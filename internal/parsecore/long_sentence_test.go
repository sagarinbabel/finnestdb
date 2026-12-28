package parsecore

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"finnestdb/internal/parserffi"
	"finnestdb/internal/store"
)

// wholeSentence builds a sentence the way the parser did before long ones were
// cut. It is the "before" side of the comparisons below.
func wholeSentence(s parserffi.Sentence) parsedSentence {
	var out parsedSentence
	prevWasOpen := false
	for i, t := range s.Tokens {
		if t.Form == "" {
			continue
		}
		out.Tokens = append(out.Tokens, parsedToken{
			Form:         t.Form,
			StubLemma:    t.Lemma,
			StubPOS:      t.POS,
			GrammarLabel: t.GrammarLabel,
			Feats:        featsFromJSON(t.Feats),
		})
		if i > 0 && t.GrammarLabel != "PUNCT_CLOSE" && !prevWasOpen {
			out.Text += " "
		}
		out.Text += t.Form
		prevWasOpen = t.GrammarLabel == "PUNCT_OPEN"
	}
	return out
}

func analyzeForTest(t *testing.T, text string) *parserffi.AnalysisResult {
	t.Helper()
	result, err := parserffi.AnalyzeText("FI", text)
	if err != nil {
		t.Fatalf("analyze: %v", err)
	}
	return result
}

// checkAgainstWhole parses text and compares every sentence with its uncut
// form: short ones must be identical, long ones must hold the same tokens and
// the same text, only spread over several pieces.
func checkAgainstWhole(t *testing.T, text string) (cut int) {
	t.Helper()
	for _, s := range analyzeForTest(t, text).Sentences {
		whole := wholeSentence(s)
		got := toParsedSentences(&parserffi.AnalysisResult{Sentences: []parserffi.Sentence{s}})
		if utf8.RuneCountInString(whole.Text) <= maxSentenceChars {
			if whole.Text != "" && !reflect.DeepEqual(got, []parsedSentence{whole}) {
				t.Fatalf("sentence under the limit changed:\n got %+v\nwant %+v", got, whole)
			}
			continue
		}
		cut++
		var tokens []parsedToken
		var texts []string
		used := 0
		for _, piece := range got {
			// Each piece must read exactly like a sentence made of its own tokens.
			own := wholeSentence(parserffi.Sentence{Tokens: s.Tokens[used : used+len(piece.Tokens)]})
			if piece.Text != own.Text {
				t.Fatalf("piece text does not match its tokens:\n got %q\nwant %q", piece.Text, own.Text)
			}
			used += len(piece.Tokens)
			tokens = append(tokens, piece.Tokens...)
			texts = append(texts, piece.Text)
		}
		if !reflect.DeepEqual(tokens, whole.Tokens) {
			t.Fatalf("tokens were lost, doubled or changed in %q", text)
		}
		if joined := strings.Join(texts, " "); joined != whole.Text {
			t.Fatalf("text was lost, doubled or changed:\n got %q\nwant %q", joined, whole.Text)
		}
	}
	return cut
}

func TestOnlySentencesOverTheLimitAreCut(t *testing.T) {
	// Counted in characters, not bytes: "ä" is two bytes.
	atLimit := strings.Repeat("ääää ", maxSentenceChars/5-1) + "äääää"
	if n := utf8.RuneCountInString(atLimit); n != maxSentenceChars {
		t.Fatalf("test text is %d characters, want %d", n, maxSentenceChars)
	}
	if got := toParsedSentences(analyzeForTest(t, atLimit)); len(got) != 1 || got[0].Text != atLimit {
		t.Fatalf("a sentence of exactly %d characters was changed: %d pieces", maxSentenceChars, len(got))
	}
	if got := toParsedSentences(analyzeForTest(t, atLimit+"ä")); len(got) != 3 {
		t.Fatalf("a sentence one character over the limit gave %d pieces, want 3", len(got))
	}
}

func TestLongSentencesKeepEveryToken(t *testing.T) {
	for name, line := range map[string]string{
		"captions":            "00:01:02,500 --> 00:01:05,000\nminä menen kotiin nyt\n",
		"windows line ending": "sataa vettä\r\nja tuulee kovasti\r\n",
		"song with quotes":    "hän sanoi \"tule tänne\" ja «mene pois» “niin”\n",
		"grouped numbers":     "väkiluku on 1 250 000 ja 65-vuotias 1990-luvulla\n",
		"abbreviations":       "esim. koira ns. kissa 3.14 jne. klo 12.30\n",
		"emoji":               "hyvää päivää 👩‍👩‍👧 🇫🇮 ja õhtust 🎉\n",
		"brackets":            "talo (vanha [punainen] talo) {ja} piha\n",
		"decomposed letters":  "a\u0308iti ja o\u0303htu\n",
	} {
		t.Run(name, func(t *testing.T) {
			if checkAgainstWhole(t, strings.Repeat(line, 80)) == 0 {
				t.Fatal("the text never went over the limit, so nothing was tested")
			}
		})
	}
}

func TestLongSentencesKeepEveryTokenOnRandomText(t *testing.T) {
	bits := []string{
		"talo", "Äiti", "õun", "1 250 000", "65-vuotias", "esim.", "3.14", ".", "!", "?", "...",
		"(", ")", "[", "]", "\"", "“", "”", "«", "»", ",", "-", "–", "'", "👩‍👩‍👧", "🇫🇮", "a\u0308",
		"\n", "\r\n", "\t", "\u00a0", "\u200b", "", strings.Repeat("ö", 400),
	}
	rng := rand.New(rand.NewSource(1))
	cut := 0
	for i := 0; i < 120; i++ {
		var b strings.Builder
		for n := rng.Intn(900); n > 0; n-- {
			b.WriteString(bits[rng.Intn(len(bits))])
			if rng.Intn(5) > 0 {
				b.WriteByte(' ')
			}
		}
		cut += checkAgainstWhole(t, b.String())
	}
	if cut < 40 {
		t.Fatalf("only %d random sentences went over the limit", cut)
	}
}

// A sentence only ends before a capital letter, so dialogue whose lines all
// open with a dash or a quote mark comes back as one sentence even though it
// is full of full stops.
func TestDialogueWithLeadingMarksIsCut(t *testing.T) {
	for name, line := range map[string]string{
		"en dash":        "– Tule tänne heti!\n",
		"hyphen":         "- Mihin sinä menet?\n",
		"straight quote": "\"En tiedä vielä.\"\n",
		"curly quote":    "”Kuka siellä on?” hän kysyi.\n",
		"estonian quote": "„Tule siia,“ ütles ema.\n",
		"angle quote":    "»Mennään kotiin.»\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			text := strings.Repeat(line, 200)
			if cut := checkAgainstWhole(t, text); cut == 0 {
				t.Fatal("the text never went over the limit, so nothing was tested")
			}
			for _, s := range toParsedSentences(analyzeForTest(t, text)) {
				if n := utf8.RuneCountInString(s.Text); n > maxSentenceChars {
					t.Fatalf("a piece is %d characters long", n)
				}
			}
		})
	}
}

func TestLongRunWithoutSpacesStaysWhole(t *testing.T) {
	run := strings.Repeat("ä", 5000)
	text := strings.TrimSpace(strings.Repeat("sana ", 300)) + " " + run + " " + strings.TrimSpace(strings.Repeat("sana ", 300))
	checkAgainstWhole(t, text)
	found := false
	for _, s := range toParsedSentences(analyzeForTest(t, text)) {
		found = found || strings.Contains(s.Text, run)
	}
	if !found {
		t.Fatal("a word was cut in the middle")
	}
}

// The reason the cut exists: each word carries the text of its first sentence,
// so without a cut the examples grow with the square of the text length.
func TestExamplesStayShortWithoutPunctuation(t *testing.T) {
	db, err := store.NewDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	words := make([]string, 5000)
	for i := range words {
		words[i] = "sana" + strings.Repeat("a", i%7) + fmt.Sprint(i)
	}
	text := strings.Join(words, "\n")

	check := func(t *testing.T, entries []WordEntry) {
		t.Helper()
		if len(entries) != len(words) {
			t.Fatalf("got %d words, want %d", len(entries), len(words))
		}
		for _, w := range entries {
			if n := utf8.RuneCountInString(w.ExampleSentence); n > maxSentenceChars {
				t.Fatalf("example for %q is %d characters long", w.Lemma, n)
			}
			if !strings.Contains(" "+w.ExampleSentence+" ", " "+w.Forms[0]+" ") {
				t.Fatalf("example for %q does not contain it: %q", w.Forms[0], w.ExampleSentence)
			}
		}
	}

	t.Run("pasted text", func(t *testing.T) {
		result, err := Analyze(db, "FI", text, "basic")
		if err != nil {
			t.Fatal(err)
		}
		check(t, result.Words)
	})
	t.Run("book chapters", func(t *testing.T) {
		result, err := AnalyzeChapters(db, "FI", []ChapterInput{{Title: "A", Text: "Lyhyt luku."}, {Title: "B", Text: text}}, "basic")
		if err != nil {
			t.Fatal(err)
		}
		check(t, result.Chapters[1].Words)
		if got := result.Chapters[1].TokenCount; got != len(words) {
			t.Fatalf("chapter lost words at the cuts: %d of %d", got, len(words))
		}
	})
}

// A list of independent readings used to become a single word, so the long
// sentence splitter could never cut the example and Inspect lost the counts.
func TestThreeDigitListsKeepSeparateWordCounts(t *testing.T) {
	db, err := store.NewDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, parser := range SupportedParsers() {
		result, err := Analyze(db, "FI", strings.Repeat("123 456 789 ", 500), parser)
		if err != nil {
			t.Fatal(err)
		}
		if result.TotalTokens != 1500 || len(result.Words) != 3 || len(result.Sentences) < 2 {
			t.Fatalf("%s: got %d tokens, %d words and %d sentences", parser, result.TotalTokens, len(result.Words), len(result.Sentences))
		}
		for _, word := range result.Words {
			if word.Count != 500 || len(word.Lemma) != 3 || word.POS != "NUM" {
				t.Fatalf("%s: wrong numeric entry: %+v", parser, word)
			}
		}
	}
}
