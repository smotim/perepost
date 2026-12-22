package post

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

// A local Bot API server keeps files in a folder named after the bot token.
func TestFileErrorsHideThePath(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "123:token")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	missing := Attached{Path: filepath.Join(folder, "missing")}
	for name, use := range map[string]func() error{
		"open": func() error {
			_, err := missing.Open()

			return err
		},
		"read": func() error { // a folder can be opened, but not read
			r, err := Attached{Path: folder}.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			_, err = io.ReadAll(r)

			return err
		},
		"remove": missing.Remove,
	} {
		if err := use(); err == nil || strings.Contains(err.Error(), "token") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLowSurrogateIsTheSecondHalfOfACharacter(t *testing.T) {
	for _, r := range []rune{0x10000, '🎤', 0x10FFFF} { // with the first and the last value of either half
		if high, low := utf16.EncodeRune(r); LowSurrogate(uint16(high)) || !LowSurrogate(uint16(low)) {
			t.Errorf("%U: halves %U and %U", r, high, low)
		}
	}
	for _, r := range "aя\ue000" {
		if LowSurrogate(uint16(r)) {
			t.Errorf("%U is a character of its own", r)
		}
	}
}

func TestFileName(t *testing.T) {
	for _, tc := range []struct {
		media Media
		want  string
	}{
		{Media{Kind: Image}, "photo.jpg"},
		{Media{Kind: File}, "file"},
		{Media{Kind: File, Name: "report.pdf"}, "report.pdf"},
	} {
		if got := tc.media.FileName(); got != tc.want {
			t.Errorf("%+v: %q", tc.media, got)
		}
	}
}
