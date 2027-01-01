//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ferry/airplay"
)

func testApp(t *testing.T) *App {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(dataDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	return newApp(c)
}

func do(h http.Handler, method, url, body, remote string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, strings.NewReader(body))
	r.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i] == "Host" {
			r.Host = hdr[i+1]
		} else {
			r.Header.Set(hdr[i], hdr[i+1])
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const lan = "192.168.1.20:5000"

func TestTV(t *testing.T) {
	a := testApp(t)
	for _, bad := range []string{"", "8.8.8.8", "tv.example.com", "192.168.1.5:22", "-h"} {
		if a.startTV("", bad, false) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if a.answerTV("1234") == nil {
		t.Error("took a code with no TV waiting")
	}
	if a.showScreen(`\\.\DISPLAY9`) == nil || a.extend(true) == nil || a.cfg.forTV() != "" {
		t.Error("took a screen that isn't there")
	}
	a.tv.run, a.tv.now = 7, tvStatus{Status: "connecting"}
	a.tvEvent(6, tvEvent{Event: "on"})
	if a.tv.now.Status != "connecting" {
		t.Error("an old connection changed the status")
	}
	a.tvEvent(7, tvEvent{Event: "error", Why: airplay.ErrIdentity})
	a.tvEvent(7, tvEvent{Event: "ended"})
	if n := a.tv.now; n.Status != "error" || !n.Again || n.Error != tvErrors[airplay.ErrIdentity] {
		t.Error(n)
	}
	a.foundTV(airplay.TV{ID: "1", Name: "A"})
	a.foundTV(airplay.TV{ID: "1", Name: "B"})
	if len(a.tv.list) != 1 || a.tv.list[0].Name != "B" {
		t.Error(a.tv.list)
	}
}

// Codes and choices of a screen go to the second copy on one line each. A code
// can be any password.
func TestOrders(t *testing.T) {
	a := testApp(t)
	r, w := io.Pipe()
	a.tv.in, a.tv.now = w, tvStatus{Status: "password"}
	go a.answerTV(` {"screen":"x"} `)
	var got tvOrder
	if err := json.NewDecoder(r).Decode(&got); err != nil || got.Screen != nil || got.Code == nil || *got.Code != `{"screen":"x"}` {
		t.Error(got, err)
	}
}

// After the second copy has ended, choices are kept for the next time.
func TestChoiceWithoutTV(t *testing.T) {
	a := testApp(t)
	a.tv.now = tvStatus{Status: "error"}
	if err := a.setScreens(func(c *Config) { c.TVExtend = true }); err != nil || a.config().forTV() != ownScreen {
		t.Error(err, a.config().forTV())
	}
	if a.setVolume(50) == nil {
		t.Error("changed the volume of nothing")
	}
	r, w := io.Pipe()
	r.Close() // it ended, but Ferry hasn't noticed yet
	a.tv.in = w
	if err := a.setScreens(func(c *Config) { c.TVExtend = false }); err != nil || a.config().TVExtend {
		t.Error(err)
	}
}

// Waiting requests must wake for news, and a slow phone must not block others.
func TestWait(t *testing.T) {
	a := testApp(t)
	h, p := a.phoneHandler(), "/p/"+a.cfg.Token
	do(h, "GET", p+"/state", "", lan)
	v := strconv.FormatUint(a.ver, 10)
	got := make(chan string, 1)
	go func() { got <- do(h, "GET", p+"/state?v="+v, "", lan).Body.String() }()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-got:
		t.Fatal("answered with nothing new")
	default:
	}
	a.queue(&Item{ID: "x", Kind: "text", Text: "hello"})
	select {
	case s := <-got:
		if !strings.Contains(s, "hello") {
			t.Error(s)
		}
	case <-time.After(2 * time.Second):
		t.Error("news never arrived")
	}
}

// The window reads these lists directly, so none may be null.
func TestStateHasNoNulls(t *testing.T) {
	a := testApp(t)
	k := []string{"Host", "127.0.0.1:" + pcPort, "X-Ferry-Key", a.cfg.PCKey}
	for _, u := range []string{"/state", "/tools"} {
		if s := do(a.pcHandler(), "GET", u, "", "127.0.0.1:1", k...).Body.String(); strings.Contains(s, "null") {
			t.Error(u, s)
		}
	}
	if s := do(a.phoneHandler(), "GET", "/p/"+a.cfg.Token+"/state", "", lan).Body.String(); strings.Contains(s, "null") {
		t.Error(s)
	}
}

func TestThumb(t *testing.T) {
	a := testApp(t)
	_ = a
	src := image.NewRGBA(image.Rect(0, 0, 900, 600)) // red on the left, blue on the right
	for i := 0; i < len(src.Pix); i += 4 {
		if i/4%900 < 450 {
			src.Pix[i] = 255
		} else {
			src.Pix[i+2] = 255
		}
		src.Pix[i+3] = 255
	}
	var b bytes.Buffer
	jpeg.Encode(&b, src, nil)
	tiff := []byte("II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00")
	p := filepath.Join(t.TempDir(), "a.jpg")
	os.WriteFile(p, withExif(b.Bytes(), tiff), 0o600)
	for range 2 { // made, then read back
		out, err := thumbnail(p)
		if err != nil {
			t.Fatal(err)
		}
		m, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil || m.Bounds().Dx() != 320 || m.Bounds().Dy() != 320 {
			t.Fatal(err, m.Bounds())
		}
		// Turned a quarter clockwise, left becomes top.
		r, _, bl, _ := m.At(160, 20).RGBA()
		r2, _, bl2, _ := m.At(160, 300).RGBA()
		if r < bl || r2 > bl2 {
			t.Error("not turned the right way")
		}
	}
	if _, err := thumbnail(filepath.Join(t.TempDir(), "none.jpg")); err == nil {
		t.Error("made a picture from nothing")
	}
}

func FuzzOrientation(f *testing.F) {
	f.Add([]byte("\xff\xd8\xff\xe1\x00\x22Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, b []byte) { jpegOrientation(bufio.NewReader(bytes.NewReader(b))) })
}

// The photo converter is stored packed, so the window has to be told.
func TestPackedConverter(t *testing.T) {
	a := testApp(t)
	w := do(a.pcHandler(), "GET", "/lib/libheif.wasm", "", "127.0.0.1:1", "Host", "127.0.0.1:"+pcPort, "X-Ferry-Key", a.cfg.PCKey)
	r, err := gzip.NewReader(w.Body)
	if err != nil || w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal(w.Code, w.Header(), err)
	}
	if b, err := io.ReadAll(r); err != nil || !bytes.HasPrefix(b, []byte("\x00asm")) {
		t.Error(len(b), err)
	}
}

// Ferry can be closed while a file arrives. Only its own leftovers may go.
func TestUnfinished(t *testing.T) {
	dir, start := t.TempDir(), time.Now()
	old := start.Add(-time.Minute)
	for name, at := range map[string]time.Time{"incoming-123.part": old, "incoming-456.part": start.Add(time.Second), "incoming-mine.part": old, "film.part": old} {
		p := filepath.Join(dir, name)
		if err := errors.Join(os.WriteFile(p, nil, 0o600), os.Chtimes(p, at, at)); err != nil {
			t.Fatal(err)
		}
	}
	removeUnfinished(dir, start)
	for name, want := range map[string]bool{"incoming-123.part": false, "incoming-456.part": true, "incoming-mine.part": true, "film.part": true} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("%s is there: %v", name, err == nil)
		}
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		`..\..\Windows\evil.exe`: "evil.exe", "../../etc/passwd": "passwd", "..": "file", "": "file",
		"CON.txt": "_CON.txt", "nul": "_nul", "a:b*c?.jpg": "a_b_c_.jpg", "photo.jpg. . ": "photo.jpg",
		"cv\u202Efdp.exe": "cvfdp.exe", "Ünïcødé 🎉.png": "Ünïcødé 🎉.png", "a\x00b\n.txt": "ab.txt",
	} {
		if got := safeName(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	if n := safeName(strings.Repeat("é", 500) + ".jpg"); len(n) > 160 || !strings.HasSuffix(n, ".jpg") {
		t.Error("long name", len(n))
	}
}

func TestPhoneSecurity(t *testing.T) {
	a := testApp(t)
	h, p := a.phoneHandler(), "/p/"+a.cfg.Token
	for _, c := range []struct {
		url, from string
		code      int
	}{
		{p + "/state", lan, 200}, {p + "/state", "8.8.8.8:1", 403}, {"/p/wrong/state", lan, 403}, {"/p//state", lan, 403},
		{"/", lan, 403}, {"/state", lan, 403}, {"/ping", lan, 200}, {p + "/", lan, 200}, {p + "/get/none", lan, 404}, {p + "/photos/next", lan, 204},
	} {
		if w := do(h, "GET", c.url, "", c.from); w.Code != c.code {
			t.Errorf("%s from %s: %d, want %d", c.url, c.from, w.Code, c.code)
		}
	}
	a.cfg.Clip = false
	if w := do(h, "GET", p+"/clip", "", lan); w.Code != 403 {
		t.Error("clipboard readable while off")
	}
	for _, bad := range []string{"javascript:alert(1)", `file:///C:/Windows/System32/calc.exe`, "ms-settings:", `\\host\share`, ""} {
		if w := do(h, "POST", p+"/open", bad, lan); w.Code != 400 {
			t.Errorf("opened %q", bad)
		}
	}
	if len(fake.opened) != 0 {
		t.Error("opened", fake.opened)
	}
}

func TestPCSecurity(t *testing.T) {
	a := testApp(t)
	h, k, good := a.pcHandler(), a.cfg.PCKey, "127.0.0.1:"+pcPort
	for i, c := range []struct {
		method, url string
		code        int
		hdr         []string
	}{
		{"GET", "/state", 403, []string{"Host", good}},
		{"GET", "/state", 403, []string{"Host", "evil.example:" + pcPort, "X-Ferry-Key", k}},
		{"GET", "/state", 200, []string{"Host", good, "Cookie", "ferry=" + k}},
		{"POST", "/do/unpair", 403, []string{"Host", good, "Cookie", "ferry=" + k}},
		{"POST", "/addpath", 403, []string{"Host", good}},
	} {
		if w := do(h, c.method, c.url, "{}", "127.0.0.1:1", c.hdr...); w.Code != c.code {
			t.Errorf("%d: %d want %d", i, w.Code, c.code)
		}
	}
}

func TestShareNoOverwriteAndCutOff(t *testing.T) {
	a := testApp(t)
	h, p := a.phoneHandler(), "/p/"+a.cfg.Token
	for i := 0; i < 2; i++ {
		var b bytes.Buffer
		m := multipart.NewWriter(&b)
		f, _ := m.CreateFormFile("file", "../../IMG_1.JPG")
		io.WriteString(f, strings.Repeat("x", i+1))
		m.Close()
		if w := do(h, "POST", p+"/share", b.String(), lan, "Content-Type", m.FormDataContentType()); w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
	}
	for n, want := range map[string]string{"IMG_1.JPG": "x", "IMG_1 (2).JPG": "xx"} {
		if b, err := os.ReadFile(filepath.Join(a.cfg.Folder, n)); err != nil || string(b) != want {
			t.Error(n, string(b), err)
		}
	}
	if _, err := a.receive("half.mov", strings.NewReader("abc"), 10); err == nil {
		t.Error("kept a cut-off file")
	}
	if l, _ := os.ReadDir(a.cfg.Folder); len(l) != 2 {
		t.Error("leftovers", l)
	}
}

func TestCollect(t *testing.T) {
	a := testApp(t)
	h, p := a.phoneHandler(), "/p/"+a.cfg.Token
	d := t.TempDir()
	for _, n := range []string{"1.jpg", "2.mov", "notes.pdf"} {
		os.WriteFile(filepath.Join(d, n), []byte(n), 0o600)
		if err := a.addPath(filepath.Join(d, n)); err != nil {
			t.Fatal(err)
		}
	}
	get := func(u string) string { return do(h, "GET", p+u, "", lan).Body.String() }
	got := get("/photos/count") + get("/photos/next") + get("/photos/next") + get("/photos/count") + get("/files/count") + get("/files/next")
	if got != "21.jpg2.mov01notes.pdf" {
		t.Error(got)
	}
	if err := a.addPath(d); err == nil {
		t.Error("accepted a folder")
	}
}

func FuzzExif(f *testing.F) {
	f.Add([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, b []byte) { withExif([]byte{0xFF, 0xD8, 0xFF, 0xD9}, exifFromHEIC(b)) })
}

func TestFolderAndMemory(t *testing.T) {
	a := testApp(t)
	if a.cfg.Folder != downloadsDir() {
		t.Error(a.cfg.Folder)
	}
	os.MkdirAll(a.cfg.Folder, 0o755)
	os.WriteFile(filepath.Join(a.cfg.Folder, "mine.txt"), []byte("not from the phone"), 0o600)
	a.receive("photo.jpg", strings.NewReader("x"), 1)
	if l := newApp(a.cfg).in; len(l) != 1 || l[0].Name != "photo.jpg" {
		t.Error("remembered", l)
	}

	// A copy from before 3.4 had its own folder.
	os.Remove(receivedFile())
	os.MkdirAll(oldFolder(), 0o755)
	os.WriteFile(filepath.Join(oldFolder(), "old.jpg"), []byte("x"), 0o600)
	a.cfg.Folder = oldFolder()
	saveConfig(a.cfg)
	c, err := loadConfig()
	if err != nil || c.Folder != downloadsDir() {
		t.Error(c.Folder, err)
	}
	if l := newApp(c).in; len(l) != 1 || l[0].Name != "old.jpg" {
		t.Error("lost the old files", l)
	}
	c.Folder = oldFolder() // chosen on purpose now
	saveConfig(c)
	if c, _ = loadConfig(); c.Folder != oldFolder() {
		t.Error("changed a folder that was chosen", c.Folder)
	}
}
