//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

// These read what a phone sends.

func FuzzPhotoDetails(f *testing.F) {
	f.Add([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00"))
	f.Add([]byte("\xff\xd8\xff\xe1\x00\x22Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, b []byte) {
		withExif(b, exifFromHEIC(b))
		if n := jpegOrientation(bufio.NewReader(bytes.NewReader(b))); n < 1 || n > 8 {
			t.Error(n)
		}
	})
}

func FuzzSafeName(f *testing.F) {
	for _, s := range []string{"../../x", "con.txt", "a:b", "\u202egpj.exe", "...", "x\x00y"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n := safeName(s)
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, `/\<>:"|?*`+"\x00\n") || strings.TrimRight(n, " .") != n || len(n) > 200 {
			t.Errorf("%q became %q", s, n)
		}
		webLink(s)
	})
}
