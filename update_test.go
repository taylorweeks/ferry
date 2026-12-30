//go:build !windows

package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// publish serves a build, as GitHub does.
func publish(t *testing.T, number int, program, sum string) {
	if sum == "" {
		sum = fmt.Sprintf("%x", sha256.Sum256([]byte(program)))
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/update.json" {
			fmt.Fprintf(w, `{"build": %d, "windows": {"name": "Ferry.exe", "size": %d, "sha256": %q}}`, number, len(program), sum)
			return
		}
		fmt.Fprint(w, program)
	}))
	t.Cleanup(s.Close)
	t.Setenv("FERRY_UPDATES", s.URL)
}

func TestUpdate(t *testing.T) {
	const good, bad = "#!/bin/sh\nexit 0\n", "#!/bin/sh\nexit 1\n"
	exe := filepath.Join(t.TempDir(), "Ferry.exe")
	read := func(what string) string { b, _ := os.ReadFile(what); return string(b) }
	os.WriteFile(exe, []byte("old"), 0o755)

	for name, c := range map[string]struct {
		number       int
		program, sum string
		fails        bool
	}{
		"same build":  {number: 7, program: good},
		"older build": {number: 6, program: good},
		"damaged":     {number: 8, program: good, sum: "00", fails: true},
		"won't start": {number: 8, program: bad, fails: true},
	} {
		publish(t, c.number, c.program, c.sum)
		n, state, err := fetchUpdate(exe, 7)
		if n != 0 || state != "" || (err != nil) != c.fails || read(beside(exe, "new")) != "" || read(beside(exe, "part")) != "" {
			t.Errorf("%s: %d %q %v", name, n, state, err)
		}
	}
	publish(t, 8, good, "")
	if n, state, err := fetchUpdate(exe, 7); n != 8 || state != updateReady || err != nil {
		t.Fatal(n, state, err)
	}
	if err := swap(exe); err != nil || read(exe) != good || read(beside(exe, "old")) != "old" {
		t.Error("swap:", err, read(exe))
	}
	if err := swap(exe); err == nil || read(exe) != good {
		t.Error("a missing update must leave Ferry alone:", err)
	}
	if n, state, err := fetchUpdate(filepath.Join(t.TempDir(), "gone", "Ferry.exe"), 7); n != 8 || state != updateManual || err != nil {
		t.Error("locked folder:", n, state, err)
	}
}

func TestRestart(t *testing.T) {
	a := testApp(t)
	if a.unused() {
		t.Error("just opened")
	}
	a.used.Store(time.Now().Unix() - 100)
	if !a.unused() || a.restart() == nil {
		t.Error("nothing to install")
	}
	a.update = updateReady
	a.queue(textItem("waiting"))
	if a.restart() == nil {
		t.Error("something is still waiting for the phone")
	}
	a.out, a.tv.now.Status = nil, "on"
	if a.restart() == nil {
		t.Error("the TV is on")
	}
	a.arrived(textItem("hello"))
	if a.unused() {
		t.Error("a text would be lost")
	}
}
