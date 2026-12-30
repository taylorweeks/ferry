package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type Config struct {
	Token     string `json:"token"` // pairing code for the phone
	PCKey     string `json:"pcKey"` // key for this PC's own window
	Folder    string `json:"folder"`
	Addr      string `json:"addr"`
	JPG       bool   `json:"jpg"`
	Clip      bool   `json:"clip"`
	Notify    bool   `json:"notify"`
	RightMenu bool   `json:"rightMenu"`
	Startup   bool   `json:"startup"`
	StartMenu bool   `json:"startMenu"`
	Paired    bool   `json:"paired"`
}

func dataDir() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "Ferry")
}

func loadConfig() (Config, error) {
	home, _ := os.UserHomeDir()
	c := Config{JPG: true, Clip: true, Notify: true, Folder: filepath.Join(home, "Downloads", "Ferry")}
	b, err := os.ReadFile(filepath.Join(dataDir(), "config.json"))
	if err == nil {
		if e := json.Unmarshal(b, &c); e != nil {
			log.Print("settings were unreadable, starting fresh: ", e)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	if len(c.Token) != 32 || len(c.PCKey) != 32 {
		c.Token, c.PCKey = newKey(), newKey()
		return c, saveConfig(c)
	}
	return c, nil
}

func saveConfig(c Config) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	p := filepath.Join(dataDir(), "config.json")
	if err := os.WriteFile(p+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".new", p)
}

// Item is one file or piece of text that crossed, or is waiting to.
type Item struct {
	ID    string    `json:"id"`
	Name  string    `json:"name,omitempty"`
	Text  string    `json:"text,omitempty"`
	Kind  string    `json:"kind"` // photo, video, file, text
	Size  int64     `json:"size"`
	Taken bool      `json:"taken"`          // outgoing: the phone has it
	Heic  bool      `json:"heic,omitempty"` // incoming: waiting to become a JPG
	At    time.Time `json:"at"`
	path  string
	temp  bool
	gone  bool // cleared on the phone
}

type App struct {
	mu       sync.Mutex
	saveMu   sync.Mutex
	cfg      Config
	out, in  []*Item
	lastSeen time.Time
	tmp      string
}

func newApp(c Config) *App {
	tmp := filepath.Join(dataDir(), "waiting")
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		log.Print(err)
	}
	return &App{cfg: c, tmp: tmp, in: recent(c)}
}

// recent lists the newest files already in the received folder.
func recent(c Config) []*Item {
	l, err := os.ReadDir(c.Folder)
	if err != nil {
		return nil
	}
	var items []*Item
	for _, e := range l {
		st, err := e.Info()
		if err != nil || !st.Mode().IsRegular() || strings.HasPrefix(e.Name(), ".") || strings.EqualFold(e.Name(), "desktop.ini") ||
			strings.HasSuffix(e.Name(), ".part") {
			continue
		}
		items = append(items, &Item{ID: newKey(), Name: e.Name(), Kind: kindOf(e.Name()), Size: st.Size(), At: st.ModTime(),
			path: filepath.Join(c.Folder, e.Name()), Heic: c.JPG && isHeic(e.Name())})
	}
	slices.SortFunc(items, func(x, y *Item) int { return y.At.Compare(x.At) })
	return items[:min(len(items), 24)]
}

func isHeic(name string) bool {
	e := strings.ToLower(filepath.Ext(name))
	return e == ".heic" || e == ".heif"
}

func (a *App) cleanup() { os.RemoveAll(a.tmp) }

func (a *App) config() Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

func (a *App) setConfig(f func(*Config)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.cfg
	f(&c)
	if err := saveConfig(c); err != nil {
		return err
	}
	a.cfg = c
	return nil
}

func kindOf(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".heic", ".heif", ".gif", ".webp", ".tif", ".tiff", ".bmp", ".dng", ".avif":
		return "photo"
	case ".mov", ".mp4", ".m4v":
		return "video"
	}
	return "file"
}

var types = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp",
	".heic": "image/heic", ".heif": "image/heif", ".mov": "video/quicktime", ".mp4": "video/mp4", ".m4v": "video/x-m4v",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".wav": "audio/wav", ".pdf": "application/pdf", ".txt": "text/plain; charset=utf-8",
	".zip": "application/zip", ".csv": "text/csv; charset=utf-8", ".tif": "image/tiff", ".tiff": "image/tiff", ".bmp": "image/bmp",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
}

func typeOf(name string) string {
	if t := types[strings.ToLower(filepath.Ext(name))]; t != "" {
		return t
	}
	return "application/octet-stream"
}

func extFor(ctype string) string {
	ctype, _, _ = strings.Cut(ctype, ";")
	ctype = strings.TrimSpace(strings.ToLower(ctype))
	for _, e := range []string{".jpg", ".png", ".gif", ".webp", ".heic", ".heif", ".mov", ".mp4", ".mp3", ".m4a", ".wav", ".pdf", ".txt", ".zip", ".csv"} {
		t, _, _ := strings.Cut(types[e], ";")
		if t == ctype {
			return e
		}
	}
	return ""
}

var reserved = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9¹²³]|lpt[0-9¹²³]|conin\$|conout\$)\s*(\.|$)`)

// safeName turns anything a phone sends into a plain Windows file name.
func safeName(s string) string {
	s = strings.ToValidUTF8(s, "")
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		if strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, s)
	s = strings.TrimLeft(strings.TrimRight(s, " ."), " ")
	if s == "" {
		s = "file"
	}
	if reserved.MatchString(s) {
		s = "_" + s
	}
	ext := filepath.Ext(s)
	if len(ext) > 20 {
		ext = ""
	}
	base := strings.TrimSuffix(s, ext)
	for len(base) > 150 {
		_, n := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-n]
	}
	return base + ext
}

// place moves a finished file to dir/name, adding (2), (3)… instead of overwriting.
func (a *App) place(tmp, dir, name string) (string, error) {
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 100000; i++ {
		n := name
		if i > 1 {
			n = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
		p := filepath.Join(dir, n)
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			return p, os.Rename(tmp, p)
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("too many files share that name")
}

// receive stores one upload. want is the announced size, or -1.
func (a *App) receive(name string, r io.Reader, want int64) (*Item, error) {
	name = safeName(name)
	c := a.config()
	if err := os.MkdirAll(c.Folder, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(c.Folder, "incoming-*.part")
	if err != nil {
		return nil, err
	}
	n, err := io.Copy(f, r)
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && want >= 0 && n != want {
		err = errors.New("the transfer was cut off")
	}
	if err != nil {
		os.Remove(f.Name())
		return nil, err
	}
	p, err := a.place(f.Name(), c.Folder, name)
	if err != nil {
		os.Remove(f.Name())
		return nil, err
	}
	it := &Item{ID: newKey(), Name: filepath.Base(p), Kind: kindOf(p), Size: n, At: time.Now(), path: p, Heic: c.JPG && isHeic(p)}
	a.arrived(it)
	return it, nil
}

func (a *App) arrived(it *Item) {
	a.mu.Lock()
	a.in = append([]*Item{it}, a.in...)
	if len(a.in) > 200 {
		a.in = a.in[:200]
	}
	on := a.cfg.Notify
	a.mu.Unlock()
	if on {
		if it.Kind == "text" {
			notify("Text from your iPhone", clipText(it.Text, 120))
		} else {
			notify("Received from your iPhone", it.Name)
		}
	}
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (a *App) addPath(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("Ferry sends files, not folders. Right-click the folder, compress it to a ZIP file, then send that.")
	}
	a.queue(&Item{ID: newKey(), Name: filepath.Base(p), Kind: kindOf(p), Size: st.Size(), At: time.Now(), path: p})
	return nil
}

func (a *App) queue(it *Item) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.out = append([]*Item{it}, a.out...)
}

func find(list []*Item, id string) *Item {
	for _, it := range list {
		if it.ID == id {
			return it
		}
	}
	return nil
}

func (a *App) item(out bool, id string) *Item {
	a.mu.Lock()
	defer a.mu.Unlock()
	if out {
		return find(a.out, id)
	}
	return find(a.in, id)
}

func (a *App) remove(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, it := range a.out {
		if it.ID == id {
			if it.temp {
				os.RemoveAll(filepath.Dir(it.path))
			}
			a.out = append(a.out[:i:i], a.out[i+1:]...)
			return
		}
	}
}

func (a *App) markTaken(it *Item) {
	a.mu.Lock()
	defer a.mu.Unlock()
	it.Taken = true
}

// addresses lists this PC's local addresses, the one used for the internet first.
func addresses() []string {
	first := ""
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil { // sends nothing
		first = c.LocalAddr().(*net.UDPAddr).IP.String()
		c.Close()
	}
	var l []string
	if ip := net.ParseIP(first); ip != nil && !ip.IsLoopback() {
		l = append(l, first)
	}
	as, _ := net.InterfaceAddrs()
	for _, x := range as {
		if n, ok := x.(*net.IPNet); ok {
			if ip := n.IP.To4(); ip != nil && ip.IsPrivate() && ip.String() != first {
				l = append(l, ip.String())
			}
		}
	}
	return l
}

func (a *App) address(list []string) string {
	want := a.config().Addr
	for _, x := range list {
		if x == want {
			return x
		}
	}
	if len(list) > 0 {
		return list[0]
	}
	return ""
}
