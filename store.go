package main

import (
	"context"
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"ferry/airplay"
	"ferry/keep"
)

type Config struct {
	Token  string `json:"token"` // pairing code for the phone
	PCKey  string `json:"pcKey"` // key for this PC's own window
	Addr   string `json:"addr"`
	Paired bool   `json:"paired"`
	Smooth bool   `json:"smoothFirst"` // tvSmooth is on unless it's turned off, since 3.8
	Settings
}

type Settings struct {
	Folder    string `json:"folder"`
	JPG       bool   `json:"jpg"`
	Clip      bool   `json:"clip"`
	Notify    bool   `json:"notify"`
	RightMenu bool   `json:"rightMenu"`
	Startup   bool   `json:"startup"`
	StartMenu bool   `json:"startMenu"`
	TVSound   bool   `json:"tvSound"`
	TVSmooth  bool   `json:"tvSmooth"`
	TVCard    bool   `json:"tvCard"`
	TVScreen  string `json:"tvScreen"` // Windows' name of the screen to show, or empty for the main one
	Screens   bool   `json:"screens"`  // iPhones can show their screen here
}

// toggle finds the switch that the window calls name.
func (s *Settings) toggle(name string) *bool {
	return map[string]*bool{
		"jpg": &s.JPG, "clip": &s.Clip, "notify": &s.Notify, "rightMenu": &s.RightMenu, "startup": &s.Startup,
		"startMenu": &s.StartMenu, "tvSound": &s.TVSound, "tvSmooth": &s.TVSmooth, "tvCard": &s.TVCard, "screens": &s.Screens,
	}[name]
}

func dataDir() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "Ferry")
}

func loadConfig() (Config, error) {
	c := Config{Settings: Settings{JPG: true, Clip: true, Notify: true, TVSound: true, TVCard: true, Screens: true, Folder: downloadsDir()}}
	b, err := os.ReadFile(filepath.Join(dataDir(), "config.json"))
	if err == nil {
		if e := json.Unmarshal(b, &c); e != nil {
			log.Print("settings were unreadable, starting fresh: ", e)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	changed := !c.Smooth
	if changed {
		c.Smooth, c.TVSmooth = true, true
	}
	_, moved := os.Stat(receivedFile())
	if errors.Is(moved, os.ErrNotExist) && strings.EqualFold(c.Folder, oldFolder()) { // the default before 3.4
		c.Folder, changed = downloadsDir(), true
	}
	if len(c.Token) != 32 || len(c.PCKey) != 32 {
		c.Token, c.PCKey, changed = newKey(), newKey(), true
	}
	if changed {
		return c, saveConfig(c)
	}
	return c, nil
}

func oldFolder() string { return filepath.Join(downloadsDir(), "Ferry") }

func saveConfig(c Config) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	return keep.File(filepath.Join(dataDir(), "config.json"), b)
}

// display is one of this PC's screens, in the pixels of the whole desktop.
type display struct {
	ID   string `json:"id"`
	X    int32  `json:"x"`
	Y    int32  `json:"y"`
	W    uint32 `json:"w"`
	H    uint32 `json:"h"`
	Main bool   `json:"main"`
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
	in    bool // from the phone
	temp  bool // Ferry's own copy
	gone  bool // cleared on the phone
}

func textItem(s string) *Item {
	return &Item{ID: newKey(), Kind: "text", Text: s, At: time.Now()}
}

func fileItem(p string, size int64) *Item {
	return &Item{ID: newKey(), Name: filepath.Base(p), Kind: kindOf(p), Size: size, At: time.Now(), path: p}
}

type App struct {
	mu      sync.Mutex
	saveMu  sync.Mutex
	tvTurn  sync.Mutex // one TV connection starts at a time
	cfg     Config
	out, in []*Item
	tmp     string
	tv      tvControl
	phone   phoneControl

	// Keeping up to date.
	lookTurn  sync.Mutex
	newest    int    // the build that's in place or ready
	update    string // updateReady, updateManual or nothing
	returning bool   // close, then open again as the new version
	active    atomic.Int64
	used      atomic.Int64 // when somebody last did something

	// The windows ask for news and the answer waits until there is some.
	ver      uint64
	news     chan struct{}
	screenID string // this PC in the list of TVs
	phones   int    // open phone pages
	online   bool   // a phone page is open, or was a moment ago
	offline  *time.Timer
}

// changedLocked wakes everything waiting for news. a.mu must be held.
func (a *App) changedLocked() {
	a.ver++
	close(a.news)
	a.news = make(chan struct{})
}

// changed wakes everything waiting for news.
func (a *App) changed() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.changedLocked()
}

// wait returns when something is newer than version v, or after max.
func (a *App) wait(ctx context.Context, v string, max time.Duration) {
	a.mu.Lock()
	now, news := strconv.FormatUint(a.ver, 10), a.news
	a.mu.Unlock()
	if v != now {
		return
	}
	t := time.NewTimer(max)
	defer t.Stop()
	select {
	case <-news:
	case <-t.C:
	case <-ctx.Done():
	}
}

// phoneHere notes an open phone page until the returned function runs.
func (a *App) phoneHere() func() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.phones++
	if a.offline != nil {
		a.offline.Stop()
	}
	if !a.online {
		a.online = true
		a.changedLocked()
	}
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.phones--; a.phones > 0 {
			return
		}
		a.offline = time.AfterFunc(5*time.Second, func() { // it may just be asking again
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.phones == 0 && a.online {
				a.online = false
				a.changedLocked()
			}
		})
	}
}

func newApp(c Config) *App {
	tmp := filepath.Join(dataDir(), "waiting")
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		log.Print(err)
	}
	a := &App{cfg: c, tmp: tmp, in: recent(c), ver: 1, news: make(chan struct{})}
	a.used.Store(time.Now().Unix())
	a.screenID = (&airplay.Receiver{Key: a.phoneKey()}).ID()
	a.rememberLocked() // nobody else has it yet
	return a
}

const remembered = 24 // files from the phone that are still listed next time

func receivedFile() string { return filepath.Join(dataDir(), "received.json") }

// recent lists the newest files from the phone that are still there.
func recent(c Config) []*Item {
	var paths []string
	if b, err := os.ReadFile(receivedFile()); err == nil {
		json.Unmarshal(b, &paths)
	} else { // Ferry had a folder of its own before 3.4
		l, _ := os.ReadDir(oldFolder())
		for _, e := range l {
			if !strings.HasPrefix(e.Name(), ".") && !strings.EqualFold(e.Name(), "desktop.ini") && !strings.HasSuffix(e.Name(), ".part") {
				paths = append(paths, filepath.Join(oldFolder(), e.Name()))
			}
		}
	}
	var items []*Item
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			it := fileItem(p, st.Size())
			it.in, it.At, it.Heic = true, st.ModTime(), c.JPG && isHeic(p)
			items = append(items, it)
		}
	}
	slices.SortFunc(items, func(x, y *Item) int { return y.At.Compare(x.At) })
	return items[:min(len(items), remembered)]
}

// rememberLocked notes which files came from the phone. a.mu must be held.
func (a *App) rememberLocked() {
	paths := []string{}
	for _, it := range a.in {
		if it.path != "" && len(paths) < remembered {
			paths = append(paths, it.path)
		}
	}
	b, _ := json.Marshal(paths)
	if err := os.WriteFile(receivedFile(), b, 0o600); err != nil {
		log.Print(err)
	}
}

func isHeic(name string) bool {
	e := strings.ToLower(filepath.Ext(name))
	return e == ".heic" || e == ".heif"
}

func (a *App) cleanup() {
	a.receiveScreens(false)
	a.stopTV()
	os.RemoveAll(a.tmp)
}

// Moving files in big pieces means far fewer trips to the disk and network.
var buffers = sync.Pool{New: func() any { b := make([]byte, 512<<10); return &b }}

func copyAll(w io.Writer, r io.Reader) (int64, error) {
	b := buffers.Get().(*[]byte)
	defer buffers.Put(b)
	return io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{r}, *b)
}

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
	a.changedLocked()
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

// store writes r to a new file in dir. want is the announced size, or -1.
func store(dir string, r io.Reader, want int64) (path string, n int64, err error) {
	f, err := os.CreateTemp(dir, "incoming-*.part")
	if err != nil {
		return "", 0, err
	}
	n, err = copyAll(f, r)
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && want >= 0 && n != want {
		err = errors.New("the transfer was cut off")
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return f.Name(), n, err
}

var unfinished = regexp.MustCompile(`^incoming-\d+\.part$`)

// removeUnfinished clears away what store was still writing when Ferry closed.
func removeUnfinished(dir string, before time.Time) {
	l, _ := os.ReadDir(dir)
	for _, e := range l {
		if !unfinished.MatchString(e.Name()) {
			continue
		}
		if st, err := e.Info(); err == nil && st.Mode().IsRegular() && st.ModTime().Before(before) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				log.Print(err)
			}
		}
	}
}

// save stores a finished file under its own name.
func (a *App) save(dir, name string, r io.Reader, want int64) (path string, n int64, err error) {
	tmp, n, err := store(dir, r, want)
	if err != nil {
		return "", 0, err
	}
	if path, err = a.place(tmp, dir, name); err != nil {
		os.Remove(tmp)
	}
	return path, n, err
}

// receive takes one file from the phone.
func (a *App) receive(name string, r io.Reader, want int64) (*Item, error) {
	c := a.config()
	if err := os.MkdirAll(c.Folder, 0o755); err != nil {
		return nil, err
	}
	p, n, err := a.save(c.Folder, safeName(name), r, want)
	if err != nil {
		return nil, err
	}
	it := fileItem(p, n)
	it.Heic = c.JPG && isHeic(p)
	a.arrived(it)
	return it, nil
}

func (a *App) arrived(it *Item) {
	a.mu.Lock()
	it.in = true
	a.in = slices.Insert(a.in, 0, it)
	a.in = a.in[:min(len(a.in), 200)]
	a.rememberLocked()
	on := a.cfg.Notify
	a.changedLocked()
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
	a.queue(fileItem(p, st.Size()))
	return nil
}

func (a *App) queue(it *Item) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.out = slices.Insert(a.out, 0, it)
	a.changedLocked()
}

func find(list []*Item, id string) *Item {
	if i := slices.IndexFunc(list, func(it *Item) bool { return it.ID == id }); i >= 0 {
		return list[i]
	}
	return nil
}

// item returns a copy, so it can be read without holding the lock.
func (a *App) item(id string) (Item, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	it := find(a.out, id)
	if it == nil {
		it = find(a.in, id)
	}
	if it == nil {
		return Item{}, false
	}
	return *it, true
}

// copies is a snapshot of a list. a.mu must be held.
func copies(l []*Item, keep func(*Item) bool) []Item {
	c := make([]Item, 0, len(l))
	for _, it := range l {
		if keep == nil || keep(it) {
			c = append(c, *it)
		}
	}
	return c
}

// remove takes things off the list for the phone.
func (a *App) remove(which func(*Item) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.out = slices.DeleteFunc(a.out, func(it *Item) bool {
		if !which(it) {
			return false
		}
		if it.temp {
			os.RemoveAll(filepath.Dir(it.path))
		}
		return true
	})
	a.changedLocked()
}

func (a *App) markTaken(id string, gone bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if it := find(a.out, id); it != nil && (!it.Taken || gone) {
		it.Taken, it.gone = true, it.gone || gone
		a.changedLocked()
	}
}

// addresses lists this PC's local addresses, the one used for the internet first.
func addresses() []string {
	first := ""
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil { // sends nothing
		first = c.LocalAddr().(*net.UDPAddr).IP.String()
		c.Close()
	}
	l := []string{} // never null, which the window can't read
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

// address picks the one the phone should use.
func (a *App) address(list []string) string {
	if len(list) == 0 {
		return ""
	}
	if want := a.config().Addr; slices.Contains(list, want) {
		return want
	}
	return list[0]
}
