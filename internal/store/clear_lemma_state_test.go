package store

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// occurrenceFirstSurfacesSQL is the query ClearLemmaState ran before it was
// told to start from decks. It is the reference for "same answer, less work".
const occurrenceFirstSurfacesSQL = `SELECT DISTINCT normalize_surface(o.surface)
	   FROM occurrence o
	   JOIN decks d ON d.id = o.deck_id
	  WHERE (d.user_id = ?
	         OR EXISTS (SELECT 1 FROM user_deck_subscriptions s
	                     WHERE s.user_id = ? AND s.deck_id = d.id))
	    AND d.lang = ?
	    AND o.lemma = ?
	    AND o.pos = ?
	    AND o.surface <> ''
	  ORDER BY normalize_surface(o.surface) ASC`

func surfacesFrom(t *testing.T, db *DB, query string, userID int64, lang, lemma, pos string) []string {
	t.Helper()
	rows, err := db.db.Query(query, userID, userID, lang, lemma, pos)
	if err != nil {
		t.Fatalf("query surfaces: %v", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan surface: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read surfaces: %v", err)
	}
	return out
}

// TestClearLemmaStateSearchesDecksFirst guards the reason for the CROSS JOIN:
// starting from occurrence reads every user's words inside a write transaction,
// so one learner's click gets slower as everybody else adds decks.
func TestClearLemmaStateSearchesDecksFirst(t *testing.T) {
	db := newTestDB(t)
	rows, err := db.db.Query(`EXPLAIN QUERY PLAN `+clearLemmaStateSurfacesSQL, 1, 1, "FI", "kissa", "NOUN")
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}

	got := strings.Join(plan, "\n")
	if want := "SEARCH o USING INDEX idx_occurrence_deck_lemma_pos (deck_id=? AND lemma=? AND pos=?)"; !strings.Contains(got, want) {
		t.Errorf("occurrence is not looked up by deck and word\nwant step: %s\nplan:\n%s", want, got)
	}
	if strings.Contains(got, "SCAN o") {
		t.Errorf("query reads the whole occurrence table; plan:\n%s", got)
	}
}

// TestClearLemmaStateSameCardsAsOccurrenceFirst clears every word for every
// user and checks both the surface list and the resulting cards against the
// occurrence-first query.
func TestClearLemmaStateSameCardsAsOccurrenceFirst(t *testing.T) {
	db := newTestDB(t)
	users := map[string]int64{}
	for _, name := range []string{"owner", "sharer", "subscriber", "nodecks"} {
		users[name] = createTestUser(t, db, name+"@example.com").ID
	}

	token := func(ix int, form, lemma, pos string) DeckTokenInput {
		return DeckTokenInput{TokenIx: ix, Form: form, Lemma: lemma, POS: pos}
	}
	deck := func(owner, lang string, public bool, tokens ...DeckTokenInput) int64 {
		t.Helper()
		id, err := db.CreateDeckWithSentencesOptions(users[owner], owner+" deck", lang, public,
			[]DeckSentenceInput{{Text: "Kissa ja talo.", Tokens: tokens}})
		if err != nil {
			t.Fatalf("create deck: %v", err)
		}
		return id
	}

	// Mixed case, two senses of one spelling, a capital SQLite's lower() leaves
	// alone, and a token with no recorded surface.
	deck("owner", "FI", false,
		token(0, "Kissa", "kissa", "NOUN"), token(1, "kissa", "kissa", "NOUN"),
		token(2, "KISSAN", "kissa", "NOUN"), token(3, "kissa", "kissa", "PROPN"),
		token(4, "Äiti", "äiti", "NOUN"), token(5, "äiti", "äiti", "NOUN"),
		token(6, "", "tyhjä", "ADJ"))
	// Same spelling in the other language must not leak across.
	deck("owner", "ET", false, token(0, "kissad", "kissa", "NOUN"))
	// One word in many decks.
	for i := 0; i < 40; i++ {
		deck("owner", "FI", false, token(0, fmt.Sprintf("talo%d", i%7), "talo", "NOUN"))
	}
	// Another user's private deck shares words under different surfaces.
	deck("sharer", "FI", false, token(0, "kissoja", "kissa", "NOUN"), token(1, "taloja", "talo", "NOUN"))
	// Public decks: one subscribed, one subscribed then unpublished, one not.
	subscribed := deck("sharer", "FI", true, token(0, "kissalla", "kissa", "NOUN"))
	unpublished := deck("sharer", "FI", true, token(0, "kissatta", "kissa", "NOUN"))
	deck("sharer", "FI", true, token(0, "kissaksi", "kissa", "NOUN"))
	for _, id := range []int64{subscribed, unpublished} {
		if err := db.SubscribeUserToPublicDeck(users["subscriber"], id); err != nil {
			t.Fatalf("subscribe: %v", err)
		}
	}
	if _, err := db.db.Exec(`UPDATE decks SET is_public = 0 WHERE id = ?`, unpublished); err != nil {
		t.Fatalf("unpublish: %v", err)
	}

	words := []LemmaKey{
		{Lemma: "kissa", POS: "NOUN"}, {Lemma: "kissa", POS: "PROPN"}, {Lemma: "talo", POS: "NOUN"},
		{Lemma: "äiti", POS: "NOUN"}, {Lemma: "tyhjä", POS: "ADJ"}, {Lemma: "puuttuva", POS: "NOUN"},
	}
	// Pin the visibility rules themselves, so the comparison below cannot pass
	// by both queries being wrong in the same way.
	for name, want := range map[string][]string{
		"owner":      {"kissa", "kissan"},
		"sharer":     {"kissaksi", "kissalla", "kissatta", "kissoja"},
		"subscriber": {"kissalla", "kissatta"},
		"nodecks":    {},
	} {
		if got := surfacesFrom(t, db, clearLemmaStateSurfacesSQL, users[name], "FI", "kissa", "NOUN"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: kissa surfaces = %q, want %q", name, got, want)
		}
	}

	for name, userID := range users {
		for _, lang := range []string{"FI", "ET"} {
			for _, w := range words {
				label := fmt.Sprintf("%s %s %s/%s", name, lang, w.Lemma, w.POS)
				want := surfacesFrom(t, db, occurrenceFirstSurfacesSQL, userID, lang, w.Lemma, w.POS)
				if got := surfacesFrom(t, db, clearLemmaStateSurfacesSQL, userID, lang, w.Lemma, w.POS); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: surfaces = %q, want %q", label, got, want)
				}

				// Start without cards, as when the deck was made while the word was known.
				if _, err := db.db.Exec(`DELETE FROM card_state WHERE card_id IN
					(SELECT id FROM cards WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?)`,
					userID, lang, w.Lemma, w.POS); err != nil {
					t.Fatalf("%s: drop card state: %v", label, err)
				}
				if _, err := db.db.Exec(`DELETE FROM cards WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
					userID, lang, w.Lemma, w.POS); err != nil {
					t.Fatalf("%s: drop cards: %v", label, err)
				}
				if err := db.MarkLemmaKnown(userID, lang, w.Lemma, w.POS); err != nil {
					t.Fatalf("%s: mark known: %v", label, err)
				}
				if err := db.ClearLemmaState(userID, lang, w.Lemma, w.POS); err != nil {
					t.Fatalf("%s: clear: %v", label, err)
				}

				if len(want) == 0 {
					want = []string{w.Lemma}
				}
				if got := cardSurfaces(t, db, userID, lang, w.Lemma, w.POS); !reflect.DeepEqual(got, cardNorms(want)) {
					t.Errorf("%s: cards = %q, want %q", label, got, cardNorms(want))
				}
				if listed, err := db.IsKnownOrIgnored(userID, lang, w.Lemma, w.POS); err != nil || listed {
					t.Errorf("%s: still known or ignored after clearing (err=%v)", label, err)
				}
			}
		}
	}
}

// cardNorms maps surfaces to the distinct, sorted card keys ensureCard stores.
func cardNorms(surfaces []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range surfaces {
		if n := NormalizeCardSurface(s); !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func cardSurfaces(t *testing.T, db *DB, userID int64, lang, lemma, pos string) []string {
	t.Helper()
	rows, err := db.db.Query(
		`SELECT c.surface_norm FROM cards c JOIN card_state cs ON cs.card_id = c.id
		  WHERE c.user_id = ? AND c.lang = ? AND c.lemma = ? AND c.pos = ?`,
		userID, lang, lemma, pos)
	if err != nil {
		t.Fatalf("query cards: %v", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan card: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read cards: %v", err)
	}
	sort.Strings(out)
	return out
}
