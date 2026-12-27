package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"finnestdb/pkg/lemmatizer-fi-et/bintable"
	"finnestdb/pkg/lemmatizer-fi-et/giellaltmap"
	"finnestdb/pkg/lemmatizer-fi-et/hfstol"
	"finnestdb/pkg/lemmatizer-fi-et/vfst"
	"finnestdb/pkg/lemmatizer-fi-et/voikkomap"
)

// analyzer is the minimal surface needed from either FI (vfst) or ET
// (hfstol) backends. Both expose Analyze(word) returning every raw
// reading as a string.
type analyzer interface {
	Analyze(word string) []string
	Close() error
}

// parseLine maps one raw analyser output to the runtime's shared
// Analysis shape. Each language has its own tag normaliser.
type parseLine func(raw string) (voikkomap.Analysis, bool)

func main() {
	var (
		lang       = flag.String("lang", "fi", "language: fi or et")
		vfstPath   = flag.String("vfst", "", "path to mor.vfst (FI only; local-only, do not commit)")
		hfstolPath = flag.String("hfstol", "", "path to .hfstol analyser (ET only; local-only, do not commit)")
		wordlist   = flag.String("wordlist", "", "path to newline-delimited word list")
		outPath    = flag.String("out", "", "output JSON path; a .json file also gets its .bin beside it (default: stdout)")
		fromJSON   = flag.String("from-json", "", "only write the .bin beside this existing {fi,et}_min.json; needs no analyser or wordlist")
	)
	flag.Parse()

	if *fromJSON != "" {
		if err := binFromJSON(*lang, *fromJSON); err != nil {
			fatalf("%v", err)
		}
		return
	}
	if *wordlist == "" {
		fatalf("-wordlist is required")
	}

	ana, parse, err := openBackend(*lang, *vfstPath, *hfstolPath)
	if err != nil {
		fatalf("%v", err)
	}
	defer ana.Close()

	words, err := readWordlist(*wordlist)
	if err != nil {
		fatalf("read wordlist: %v", err)
	}

	table := map[string][]voikkomap.Analysis{}
	for _, w := range words {
		out := analyzeWord(ana, parse, w)
		if len(out) == 0 {
			continue
		}
		table[w] = out
	}

	var keys []string
	for k := range table {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	ordered := make(map[string][]voikkomap.Analysis, len(keys))
	for _, k := range keys {
		ordered[k] = table[k]
	}

	b, err := json.MarshalIndent(ordered, "", "  ")
	if err != nil {
		fatalf("marshal: %v", err)
	}
	b = append(b, '\n')

	if *outPath == "" {
		_, _ = os.Stdout.Write(b)
		return
	}
	if err := os.WriteFile(*outPath, b, 0o644); err != nil {
		fatalf("write %s: %v", *outPath, err)
	}
	if strings.HasSuffix(*outPath, ".json") {
		// Not fatal: the table is complete and the server can load it, and a
		// failure here would stop scripts/setup-local.sh halfway.
		if err := writeBin(*lang, *outPath, b); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %s is complete, but its .bin is not: %v\n", *outPath, err)
		}
	}
}

// binFromJSON writes the .bin for a JSON table made earlier. The name must be
// the one the server opens for lang, or a forgotten -lang would label an
// Estonian table Finnish.
func binFromJSON(lang, path string) error {
	if want := strings.ToLower(lang) + "_min.json"; filepath.Base(path) != want {
		return fmt.Errorf("-lang %s goes with %s, not %s", lang, want, filepath.Base(path))
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return writeBin(lang, path, b)
}

// writeBin converts a JSON table and writes the result beside it. The rename
// keeps a server that starts meanwhile from reading half a file.
func writeBin(lang, jsonPath string, src []byte) error {
	bin, err := bintable.FromJSON(strings.ToUpper(lang), src)
	if err != nil {
		return fmt.Errorf("convert %s: %w", jsonPath, err)
	}
	path := bintable.PathFor(jsonPath)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, bin, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// analyzeWord runs the language-specific analyser for one surface form,
// projects each raw reading through `parse`, and returns the result in
// the analyser's emission order.
//
// Order is significant. Both Voikko's VFST and Giellalt's HFST OL emit
// analyses in a fixed, priority-encoding sequence - surface-compatible /
// nominative readings tend to come first. Downstream consumers
// (`internal/store::mergeAndRankDictFSTCandidates`, FST-only lookup)
// treat the first analysis on ties as the highest-priority reading and
// use it to enrich same-lemma dict candidates. Sorting the slice here
// (e.g. by GrammarLabel) silently reorders cases - for ET, "maja"'s
// genitive/nominative/partitive readings get realphabetised so genitive
// wins on ties, marking nominative base forms as genitive. Preserve
// analyser order; reproducibility comes from FST determinism, not from
// re-sorting.
func analyzeWord(ana analyzer, parse parseLine, word string) []voikkomap.Analysis {
	raw := ana.Analyze(word)
	if len(raw) == 0 {
		return nil
	}
	out := make([]voikkomap.Analysis, 0, len(raw))
	for _, line := range raw {
		a, ok := parse(line)
		if !ok {
			continue
		}
		out = append(out, a)
	}
	return out
}

// openBackend resolves the language-specific analyser and parser. ET
// uses Giellalt's HFST optimised-lookup analyser and giellaltmap; FI
// uses Voikko's mor.vfst and voikkomap. The two backends are mutually
// exclusive - supplying the wrong flag for the chosen language is a
// hard error so a misconfigured run fails fast instead of silently
// emitting an empty table.
func openBackend(lang, vfstPath, hfstolPath string) (analyzer, parseLine, error) {
	switch strings.ToLower(lang) {
	case "fi":
		if vfstPath == "" {
			return nil, nil, fmt.Errorf("-vfst is required for -lang fi (local path to mor.vfst)")
		}
		if hfstolPath != "" {
			return nil, nil, fmt.Errorf("-hfstol must not be set for -lang fi")
		}
		tr, err := vfst.Open(vfstPath)
		if err != nil {
			return nil, nil, fmt.Errorf("open vfst: %w", err)
		}
		parse := func(raw string) (voikkomap.Analysis, bool) {
			a := voikkomap.Parse(raw)
			if a.Lemma == "" || a.UPOS == "" {
				return voikkomap.Analysis{}, false
			}
			return a, true
		}
		return tr, parse, nil
	case "et":
		if hfstolPath == "" {
			return nil, nil, fmt.Errorf("-hfstol is required for -lang et (local path to analyser-gt-desc.hfstol)")
		}
		if vfstPath != "" {
			return nil, nil, fmt.Errorf("-vfst must not be set for -lang et")
		}
		tr, err := hfstol.Open(hfstolPath)
		if err != nil {
			return nil, nil, fmt.Errorf("open hfstol: %w", err)
		}
		parse := func(raw string) (voikkomap.Analysis, bool) {
			g := giellaltmap.Parse(raw)
			if g.Lemma == "" || g.UPOS == "" {
				return voikkomap.Analysis{}, false
			}
			// giellaltmap.Analysis carries an extra IsCompound bit that
			// voikkomap.Analysis doesn't. Project it down to the runtime's
			// shared shape so the JSON written here matches what
			// pkg/lemmatizer-fi-et reads on load.
			return voikkomap.Analysis{
				Lemma:        g.Lemma,
				UPOS:         g.UPOS,
				GrammarLabel: g.GrammarLabel,
				Number:       g.Number,
				Tense:        g.Tense,
				Mood:         g.Mood,
				Person:       g.Person,
				Voice:        g.Voice,
				VerbForm:     g.VerbForm,
				Degree:       g.Degree,
				PronType:     g.PronType,
				PartForm:     g.PartForm,
				InfForm:      g.InfForm,
				PersonPsor:   g.PersonPsor,
				NumberPsor:   g.NumberPsor,
				Clitic:       g.Clitic,
				NumType:      g.NumType,
				Connegative:  g.Connegative,
				AdpType:      g.AdpType,
				Feats:        g.Feats,
				Raw:          g.Raw,
			}, true
		}
		return tr, parse, nil
	default:
		return nil, nil, fmt.Errorf("unsupported -lang %q (want fi or et)", lang)
	}
}

func readWordlist(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	seen := map[string]bool{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		w := strings.TrimSpace(s.Text())
		if w == "" || strings.HasPrefix(w, "#") {
			continue
		}
		w = strings.ToLower(w)
		if seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out, s.Err()
}

func fatalf(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
