package screens

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestOrdinary(t *testing.T) {
	out, _ := os.Create(os.Getenv("PUBLIC") + `\plug.txt`)
	defer out.Close()
	say := func(s string) { out.WriteString("PLUG " + s + "\n") }
	admins, _ := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	member, err := windows.Token(0).IsMember(admins)
	say("administrator: " + map[bool]string{true: "yes", false: "no"}[member])
	if err != nil {
		say(err.Error())
	}
	name, err := Add()
	say("added " + name)
	if err != nil {
		say(err.Error())
	}
	for _, s := range List() {
		say(s.ID)
	}
	if err := Remove(); err != nil {
		say(err.Error())
	}
	for _, s := range List() {
		say("left " + s.ID)
	}
	if err := InstallDriver(); err != nil {
		say("install again: " + err.Error())
	}
	if os.Getenv("FIRST") == "" {
		if err := UninstallDriver(); err != nil {
			say("uninstall is refused: " + err.Error())
		}
	}
	say("done")
}
