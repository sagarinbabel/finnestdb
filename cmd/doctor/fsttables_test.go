package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"finnestdb/pkg/lemmatizer-fi-et/bintable"
)

func TestCheckFSTTables(t *testing.T) {
	src := []byte(`{"maja":[{"Lemma":"maja","UPOS":"NOUN"}]}`)
	fi, err := bintable.FromJSON("FI", src)
	if err != nil {
		t.Fatal(err)
	}
	et, err := bintable.FromJSON("ET", src)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		files  map[string][]byte
		level  level
		detail string
		hint   string // "-" means none
	}{
		{"JSON only", map[string][]byte{"fi_min.json": src, "et_min.json": src}, levelOK, "fi_min.json", "make gen-lemmatizer-bin"},
		{"both forms", map[string][]byte{"fi_min.json": src, "et_min.json": src, "fi_min.bin": fi, "et_min.bin": et}, levelOK, "loads from", "-"},
		{"binary only", map[string][]byte{"fi_min.bin": fi, "et_min.bin": et}, levelOK, "et_min.bin", "-"},
		{"damaged binary beside JSON", map[string][]byte{"fi_min.json": src, "et_min.json": src, "fi_min.bin": fi[:90], "et_min.bin": et}, levelOK, "is ignored: incomplete", "make gen-lemmatizer-bin"},
		{"damaged binary alone", map[string][]byte{"fi_min.bin": fi, "et_min.bin": et[:90]}, levelWarn, "is unusable: incomplete", "ET"},
		{"nothing", nil, levelWarn, "no usable table", "gen-lemmatizer-tables-fi"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			chdirForTest(t, t.TempDir())
			dir := filepath.Join("localdata", "lemmatizer-fi-et", "tables")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, b := range c.files {
				if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got := checkFSTTables()
			if got.level != c.level || !strings.Contains(got.detail, c.detail) {
				t.Errorf("level %v, detail %q; want level %v and %q", got.level, got.detail, c.level, c.detail)
			}
			if c.hint == "-" && got.hint != "" || c.hint != "-" && !strings.Contains(got.hint, c.hint) {
				t.Errorf("hint %q, want %q", got.hint, c.hint)
			}
		})
	}
}
