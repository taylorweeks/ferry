package keep

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.json")
	for _, s := range []string{"first and longer", "second"} {
		if err := File(path, []byte(s)); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(path); string(b) != s {
			t.Errorf("%q", b)
		}
	}
	if l, _ := os.ReadDir(filepath.Dir(path)); len(l) != 1 {
		t.Error("it left something behind: ", l)
	}
	// What's there has to survive a write that fails.
	if err := os.MkdirAll(filepath.Join(path+".new", "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	if File(path, []byte("third")) == nil {
		t.Error("no error")
	}
	if b, _ := os.ReadFile(path); string(b) != "second" {
		t.Errorf("the old file is gone: %q", b)
	}
}
