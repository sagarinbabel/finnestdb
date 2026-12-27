package main

import (
	"os"
	"path/filepath"
	"testing"

	"finnestdb/pkg/lemmatizer-fi-et/bintable"
)

func writeTable(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(`{"maja":[{"Lemma":"maja","UPOS":"NOUN"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBinFromJSON_WritesAFileTheServerAccepts(t *testing.T) {
	path := writeTable(t, "et_min.json")
	if err := binFromJSON("et", path); err != nil {
		t.Fatal(err)
	}
	tab, err := bintable.Load(path, "ET")
	if err != nil {
		t.Fatal(err)
	}
	if got := tab.Lookup("maja"); len(got) != 1 || got[0].Lemma != "maja" {
		t.Errorf("maja = %+v", got)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp"))
	if len(left) != 0 {
		t.Errorf("left behind %v", left)
	}
}

// -lang defaults to fi, so forgetting it with an Estonian table must fail here
// rather than write a file the server will refuse.
func TestBinFromJSON_RefusesTheOtherLanguagesTable(t *testing.T) {
	path := writeTable(t, "et_min.json")
	if err := binFromJSON("fi", path); err == nil {
		t.Error("an Estonian table was accepted as Finnish")
	}
	if _, err := os.Stat(bintable.PathFor(path)); !os.IsNotExist(err) {
		t.Errorf("a file was written anyway: %v", err)
	}
}

// A failed conversion must leave the previous file alone.
func TestBinFromJSON_FailureKeepsTheOldFile(t *testing.T) {
	path := writeTable(t, "fi_min.json")
	if err := binFromJSON("fi", path); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(bintable.PathFor(path))
	if err := os.WriteFile(path, []byte(`{"maja": [`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := binFromJSON("fi", path); err == nil {
		t.Error("a broken JSON was converted")
	}
	if after, _ := os.ReadFile(bintable.PathFor(path)); string(after) != string(before) {
		t.Error("the old .bin was changed")
	}
}
