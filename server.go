package main

import (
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
)

//go:embed web
var webFS embed.FS

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func sendJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	log.Print(err)
	http.Error(w, err.Error(), code)
}

func common(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
}

func page(w http.ResponseWriter, name string) {
	b, err := webFS.ReadFile("web/" + name)
	if err != nil {
		http.Error(w, "missing page", 500)
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval'; img-src 'self' data: blob:; media-src 'self'; connect-src 'self' http:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

func disposition(kind, name string) string {
	if v := mime.FormatMediaType(kind, map[string]string{"filename": name}); v != "" {
		return v
	}
	return kind
}

// ---------- phone side ----------

var linkRe = regexp.MustCompile(`https?://[^\s<>"]+`)

func webLink(s string) string {
	l := linkRe.FindString(s)
	u, err := url.Parse(l)
	if l == "" || err != nil || u.Host == "" || len(l) > 8000 {
		return ""
	}
	return u.String()
}

// field reads one value from a form, a JSON body or a plain body.
func field(w http.ResponseWriter, r *http.Request, name string) (string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "multipart/form-data", "application/x-www-form-urlencoded":
		if err := r.ParseMultipartForm(4 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
			return "", err
		}
		return r.PostFormValue(name), nil
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return "", err
	}
	if ct == "application/json" {
		m := map[string]any{}
		if err := json.Unmarshal(b, &m); err != nil {
			return "", err
		}
		s, _ := m[name].(string)
		return s, nil
	}
	return string(b), nil
}

func (a *App) phoneHandler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { a.page(w, r) })
	m.HandleFunc("GET /state", a.phoneState)
	for _, kind := range []string{"photos", "files"} {
		m.HandleFunc("GET /"+kind+"/count", func(w http.ResponseWriter, r *http.Request) { a.phoneCount(w, kind) })
		m.HandleFunc("GET /"+kind+"/next", func(w http.ResponseWriter, r *http.Request) { a.phoneNext(w, kind) })
	}
	m.HandleFunc("GET /get/{id}", a.phoneGet)
	m.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		if _, err := a.receive(r.URL.Query().Get("name"), r.Body, r.ContentLength); err != nil {
			fail(w, 500, err)
			return
		}
		fmt.Fprint(w, "ok")
	})
	m.HandleFunc("POST /share", a.phoneShare)
	m.HandleFunc("POST /done", func(w http.ResponseWriter, r *http.Request) {
		id, _ := field(w, r, "id")
		a.markTaken(id, true)
	})
	m.HandleFunc("POST /text", func(w http.ResponseWriter, r *http.Request) {
		s, err := field(w, r, "text")
		if err != nil || strings.TrimSpace(s) == "" {
			http.Error(w, "There was no text to send.", 400)
			return
		}
		a.arrived(&Item{ID: newKey(), Kind: "text", Text: s, At: time.Now()})
		if r.URL.Query().Has("copy") && a.config().Clip && writeClipboard(s) == nil {
			fmt.Fprint(w, "Sent. It's ready to paste on your PC.")
			return
		}
		fmt.Fprint(w, "Sent to your PC")
	})
	m.HandleFunc("POST /open", func(w http.ResponseWriter, r *http.Request) {
		s, err := field(w, r, "url")
		l := webLink(s)
		if err != nil || l == "" {
			http.Error(w, "That wasn't a web link.", 400)
			return
		}
		if err := openExternal(l); err != nil {
			fail(w, 500, err)
			return
		}
		fmt.Fprint(w, "Opened on your PC")
	})
	m.HandleFunc("GET /clip", func(w http.ResponseWriter, r *http.Request) {
		if !a.config().Clip {
			http.Error(w, "Clipboard sharing is turned off in Ferry's settings on the PC.", 403)
			return
		}
		s, err := readClipboard()
		if err != nil {
			fail(w, 500, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, s)
	})
	m.HandleFunc("POST /clip", func(w http.ResponseWriter, r *http.Request) {
		if !a.config().Clip {
			http.Error(w, "Clipboard sharing is turned off in Ferry's settings on the PC.", 403)
			return
		}
		s, err := field(w, r, "text")
		if err != nil || s == "" {
			http.Error(w, "There was no text to copy.", 400)
			return
		}
		if err := writeClipboard(s); err != nil {
			fail(w, 500, err)
			return
		}
		fmt.Fprint(w, "Copied to your PC's clipboard")
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		common(w)
		ap, err := netip.ParseAddrPort(r.RemoteAddr)
		ip := ap.Addr().Unmap()
		if err != nil || !(ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
			http.Error(w, "Ferry only talks to devices on your own network.", 403)
			return
		}
		if r.URL.Path == "/ping" { // lets the phone page check the PC's .local name
			w.Header().Set("Access-Control-Allow-Origin", "*")
			fmt.Fprint(w, "ferry")
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/p/")
		token, rest, _ := strings.Cut(rest, "/")
		if !ok || !same(token, a.config().Token) {
			http.Error(w, "This link isn't paired with this PC. Open Ferry on the PC and scan the code again.", 403)
			return
		}
		a.paired()
		r2 := r.Clone(r.Context())
		r2.URL.Path, r2.URL.RawPath = "/"+rest, ""
		m.ServeHTTP(w, r2)
	})
}

func (a *App) page(w http.ResponseWriter, _ *http.Request) { page(w, "phone.html") }

func (a *App) paired() {
	if !a.config().Paired {
		if err := a.setConfig(func(c *Config) { c.Paired = true }); err != nil {
			log.Print(err)
		}
	}
}

func (a *App) phoneState(w http.ResponseWriter, r *http.Request) {
	defer a.phoneHere()()
	if v := r.URL.Query().Get("v"); v != "" {
		a.wait(r.Context(), v, 25*time.Second)
	}
	host, _ := os.Hostname()
	a.mu.Lock()
	s := map[string]any{"v": strconv.FormatUint(a.ver, 10), "pc": host, "clip": a.cfg.Clip,
		"items": copies(a.out, func(it *Item) bool { return !it.gone })}
	a.mu.Unlock()
	sendJSON(w, s)
}

func (a *App) nextFor(kind string) (n int, first Item) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := len(a.out) - 1; i >= 0; i-- { // oldest first
		it := a.out[i]
		pic := it.Kind == "photo" || it.Kind == "video"
		if it.Taken || it.Kind == "text" || (kind == "photos" && !pic) || (kind == "files" && pic) {
			continue
		}
		if n++; n == 1 {
			first = *it
		}
	}
	return
}

func (a *App) phoneCount(w http.ResponseWriter, kind string) {
	n, _ := a.nextFor(kind)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprint(w, n)
}

func (a *App) phoneNext(w http.ResponseWriter, kind string) {
	n, it := a.nextFor(kind)
	if n == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	f, err := os.Open(it.path)
	if err != nil {
		a.markTaken(it.ID, false) // the file is gone; don't block the ones behind it
		fail(w, 410, errors.New(it.Name+" was moved or deleted on the PC."))
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, 500, err)
		return
	}
	w.Header().Set("Content-Type", typeOf(it.Name))
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	w.Header().Set("Content-Disposition", disposition("attachment", it.Name))
	if n, err := io.CopyN(w, f, st.Size()); err == nil && n == st.Size() {
		a.markTaken(it.ID, false)
	}
}

func (a *App) phoneGet(w http.ResponseWriter, r *http.Request) {
	it, ok := a.item(true, r.PathValue("id"))
	if !ok || it.Kind == "text" {
		http.Error(w, "That file isn't waiting any more.", 404)
		return
	}
	f, err := os.Open(it.path)
	if err != nil {
		fail(w, 410, errors.New(it.Name+" was moved or deleted on the PC."))
		return
	}
	defer f.Close()
	t := typeOf(it.Name)
	kind := "attachment"
	if r.URL.Query().Has("view") && (strings.HasPrefix(t, "image/") || strings.HasPrefix(t, "video/")) {
		kind = "inline"
	}
	w.Header().Set("Content-Type", t)
	w.Header().Set("Content-Disposition", disposition(kind, it.Name))
	http.ServeContent(w, r, "", it.At, f)
	if r.Context().Err() == nil && kind == "attachment" { // looking at a preview isn't collecting it
		a.markTaken(it.ID, false)
	}
}

// phoneShare takes what the "Send to PC" shortcut posts.
func (a *App) phoneShare(w http.ResponseWriter, r *http.Request) {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "multipart/form-data" {
		it, err := a.receive("From iPhone"+extFor(ct), r.Body, r.ContentLength)
		if err != nil {
			fail(w, 500, err)
			return
		}
		fmt.Fprint(w, "Sent "+it.Name)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, 400, err)
		return
	}
	var names []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(w, 400, err)
			return
		}
		name, pt := p.FileName(), p.Header.Get("Content-Type")
		if name == "" && (pt == "" || strings.HasPrefix(pt, "text/plain")) {
			b, err := io.ReadAll(io.LimitReader(p, 4<<20))
			if err != nil {
				fail(w, 400, err)
				return
			}
			if s := strings.TrimSpace(string(b)); s != "" {
				a.arrived(&Item{ID: newKey(), Kind: "text", Text: s, At: time.Now()})
				names = append(names, "text")
			}
			continue
		}
		if name == "" {
			name = "From iPhone"
		}
		if filepath.Ext(name) == "" {
			name += extFor(pt)
		}
		it, err := a.receive(name, p, -1)
		if err != nil {
			fail(w, 500, err)
			return
		}
		names = append(names, it.Name)
	}
	if len(names) == 0 {
		http.Error(w, "Nothing arrived. Check that the shortcut's form field is set to File.", 400)
		return
	}
	fmt.Fprint(w, "Sent "+strings.Join(names, ", "))
}

// ---------- PC side ----------

func (a *App) pcHandler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { page(w, "pc.html") })
	sub, _ := fs.Sub(webFS, "web/lib")
	lib := http.StripPrefix("/lib/", http.FileServerFS(sub))
	m.HandleFunc("GET /lib/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, max-age=600")
		lib.ServeHTTP(w, r)
	})
	m.HandleFunc("GET /state", a.pcState)
	m.HandleFunc("GET /tools", func(w http.ResponseWriter, r *http.Request) {
		sendJSON(w, map[string]any{"tools": toolStates(), "cards": append([]Card{}, wifiCards()...)})
	})
	m.HandleFunc("GET /in/{id}", func(w http.ResponseWriter, r *http.Request) {
		it, _ := a.item(false, r.PathValue("id"))
		if !it.Heic {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, r, it.path)
	})
	m.HandleFunc("GET /thumb/{id}", func(w http.ResponseWriter, r *http.Request) {
		it, ok := a.item(false, r.PathValue("id"))
		if !ok {
			it, _ = a.item(true, r.PathValue("id"))
		}
		t := typeOf(it.Name)
		if !strings.HasPrefix(t, "image/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=3600")
		if t == "image/webp" || t == "image/bmp" { // the window can draw these; Go can't
			w.Header().Set("Content-Type", t)
			http.ServeFile(w, r, it.path)
			return
		}
		b, err := thumbnail(it.path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(b)
	})
	m.HandleFunc("POST /jpg/{id}", a.pcJPG)
	m.HandleFunc("POST /add", a.pcAdd)
	m.HandleFunc("POST /do/{what}", a.pcDo)
	m.HandleFunc("POST /show", func(w http.ResponseWriter, r *http.Request) { a.showWindow() })
	m.HandleFunc("POST /addpath", func(w http.ResponseWriter, r *http.Request) {
		var q struct{ Path string }
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&q); err != nil {
			fail(w, 400, err)
			return
		}
		if err := a.addPath(q.Path); err != nil {
			fail(w, 400, err)
			return
		}
		if a.config().Notify {
			notify("Ready for your iPhone", filepath.Base(q.Path)+" is waiting on the Ferry page.")
		}
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		common(w)
		// The Host check stops web pages from reaching this through a fake domain.
		if r.Host != "127.0.0.1:"+pcPort && r.Host != "localhost:"+pcPort {
			http.Error(w, "forbidden", 403)
			return
		}
		key := a.config().PCKey
		if r.Method == "GET" && r.URL.Path == "/" && same(r.URL.Query().Get("k"), key) {
			http.SetCookie(w, &http.Cookie{Name: "ferry", Value: key, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 31536000})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		ok := same(r.Header.Get("X-Ferry-Key"), key)
		if c, err := r.Cookie("ferry"); err == nil && same(c.Value, key) {
			ok = r.Method == "GET" || r.Header.Get("X-Ferry") == "1" // header can't be sent cross-site
		}
		if !ok {
			http.Error(w, "Open Ferry from its icon by the clock.", 403)
			return
		}
		m.ServeHTTP(w, r)
	})
}

func (a *App) pcState(w http.ResponseWriter, r *http.Request) {
	if v := r.URL.Query().Get("v"); v != "" {
		max := 25 * time.Second
		if len(addresses()) == 0 {
			max = 3 * time.Second // watch for the network coming back
		}
		a.wait(r.Context(), v, max)
	}
	ips := addresses()
	addr := a.address(ips)
	a.mu.Lock()
	c, out, in, online, ver := a.cfg, copies(a.out, nil), copies(a.in, nil), a.online, a.ver
	tv := map[string]any{"list": append([]TV{}, a.tv.list...), "scanning": a.tv.scanning, "now": a.tv.now}
	a.mu.Unlock()
	link := ""
	if addr != "" {
		link = "http://" + addr + ":" + phonePort + "/p/" + c.Token + "/"
	}
	sendJSON(w, map[string]any{
		"v": strconv.FormatUint(ver, 10), "version": version, "out": out, "in": in, "online": online, "paired": c.Paired,
		"link": link, "addr": addr, "ips": ips, "tv": tv,
		"settings": map[string]any{"folder": c.Folder, "jpg": c.JPG, "clip": c.Clip, "notify": c.Notify, "rightMenu": c.RightMenu, "startup": c.Startup, "startMenu": c.StartMenu, "tvSound": c.TVSound, "tvSmooth": c.TVSmooth},
	})
}

func (a *App) pcAdd(w http.ResponseWriter, r *http.Request) {
	dir := filepath.Join(a.tmp, newKey())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fail(w, 500, err)
		return
	}
	p := filepath.Join(dir, safeName(r.URL.Query().Get("name")))
	f, err := os.Create(p)
	if err != nil {
		os.RemoveAll(dir)
		fail(w, 500, err)
		return
	}
	n, err := copyAll(f, r.Body)
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && r.ContentLength >= 0 && n != r.ContentLength {
		err = errors.New("the copy was cut off")
	}
	if err != nil {
		os.RemoveAll(dir)
		fail(w, 500, err)
		return
	}
	a.queue(&Item{ID: newKey(), Name: filepath.Base(p), Kind: kindOf(p), Size: n, At: time.Now(), path: p, temp: true})
}

// pcJPG saves the JPG that Ferry's window made from a HEIC photo, and moves
// the original into a subfolder. An empty body means it couldn't be converted.
func (a *App) pcJPG(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<20))
	if err != nil {
		fail(w, 400, err)
		return
	}
	a.mu.Lock()
	it := find(a.in, id)
	if it == nil || !it.Heic {
		a.mu.Unlock()
		return
	}
	it.Heic = false
	src := it.path
	a.changedLocked()
	a.mu.Unlock()
	if len(b) == 0 {
		return
	}
	orig, err := os.ReadFile(src)
	if err != nil {
		fail(w, 410, err)
		return
	}
	b = withExif(b, exifFromHEIC(orig))
	dir := filepath.Dir(src)
	tmp, err := os.CreateTemp(dir, "converting-*.part")
	if err != nil {
		fail(w, 500, err)
		return
	}
	_, err = tmp.Write(b)
	if e := tmp.Close(); err == nil {
		err = e
	}
	var dst string
	if err == nil {
		name := strings.TrimSuffix(filepath.Base(src), filepath.Ext(src)) + ".jpg"
		dst, err = a.place(tmp.Name(), dir, name)
	}
	if err != nil {
		os.Remove(tmp.Name())
		fail(w, 500, err)
		return
	}
	keep := filepath.Join(dir, "HEIC originals")
	if err := os.MkdirAll(keep, 0o755); err == nil {
		if _, err := a.place(src, keep, filepath.Base(src)); err != nil {
			log.Print(err)
		}
	}
	a.mu.Lock()
	it.path, it.Name, it.Size = dst, filepath.Base(dst), int64(len(b))
	a.changedLocked()
	a.mu.Unlock()
}

// Only these open directly. Anything else, like a program, is shown in its folder.
var openable = regexp.MustCompile(`(?i)\.(jpe?g|png|gif|webp|hei[cf]|tiff?|bmp|mov|mp4|m4v|mp3|m4a|wav|pdf|txt|csv|docx|xlsx|pptx)$`)

func (a *App) pcDo(w http.ResponseWriter, r *http.Request) {
	var q struct {
		ID, Text, Value string
		On              bool
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&q); err != nil {
		fail(w, 400, err)
		return
	}
	var err error
	switch r.PathValue("what") {
	case "text":
		if strings.TrimSpace(q.Text) == "" {
			err = errors.New("Type some text first.")
			break
		}
		a.queue(&Item{ID: newKey(), Kind: "text", Text: q.Text, At: time.Now()})
	case "sendclip":
		var s string
		if s, err = readClipboard(); err == nil && s == "" {
			err = errors.New("There's no text on the clipboard.")
		}
		if err == nil {
			a.queue(&Item{ID: newKey(), Kind: "text", Text: s, At: time.Now()})
		}
	case "remove":
		a.remove(q.ID)
	case "cleartaken":
		a.mu.Lock()
		var ids []string
		for _, it := range a.out {
			if it.Taken {
				ids = append(ids, it.ID)
			}
		}
		a.mu.Unlock()
		for _, id := range ids {
			a.remove(id)
		}
	case "pickfolder":
		var p string
		if p, err = pickFolder(); err == nil && p != "" {
			err = a.set("folder", p, false)
		}
	case "copy":
		if it, ok := a.item(false, q.ID); ok {
			err = writeClipboard(it.Text)
		}
	case "link":
		if it, ok := a.item(false, q.ID); ok {
			if l := webLink(it.Text); l != "" {
				err = openExternal(l)
			}
		}
	case "open":
		if it, ok := a.item(false, q.ID); ok {
			if openable.MatchString(it.path) {
				err = openExternal(it.path)
			} else {
				err = revealFile(it.path)
			}
		}
	case "reveal":
		if it, ok := a.item(false, q.ID); ok {
			err = revealFile(it.path)
		}
	case "folder":
		err = a.openFolder()
	case "tool":
		err = openTool(q.ID, q.Value)
	case "set":
		err = a.set(q.ID, q.Value, q.On)
	case "unpair":
		err = a.setConfig(func(c *Config) { c.Token, c.Paired = newKey(), false })
	case "tvscan":
		a.scanTVs()
	case "tvstart":
		err = a.startTV(q.ID, q.Value, q.On)
	case "tvcode":
		err = a.answerTV(q.Value)
	case "tvstop":
		a.tvTurn.Lock()
		a.stopTV()
		a.tvTurn.Unlock()
	case "tvforget":
		if err = os.Remove(filepath.Join(dataDir(), "tvs.json")); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fail(w, 400, err)
	}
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
		value = strings.Trim(strings.TrimSpace(value), `"`)
		if !filepath.IsAbs(value) {
			return errors.New(`Enter the whole path, like C:\Users\You\Pictures.`)
		}
		value = filepath.Clean(value)
		if err := os.MkdirAll(value, 0o755); err != nil {
			return fmt.Errorf("Ferry can't use that folder: %w", err)
		}
	}
	if name == "rightMenu" || name == "startup" || name == "startMenu" {
		if err := setSystem(name, on); err != nil {
			return err
		}
	}
	return a.setConfig(func(c *Config) {
		switch name {
		case "folder":
			c.Folder = value
		case "addr":
			c.Addr = value
		case "jpg":
			c.JPG = on
		case "clip":
			c.Clip = on
		case "notify":
			c.Notify = on
		case "rightMenu":
			c.RightMenu = on
		case "startup":
			c.Startup = on
		case "startMenu":
			c.StartMenu = on
		case "tvSound":
			c.TVSound = on
		case "tvSmooth":
			c.TVSmooth = on
		}
	})
}

// applySystemSettings refreshes Windows entries in case Ferry.exe was moved.
func (a *App) applySystemSettings() {
	c := a.config()
	for name, on := range map[string]bool{"rightMenu": c.RightMenu, "startup": c.Startup, "startMenu": c.StartMenu} {
		if on {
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
