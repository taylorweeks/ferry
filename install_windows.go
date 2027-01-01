package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"ferry/screens"
)

// The first time Ferry is opened from a download, it puts itself with this
// person's other programs, and opens from there. Windows can then uninstall it.

const listed = `Software\Microsoft\Windows\CurrentVersion\Uninstall\Ferry`

// home is where Ferry belongs.
func home() string {
	d, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		d = os.Getenv("LOCALAPPDATA")
	}
	return filepath.Join(d, "Programs", "Ferry", "Ferry.exe")
}

func atHome() bool {
	exe, err := os.Executable()
	return err == nil && strings.EqualFold(exe, home())
}

func desktopLink() string {
	d, err := windows.KnownFolderPath(windows.FOLDERID_Desktop, 0)
	if err != nil {
		return ""
	}
	return filepath.Join(d, "Ferry.lnk")
}

// downloaded is true for a fresh download. A copy that someone has put
// somewhere themselves stays there.
func downloaded(file string) bool {
	for _, dir := range []string{downloadsDir(), os.TempDir()} {
		if r, err := filepath.Rel(dir, file); err == nil && !strings.HasPrefix(r, "..") {
			return true
		}
	}
	return false
}

// installedBuild is the build that's in place, or -1 for none.
func installedBuild() int {
	if _, err := os.Stat(home()); err != nil {
		return -1
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, listed, registry.QUERY_VALUE)
	if err != nil {
		return 0
	}
	defer k.Close()
	v, _, _ := k.GetStringValue("DisplayVersion")
	n, _ := strconv.Atoi(v[strings.LastIndex(v, ".")+1:])
	return n
}

// moveIn returns true if this copy should end, because the one in place takes
// over. If anything goes wrong, Ferry just opens where it is.
func moveIn(cfg Config, send []string) bool {
	exe, err := os.Executable()
	if err != nil || buildNumber() == 0 || atHome() || !downloaded(exe) {
		return false
	}
	for {
		number, open := runningBuild(cfg)
		if !open {
			break
		}
		if number >= buildNumber() {
			return false // main hands over to it
		}
		if closeRunning(cfg) {
			break
		}
		r, _ := windows.MessageBox(0, u16("An older Ferry is still open. Right-click its icon by the clock and choose Quit Ferry, then click Retry."),
			u16("Ferry"), windows.MB_RETRYCANCEL|windows.MB_ICONINFORMATION|windows.MB_SETFOREGROUND)
		if r != 4 { // Retry
			return true
		}
	}
	if installedBuild() < buildNumber() {
		if err := copyHome(exe); err != nil {
			log.Print("install: ", err)
			return false
		}
	}
	args := []string{"--moved-from", exe}
	if len(send) > 0 {
		args = append(append(args, "--send"), send...)
	}
	if err := exec.Command(home(), args...).Start(); err != nil {
		log.Print("install: ", err)
		return false
	}
	return true
}

// copyHome copies only what's in the file, not the mark that it was
// downloaded, which this person has agreed to already.
func copyHome(exe string) error {
	if err := os.MkdirAll(filepath.Dir(home()), 0o755); err != nil {
		return err
	}
	from, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.Create(beside(home(), "new"))
	if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	if err = errors.Join(err, to.Close()); err != nil {
		return err
	}
	return swap(home())
}

// settle finishes moving in, from the new place.
func (a *App) settle(from string) {
	if !atHome() || buildNumber() == 0 {
		return
	}
	dir := filepath.Dir(home())
	for name, value := range map[string]string{
		"DisplayName": "Ferry", "DisplayIcon": home(), "Publisher": "Taylor Weeks", "DisplayVersion": fmt.Sprintf("%s.%d", version, buildNumber()),
		"InstallLocation": dir, "URLInfoAbout": "https://github.com/taylorweeks/ferry", "UninstallString": `"` + home() + `" --uninstall`,
	} {
		if err := regSet(listed, name, value); err != nil {
			log.Print("list of apps: ", err)
		}
	}
	if k, err := registry.OpenKey(registry.CURRENT_USER, listed, registry.SET_VALUE); err == nil {
		k.SetDWordValue("NoModify", 1)
		k.SetDWordValue("NoRepair", 1)
		k.Close()
	}
	if from == "" {
		return
	}
	if err := a.setConfig(func(c *Config) { c.StartMenu = true }); err != nil {
		log.Print(err)
	}
	if err := makeShortcut(desktopLink(), home()); err != nil {
		log.Print("desktop: ", err)
	}
	if !strings.EqualFold(from, home()) && strings.EqualFold(filepath.Ext(from), ".exe") && downloaded(from) {
		go removeSoon(from)
	}
}

// uninstall runs from Windows' list of apps. Files that came from the phone stay.
func uninstall() {
	if cfg, err := loadConfig(); err == nil {
		closeRunning(cfg)
	}
	for _, name := range []string{"rightMenu", "startup", "startMenu"} {
		setSystem(name, false)
	}
	if screens.Ready() {
		if err := asAdministrator(removeDriver); err != nil {
			log.Print(err)
		}
	}
	os.Remove(desktopLink())
	registry.DeleteKey(registry.CURRENT_USER, listed)
	for range 20 { // the window's cache may still be closing
		if errors.Join(os.RemoveAll(dataDir()), os.RemoveAll(windowDir())) == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !atHome() {
		return
	}
	// A program can't delete itself while it runs.
	again := `ping -n 3 127.0.0.1 >nul & rmdir /s /q "` + filepath.Dir(home()) + `"`
	c := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
	c.Dir = os.Getenv("SystemRoot")
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: `cmd.exe /c "` + again + " & " + again + " & " + again + `"`}
	c.Start()
}
