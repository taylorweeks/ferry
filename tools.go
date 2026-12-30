package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Tool is a separate program that covers something Ferry can't do itself.
type Tool struct {
	ID        string `json:"id"`
	Installed bool   `json:"installed"`
	site      string
	match     string
}

var tools = []Tool{
	{ID: "airplay", match: "rustplay", site: "https://github.com/alvarilloo/rustplay/releases"},
	{ID: "airdrop", match: "nekodrop", site: "https://github.com/zheznanohana/nekodrop/releases/latest"},
	{ID: "ipad", match: "spacedesk", site: "https://www.spacedesk.net"},
	{ID: "messages", Installed: true},
	{ID: "usb", match: "windrop", site: "https://github.com/khy1414khy/WinDrop"},
}

// startMenu finds a program's Start menu shortcut by name.
func startMenu(match string, restore bool) string {
	best := ""
	for _, env := range []string{"ProgramData", "APPDATA"} {
		root := os.Getenv(env)
		if root == "" {
			continue
		}
		filepath.WalkDir(filepath.Join(root, "Microsoft", "Windows", "Start Menu"), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			n := strings.ToLower(d.Name())
			if !strings.HasSuffix(n, ".lnk") || !strings.Contains(n, match) || strings.Contains(n, "uninstall") ||
				strings.Contains(n, "restore") != restore {
				return nil
			}
			if best == "" || len(d.Name()) < len(filepath.Base(best)) {
				best = p
			}
			return nil
		})
	}
	return best
}

var toolCache struct {
	sync.Mutex
	at   time.Time
	list []Tool
}

func toolStates() []Tool {
	toolCache.Lock()
	defer toolCache.Unlock()
	if time.Since(toolCache.at) > 10*time.Second {
		l := append([]Tool(nil), tools...)
		for i := range l {
			if l[i].match != "" {
				l[i].Installed = startMenu(l[i].match, false) != ""
			}
		}
		toolCache.list, toolCache.at = l, time.Now()
	}
	return toolCache.list
}

func openTool(id, action string) error {
	if id == "airdrop" && action == "restore" {
		if p := startMenu("nekodrop", true); p != "" {
			return openExternal(p)
		}
		return errors.New(`Open the Start menu and search for "nekodrop - restore Windows Wi-Fi".`)
	}
	if id == "airdrop" && action == "restorepoint" {
		return openExternal(systemProtection())
	}
	if id == "messages" {
		return openExternal(`shell:AppsFolder\Microsoft.YourPhone_8wekyb3d8bbwe!App`)
	}
	for _, t := range tools {
		if t.ID == id {
			if action != "site" {
				if p := startMenu(t.match, false); p != "" {
					return openExternal(p)
				}
			}
			return openExternal(t.site)
		}
	}
	return errors.New("unknown tool")
}

// Card says how well a Wi-Fi card is expected to work with nekodrop, going by
// that project's published compatibility list (read December 2026).
type Card struct {
	Name  string `json:"name"`
	Level string `json:"level"` // good, drops, rough, maybe, no, unknown
}

func cardLevel(name string) string {
	n := strings.ToUpper(name)
	has := func(l ...string) bool {
		for _, s := range l {
			if strings.Contains(n, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("AX201", "AX211", "AX200", "AX210", "AX203", "AX411", "AX1690", "MT7925", "RZ717", "MT7922", "RZ616", "MT7902"):
		return "good"
	case has("8852CE", "8922AE"):
		return "drops"
	case has("BE200", "BE201", "MT7921", "RZ608", "MT7920", "MT7927", "RZ738", "8852BE", "8822CE"):
		return "rough"
	case has("9560", "9462", "BE211"):
		return "maybe"
	case has("QUALCOMM", "BROADCOM", "ATHEROS", "SNAPDRAGON", "9260"):
		return "no"
	}
	return "unknown"
}
