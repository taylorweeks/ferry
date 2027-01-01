// Ferry moves files, text and links between a Windows PC and an iPhone or iPad
// over the local Wi-Fi network.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"ferry/screens"
)

const (
	version   = "3.11"
	phonePort = "47800" // reachable from the local network, needs the pairing code
	pcPort    = "47801" // this PC only
)

func newKey() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func pcURL(path string) string { return "http://127.0.0.1:" + pcPort + path }

// callRunning hands a request to a copy of Ferry that is already open.
func callRunning(cfg Config, path string, body any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", pcURL(path), bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("X-Ferry-Key", cfg.PCKey)
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "--airplay":
			tvMain()
			return
		case addDriver:
			changeDriver(screens.InstallDriver)
			return
		case removeDriver:
			changeDriver(screens.UninstallDriver)
			return
		case "--check": // a new version shows that it starts here
			return
		case "--uninstall":
			uninstall()
			return
		}
	}
	quiet, again, from := false, false, ""
	var send []string
	for i := 1; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--quiet":
			quiet = true
		case "--again":
			again = true
		case "--moved-from":
			if i++; i < len(os.Args) {
				from = os.Args[i]
			}
		case "--send":
		default:
			if p, err := filepath.Abs(os.Args[i]); err == nil {
				send = append(send, p)
			}
		}
	}

	if err := os.MkdirAll(dataDir(), 0o700); err != nil {
		fatal("Ferry can't create its settings folder: " + err.Error())
	}
	if f, err := os.OpenFile(filepath.Join(dataDir(), "ferry.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600); err == nil {
		log.SetOutput(f)
	}
	cfg, err := loadConfig()
	if err != nil {
		fatal("Ferry can't read or save its settings: " + err.Error())
	}

	if moveIn(cfg, send) {
		return
	}

	pcL, err := net.Listen("tcp4", "127.0.0.1:"+pcPort)
	for i := 0; err != nil && again && i < 100; i++ { // the version before this one is still closing
		time.Sleep(200 * time.Millisecond)
		pcL, err = net.Listen("tcp4", "127.0.0.1:"+pcPort)
	}
	if err != nil {
		// Probably already running: pass the files on and stop.
		for _, p := range send {
			if e := callRunning(cfg, "/addpath", map[string]string{"path": p}); e != nil {
				fatal("Ferry couldn't add that file. Quit Ferry from the icon by the clock, open it again, and retry.")
			}
		}
		if len(send) == 0 {
			letFront()
			if e := callRunning(cfg, "/show", nil); e != nil {
				fatal("Another program is using port " + pcPort + ", so Ferry can't start.")
			}
		}
		return
	}
	phoneL, err := net.Listen("tcp4", "0.0.0.0:"+phonePort)
	if err != nil {
		fatal("Another program is using port " + phonePort + ", so your iPhone couldn't reach Ferry.")
	}

	a, opened := newApp(cfg), time.Now()
	for _, p := range send {
		if err := a.addPath(p); err != nil {
			log.Print("add: ", err)
		}
	}
	go func() { // none of this should hold up the window
		dropScreen() // left over if this PC lost its power, for example
		a.settle(from)
		a.applySystemSettings()
		pruneThumbs()
		removeUnfinished(a.config().Folder, opened)
	}()
	go a.keepCurrent(again)
	go a.receiveScreens(a.config().Screens)
	go func() {
		s := &http.Server{Handler: a.watched(a.phoneHandler()), ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.Default()}
		log.Print("phone server stopped: ", s.Serve(phoneL))
	}()
	go func() {
		s := &http.Server{Handler: a.watched(a.pcHandler()), ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.Default()}
		log.Print("pc server stopped: ", s.Serve(pcL))
	}()
	if !quiet {
		a.showWindow()
	}
	runTray(a) // blocks until Quit
	a.cleanup()
	a.finish()
}
