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
)

const (
	version   = "3.0"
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
	if len(os.Args) == 2 && os.Args[1] == "--airplay" {
		tvMain(sendToTV)
		return
	}
	quiet := false
	var send []string
	for i := 1; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--quiet":
			quiet = true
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

	pcL, err := net.Listen("tcp4", "127.0.0.1:"+pcPort)
	if err != nil {
		// Probably already running: pass the files on and stop.
		for _, p := range send {
			if e := callRunning(cfg, "/addpath", map[string]string{"path": p}); e != nil {
				fatal("Ferry couldn't add that file. Quit Ferry from the icon by the clock, open it again, and retry.")
			}
		}
		if len(send) == 0 {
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

	a := newApp(cfg)
	for _, p := range send {
		if err := a.addPath(p); err != nil {
			log.Print("add: ", err)
		}
	}
	a.applySystemSettings()
	go pruneThumbs()
	go func() {
		s := &http.Server{Handler: a.phoneHandler(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.Default()}
		log.Print("phone server stopped: ", s.Serve(phoneL))
	}()
	go func() {
		s := &http.Server{Handler: a.pcHandler(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.Default()}
		log.Print("pc server stopped: ", s.Serve(pcL))
	}()
	if !quiet {
		a.showWindow()
	}
	runTray(a) // blocks until Quit
	a.cleanup()
}
