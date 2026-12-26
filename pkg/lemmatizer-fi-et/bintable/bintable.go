// Package bintable is the compact form of the {fi,et}_min.json word tables.
//
// Parsing the JSON builds millions of small objects: seconds of CPU and
// hundreds of MB on the first parse after every restart. The .bin beside it
// holds the same words sorted, is read into memory as one block and searched
// in place.
//
// The JSON stays the source of truth. Load refuses a .bin that is damaged, of
// another version or language, or made from a different JSON, and the caller
// falls back to the JSON.
//
// Every number is little-endian and assembled byte by byte, so a file made on
// one machine reads the same on any other.
package bintable

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"os"
	"reflect"
	"sort"
	"strings"
	"time"

	"finnestdb/pkg/lemmatizer-fi-et/voikkomap"
)

// Analysis is one structured reading of a surface form.
type Analysis = voikkomap.Analysis

// File layout: a 64-byte header, then the sections in the order of
// header.sectionSizes. Bump version when any of it changes.
//
//	 0  magic       8 bytes
//	 8  version     uint32
//	12  checksum    uint32, CRC-32C of everything after it
//	16  fields      uint32, see fieldsID
//	20  language    4 bytes, "FI" or "ET", zero padded
//	24  JSON size   uint64
//	32  JSON CRC    uint32, CRC-32C of the JSON this was made from
//	36  words, analyses, lemmas                   uint32 each
//	48  bytes of tails, words, lemmas, raw text   uint32 each
const (
	magic      = "FSTTABLE"
	version    = 1
	headerSize = 64
	summedFrom = 16
)

var (
	le         = binary.LittleEndian
	castagnoli = crc32.MakeTable(crc32.Castagnoli)
)

// fieldsID changes when Analysis gains, loses or renames a field. A .bin made
// before that would silently lack the new field, so it counts as outdated.
var fieldsID = func() uint32 {
	t := reflect.TypeOf(Analysis{})
	var names []string
	for i := 0; i < t.NumField(); i++ {
		names = append(names, t.Field(i).Name)
	}
	return crc32.Checksum([]byte(strings.Join(names, ",")), castagnoli)
}()

type header struct {
	jsonSize                               uint64
	jsonCRC                                uint32
	words, analyses, lemmas                uint32
	tailBytes, wordBytes, lemmaBytes, raws uint32
}

// sectionSizes lists the byte length of every section, in file order.
func (h header) sectionSizes() [10]uint64 {
	words, analyses, lemmas := uint64(h.words), uint64(h.analyses), uint64(h.lemmas)
	return [10]uint64{
		4 * (words + 1),    // where each word's text starts
		4 * (words + 1),    // where each word's analyses start
		4 * analyses,       // lemma number of each analysis
		4 * (lemmas + 1),   // where each lemma's text starts
		4 * (analyses + 1), // where each analysis's raw text starts
		2 * analyses,       // tail number of each analysis
		uint64(h.tailBytes),
		uint64(h.wordBytes),
		uint64(h.lemmaBytes),
		uint64(h.raws),
	}
}

func (h header) fileSize() uint64 {
	n := uint64(headerSize)
	for _, s := range h.sectionSizes() {
		n += s
	}
	return n
}

// Table answers lookups from the file's bytes. Safe for concurrent use.
type Table struct {
	words                                                  int
	wordOff, firstAna, anaLemma, lemmaOff, rawOff, anaTail string
	wordText, lemmaText, rawText                           string
	tails                                                  []Analysis // everything but Lemma and Raw; few distinct ones exist
}

// PathFor names the binary table that belongs beside a JSON table.
func PathFor(jsonPath string) string {
	return strings.TrimSuffix(jsonPath, ".json") + ".bin"
}

// FromJSON converts the bytes of a JSON table. It reads its own result back
// and compares every word, so a file that would answer differently from the
// JSON is never produced.
func FromJSON(lang string, src []byte) ([]byte, error) {
	var t map[string][]Analysis
	if err := json.Unmarshal(src, &t); err != nil {
		return nil, err
	}
	if len(t) == 0 {
		return nil, errors.New("the JSON holds no words")
	}
	out, err := encode(lang, t, src)
	if err != nil {
		return nil, err
	}
	h, err := parseHeader(out[:headerSize], lang)
	if err != nil {
		return nil, fmt.Errorf("reading back: %w", err)
	}
	back, err := newTable(h, string(out[headerSize:]))
	if err != nil {
		return nil, fmt.Errorf("reading back: %w", err)
	}
	for w, want := range t {
		got := back.Lookup(w)
		same := len(got) == len(want)
		for i := 0; same && i < len(want); i++ {
			same = got[i] == want[i]
		}
		if !same {
			return nil, fmt.Errorf("reading back: %q differs from the JSON", w)
		}
	}
	return out, nil
}

func encode(lang string, t map[string][]Analysis, src []byte) ([]byte, error) {
	words := make([]string, 0, len(t))
	for w := range t {
		words = append(words, w)
	}
	sort.Strings(words)

	var wordOff, firstAna, anaLemma, lemmaOff, rawOff, anaTail, wordText, lemmaText, rawText []byte
	var tails []Analysis
	tailID := map[Analysis]uint16{}
	lemmaID := map[string]uint32{}
	analyses := 0
	for _, w := range words {
		wordOff = le.AppendUint32(wordOff, uint32(len(wordText)))
		wordText = append(wordText, w...)
		firstAna = le.AppendUint32(firstAna, uint32(analyses))
		// Keep the JSON's order: the first analysis wins ties downstream.
		for _, a := range t[w] {
			li, ok := lemmaID[a.Lemma]
			if !ok {
				li = uint32(len(lemmaID))
				lemmaID[a.Lemma] = li
				lemmaOff = le.AppendUint32(lemmaOff, uint32(len(lemmaText)))
				lemmaText = append(lemmaText, a.Lemma...)
			}
			anaLemma = le.AppendUint32(anaLemma, li)
			rawOff = le.AppendUint32(rawOff, uint32(len(rawText)))
			rawText = append(rawText, a.Raw...)

			a.Lemma, a.Raw = "", ""
			ti, ok := tailID[a]
			if !ok {
				if len(tails) > math.MaxUint16 {
					return nil, errors.New("too many distinct analyses for this format")
				}
				ti = uint16(len(tails))
				tailID[a] = ti
				tails = append(tails, a)
			}
			anaTail = le.AppendUint16(anaTail, ti)
			analyses++
		}
	}
	wordOff = le.AppendUint32(wordOff, uint32(len(wordText)))
	firstAna = le.AppendUint32(firstAna, uint32(analyses))
	lemmaOff = le.AppendUint32(lemmaOff, uint32(len(lemmaText)))
	rawOff = le.AppendUint32(rawOff, uint32(len(rawText)))
	tailText, err := json.Marshal(tails)
	if err != nil {
		return nil, err
	}
	for _, n := range []int{len(words), analyses, len(tailText), len(wordText), len(lemmaText), len(rawText)} {
		if uint64(n) > math.MaxUint32 {
			return nil, errors.New("table too large for this format")
		}
	}

	out := append(make([]byte, 0, headerSize), magic...)
	out = le.AppendUint32(out, version)
	out = le.AppendUint32(out, 0) // checksum, filled in last
	out = le.AppendUint32(out, fieldsID)
	out = append(out, langTag(lang)...)
	out = le.AppendUint64(out, uint64(len(src)))
	out = le.AppendUint32(out, crc32.Checksum(src, castagnoli))
	for _, n := range []int{len(words), analyses, len(lemmaID), len(tailText), len(wordText), len(lemmaText), len(rawText)} {
		out = le.AppendUint32(out, uint32(n))
	}
	for _, s := range [][]byte{wordOff, firstAna, anaLemma, lemmaOff, rawOff, anaTail, tailText, wordText, lemmaText, rawText} {
		out = append(out, s...)
	}
	le.PutUint32(out[12:], crc32.Checksum(out[summedFrom:], castagnoli))
	return out, nil
}

func langTag(lang string) string {
	return (lang + "\x00\x00\x00\x00")[:4]
}

// Load opens the .bin beside jsonPath. The error wraps fs.ErrNotExist when
// there is none; any other error means the file must not be used. The JSON
// itself may be absent, so a server can ship only the small file.
func Load(jsonPath, lang string) (*Table, error) {
	f, err := os.Open(PathFor(jsonPath))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	head := make([]byte, headerSize)
	if _, err := io.ReadFull(f, head); err != nil {
		return nil, fmt.Errorf("incomplete header: %w", err)
	}
	h, err := parseHeader(head, lang)
	if err != nil {
		return nil, err
	}
	if h.fileSize() != uint64(info.Size()) {
		return nil, fmt.Errorf("incomplete file: %d bytes, expected %d", info.Size(), h.fileSize())
	}
	if err := h.madeFrom(jsonPath, info.ModTime()); err != nil {
		return nil, err
	}

	// A Builder yields a string without a second copy, so lookups can hand
	// out substrings of the file.
	var body strings.Builder
	body.Grow(int(info.Size()) - headerSize)
	sum := crc32.New(castagnoli)
	sum.Write(head[summedFrom:])
	if _, err := io.Copy(io.MultiWriter(&body, sum), f); err != nil {
		return nil, err
	}
	if sum.Sum32() != le.Uint32(head[12:]) {
		return nil, errors.New("damaged file: checksum mismatch")
	}
	return newTable(h, body.String())
}

func parseHeader(b []byte, lang string) (header, error) {
	if string(b[:8]) != magic {
		return header{}, errors.New("not a binary word table")
	}
	if v := le.Uint32(b[8:]); v != version {
		return header{}, fmt.Errorf("format version %d, this build reads %d", v, version)
	}
	if le.Uint32(b[16:]) != fieldsID {
		return header{}, errors.New("made by a build with different analysis fields")
	}
	if got := string(b[20:24]); got != langTag(lang) {
		return header{}, fmt.Errorf("language %q, expected %q", strings.TrimRight(got, "\x00"), lang)
	}
	return header{
		jsonSize: le.Uint64(b[24:]), jsonCRC: le.Uint32(b[32:]),
		words: le.Uint32(b[36:]), analyses: le.Uint32(b[40:]), lemmas: le.Uint32(b[44:]),
		tailBytes: le.Uint32(b[48:]), wordBytes: le.Uint32(b[52:]), lemmaBytes: le.Uint32(b[56:]), raws: le.Uint32(b[60:]),
	}, nil
}

// madeFrom reports whether the JSON at jsonPath, if there is one, is the one
// this file was made from. Reading a 255 MB JSON on every start would give
// back much of the win, so its size decides unless its date says it may have
// changed since. Copying can scramble dates; that costs one read, not a
// wrong answer.
func (h header) madeFrom(jsonPath string, binTime time.Time) error {
	info, err := os.Stat(jsonPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	stale := fmt.Errorf("made from a different version of %s", jsonPath)
	if uint64(info.Size()) != h.jsonSize {
		return stale
	}
	if info.ModTime().Before(binTime) {
		return nil
	}
	f, err := os.Open(jsonPath)
	if err != nil {
		return err
	}
	defer f.Close()
	sum := crc32.New(castagnoli)
	if _, err := io.Copy(sum, f); err != nil {
		return err
	}
	if sum.Sum32() != h.jsonCRC {
		return stale
	}
	return nil
}

// newTable cuts body into its sections and checks every stored position, so
// that no lookup can run outside them.
func newTable(h header, body string) (*Table, error) {
	if uint64(len(body))+headerSize != h.fileSize() {
		return nil, errors.New("incomplete file")
	}
	var sec [10]string
	for i, n := range h.sectionSizes() {
		sec[i], body = body[:n], body[n:]
	}
	t := &Table{
		words:   int(h.words),
		wordOff: sec[0], firstAna: sec[1], anaLemma: sec[2], lemmaOff: sec[3], rawOff: sec[4], anaTail: sec[5],
		wordText: sec[7], lemmaText: sec[8], rawText: sec[9],
	}
	if err := json.Unmarshal([]byte(sec[6]), &t.tails); err != nil {
		return nil, fmt.Errorf("damaged file: %w", err)
	}
	ok := rising(t.wordOff, len(t.wordText)) && rising(t.firstAna, int(h.analyses)) &&
		rising(t.lemmaOff, len(t.lemmaText)) && rising(t.rawOff, len(t.rawText))
	for i := 0; ok && i < int(h.analyses); i++ {
		ok = u32(t.anaLemma, i) < h.lemmas && int(u16(t.anaTail, i)) < len(t.tails)
	}
	if !ok {
		return nil, errors.New("damaged file: position out of range")
	}
	return t, nil
}

// rising reports whether the positions in off climb from 0 to end.
func rising(off string, end int) bool {
	prev := uint32(0)
	for i := 0; i < len(off)/4; i++ {
		v := u32(off, i)
		if v < prev || i == 0 && v != 0 {
			return false
		}
		prev = v
	}
	return uint64(prev) == uint64(end)
}

func u32(s string, i int) uint32 {
	s = s[4*i : 4*i+4]
	return uint32(s[0]) | uint32(s[1])<<8 | uint32(s[2])<<16 | uint32(s[3])<<24
}

func u16(s string, i int) uint16 {
	s = s[2*i : 2*i+2]
	return uint16(s[0]) | uint16(s[1])<<8
}

func text(s, off string, i int) string {
	return s[u32(off, i):u32(off, i+1)]
}

// Len is the number of words.
func (t *Table) Len() int { return t.words }

// Lookup returns the analyses of word in the order the JSON lists them, in a
// slice the caller owns; nil when the word is absent.
func (t *Table) Lookup(word string) []Analysis {
	n := sort.Search(t.words, func(i int) bool { return text(t.wordText, t.wordOff, i) >= word })
	if n == t.words || text(t.wordText, t.wordOff, n) != word {
		return nil
	}
	first, end := int(u32(t.firstAna, n)), int(u32(t.firstAna, n+1))
	out := make([]Analysis, end-first)
	for i := range out {
		out[i] = t.tails[u16(t.anaTail, first+i)]
		out[i].Lemma = text(t.lemmaText, t.lemmaOff, int(u32(t.anaLemma, first+i)))
		out[i].Raw = text(t.rawText, t.rawOff, first+i)
	}
	return out
}
