package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ferry/airplay"
	"ferry/screens"
)

// Showing the screen on a TV runs in a second copy of Ferry.exe, so trouble
// there can't take down file sending. The two talk in lines of JSON.

// Tests replace these.
var (
	browseTVs = airplay.Browse
	sendToTV  = airplay.Send
)

func tvFile() string { return filepath.Join(dataDir(), "tvs.json") }

// tvOrder is what the first copy tells the second one after the start.
type tvOrder struct {
	Code   *string `json:"code,omitempty"`
	Screen *string `json:"screen,omitempty"`
	Volume *int    `json:"volume,omitempty"`
}

type tvEvent struct {
	Event string         `json:"event"` // name, pin, password, on, error
	Name  string         `json:"name,omitempty"`
	Sound bool           `json:"sound,omitempty"`
	Level int            `json:"level,omitempty"`
	Why   airplay.Reason `json:"why,omitempty"`
}

// tvStatus is what the window shows.
type tvStatus struct {
	Status  string     `json:"status"` // "", connecting, pin, password, on, error
	TV      airplay.TV `json:"tv"`
	Sound   bool       `json:"sound"`
	Volume  int        `json:"volume"` // of the TV, 0 to 100
	Error   string     `json:"error,omitempty"`
	Again   bool       `json:"again,omitempty"`   // offer to pair again
	Dropped bool       `json:"dropped,omitempty"` // it was working before
}

type tvControl struct {
	list     []airplay.TV
	scanning bool
	stopScan *time.Timer
	now      tvStatus
	run      int // counts connections, so an old one can't change the status
	in       io.WriteCloser
	done     chan struct{}
	proc     *os.Process
}

var tvErrors = map[airplay.Reason]string{
	airplay.ErrUnreachable: "Ferry can't reach that TV. Check that it's on, awake, and on the same Wi-Fi as this PC.",
	airplay.ErrCode:        "That code didn't work. Try again to get a new one.",
	airplay.ErrIdentity:    "This doesn't look like the TV you paired with before. If you reset or replaced it, pair again.",
	airplay.ErrSetup:       `The TV turned down the connection. On the TV, open Settings, then "AirPlay and HomeKit", and check that AirPlay is on.`,
	airplay.ErrCapture:     `Windows couldn't record the screen. If this is an "N" edition of Windows, add the Media Feature Pack in Windows Settings.`,
	airplay.ErrLost:        "The connection to the TV dropped.",
	airplay.ErrScreen:      `Windows couldn't add a screen for the TV. Choose "Duplicate" under "Multiple displays", or restart this PC and try again.`,
}

const tvCrash = `Showing the screen stopped unexpectedly. Details are in airplay.log, in %APPDATA%\Ferry.`

// scanTVs looks for TVs for a while. The window repeats it while it's needed.
func (a *App) scanTVs() {
	const long = 40 * time.Second
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tv.scanning {
		a.tv.stopScan.Reset(long)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.tv.scanning, a.tv.list, a.tv.stopScan = true, nil, time.AfterFunc(long, cancel)
	a.changedLocked()
	go func() {
		err := browseTVs(ctx, a.foundTV)
		if err != nil && ctx.Err() == nil {
			log.Print("looking for TVs: ", err)
		}
		cancel()
		a.mu.Lock()
		defer a.mu.Unlock()
		a.tv.stopScan.Stop()
		a.tv.scanning = false
		a.changedLocked()
	}()
}

func (a *App) foundTV(t airplay.TV) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t.ID == a.screenID {
		return // this PC itself
	}
	i := slices.IndexFunc(a.tv.list, func(x airplay.TV) bool { return x.ID == t.ID })
	switch {
	case i < 0:
		a.tv.list = append(a.tv.list, t)
	case a.tv.list[i] == t:
		return
	default:
		a.tv.list[i] = t
	}
	a.changedLocked()
}

// startTV connects to a found TV by ID, or to one by its address.
func (a *App) startTV(id, address string, again bool) error {
	a.tvTurn.Lock()
	defer a.tvTurn.Unlock()
	a.stopTV()
	a.mu.Lock()
	defer a.mu.Unlock()
	var t airplay.TV
	for _, x := range append([]airplay.TV{a.tv.now.TV}, a.tv.list...) {
		if id != "" && x.ID == id {
			t = x
		}
	}
	if address != "" {
		ip, err := netip.ParseAddr(strings.TrimSpace(address))
		if err != nil || !isLocal(ip) {
			return errors.New("Enter the TV's address on your network, like 192.168.1.50.")
		}
		t = airplay.TV{Name: "TV at " + ip.String(), IP: ip.String(), Port: 7000}
	}
	if t.IP == "" {
		return errors.New("That TV isn't there any more. Look for it again.")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logFile, err := os.Create(filepath.Join(dataDir(), "airplay.log"))
	if err != nil {
		return err
	}
	defer logFile.Close() // the second copy keeps its own handle
	cmd := exec.Command(exe, "--airplay")
	cmd.Stderr = logFile
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	c := a.cfg
	a.tv.run++
	run, done := a.tv.run, make(chan struct{})
	a.tv.in, a.tv.done, a.tv.proc, a.tv.now = in, done, cmd.Process, tvStatus{Status: "connecting", TV: t}
	a.changedLocked()
	b, _ := json.Marshal(airplay.Options{TV: t, Creds: tvFile(), Sound: c.TVSound, Smooth: c.TVSmooth, Card: c.TVCard, Screen: c.forTV(), Again: again})
	go func() {
		defer close(done)
		in.Write(append(b, '\n'))
		noPicture := false
		for sc := bufio.NewScanner(out); sc.Scan(); {
			var e tvEvent
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			noPicture = c.TVCard && e.Event == "error" && e.Why == airplay.ErrCapture
			if !noPicture {
				a.tvEvent(run, e)
			}
		}
		err := cmd.Wait()
		if err != nil {
			log.Print("airplay: ", err)
		}
		dropScreen() // in case it couldn't do that itself
		a.mu.Lock()
		if run == a.tv.run { // nobody is there to talk to any more
			a.tv.in, a.tv.proc = nil, nil
		}
		a.mu.Unlock()
		if noPicture || c.TVCard && err != nil {
			a.withoutCard(run, t, again)
		} else {
			a.tvEvent(run, tvEvent{Event: "ended"})
		}
	}()
	return nil
}

// withoutCard connects again after trouble that could be the graphics card's.
func (a *App) withoutCard(run int, t airplay.TV, again bool) {
	a.mu.Lock()
	stopped := run != a.tv.run
	a.mu.Unlock()
	if stopped {
		return
	}
	log.Print("trying the TV again without the graphics card")
	if err := a.setConfig(func(c *Config) { c.TVCard = false }); err != nil {
		log.Print(err)
	}
	address := ""
	if t.ID == "" {
		address = t.IP
	}
	go func() {
		if err := a.startTV(t.ID, address, again); err != nil {
			log.Print(err)
		}
	}()
}

func (a *App) tvEvent(run int, e tvEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if run != a.tv.run {
		return // from a connection that was already stopped
	}
	n := &a.tv.now
	switch e.Event {
	case "name":
		if e.Name != "" {
			n.TV.Name = e.Name
		}
	case "pin", "password":
		n.Status = e.Event
	case "on":
		n.Status, n.Sound, n.Volume = "on", e.Sound, e.Level
	case "error":
		n.Status, n.Error, n.Again, n.Dropped = "error", tvErrors[e.Why], e.Why == airplay.ErrIdentity, e.Why == airplay.ErrLost
	case "ended":
		if n.Status == "error" {
			return
		}
		n.Status, n.Error = "error", tvCrash
	}
	a.changedLocked()
}

// answerTV passes on the code typed in the window.
func (a *App) answerTV(code string) error {
	code = strings.TrimSpace(code)
	if code == "" || strings.ContainsAny(code, "\r\n") {
		return errors.New("Type the code from the TV.")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.tv.now.Status; s != "pin" && s != "password" {
		return errors.New("The TV isn't waiting for a code any more. Connect again.")
	}
	a.tv.now.Status = "connecting"
	a.changedLocked()
	return json.NewEncoder(a.tv.in).Encode(tvOrder{Code: &code})
}

// ownScreen stands for a screen that only the TV has, in place of a name.
const ownScreen = "+"

// forTV is the screen to show. It's empty for the main one.
func (s Settings) forTV() string {
	if s.TVExtend {
		return ownScreen
	}
	return s.TVScreen
}

// showScreen chooses which of this PC's screens goes to the TV, also while one
// is there already.
func (a *App) showScreen(id string) error {
	if !slices.ContainsFunc(screens.List(), func(s screens.Screen) bool { return s.ID == id && !s.Extra }) {
		return errors.New("That screen isn't connected any more.")
	}
	return a.setScreens(func(c *Config) { c.TVScreen, c.TVExtend = id, false })
}

// extend gives the TV a screen of its own, or goes back to copying one. The
// first time, Windows has to let Ferry add a driver for that.
func (a *App) extend(on bool) error {
	if on && !screens.Ready() {
		if err := asAdministrator(addDriver); err != nil {
			return err
		}
	}
	return a.setScreens(func(c *Config) { c.TVExtend = on })
}

func (a *App) setScreens(change func(*Config)) error {
	if err := a.setConfig(change); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tv.in == nil {
		return nil
	}
	screen := a.cfg.forTV()
	if err := json.NewEncoder(a.tv.in).Encode(tvOrder{Screen: &screen}); err != nil {
		log.Print("the TV's connection just ended: ", err) // the next one starts with this choice
	}
	return nil
}

// setVolume changes how loud the TV is, from 0 to 100.
func (a *App) setVolume(volume int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tv.in == nil || a.tv.now.Status != "on" || volume < 0 || volume > 100 {
		return errors.New("Nothing is on the TV.")
	}
	a.tv.now.Volume = volume
	a.changedLocked()
	return json.NewEncoder(a.tv.in).Encode(tvOrder{Volume: &volume})
}

func (a *App) removeExtraDriver() error {
	a.tvTurn.Lock()
	defer a.tvTurn.Unlock()
	if a.config().TVExtend {
		a.stopTV()
		if err := a.setConfig(func(c *Config) { c.TVExtend = false }); err != nil {
			return err
		}
	}
	defer a.changed()
	return asAdministrator(removeDriver)
}

// What Ferry is started with as an administrator.
const (
	addDriver    = "--add-screen-driver"
	removeDriver = "--remove-screen-driver"
)

func changeDriver(f func() error) {
	if err := f(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// stopTV ends the connection and waits for the TV to be told.
func (a *App) stopTV() {
	a.mu.Lock()
	t := a.tv
	a.tv.run++
	a.tv.in, a.tv.done, a.tv.proc = nil, nil, nil
	if a.tv.now.Status != "" {
		a.tv.now = tvStatus{TV: a.tv.now.TV}
		a.changedLocked()
	}
	a.mu.Unlock()
	if t.proc == nil {
		return
	}
	t.in.Close() // asks the second copy to finish
	select {
	case <-t.done:
	case <-time.After(6 * time.Second):
		t.proc.Kill()
		<-t.done
	}
}

func (a *App) tvBusy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tv.proc != nil
}

func dropScreen() {
	if err := screens.Remove(); err != nil {
		log.Print(err)
	}
}

// latest puts v in a channel with room for one, in place of what wasn't used.
func latest[T any](c chan T, v T) {
	select {
	case <-c:
	default:
	}
	c <- v
}

// tvMain is the second copy of Ferry. It ends when its input closes, which
// also happens if the main copy goes away.
func tvMain() {
	log.SetOutput(os.Stderr)
	dontThrottle()
	out := json.NewEncoder(os.Stdout)
	tell := func(e tvEvent) { _ = out.Encode(e) }
	in := bufio.NewReader(os.Stdin)
	line, err := in.ReadBytes('\n')
	var opt airplay.Options
	if err != nil || json.Unmarshal(line, &opt) != nil {
		os.Exit(2)
	}
	ctx, cancel := context.WithCancel(context.Background())
	answers, chosen, volumes := make(chan string), make(chan string, 1), make(chan int, 1)
	go func() {
		defer cancel()
		for {
			l, err := in.ReadBytes('\n')
			var order tvOrder
			if err != nil || json.Unmarshal(l, &order) != nil {
				return
			}
			if order.Screen != nil {
				latest(chosen, *order.Screen)
			}
			if order.Volume != nil {
				latest(volumes, *order.Volume)
			}
			if order.Code != nil {
				select {
				case answers <- *order.Code:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	ask := func(kind string) (string, error) {
		tell(tvEvent{Event: kind})
		select {
		case s := <-answers:
			return s, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	// The TV's own screen is only there while it's shown.
	drop := time.AfterFunc(time.Hour, dropScreen)
	pick := func(screen string) (string, error) {
		drop.Stop()
		if screen == ownScreen {
			return screens.Add()
		}
		drop.Reset(time.Second) // once the other one is shown
		return screen, nil
	}
	defer dropScreen()
	err = sendToTV(ctx, opt, airplay.Person{
		Ask: ask, Pick: pick, Screens: chosen, Volumes: volumes,
		Connected: func(name string) { tell(tvEvent{Event: "name", Name: name}) },
		Started: func(sound bool, volume int) {
			keepAwake()
			tell(tvEvent{Event: "on", Sound: sound, Level: volume})
		},
	})
	if err != nil && ctx.Err() == nil {
		log.Print(err)
		why := airplay.ErrSetup
		errors.As(err, &why)
		tell(tvEvent{Event: "error", Why: why})
	}
}
