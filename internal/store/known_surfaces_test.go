package store

import (
	"fmt"
	"testing"
	"time"
)

func TestKnownSurfaceImportDeckReview(t *testing.T) {
	db := newTestDB(t)
	u := createTestUser(t, db, "inflections@example.com")
	if err := db.InsertFormForTest("kissat", "kissa", "NOUN", "FI"); err != nil {
		t.Fatal(err)
	}
	if imported, _, err := db.ImportKnownWords(u.ID, "FI", []string{" Kissat ", "kissat"}, SourceAnki); err != nil || len(imported) != 1 {
		t.Fatalf("case-insensitive import = %+v, %v", imported, err)
	}
	deck, err := db.CreateDeckWithSentences(u.ID, "Cats", "FI", []DeckSentenceInput{{
		Text: "Kissat. Kissa.",
		Tokens: []DeckTokenInput{
			{TokenIx: 0, Form: "KISSAT", Lemma: "kissa", POS: "NOUN"},
			{TokenIx: 1, Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := db.DeckComprehension(u.ID, deck, 2)
	if err != nil || stats.CoveredTokens != 1 || stats.TotalTokens != 2 {
		t.Errorf("knowing plural must leave singular uncovered: %+v, %v", stats, err)
	}
	card, err := db.GetNextReviewCard(u.ID, &deck, "FI")
	if err != nil || card == nil || card.Surface != "kissa" {
		t.Fatalf("singular must remain studyable: %+v, %v", card, err)
	}
	if err := db.MarkCardKnown(u.ID, card.CardID); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListKnownWords(u.ID, "FI"); err != nil || len(list) != 2 {
		t.Fatalf("review adds separate manual evidence: %+v, %v", list, err)
	}
	if _, removed, _, err := db.ReplaceKnownWords(u.ID, "FI", nil, SourceAnki); err != nil || len(removed) != 1 {
		t.Fatalf("sync removes only imported plural: %+v, %v", removed, err)
	}
	if card, err := db.GetNextReviewCard(u.ID, &deck, "FI"); err != nil || card == nil || card.Surface != "kissat" {
		t.Fatalf("plural skipped during deck creation must return after sync: %+v, %v", card, err)
	}
}

func TestKnownSurfaceAmbiguousWaitsForChosenSense(t *testing.T) {
	db := newTestDB(t)
	user := createTestUser(t, db, "ambig@example.com").ID
	seedForms(t, db, [][4]string{{"joon", "joon", "NOUN", "ET"}, {"joon", "jooma", "VERB", "ET"}})
	words, skipped, err := db.ImportKnownWords(user, "ET", []string{" Joon ", "joon", "qzxzyxq"}, SourceAnki)
	if err != nil || len(words) != 1 || !words[0].Pending || words[0].Surface != "Joon" || len(skipped) != 1 || skipped[0] != "qzxzyxq" {
		t.Fatalf("save spelling, leave meaning open and skip unknowns: %+v %+v %v", words, skipped, err)
	}
	noun := SurfaceKey{"joon", "joon", "NOUN"}
	verb := SurfaceKey{"JOON", "jooma", "VERB"}
	keys := []SurfaceKey{noun, verb}
	if states, err := db.BatchSurfaceStates(user, "ET", keys); err != nil || len(states) != 0 {
		t.Fatalf("import guessed a meaning: %v %v", states, err)
	}
	if n, err := db.CountKnownLemmas(user); err != nil || n != 0 {
		t.Fatalf("pending counted on dashboard: %d %v", n, err)
	}
	deck, err := db.CreateDeckWithSentences(user, "Joon", "ET", []DeckSentenceInput{{
		Text: "Joon.", Tokens: []DeckTokenInput{
			{TokenIx: 0, Form: "Joon", Lemma: noun.Lemma, POS: noun.POS},
			{TokenIx: 0, Form: "Joon", Lemma: verb.Lemma, POS: verb.POS},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := db.CountNewCards(user); err != nil || n != 2 {
		t.Fatalf("pending hid a meaning: %d, %v", n, err)
	}
	if s, err := db.DeckComprehension(user, deck, 0); err != nil || s.CoveredTokens != 0 {
		t.Fatalf("pending counted toward coverage: %+v %v", s, err)
	}
	chosen, other := noun, verb
	if words[0].Lemma == noun.Lemma {
		chosen, other = verb, noun
	}
	if err := db.MarkSurfaceKnown(user, "ET", " Joon ", chosen.Lemma, chosen.POS); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ImportKnownWords(user, "ET", []string{"joon"}, SourceAnki); err != nil {
		t.Fatal(err)
	}
	if _, removed, _, err := db.ReplaceKnownWords(user, "ET", nil, SourceAnki); err != nil || len(removed) != 0 {
		t.Fatalf("Anki claimed explicit meaning: %v %v", removed, err)
	}
	if words, err := db.ListKnownWords(user, "ET"); err != nil || len(words) != 1 || words[0].Pending || words[0].Surface != "Joon" || words[0].Lemma != chosen.Lemma {
		t.Fatalf("confirmation must replace pending evidence: %+v %v", words, err)
	}
	if states, err := db.BatchSurfaceStates(user, "ET", keys); err != nil || len(states) != 1 || states[chosen] != "known" {
		t.Fatalf("confirmed wrong meaning: %v %v", states, err)
	}
	if next, err := db.GetNextReviewCard(user, &deck, "ET"); err != nil || next == nil || next.Lemma != other.Lemma {
		t.Fatalf("other meaning hidden: %+v %v", next, err)
	}
	if err := db.DeleteKnownSurface(user, "ET", "joon", chosen.Lemma, chosen.POS); err != nil {
		t.Fatal(err)
	}
	pending, _, _, err := db.ReplaceKnownWords(user, "ET", []string{"JOON"}, "all")
	if err != nil || len(pending) != 1 || !pending[0].Pending {
		t.Fatalf("sync resolved ambiguous sense: %v %v", pending, err)
	}
	if err := db.DeleteKnownSurface(user, "ET", " joon ", pending[0].Lemma, pending[0].POS); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListKnownWords(user, "ET"); err != nil || len(list) != 0 {
		t.Fatalf("pending spelling retained on deletion: %v %v", list, err)
	}
}

func TestKnownSurfaceSubscriptionStatsAndProvenance(t *testing.T) {
	db := newTestDB(t)
	user := createTestUser(t, db, "reader@example.com").ID
	owner := createTestUser(t, db, "owner@example.com").ID
	seedForms(t, db, [][4]string{{"õun", "õun", "NOUN", "ET"}, {"õunad", "õun", "NOUN", "ET"}})
	entries, _, err := db.ImportKnownWords(user, "ET", []string{" ÕUNAD ", "õun", "õunad"}, SourceAnki)
	if err != nil || len(entries) != 2 || entries[0].Surface != "ÕUNAD" {
		t.Fatalf("distinct forms collapsed: %v %v", entries, err)
	}
	if _, _, err := db.ImportKnownWords(user, "ET", []string{"Õunad"}, SourceManual); err != nil {
		t.Fatal(err)
	}
	if _, removed, _, err := db.ReplaceKnownWords(user, "ET", nil, SourceAnki); err != nil || len(removed) != 1 || removed[0].Surface != "õun" {
		t.Fatalf("source upgrade must be per form: %v %v", removed, err)
	}
	deck, err := db.CreateDeckWithSentencesOptions(owner, "Apples", "ET", true, []DeckSentenceInput{
		{Text: "Õun.", Tokens: []DeckTokenInput{{TokenIx: 0, Form: "Õun", Lemma: "õun", POS: "NOUN"}}},
		{Text: "Õunad.", Tokens: []DeckTokenInput{{TokenIx: 0, Form: "õunad", Lemma: "õun", POS: "NOUN"}}},
		{Text: "ÕUNAD!", Tokens: []DeckTokenInput{{TokenIx: 0, Form: "ÕUNAD", Lemma: "õun", POS: "NOUN"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SubscribeUserToPublicDeck(user, deck); err != nil {
		t.Fatal(err)
	}
	if got := cardSurfaces(t, db, user, "ET", "õun", "NOUN"); len(got) != 1 || got[0] != "õun" {
		t.Fatalf("subscription card(s): %v", got)
	}
	details, err := db.GetDeckDetails(user, deck)
	if err != nil || len(details.Lemmas) != 2 || details.Lemmas[0].Count != 2 || details.Lemmas[0].ExampleSentence != "Õunad." || details.Lemmas[1].ExampleSentence != "Õun." {
		t.Fatalf("details must pair examples with their own form: %+v, %v", details, err)
	}
	keys := []SurfaceKey{{"Õunad", "õun", "NOUN"}, {"õun", "õun", "NOUN"}}
	for _, tc := range []struct {
		id   int64
		lang string
		want int
	}{{user, "ET", 1}, {user, "FI", 0}, {owner, "ET", 0}} {
		states, err := db.BatchSurfaceStates(tc.id, tc.lang, keys)
		if err != nil || len(states) != tc.want || states[keys[1]] != "" {
			t.Fatalf("state leaked across user, language or spelling: %v %v", states, err)
		}
	}
	if err := db.DeleteKnownWord(user, "ET", "õun", "NOUN"); err != nil {
		t.Fatal(err)
	}
	if n, err := db.CountKnownLemmasByLang(user); err != nil || n["ET"] != 1 {
		t.Fatalf("legacy delete removed another form: %v %v", n, err)
	}
	if err := db.ClearSurfaceState(user, "ET", "Õunad", "õun", "NOUN"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE card_state SET introduced_at = CURRENT_TIMESTAMP,last_answer_at = CURRENT_TIMESTAMP, fsrs_json='{"step":3}' WHERE user_id=?`, user)
	if err := db.MarkSurfaceKnown(user, "ET", "ÕUNAD", "õun", "NOUN"); err != nil {
		t.Fatal(err)
	}
	if due, review, err := db.CountReviewCards(user); err != nil || due != 1 || review != 1 {
		t.Fatalf("dashboard must count uncovered sibling: %d %d %v", due, review, err)
	}
	if decks, err := db.GetUserDeckStats(user); err != nil || len(decks) != 1 || decks[0].CoveredTokens != 2 || decks[0].TotalTokens != 3 || decks[0].Due != 1 || decks[0].Known != 0 {
		t.Fatalf("only partial knowledge of one word: %+v %v", decks, err)
	}
	if err := db.MarkLemmaKnown(user, "ET", "õun", "NOUN"); err != nil {
		t.Fatal(err)
	}
	if decks, err := db.GetUserDeckStats(user); err != nil || len(decks) != 1 || decks[0].CoveredTokens != 3 || decks[0].Due != 0 || decks[0].Known != 1 {
		t.Fatalf("all forms known: %+v %v", decks, err)
	}
	if err := db.ClearLemmaState(user, "ET", "õun", "NOUN"); err != nil {
		t.Fatal(err)
	}
	next, err := db.GetNextReviewCard(user, &deck, "ET")
	if err != nil || next == nil || next.Surface != "õun" {
		t.Fatalf("only singular should be reachable: %+v %v", next, err)
	}
	if n, err := db.DeleteAllKnownWords(user, "ET"); err != nil || n != 1 {
		t.Fatalf("clear remaining: %d %v", n, err)
	}
	if n := deckTotalsInt(t, db, `SELECT COUNT(*) FROM card_state WHERE user_id=? AND fsrs_json='{"step":3}'`, user); n != 2 {
		t.Fatalf("lost review history for %d card(s)", 2-n)
	}
}

func TestKnownSurfaceMigrationDoesNotInventFormsOrResetHistory(t *testing.T) {
	db := invariantTestDB(t)
	user := createTestUser(t, db, "legacy@example.com").ID
	owner := createTestUser(t, db, "publisher@example.com").ID
	deck, err := db.CreateDeckWithSentencesOptions(owner, "Study", "ET", true, []DeckSentenceInput{{
		Text: "Õun. Õunad.", Tokens: []DeckTokenInput{
			{TokenIx: 0, Form: "Õun", Lemma: "Õun", POS: "NOUN"},
			{TokenIx: 1, Form: "Õunad", Lemma: "Õun", POS: "NOUN"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the old subscription path. The historical card already
	// existed but the sibling was skipped as if both forms were known.
	mustExec(t, db, `INSERT INTO user_deck_subscriptions(user_id,deck_id) VALUES(?,?)`, user, deck)
	previous, err := db.EnsureCard(user, "ET", "õun", "Õun", "NOUN")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE card_state SET fsrs_json='{"step":4}' WHERE card_id=?`, previous)
	mustExec(t, db, `DROP TABLE user_known_lemmas;
        CREATE TABLE user_known_lemmas(user_id INTEGER NOT NULL,lang TEXT NOT NULL,
           lemma TEXT NOT NULL,pos TEXT NOT NULL,source TEXT NOT NULL,PRIMARY KEY(user_id,lang,lemma,pos));
        INSERT INTO user_known_lemmas VALUES(?,'ET','Õun','NOUN','manual'),(?,'FI','kissa','NOUN','anki')`, user, user)
	for i := 0; i < 2; i++ {
		if err := db.initSchema(); err != nil {
			t.Fatalf("restart %d: %v", i, err)
		}
	}
	words, err := db.ListKnownWords(user, "ET")
	if err != nil || len(words) != 1 || words[0].Surface != "" || words[0].Pending || words[0].Lemma != "Õun" {
		t.Fatalf("legacy spelling fabricated: %+v %v", words, err)
	}
	keys := []SurfaceKey{{"õun", "Õun", "NOUN"}, {"ÕUNAD", "Õun", "NOUN"}}
	if states, err := db.BatchSurfaceStates(user, "ET", keys); err != nil || len(states) != 1 || states[keys[0]] != "known" {
		t.Fatalf("legacy knowledge generalized: %v %v", states, err)
	}
	if card, err := db.GetNextReviewCard(user, &deck, "ET"); err != nil || card == nil || card.Surface != "õunad" {
		t.Fatalf("skipped sibling never seeded: %+v %v", card, err)
	}
	if n := deckTotalsInt(t, db, `SELECT COUNT(*) FROM card_state WHERE card_id=? AND fsrs_json='{"step":4}'`, previous); n != 1 {
		t.Fatal("migration reset existing schedule")
	}
	if _, removed, _, err := db.ReplaceKnownWords(user, "FI", nil, SourceAnki); err != nil || len(removed) != 1 {
		t.Fatalf("lost legacy Anki provenance: %v %v", removed, err)
	}
	if _, removed, _, err := db.ReplaceKnownWords(user, "ET", nil, SourceAnki); err != nil || len(removed) != 0 {
		t.Fatalf("lost legacy manual provenance: %v %v", removed, err)
	}
	if err := db.DeleteKnownWord(user, "ET", "Õun", "NOUN"); err != nil {
		t.Fatal(err)
	}
	if count, err := db.CountKnownLemmas(user); err != nil || count != 0 {
		t.Fatalf("legacy row not removable: %d %v", count, err)
	}
}

func TestKnownSurfaceRollbackAndAccountDeletion(t *testing.T) {
	db := newTestDB(t)
	user := createTestUser(t, db, "rollback@example.com").ID
	seedForms(t, db, [][4]string{{"õun", "õun", "NOUN", "ET"}, {"õunad", "õun", "NOUN", "ET"}, {"joon", "joon", "NOUN", "ET"}, {"joon", "jooma", "VERB", "ET"}})
	if _, _, err := db.ImportKnownWords(user, "ET", []string{"õun"}, SourceAnki); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TRIGGER reject_test_word BEFORE INSERT ON user_known_lemmas WHEN new.surface_norm='õunad' BEGIN SELECT RAISE(ABORT,'write failed'); END`)
	if _, _, err := db.ImportKnownWords(user, "ET", []string{"joon", "õunad"}, SourceManual); err == nil {
		t.Fatal("failed import reported success")
	}
	if _, _, _, err := db.ReplaceKnownWords(user, "ET", []string{"joon", "õunad"}, SourceAnki); err == nil {
		t.Fatal("failed sync reported success")
	}
	if _, _, _, err := db.ReplaceKnownWords(user, "ET", []string{"qzxzyxq"}, "all"); err != ErrKnownWordsReplaceNoResolvedWords {
		t.Fatalf("unresolved sync wiped vocabulary: %v", err)
	}
	if list, err := db.ListKnownWords(user, "ET"); err != nil || len(list) != 1 || list[0].Surface != "õun" {
		t.Fatalf("partial import/sync: %+v %v", list, err)
	}
	if _, _, err := db.ImportKnownWords(user, "ET", []string{"joon"}, SourceManual); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteUserCascade(user); err != nil {
		t.Fatal(err)
	}
	if n := deckTotalsInt(t, db, `SELECT COUNT(*) FROM user_known_lemmas WHERE user_id=?`, user); n != 0 {
		t.Fatalf("account deletion retained %d words", n)
	}
}

// A bulk sync can contain several forms of the same word. The diff and deck
// counts must stay exact well past SQLite's parameter limit for one statement.
func TestKnownSurfaceBulkSync(t *testing.T) {
	db := newTestDB(t)
	user := createTestUser(t, db, "bulk@example.com").ID
	const total = 3000
	words := make([]string, total)
	forms := make([][4]string, total)
	tokens := make([]DeckTokenInput, total)
	for i := range words {
		words[i] = fmt.Sprintf("sana%d", i)
		lemma := fmt.Sprintf("sana%d", i/3)
		forms[i] = [4]string{words[i], lemma, "NOUN", "ET"}
		tokens[i] = DeckTokenInput{TokenIx: i, Form: words[i], Lemma: lemma, POS: "NOUN"}
	}
	seedForms(t, db, forms)
	start := time.Now()
	if entries, _, _, err := db.ReplaceKnownWords(user, "ET", words, SourceAnki); err != nil || len(entries) != total {
		t.Fatalf("imported %d forms: %v", len(entries), err)
	}
	t.Logf("import %d: %s", total, time.Since(start))
	if _, err := db.CreateDeckWithSentences(user, "Bulk", "ET", []DeckSentenceInput{{Text: "Bulk", Tokens: tokens}}); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if added, removed, _, err := db.ReplaceKnownWords(user, "ET", words[:total/2], SourceAnki); err != nil || len(added) != 0 || len(removed) != total/2 {
		t.Fatalf("added %d removed %d: %v", len(added), len(removed), err)
	}
	t.Logf("replace half: %s", time.Since(start))
	start = time.Now()
	if stats, err := db.GetUserDeckStats(user); err != nil || len(stats) != 1 || stats[0].Known != total/6 || stats[0].CoveredTokens != total/2 {
		t.Fatalf("partial deck stats: %+v %v", stats, err)
	}
	t.Logf("summary: %s", time.Since(start))
	if n, err := db.CountCards(user, "ET"); err != nil || n != total/2 {
		t.Fatalf("seeded %d cards, want exactly removed spellings: %v", n, err)
	}
}
