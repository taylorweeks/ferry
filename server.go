package main

import (
	"bytes"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ferry/airplay"
	"ferry/screens"
)

//go:embed web
var webFS embed.FS

const maxText = 4 << 20

// handler answers a request. An error becomes the reply.
type handler func(w http.ResponseWriter, r *http.Request) error

// problem is an error with its own HTTP status.
type problem struct {
	code int
	text string
}

func (p problem) Error() string { return p.text }

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	err := h(w, r)
	if err == nil {
		return
	}
	p := problem{500, err.Error()}
	if !errors.As(err, &p) {
		log.Print(r.URL.Path, ": ", err)
	}
	http.Error(w, p.text, p.code)
}

func say(w io.Writer, s string) error {
	_, err := io.WriteString(w, s)
	return err
}

func sendJSON(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func isLocal(ip netip.Addr) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

func common(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
}

func page(name string) handler {
	return func(w http.ResponseWriter, _ *http.Request) error {
		b, err := webFS.ReadFile("web/" + name)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval'; img-src 'self' data: blob:; media-src 'self'; connect-src 'self' http:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, err = w.Write(b)
		return err
	}
}

// ---------- phone side ----------

var linkRe = regexp.MustCompile(`https?://[^\s<>"]+`)

func webLink(s string) string {
	l := linkRe.FindString(s)
	u, err := url.Parse(l)
	if err != nil || u.Host == "" || len(l) > 8000 {
		return ""
	}
	return u.String()
}

// field reads one value from a form, a JSON body or a plain body.
func field(w http.ResponseWriter, r *http.Request, name string) (string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxText)
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "multipart/form-data", "application/x-www-form-urlencoded":
		if err := r.ParseMultipartForm(maxText); err != nil && !errors.Is(err, http.ErrNotMultipart) {
			return "", err
		}
		return r.PostFormValue(name), nil
	}
	b, err := io.ReadAll(r.Body)
	if err != nil || ct != "application/json" {
		return string(b), err
	}
	var m map[string]any
	err = json.Unmarshal(b, &m)
	s, _ := m[name].(string)
	return s, err
}

func (a *App) phoneHandler() http.Handler {
	m := http.NewServeMux()
	on := func(pattern string, h handler) { m.Handle(pattern, h) }
	on("GET /{$}", page("phone.html"))
	on("GET /state", a.phoneState)
	for _, kind := range []string{"photos", "files"} {
		on("GET /"+kind+"/count", func(w http.ResponseWriter, _ *http.Request) error {
			n, _ := a.nextFor(kind)
			w.Header().Set("Content-Type", "text/plain")
			return say(w, strconv.Itoa(n))
		})
		on("GET /"+kind+"/next", func(w http.ResponseWriter, _ *http.Request) error { return a.phoneNext(w, kind) })
	}
	on("GET /get/{id}", a.phoneGet)
	on("POST /upload", func(w http.ResponseWriter, r *http.Request) error {
		_, err := a.receive(r.URL.Query().Get("name"), r.Body, r.ContentLength)
		return err
	})
	on("POST /share", a.phoneShare)
	on("POST /done", func(w http.ResponseWriter, r *http.Request) error {
		id, err := field(w, r, "id")
		a.markTaken(id, true)
		return err
	})
	on("POST /text", func(w http.ResponseWriter, r *http.Request) error {
		s, err := field(w, r, "text")
		if err != nil || strings.TrimSpace(s) == "" {
			return problem{400, "There was no text to send."}
		}
		a.arrived(textItem(s))
		if r.URL.Query().Has("copy") && a.config().Clip && writeClipboard(s) == nil {
			return say(w, "Sent. It's ready to paste on your PC.")
		}
		return say(w, "Sent to your PC")
	})
	on("POST /open", func(w http.ResponseWriter, r *http.Request) error {
		s, err := field(w, r, "url")
		l := webLink(s)
		if err != nil || l == "" {
			return problem{400, "That wasn't a web link."}
		}
		if err := openExternal(l); err != nil {
			return err
		}
		return say(w, "Opened on your PC")
	})
	clip := func(h handler) handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			if !a.config().Clip {
				return problem{403, "Clipboard sharing is turned off in Ferry's settings on the PC."}
			}
			return h(w, r)
		}
	}
	on("GET /clip", clip(func(w http.ResponseWriter, _ *http.Request) error {
		s, err := readClipboard()
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		return say(w, s)
	}))
	on("POST /clip", clip(func(w http.ResponseWriter, r *http.Request) error {
		s, err := field(w, r, "text")
		if err != nil || s == "" {
			return problem{400, "There was no text to copy."}
		}
		if err := writeClipboard(s); err != nil {
			return err
		}
		return say(w, "Copied to your PC's clipboard")
	}))

	return handler(func(w http.ResponseWriter, r *http.Request) error {
		common(w)
		from, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !isLocal(from.Addr().Unmap()) {
			return problem{403, "Ferry only talks to devices on your own network."}
		}
		if r.URL.Path == "/ping" { // lets the phone page check the PC's .local name
			w.Header().Set("Access-Control-Allow-Origin", "*")
			return say(w, "ferry")
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/p/")
		token, rest, _ := strings.Cut(rest, "/")
		c := a.config()
		if !ok || !same(token, c.Token) {
			return problem{403, "This link isn't paired with this PC. Open Ferry on the PC and scan the code again."}
		}
		if !c.Paired {
			if err := a.setConfig(func(c *Config) { c.Paired = true }); err != nil {
				log.Print(err)
			}
		}
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = "/"+rest, ""
		m.ServeHTTP(w, r)
		return nil
	})
}

func (a *App) phoneState(w http.ResponseWriter, r *http.Request) error {
	defer a.phoneHere()()
	if v := r.URL.Query().Get("v"); v != "" {
		a.wait(r.Context(), v, 25*time.Second)
	}
	host, _ := os.Hostname()
	a.mu.Lock()
	s := map[string]any{"v": strconv.FormatUint(a.ver, 10), "pc": host, "clip": a.cfg.Clip,
		"items": copies(a.out, func(it *Item) bool { return !it.gone })}
	a.mu.Unlock()
	return sendJSON(w, s)
}

// nextFor counts what a shortcut can collect, and returns the oldest one.
func (a *App) nextFor(kind string) (n int, first Item) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, it := range a.out {
		photo := it.Kind == "photo" || it.Kind == "video"
		if !it.Taken && it.Kind != "text" && photo == (kind == "photos") {
			n++
			first = *it // the newest come first
		}
	}
	return n, first
}

func openWaiting(it Item) (*os.File, error) {
	f, err := os.Open(it.path)
	if err != nil {
		return nil, problem{410, it.Name + " was moved or deleted on the PC."}
	}
	return f, nil
}

func describe(w http.ResponseWriter, it Item, how string) {
	w.Header().Set("Content-Type", typeOf(it.Name))
	if v := mime.FormatMediaType(how, map[string]string{"filename": it.Name}); v != "" {
		how = v
	}
	w.Header().Set("Content-Disposition", how)
}

func (a *App) phoneNext(w http.ResponseWriter, kind string) error {
	n, it := a.nextFor(kind)
	if n == 0 {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	f, err := openWaiting(it)
	if err != nil {
		a.markTaken(it.ID, false) // don't block the ones behind it
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	describe(w, it, "attachment")
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	if _, err := io.CopyN(w, f, st.Size()); err == nil {
		a.markTaken(it.ID, false)
	}
	return nil // too late to say anything else
}

func (a *App) phoneGet(w http.ResponseWriter, r *http.Request) error {
	it, ok := a.item(r.PathValue("id"))
	if !ok || it.Kind == "text" || it.in {
		return problem{404, "That file isn't waiting any more."}
	}
	f, err := openWaiting(it)
	if err != nil {
		return err
	}
	defer f.Close()
	look := r.URL.Query().Has("view") && (it.Kind == "photo" || it.Kind == "video")
	if look { // that isn't collecting it
		describe(w, it, "inline")
	} else {
		describe(w, it, "attachment")
	}
	http.ServeContent(w, r, "", it.At, f)
	if r.Context().Err() == nil && !look {
		a.markTaken(it.ID, false)
	}
	return nil
}

// phoneShare takes what the "Send to PC" shortcut posts.
func (a *App) phoneShare(w http.ResponseWriter, r *http.Request) error {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "multipart/form-data" {
		it, err := a.receive("From iPhone"+extFor(ct), r.Body, r.ContentLength)
		if err != nil {
			return err
		}
		return say(w, "Sent "+it.Name)
	}
	parts, err := r.MultipartReader()
	if err != nil {
		return problem{400, err.Error()}
	}
	var names []string
	for {
		p, err := parts.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return problem{400, err.Error()}
		}
		name, ct := p.FileName(), p.Header.Get("Content-Type")
		if name == "" && (ct == "" || strings.HasPrefix(ct, "text/plain")) {
			b, err := io.ReadAll(io.LimitReader(p, maxText))
			if err != nil {
				return problem{400, err.Error()}
			}
			if s := strings.TrimSpace(string(b)); s != "" {
				a.arrived(textItem(s))
				names = append(names, "text")
			}
			continue
		}
		if name == "" {
			name = "From iPhone"
		}
		if filepath.Ext(name) == "" {
			name += extFor(ct)
		}
		it, err := a.receive(name, p, -1)
		if err != nil {
			return err
		}
		names = append(names, it.Name)
	}
	if len(names) == 0 {
		return problem{400, "Nothing arrived. Check that the shortcut's form field is set to File."}
	}
	return say(w, "Sent "+strings.Join(names, ", "))
}

// ---------- PC side ----------

func (a *App) pcHandler() http.Handler {
	m := http.NewServeMux()
	on := func(pattern string, h handler) { m.Handle(pattern, h) }
	on("GET /{$}", page("pc.html"))
	sub, _ := fs.Sub(webFS, "web/lib")
	lib := http.StripPrefix("/lib/", http.FileServerFS(sub))
	on("GET /lib/", func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "private, max-age=600")
		if strings.HasSuffix(r.URL.Path, ".wasm") { // packed, which makes Ferry.exe smaller
			r.URL.Path += ".gz"
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/wasm")
		}
		lib.ServeHTTP(w, r)
		return nil
	})
	on("GET /state", a.pcState)
	on("GET /in/{id}", func(w http.ResponseWriter, r *http.Request) error {
		it, _ := a.item(r.PathValue("id"))
		if !it.Heic {
			return problem{404, "Not found"}
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, r, it.path)
		return nil
	})
	on("GET /thumb/{id}", a.pcThumb)
	on("GET /screen", page("screen.html"))
	on("GET /screen/data", a.screenData)
	on("POST /jpg/{id}", a.pcJPG)
	on("POST /add", a.pcAdd)
	on("POST /do/{what}", a.pcDo)
	on("POST /show", func(http.ResponseWriter, *http.Request) error { a.showWindow(); return nil })
	on("POST /addpath", func(_ http.ResponseWriter, r *http.Request) error {
		var q struct{ Path string }
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&q); err != nil {
			return problem{400, err.Error()}
		}
		if err := a.addPath(q.Path); err != nil {
			return problem{400, err.Error()}
		}
		if a.config().Notify {
			notify("Ready for your iPhone", filepath.Base(q.Path)+" is waiting on the Ferry page.")
		}
		return nil
	})

	return handler(func(w http.ResponseWriter, r *http.Request) error {
		common(w)
		// The Host check stops web pages from reaching this through a fake domain.
		if r.Host != "127.0.0.1:"+pcPort && r.Host != "localhost:"+pcPort {
			return problem{403, "forbidden"}
		}
		key := a.config().PCKey
		if r.Method == "GET" && (r.URL.Path == "/" || r.URL.Path == "/screen") && same(r.URL.Query().Get("k"), key) {
			http.SetCookie(w, &http.Cookie{Name: "ferry", Value: key, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 31536000})
			http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
			return nil
		}
		ok := same(r.Header.Get("X-Ferry-Key"), key)
		if c, err := r.Cookie("ferry"); err == nil && same(c.Value, key) {
			ok = r.Method == "GET" || r.Header.Get("X-Ferry") == "1" // header can't be sent cross-site
		}
		if !ok {
			return problem{403, "Open Ferry from its icon by the clock."}
		}
		m.ServeHTTP(w, r)
		return nil
	})
}

func (a *App) pcState(w http.ResponseWriter, r *http.Request) error {
	if v := r.URL.Query().Get("v"); v != "" {
		most := 25 * time.Second
		if len(addresses()) == 0 {
			most = 3 * time.Second // watch for the network coming back
		}
		a.wait(r.Context(), v, most)
	}
	ips := addresses()
	addr, all, extra := a.address(ips), screens.List(), screens.Ready()
	a.mu.Lock()
	c := a.cfg
	s := map[string]any{
		"v": strconv.FormatUint(a.ver, 10), "version": version, "build": buildNumber(), "update": a.update, "out": copies(a.out, nil), "in": copies(a.in, nil),
		"online": a.online, "paired": c.Paired, "link": "", "addr": addr, "ips": ips, "settings": c.Settings, "name": pcName(), "screen": "", "displays": all, "extraDriver": extra,
		"tv": map[string]any{"list": append([]airplay.TV{}, a.tv.list...), "scanning": a.tv.scanning, "now": a.tv.now},
	}
	if a.phone.now != nil {
		s["screen"] = a.phone.now.name
	}
	a.mu.Unlock()
	if addr != "" {
		s["link"] = "http://" + addr + ":" + phonePort + "/p/" + c.Token + "/"
	}
	return sendJSON(w, s)
}

func (a *App) pcThumb(w http.ResponseWriter, r *http.Request) error {
	it, _ := a.item(r.PathValue("id"))
	t := typeOf(it.Name)
	if !strings.HasPrefix(t, "image/") {
		return problem{404, "Not found"}
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if t == "image/webp" || t == "image/bmp" { // the window can draw these; Go can't
		w.Header().Set("Content-Type", t)
		http.ServeFile(w, r, it.path)
		return nil
	}
	b, err := thumbnail(it.path)
	if err != nil {
		return problem{404, err.Error()}
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, err = w.Write(b)
	return err
}

// pcAdd queues a file that was dropped on the window.
func (a *App) pcAdd(_ http.ResponseWriter, r *http.Request) error {
	dir := filepath.Join(a.tmp, newKey())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, n, err := store(dir, r.Body, r.ContentLength)
	p := filepath.Join(dir, safeName(r.URL.Query().Get("name")))
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		os.RemoveAll(dir)
		return err
	}
	it := fileItem(p, n)
	it.temp = true
	a.queue(it)
	return nil
}

// pcJPG saves the JPG that Ferry's window made from a HEIC photo, and moves
// the original into a subfolder. An empty body means it couldn't be converted.
func (a *App) pcJPG(w http.ResponseWriter, r *http.Request) error {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<20))
	if err != nil {
		return problem{400, err.Error()}
	}
	a.mu.Lock()
	it := find(a.in, r.PathValue("id"))
	if it == nil || !it.Heic {
		a.mu.Unlock()
		return nil
	}
	it.Heic = false
	src := it.path
	a.changedLocked()
	a.mu.Unlock()
	if len(b) == 0 {
		return nil
	}
	orig, err := os.ReadFile(src)
	if err != nil {
		return problem{410, err.Error()}
	}
	b = withExif(b, exifFromHEIC(orig))
	dir, name := filepath.Split(src)
	dst, _, err := a.save(dir, strings.TrimSuffix(name, filepath.Ext(name))+".jpg", bytes.NewReader(b), -1)
	if err != nil {
		return err
	}
	keep := filepath.Join(dir, "HEIC originals")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		log.Print(err)
	} else if _, err := a.place(src, keep, name); err != nil {
		log.Print(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	it.path, it.Name, it.Size = dst, filepath.Base(dst), int64(len(b))
	a.rememberLocked()
	a.changedLocked()
	return nil
}

// Only these open directly. Anything else, like a program, is shown in its folder.
var openable = regexp.MustCompile(`(?i)\.(jpe?g|png|gif|webp|hei[cf]|tiff?|bmp|mov|mp4|m4v|mp3|m4a|wav|pdf|txt|csv|docx|xlsx|pptx)$`)

func (a *App) pcDo(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		ID, Text, Value string
		On              bool
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxText)).Decode(&q); err != nil {
		return problem{400, err.Error()}
	}
	if err := a.act(r.PathValue("what"), q.ID, q.Text, q.Value, q.On); err != nil {
		log.Print(r.URL.Path, ": ", err)
		return problem{400, err.Error()}
	}
	return nil
}

// act does what a button in the window asks for.
func (a *App) act(what, id, text, value string, on bool) error {
	it, found := a.item(id)
	switch what {
	case "text":
		if strings.TrimSpace(text) == "" {
			return errors.New("Type some text first.")
		}
		a.queue(textItem(text))
	case "remove":
		a.remove(func(it *Item) bool { return it.ID == id })
	case "cleartaken":
		a.remove(func(it *Item) bool { return it.Taken })
	case "pickfolder":
		if p, err := pickFolder(); err != nil || p == "" {
			return err
		} else {
			return a.set("folder", p, false)
		}
	case "copy", "link", "open", "reveal":
		if !found {
			return nil
		}
		switch l := webLink(it.Text); {
		case what == "copy":
			return writeClipboard(it.Text)
		case what == "link" && l != "":
			return openExternal(l)
		case what == "open" && openable.MatchString(it.path):
			return openExternal(it.path)
		case it.path != "":
			return revealFile(it.path)
		}
	case "folder":
		return a.openFolder()
	case "set":
		return a.set(id, value, on)
	case "unpair":
		return a.setConfig(func(c *Config) { c.Token, c.Paired = newKey(), false })
	case "tvscan":
		a.scanTVs()
	case "tvstart":
		return a.startTV(id, value, on)
	case "tvcode":
		return a.answerTV(value)
	case "tvstop":
		a.tvTurn.Lock()
		defer a.tvTurn.Unlock()
		a.stopTV()
	case "tvscreen":
		return a.showScreen(value)
	case "tvvolume":
		volume, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		return a.setVolume(volume)
	case "identify":
		identify(screens.List())
	case "tvextend":
		return a.extend(on)
	case "extraremove":
		return a.removeExtraDriver()
	case "arrange":
		return openExternal("ms-settings:display")
	case "screenstop":
		a.stopScreen()
	case "tvforget":
		if err := os.Remove(tvFile()); !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case "look":
		return a.look()
	case "update":
		return a.restart()
	case "site":
		return openExternal("https://github.com/taylorweeks/ferry/releases/latest")
	case "quit":
		closeSoon()
	default:
		return errors.New("Ferry doesn't know that button.")
	}
	return nil
}

func (a *App) openFolder() error {
	d := a.config().Folder
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	return openExternal(d)
}

func (a *App) set(name, value string, on bool) error {
	if name == "folder" {
		value = filepath.Clean(strings.Trim(strings.TrimSpace(value), `"`))
		if !filepath.IsAbs(value) {
			return errors.New(`Enter the whole path, like C:\Users\You\Pictures.`)
		}
		if err := os.MkdirAll(value, 0o755); err != nil {
			return fmt.Errorf("Ferry can't use that folder: %w", err)
		}
	}
	if name == "rightMenu" || name == "startup" || name == "startMenu" {
		if err := setSystem(name, on); err != nil {
			return err
		}
	}
	if name == "screens" {
		defer func() { go a.receiveScreens(a.config().Screens) }()
	}
	return a.setConfig(func(c *Config) {
		switch name {
		case "folder":
			c.Folder = value
		case "addr":
			c.Addr = value
		default:
			if s := c.toggle(name); s != nil {
				*s = on
			}
		}
	})
}

// applySystemSettings refreshes Windows entries in case Ferry.exe was moved.
func (a *App) applySystemSettings() {
	c := a.config()
	for _, name := range []string{"rightMenu", "startup", "startMenu"} {
		if *c.toggle(name) {
			if err := setSystem(name, true); err != nil {
				log.Print(err)
			}
		}
	}
}

func (a *App) showWindow() {
	if err := openWindow(pcURL("/?k=" + a.config().PCKey)); err != nil {
		log.Print(err)
	}
}
