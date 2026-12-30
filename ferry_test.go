//go:build !windows

package main

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestCards(t *testing.T) {
	for n, want := range map[string]string{
		"Intel(R) Wi-Fi 6E AX211 160MHz": "good", "Realtek 8852CE WiFi 6E PCI-E NIC": "drops", "MediaTek Wi-Fi 6 MT7921 Wireless LAN Card": "rough",
		"Qualcomm FastConnect 7800": "no", "Intel(R) Wireless-AC 9260 160MHz": "no", "Realtek 8821CE Wireless LAN": "unknown",
	} {
		if got := cardLevel(n); got != want {
			t.Error(n, got, want)
		}
	}
}

func FuzzExif(f *testing.F) {
	f.Add([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, b []byte) { withExif([]byte{0xFF, 0xD8, 0xFF, 0xD9}, exifFromHEIC(b)) })
}
