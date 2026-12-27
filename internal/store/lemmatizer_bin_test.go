package store

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	lemmatizer "finnestdb/pkg/lemmatizer-fi-et"
	"finnestdb/pkg/lemmatizer-fi-et/bintable"
)

// The server answers from fi_min.bin / et_min.bin when they are good and from
// the JSON when they are not. Learners must never be able to tell which. These
// tests live here, next to the code that loads the tables for the server,
// because CI runs ./internal/... only.

// severalReadings has what the checked-in tables lack: words with more than
// one analysis, where the first wins ties, plus shared prefixes, repeated
// analyses and non-ASCII text.
const severalReadings = `{
  "maja": [
    {"Lemma": "maja", "UPOS": "NOUN", "Feats": "Case=Nom|Number=Sing", "Raw": "maja+N+Sg+Nom"},
    {"Lemma": "maja", "UPOS": "NOUN", "Feats": "Case=Gen|Number=Sing", "Raw": "maja+N+Sg+Gen"},
    {"Lemma": "maja", "UPOS": "NOUN", "Feats": "Case=Par|Number=Sing", "Raw": "maja+N+Sg+Par"}
  ],
  "maj": [{"Lemma": "Z", "UPOS": "X"}, {"Lemma": "A", "UPOS": "X"}, {"Lemma": "Z", "UPOS": "X"}],
  "majad": [{"Lemma": "maja", "UPOS": "NOUN", "Feats": "Case=Nom|Number=Plur"}],
  "öö": [{"Lemma": "öö", "UPOS": "NOUN"}, {"Lemma": "ööbima", "UPOS": "VERB", "Mood": "Imp"}],
  "o": [{"Lemma": "o", "UPOS": "INTJ"}],
  "\"\\\n": [{"Lemma": "\"", "UPOS": "PUNCT", "Raw": "\t<&>"}]
}
`

func fixtureJSON(t *testing.T, lang string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "lemmatizer", lang+"_min.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func makeBin(t *testing.T, lang string, src []byte) []byte {
	t.Helper()
	b, err := bintable.FromJSON(lang, src)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// tablesDir writes files into a new folder. The JSON is dated before the .bin,
// as it is when the generator has just made both.
func tablesDir(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, b := range files {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, ".json") {
			setAge(t, path, time.Hour)
		}
	}
	return dir
}

func setAge(t *testing.T, path string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// openTables loads dir and returns what was logged while doing so.
func openTables(t *testing.T, dir string) (*lemmatizer.Lemmatizer, string, error) {
	t.Helper()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	l, err := lemmatizer.NewFromDir(dir)
	return l, logged.String(), err
}

func mustOpenTables(t *testing.T, dir string) (*lemmatizer.Lemmatizer, string) {
	t.Helper()
	l, logged, err := openTables(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	return l, logged
}

// sameWords compares every word of src, and near misses of each, between two
// lemmatizers. Slices compare in order, so a reordered analysis fails.
func sameWords(t *testing.T, lang string, src []byte, got, want *lemmatizer.Lemmatizer) {
	t.Helper()
	var words map[string]json.RawMessage
	if err := json.Unmarshal(src, &words); err != nil {
		t.Fatal(err)
	}
	if len(words) == 0 {
		t.Fatal("nothing to compare")
	}
	for w := range words {
		if len(want.Lemmatize(lang, w)) == 0 {
			t.Fatalf("%q: the JSON path found nothing, so this comparison proves nothing", w)
		}
		for _, s := range []string{w, w + "x", w + "\x00", "x" + w, w[:len(w)-1], strings.ToUpper(w)} {
			if g, j := got.Lemmatize(lang, s), want.Lemmatize(lang, s); !reflect.DeepEqual(g, j) {
				t.Errorf("%s %q:\n got %+v\nwant %+v", lang, s, g, j)
			}
		}
	}
}

func TestLemmatizerBin_EveryCheckedInWordSame(t *testing.T) {
	fi, et := fixtureJSON(t, "fi"), fixtureJSON(t, "et")
	fromJSON, _ := mustOpenTables(t, tablesDir(t, map[string][]byte{"fi_min.json": fi, "et_min.json": et}))
	bins := map[string][]byte{"fi_min.bin": makeBin(t, "FI", fi), "et_min.bin": makeBin(t, "ET", et)}

	// No JSON in this folder: the words can only have come from the .bin.
	alone, _ := mustOpenTables(t, tablesDir(t, bins))
	sameWords(t, "FI", fi, alone, fromJSON)
	sameWords(t, "ET", et, alone, fromJSON)

	bins["fi_min.json"], bins["et_min.json"] = fi, et
	both, logged := mustOpenTables(t, tablesDir(t, bins))
	if logged != "" {
		t.Errorf("a good pair of files was not used: %s", logged)
	}
	sameWords(t, "FI", fi, both, fromJSON)
	sameWords(t, "ET", et, both, fromJSON)
}

func TestLemmatizerBin_KeepsOrderOfReadings(t *testing.T) {
	src := []byte(severalReadings)
	for _, lang := range []string{"FI", "ET"} {
		name := strings.ToLower(lang) + "_min"
		fromJSON, _ := mustOpenTables(t, tablesDir(t, map[string][]byte{name + ".json": src}))
		fromBin, _ := mustOpenTables(t, tablesDir(t, map[string][]byte{name + ".bin": makeBin(t, lang, src)}))
		sameWords(t, lang, src, fromBin, fromJSON)

		var lemmas []string
		for _, a := range fromBin.Lemmatize(lang, "maj") {
			lemmas = append(lemmas, a.Lemma)
		}
		if got := strings.Join(lemmas, ""); got != "ZAZ" {
			t.Errorf("%s: readings came back as %s, want ZAZ: the first one wins ties", lang, got)
		}
	}
}

// reseal makes a changed file pass its checksum, so only the check under test
// can refuse it.
func reseal(b []byte) []byte {
	binary.LittleEndian.PutUint32(b[12:], crc32.Checksum(b[16:], crc32.MakeTable(crc32.Castagnoli)))
	return b
}

// Every unusable .bin must leave the server with exactly the JSON's words and
// say why in one line.
func TestLemmatizerBin_FallsBackToJSON(t *testing.T) {
	src := []byte(severalReadings)
	good := makeBin(t, "FI", src)
	other := bytes.Replace(src, []byte(`"Lemma": "o"`), []byte(`"Lemma": "a"`), 1) // same length
	if len(other) != len(src) || bytes.Equal(other, src) {
		t.Fatal("other must be a same-length edit of src")
	}
	edit := func(f func(b []byte) []byte) []byte { return f(bytes.Clone(good)) }

	cases := []struct {
		name    string
		bin     []byte
		jsonAge time.Duration // the .bin is new
		why     string        // "" means no log line
	}{
		{"missing", nil, time.Hour, ""},
		{"empty", []byte{}, time.Hour, "incomplete"},
		{"cut inside the header", good[:40], time.Hour, "incomplete"},
		{"cut in half", good[:len(good)/2], time.Hour, "incomplete"},
		{"last byte missing", good[:len(good)-1], time.Hour, "incomplete"},
		{"bytes added", append(bytes.Clone(good), 0), time.Hour, "incomplete"},
		{"one byte flipped", edit(func(b []byte) []byte { b[len(b)-3] ^= 1; return b }), time.Hour, "checksum"},
		{"another kind of file", bytes.Repeat([]byte("not a table "), 50), time.Hour, "not a binary word table"},
		{"older or newer version", edit(func(b []byte) []byte { b[8]++; return reseal(b) }), time.Hour, "version"},
		{"analysis fields changed", edit(func(b []byte) []byte { b[16]++; return reseal(b) }), time.Hour, "fields"},
		{"wrong language", makeBin(t, "ET", src), time.Hour, "language"},
		{"JSON regenerated, new size", makeBin(t, "FI", append([]byte(" "), src...)), time.Hour, "different version"},
		{"JSON edited later, same size", makeBin(t, "FI", other), -time.Hour, "different version"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := tablesDir(t, map[string][]byte{"fi_min.json": src})
			fromJSON, _ := mustOpenTables(t, dir)
			setAge(t, filepath.Join(dir, "fi_min.json"), c.jsonAge)
			if c.bin != nil {
				if err := os.WriteFile(filepath.Join(dir, "fi_min.bin"), c.bin, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got, logged := mustOpenTables(t, dir)
			sameWords(t, "FI", src, got, fromJSON)
			if c.why == "" {
				if logged != "" {
					t.Errorf("logged %q, want nothing", logged)
				}
			} else if strings.Count(logged, "\n") != 1 || !strings.Contains(logged, c.why) || !strings.Contains(logged, "fi_min.bin") {
				t.Errorf("logged %q, want one line naming fi_min.bin and %q", logged, c.why)
			}
		})
	}
}

// Damage anywhere, not only where the cases above put it.
func TestLemmatizerBin_EveryFlippedByteIsCaught(t *testing.T) {
	src := []byte(severalReadings)
	good := makeBin(t, "FI", src)
	jsonPath := filepath.Join(tablesDir(t, map[string][]byte{"fi_min.json": src}), "fi_min.json")
	for i := range good {
		bad := bytes.Clone(good)
		bad[i] ^= 0x10
		if err := os.WriteFile(bintable.PathFor(jsonPath), bad, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := bintable.Load(jsonPath, "FI"); err == nil {
			t.Fatalf("byte %d flipped and the file was still accepted", i)
		}
	}
}

// Without a .bin nothing may change: same words, same errors, nothing logged.
func TestLemmatizerBin_NoneMeansAsBefore(t *testing.T) {
	if _, logged, err := openTables(t, t.TempDir()); !errors.Is(err, lemmatizer.ErrNoTables) || logged != "" {
		t.Errorf("empty folder: err %v, logged %q; want ErrNoTables and silence", err, logged)
	}
	if _, logged, err := openTables(t, tablesDir(t, map[string][]byte{"fi_min.json": []byte(`{"talo": [`)})); err == nil || errors.Is(err, lemmatizer.ErrNoTables) || logged != "" {
		t.Errorf("broken JSON: err %v, logged %q; want a parse error and silence", err, logged)
	}
	l, logged := mustOpenTables(t, tablesDir(t, map[string][]byte{"fi_min.json": fixtureJSON(t, "fi")}))
	if len(l.Lemmatize("FI", "talossa")) != 1 || l.Lemmatize("ET", "maja") != nil || logged != "" {
		t.Errorf("FI only: want FI words, no ET words and silence; logged %q", logged)
	}
}

// With no JSON to fall back to, a damaged file is reported as broken, not as
// "tables were never generated".
func TestLemmatizerBin_DamagedAndNoJSONIsAnError(t *testing.T) {
	bin := makeBin(t, "FI", fixtureJSON(t, "fi"))
	_, _, err := openTables(t, tablesDir(t, map[string][]byte{"fi_min.bin": bin[:len(bin)-1]}))
	if err == nil || errors.Is(err, lemmatizer.ErrNoTables) || !strings.Contains(err.Error(), "fi_min.bin") {
		t.Errorf("err = %v, want one that names fi_min.bin", err)
	}
}

// Copying files can leave the JSON dated after the .bin. That alone must not
// cost anyone the fast path.
func TestLemmatizerBin_ScrambledDatesStillMatch(t *testing.T) {
	src := fixtureJSON(t, "fi")
	dir := tablesDir(t, map[string][]byte{"fi_min.json": src, "fi_min.bin": makeBin(t, "FI", src)})
	setAge(t, filepath.Join(dir, "fi_min.json"), -time.Hour)
	if _, logged := mustOpenTables(t, dir); logged != "" {
		t.Errorf("an unchanged JSON with a newer date was treated as different: %s", logged)
	}
}

func TestLemmatizerBin_FileReplacedWhileInUse(t *testing.T) {
	src := []byte(severalReadings)
	fromJSON, _ := mustOpenTables(t, tablesDir(t, map[string][]byte{"et_min.json": src}))
	dir := tablesDir(t, map[string][]byte{"et_min.bin": makeBin(t, "ET", src)})
	l, _ := mustOpenTables(t, dir)
	path := filepath.Join(dir, "et_min.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte{0xff}, 4096), 0o644); err != nil { // overwritten in place
		t.Fatal(err)
	}
	sameWords(t, "ET", src, l, fromJSON)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	sameWords(t, "ET", src, l, fromJSON)
}

// The point of the .bin: loading must not create objects per word. Counts
// them instead of timing, so it holds on any machine.
func TestLemmatizerBin_LoadsWithoutBuildingObjectsPerWord(t *testing.T) {
	const words = 20000
	var sb strings.Builder
	sb.WriteString("{")
	for i := 0; i < words; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `"sana%d":[{"Lemma":"sana%d","UPOS":"NOUN","Raw":"r%d"}]`, i, i/3, i)
	}
	sb.WriteString("}")
	src := []byte(sb.String())
	objects := func(files map[string][]byte) uint64 {
		dir := tablesDir(t, files)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		l, _ := mustOpenTables(t, dir)
		runtime.ReadMemStats(&after)
		if got := l.Lemmatize("FI", "sana19999"); len(got) != 1 || got[0].Lemma != "sana6666" {
			t.Fatalf("sana19999 = %+v", got)
		}
		return after.Mallocs - before.Mallocs
	}
	bin := makeBin(t, "FI", src)
	if n := objects(map[string][]byte{"fi_min.json": src}); n < words {
		t.Fatalf("the JSON path made only %d objects, so this test no longer measures the difference", n)
	}
	if n := objects(map[string][]byte{"fi_min.json": src, "fi_min.bin": bin}); n > words/10 {
		t.Errorf("loading %d words from the .bin made %d objects", words, n)
	}
}

// knownBin is the .bin of knownJSON, written down so that a build on any
// machine (CI is Linux x86_64) must both produce and read these exact bytes.
// If it fails because the format or Analysis changed, bump bintable's version
// when the layout changed, then update the bytes.
const knownJSON = `{"yö":[{"Lemma":"yö","UPOS":"NOUN","Raw":"r1"},{"Lemma":"y","UPOS":"X"}],"a":[{"Lemma":"yö","UPOS":"X"}]}`

var knownBin = strings.Join([]string{
	// Header.
	"FSTTABLE",
	unhex("01000000 6d4e787c 937d9433"), // version, checksum, analysis fields
	"FI\x00\x00",
	unhex("6c00000000000000 7e7ffe67"),                   // size and checksum of knownJSON
	unhex("02000000 03000000 02000000"),                  // 2 words, 3 analyses, 2 lemmas
	unhex("24020000 04000000 04000000 02000000"),         // bytes of tails, words, lemmas, raw text
	unhex("00000000 01000000 04000000"),                  // "a" at 0, "yö" at 1, end at 4
	unhex("00000000 01000000 03000000"),                  // analyses of "a" from 0, of "yö" from 1
	unhex("00000000 00000000 01000000"),                  // lemmas yö, yö, y
	unhex("00000000 03000000 04000000"),                  // where the lemmas start
	unhex("00000000 00000000 02000000 02000000"),         // where the raw texts start
	unhex("0000 0100 0000"),                              // tails X, NOUN, X
	"[" + knownTail("X") + "," + knownTail("NOUN") + "]", // tails
	"ayö", "yöy", "r1", // words, lemmas, raw text
}, "")

func unhex(s string) string {
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		panic(err)
	}
	return string(b)
}

func knownTail(upos string) string {
	return `{"Lemma":"","UPOS":"` + upos + `","GrammarLabel":"","Number":"","Tense":"","Mood":"","Person":"",` +
		`"Voice":"","VerbForm":"","Degree":"","PronType":"","PartForm":"","InfForm":"","PersonPsor":"",` +
		`"NumberPsor":"","Clitic":"","NumType":"","Connegative":"","AdpType":"","Feats":"","Raw":""}`
}

func TestLemmatizerBin_KnownBytes(t *testing.T) {
	want := []byte(knownBin)
	if got := makeBin(t, "FI", []byte(knownJSON)); !bytes.Equal(got, want) {
		t.Errorf("made\n%s\nwant\n%s", hex.Dump(got), hex.Dump(want))
	}
	l, _ := mustOpenTables(t, tablesDir(t, map[string][]byte{"fi_min.bin": want}))
	yo := l.Lemmatize("FI", "yö")
	if len(yo) != 2 || yo[0].Lemma != "yö" || yo[0].UPOS != "NOUN" || yo[0].Raw != "r1" || yo[1].Lemma != "y" || yo[1].UPOS != "X" {
		t.Errorf("yö = %+v", yo)
	}
	if a := l.Lemmatize("FI", "a"); len(a) != 1 || a[0].Lemma != "yö" || a[0].UPOS != "X" {
		t.Errorf("a = %+v", a)
	}
}
