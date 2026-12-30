package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Ferry keeps itself up to date. Each build that GitHub publishes is
// downloaded, checked and tried out, then put in place when Ferry closes or
// nobody is using it.

var build string // the number of a published build; one made by hand has none

const lookEvery = 6 * time.Hour

// What the window hears about a newer version.
const (
	updateReady  = "ready"
	updateManual = "manual" // Ferry can't replace itself where it is
)

func buildNumber() int { n, _ := strconv.Atoi(build); return n }

func updatesFrom() string {
	if u := os.Getenv("FERRY_UPDATES"); u != "" { // for tests/on_windows.py
		return u
	}
	return "https://github.com/taylorweeks/ferry/releases/latest/download"
}

// beside names a file next to the program, like Ferry.new.exe.
func beside(exe, what string) string {
	ext := filepath.Ext(exe)
	return strings.TrimSuffix(exe, ext) + "." + what + ext
}

func download(name string, limit int64, to io.Writer) error {
	res, err := (&http.Client{Timeout: 10 * time.Minute}).Get(updatesFrom() + "/" + name)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("GitHub answered %s", res.Status)
	}
	_, err = copyAll(to, io.LimitReader(res.Body, limit))
	return err
}

// fetchUpdate puts a build newer than have next to exe, and returns its
// number. It returns 0 if there is none.
func fetchUpdate(exe string, have int) (number int, state string, err error) {
	var about strings.Builder
	if err := download("update.json", 1<<20, &about); err != nil {
		return 0, "", err
	}
	var newest struct {
		Build   int
		Windows struct {
			Name, SHA256 string
			Size         int64
		}
	}
	if err := json.Unmarshal([]byte(about.String()), &newest); err != nil {
		return 0, "", err
	}
	if newest.Build <= have {
		return 0, "", nil
	}
	part := beside(exe, "part")
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return newest.Build, updateManual, nil
	}
	sum := sha256.New()
	err = download(newest.Windows.Name, newest.Windows.Size, io.MultiWriter(f, sum))
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && hex.EncodeToString(sum.Sum(nil)) != newest.Windows.SHA256 {
		err = errors.New("the download arrived damaged")
	}
	if err == nil {
		// It has to start on this PC before it may replace a version that does.
		ctx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		err = exec.CommandContext(ctx, part, "--check").Run()
	}
	if err == nil {
		err = os.Rename(part, beside(exe, "new"))
	}
	if err != nil {
		os.Remove(part)
		return 0, "", err
	}
	return newest.Build, updateReady, nil
}

// swap puts the new file in place of exe. A running program can be renamed.
func swap(exe string) error {
	old := beside(exe, "old")
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var err error
	for range 20 { // a virus scanner may still be looking at it
		if err = os.Rename(beside(exe, "new"), exe); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.Join(err, os.Rename(old, exe))
}

// removeSoon deletes a program that may still be closing.
func removeSoon(file string) {
	for range 40 {
		if err := os.Remove(file); err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// look checks for a newer version now.
func (a *App) look() error {
	a.lookTurn.Lock()
	defer a.lookTurn.Unlock()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if a.newest == 0 {
		a.newest = buildNumber()
	}
	number, state, err := fetchUpdate(exe, a.newest)
	if err != nil {
		log.Print("update: ", err)
		return errors.New("Ferry couldn't check for updates. Check your internet connection and try again.")
	}
	if number > 0 {
		log.Printf("build %d: %s", number, state)
		a.newest = number
		a.mu.Lock()
		a.update = state
		a.changedLocked()
		a.mu.Unlock()
	}
	return nil
}

// keepCurrent looks for new versions while Ferry is open. After an update,
// again is true, and the next one waits, so a bad one can't go in circles.
func (a *App) keepCurrent(again bool) {
	if buildNumber() == 0 {
		return
	}
	if exe, err := os.Executable(); err == nil {
		removeSoon(beside(exe, "old"))
	}
	const nap = 30 * time.Second
	for first := true; ; first = false {
		a.look() // it writes down what goes wrong
		for range lookEvery / nap {
			time.Sleep(nap)
			if (!again || !first) && a.unused() && a.restart() == nil {
				return
			}
		}
	}
}

// watched notes when somebody is using Ferry.
func (a *App) watched(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.active.Add(1)
		defer func() {
			a.used.Store(time.Now().Unix())
			a.active.Add(-1)
		}()
		h.ServeHTTP(w, r)
	})
}

// unused reports whether nobody would miss Ferry for a few seconds. Texts that
// arrived are only kept while it's open.
func (a *App) unused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active.Load() == 0 && time.Now().Unix()-a.used.Load() > 60 &&
		!slices.ContainsFunc(a.in, func(it *Item) bool { return it.Kind == "text" })
}

// restart closes Ferry just long enough to come back as the new version.
func (a *App) restart() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.update != updateReady:
		return errors.New("There's no new version to install yet.")
	case a.phone.now != nil:
		return errors.New("Stop showing your iPhone's screen first, then update.")
	case a.tv.now.Status != "":
		return errors.New("Stop showing your screen on the TV first, then update.")
	case slices.ContainsFunc(a.out, func(it *Item) bool { return !it.Taken }):
		return errors.New("Something is still waiting for your iPhone. Collect it or cancel it first, then update.")
	}
	a.returning = true
	closeSoon()
	return nil
}

// closeSoon quits Ferry once the answer to this request is on its way.
func closeSoon() { time.AfterFunc(300*time.Millisecond, closeTray) }

// finish is the last thing Ferry does: a new version takes its place.
func (a *App) finish() {
	a.mu.Lock()
	ready, returning := a.update == updateReady, a.returning
	a.mu.Unlock()
	exe, err := os.Executable()
	if err != nil || !ready {
		return
	}
	if err := swap(exe); err != nil {
		log.Print("update: ", err)
	}
	if returning {
		args := []string{"--again"}
		if !windowOpen() {
			args = append(args, "--quiet")
		}
		if err := exec.Command(exe, args...).Start(); err != nil {
			log.Print("update: ", err)
		}
	}
}

// runningBuild asks the copy of Ferry that is open which build it is.
func runningBuild(cfg Config) (number int, open bool) {
	req, err := http.NewRequest("GET", pcURL("/state"), nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("X-Ferry-Key", cfg.PCKey)
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, false
	}
	defer res.Body.Close()
	var s struct{ Build int }
	return s.Build, json.NewDecoder(res.Body).Decode(&s) == nil
}

// closeRunning asks the open copy to quit. Versions before 3.3 can't.
func closeRunning(cfg Config) bool {
	if callRunning(cfg, "/do/quit", struct{}{}) != nil {
		return false
	}
	for range 100 {
		if _, open := runningBuild(cfg); !open {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}
