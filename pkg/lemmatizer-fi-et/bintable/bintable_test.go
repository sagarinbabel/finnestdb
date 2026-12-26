package bintable

import (
	"encoding/json"
	"errors"
	"hash/crc32"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// How the server behaves with good and bad files is tested in
// internal/store/lemmatizer_bin_test.go, which CI runs.

// awkward has every shape a table could take, including ones the generator
// does not write today.
const awkward = `{
  "": [{"Lemma": "empty key"}],
  "a": [], "ab": null,
  "abc": [{"Lemma": "x", "Raw": "1"}, {"Lemma": "x", "Raw": "1"}, {"Lemma": "", "Raw": ""}],
  "ä": [{"Lemma": "ä"}], "a\u0308": [{"Lemma": "two code points"}],
  "z\u0000z": [{"Lemma": "nul"}], "\ud800": [{"Lemma": "lone surrogate"}],
  "dup": [{"Lemma": "first"}], "dup": [{"Lemma": "second"}],
  "日本": [{"Lemma": "日本", "Clitic": "Kin", "NumberPsor": "Sing", "AdpType": "Post"}],
  "lower": [{"lemma": "keys match in any case", "Unknown": 1}]
}`

func TestSameAsParsingTheJSON(t *testing.T) {
	var want map[string][]Analysis
	if err := json.Unmarshal([]byte(awkward), &want); err != nil {
		t.Fatal(err)
	}
	bin, err := FromJSON("FI", []byte(awkward))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fi_min.json")
	if err := os.WriteFile(PathFor(path), bin, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path, "FI")
	if err != nil {
		t.Fatal(err)
	}
	if got.Len() != len(want) {
		t.Errorf("%d words, want %d", got.Len(), len(want))
	}
	for w, a := range want {
		if g := got.Lookup(w); len(g)+len(a) > 0 && !reflect.DeepEqual(g, a) {
			t.Errorf("%q = %+v, want %+v", w, g, a)
		}
	}
	for _, w := range []string{"abcd", "A", "zzz", "\x00", "\xff"} {
		if g := got.Lookup(w); g != nil {
			t.Errorf("%q is not in the table but gave %+v", w, g)
		}
	}
}

func TestLookupResultBelongsToTheCaller(t *testing.T) {
	bin, err := FromJSON("FI", []byte(awkward))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := parseHeader(bin[:headerSize], "FI")
	tab, err := newTable(h, string(bin[headerSize:]))
	if err != nil {
		t.Fatal(err)
	}
	tab.Lookup("abc")[0].Feats = "changed by a caller"
	if got := tab.Lookup("abc")[0].Feats; got != "" {
		t.Errorf("a caller's change reached the table: %q", got)
	}
}

func TestFromJSONRefusesWhatIsNotATable(t *testing.T) {
	for _, src := range []string{"", "null", "{}", "[]", `{"a": [`, `{"a": "b"}`} {
		if _, err := FromJSON("FI", []byte(src)); err == nil {
			t.Errorf("FromJSON(%q) made a file", src)
		}
	}
}

// A file can pass its checksum and still be nonsense, if whatever wrote it was
// wrong. Loading it may fail and lookups may miss, but nothing may panic: that
// would take the whole server down.
func TestNonsenseWithAValidChecksumNeverPanics(t *testing.T) {
	good, err := FromJSON("FI", []byte(awkward))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "fi_min.json")
	if err := os.WriteFile(PathFor(path), good, 0o644); err != nil {
		t.Fatal(err)
	}
	words := []string{"", "a", "ab", "abc", "ä", "dup", "日本", "zz"}
	h, err := parseHeader(good[:headerSize], "FI")
	if err != nil {
		t.Fatal(err)
	}
	numbers := headerSize // the sections before the tails hold only numbers
	sizes := h.sectionSizes()
	for _, s := range sizes[:6] {
		numbers += int(s)
	}
	refused := 0
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		bad := append([]byte(nil), good...)
		for n := 1 + rng.Intn(3); n > 0; n-- {
			at := 36 + rng.Intn(numbers-36)
			bad[at] = byte(rng.Intn(256))
		}
		le.PutUint32(bad[12:], crc32.Checksum(bad[summedFrom:], castagnoli))
		h, err := parseHeader(bad[:headerSize], "FI")
		if err != nil {
			t.Fatal(err)
		}
		tab, err := newTable(h, string(bad[headerSize:]))
		if err != nil {
			refused++
			continue
		}
		for _, w := range words {
			tab.Lookup(w)
		}
	}
	if refused == 0 || refused == 20000 {
		t.Errorf("%d of 20000 refused; the changes no longer reach the checks", refused)
	}
}

func TestLoadSaysWhenThereIsNoFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "fi_min.json"), "FI"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want fs.ErrNotExist", err)
	}
}

// The header names a size before anything is read, so a huge or absurd file
// must be turned away without allocating for it.
func TestAbsurdHeaderIsRefusedBeforeReading(t *testing.T) {
	good, err := FromJSON("FI", []byte(awkward))
	if err != nil {
		t.Fatal(err)
	}
	for i := 36; i < headerSize; i++ {
		good[i] = 0xff
	}
	path := filepath.Join(t.TempDir(), "fi_min.json")
	if err := os.WriteFile(PathFor(path), good, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, "FI"); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Errorf("err = %v, want the size check to refuse it", err)
	}
}
