package store

import (
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The deck lists used to be counted from every occurrence row on each request.
// They now read totals stored with the deck. These are the queries as they were,
// kept as the reference: for any data the new ones must give the same numbers.
// (The public list no longer counts known words, so its reference does not.)

const countedSuppressedOccurrence = `EXISTS (
	SELECT 1 FROM correction_issues ci
	 WHERE ci.status = 'quarantined'
	   AND ci.lang = d.lang
	   AND (
	         (ci.lemma <> '' AND ci.pos <> ''
	          AND ci.lemma = o.lemma AND ci.pos = o.pos)
	      OR (ci.lemma = '' AND ci.pos = ''
	          AND ci.norm_surface = normalize_surface(o.surface))
	       )
)`

const countedUserDeckStats = `
	SELECT d.id, d.user_id, d.title, d.lang, d.is_public, d.created_at,
	       EXISTS (SELECT 1 FROM user_deck_subscriptions s WHERE s.user_id = ?1 AND s.deck_id = d.id),
	       COUNT(DISTINCT o.lemma || char(31) || o.pos),
	       COUNT(DISTINCT o.lemma || char(31) || o.pos)
	       - COUNT(DISTINCT CASE WHEN uk.lemma IS NULL THEN o.lemma || char(31) || o.pos END),
	       COUNT(DISTINCT CASE
	           WHEN uk.lemma IS NULL AND ui.lemma IS NULL AND c.id IS NOT NULL
	            AND (cs.introduced_at IS NOT NULL OR cs.last_answer_at IS NOT NULL)
	            AND (cs.next_due IS NULL OR cs.next_due <= CURRENT_TIMESTAMP)
	           THEN o.lemma || char(31) || o.pos END),
	       COUNT(DISTINCT o.sentence_id || char(31) || o.token_ix),
	       COUNT(DISTINCT CASE WHEN uk.lemma IS NOT NULL OR ui.lemma IS NOT NULL
	           THEN o.sentence_id || char(31) || o.token_ix END)
	  FROM decks d
	  LEFT JOIN occurrence o ON o.deck_id = d.id AND NOT ` + countedSuppressedOccurrence + `
	  LEFT JOIN user_known_lemmas uk
	         ON uk.user_id = ?1 AND uk.lang = d.lang AND uk.lemma = o.lemma AND uk.pos = o.pos
	        AND uk.pending = 0 AND uk.surface_norm = CASE WHEN o.surface <> '' THEN normalize_surface(o.surface) ELSE normalize_surface(o.lemma) END
	  LEFT JOIN user_ignored_lemmas ui
	         ON ui.user_id = ?1 AND ui.lang = d.lang AND ui.lemma = o.lemma AND ui.pos = o.pos
	  LEFT JOIN cards c
	         ON c.user_id = ?1 AND c.lang = d.lang AND c.lemma = o.lemma AND c.pos = o.pos
	        AND c.surface_norm = CASE WHEN o.surface <> '' THEN normalize_surface(o.surface) ELSE normalize_surface(o.lemma) END
	        AND c.mwe_id IS NULL
	  LEFT JOIN card_state cs ON cs.card_id = c.id
	 WHERE d.user_id = ?1
	    OR EXISTS (SELECT 1 FROM user_deck_subscriptions s WHERE s.user_id = ?1 AND s.deck_id = d.id)
	 GROUP BY d.id, d.user_id, d.title, d.lang, d.is_public, d.created_at
	 ORDER BY d.created_at DESC, d.id DESC`

const countedPublicDecks = `
	SELECT d.id, d.user_id, d.title, d.lang, d.is_public, d.created_at,
	       COUNT(DISTINCT o.lemma || char(31) || o.pos),
	       EXISTS (SELECT 1 FROM user_deck_subscriptions s WHERE s.user_id = ?1 AND s.deck_id = d.id)
	  FROM decks d
	  LEFT JOIN occurrence o ON o.deck_id = d.id AND NOT ` + countedSuppressedOccurrence + `
	 WHERE d.is_public = 1
	 GROUP BY d.id, d.user_id, d.title, d.lang, d.is_public, d.created_at
	 ORDER BY d.created_at DESC, d.id DESC`

func deckTotalsExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.db.Exec(query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

func deckTotalsInt(t *testing.T, db *DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	return n
}

// requireCountedDeckNumbers compares both deck lists with a full count, for
// every account and for one that does not exist.
func requireCountedDeckNumbers(t *testing.T, db *DB, when string) []DeckStats {
	t.Helper()
	var all []DeckStats
	for userID := int64(1); userID <= int64(deckTotalsInt(t, db, `SELECT COALESCE(MAX(id), 0) + 1 FROM users`)); userID++ {
		var want []DeckStats
		rows, err := db.db.Query(countedUserDeckStats, userID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var d DeckStats
			if err := rows.Scan(&d.ID, &d.UserID, &d.Title, &d.Lang, &d.IsPublic, &d.CreatedAt, &d.Subscribed,
				&d.Unique, &d.Known, &d.Due, &d.TotalTokens, &d.CoveredTokens); err != nil {
				t.Fatal(err)
			}
			want = append(want, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetUserDeckStats(userID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: account %d deck list\n got %+v\nwant %+v", when, userID, got, want)
		}
		all = append(all, got...)

		var wantPublic []PublicDeckSummary
		rows, err = db.db.Query(countedPublicDecks, userID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var d PublicDeckSummary
			if err := rows.Scan(&d.ID, &d.UserID, &d.Title, &d.Lang, &d.IsPublic, &d.CreatedAt,
				&d.Unique, &d.Subscribed); err != nil {
				t.Fatal(err)
			}
			d.IsOwner = d.UserID == userID
			wantPublic = append(wantPublic, d)
		}
		rows.Close()
		gotPublic, err := db.ListPublicDecksForUser(userID)
		if err != nil {
			t.Fatal(err)
		}
		if len(gotPublic)+len(wantPublic) > 0 && !reflect.DeepEqual(gotPublic, wantPublic) {
			t.Fatalf("%s: account %d public list\n got %+v\nwant %+v", when, userID, gotPublic, wantPublic)
		}
	}
	// Deck comprehension uses the same quarantine test, so check that by itself too.
	if n := deckTotalsInt(t, db, `SELECT COUNT(*) FROM occurrence o JOIN decks d ON d.id = o.deck_id
		WHERE `+suppressedOccurrencePredicate("o", "d.lang")+` <> `+countedSuppressedOccurrence); n != 0 {
		t.Fatalf("%s: %d occurrences are quarantined by one test and not the other", when, n)
	}
	return all
}

// requireTrueTotals fails if any deck carries totals that its rows do not have.
func requireTrueTotals(t *testing.T, db *DB, when string) {
	t.Helper()
	if n := deckTotalsInt(t, db, `SELECT COUNT(*) FROM decks d WHERE occurrence_count IS NOT NULL AND (
		word_count IS NOT (SELECT COUNT(DISTINCT lemma || char(31) || pos) FROM occurrence WHERE deck_id = d.id)
		OR token_count IS NOT (SELECT COUNT(DISTINCT sentence_id || char(31) || token_ix) FROM occurrence WHERE deck_id = d.id)
		OR occurrence_count IS NOT (SELECT COUNT(*) FROM occurrence WHERE deck_id = d.id))`); n != 0 {
		t.Fatalf("%s: %d decks have wrong stored totals", when, n)
	}
	if n := deckTotalsInt(t, db, `SELECT COUNT(*) FROM decks WHERE (occurrence_count IS NULL) <> (word_count IS NULL)
		OR (occurrence_count IS NULL) <> (token_count IS NULL)`); n != 0 {
		t.Fatalf("%s: %d decks have only some of their totals", when, n)
	}
}

func uncountedDecks(t *testing.T, db *DB) int {
	t.Helper()
	return deckTotalsInt(t, db, `SELECT COUNT(*) FROM decks WHERE occurrence_count IS NULL`)
}

// Include capitals outside SQLite's built-in ASCII lowercasing.
var (
	deckTotalsWords    = []string{"koira", "Äiti", "äiti", "Öljy", "Õun", "Ülo", "olla", "maa", "see", "", "a_b", "kuu"}
	deckTotalsPOS      = []string{"NOUN", "VERB", "PROPN", ""}
	deckTotalsSurfaces = []string{"Koira", "ÄITI", "äiti", "ÖLJY", "Õuna", "ÜLO", "on", "maa", "", "koira"}
)

// fillAwkwardDecks writes random rows straight into the tables, so that it also
// makes data the save path never would (empty lemmas, several senses in one
// place, cards without a deck).
func fillAwkwardDecks(t *testing.T, db *DB, r *rand.Rand) {
	t.Helper()
	pick := func(words []string) string { return words[r.Intn(len(words))] }
	lang := func() string { return []string{"FI", "ET"}[r.Intn(2)] }
	const users = 4
	for u := 1; u <= users; u++ {
		createTestUser(t, db, fmt.Sprintf("u%d@example.com", u))
	}
	for i := r.Intn(9); i > 0; i-- {
		deckLang := lang()
		// The last account never owns a deck.
		res, err := db.db.Exec(`INSERT INTO decks(user_id, title, lang, is_public, created_at) VALUES (?, 'deck', ?, ?, ?)`,
			1+r.Intn(users-1), deckLang, r.Intn(2), fmt.Sprintf("2026-01-0%d 00:00:00", 1+r.Intn(3)))
		if err != nil {
			t.Fatal(err)
		}
		deckID, _ := res.LastInsertId()
		severalSenses := r.Intn(2) == 0
		for s := r.Intn(4); s > 0; s-- {
			sentenceID, err := db.CreateSentence(deckID, "text", deckLang)
			if err != nil {
				t.Fatal(err)
			}
			for token := r.Intn(12); token >= 0; token-- {
				for sense := 0; sense == 0 || (severalSenses && r.Intn(3) == 0); sense++ {
					deckTotalsExec(t, db, `INSERT OR IGNORE INTO occurrence VALUES (?, ?, ?, ?, ?, ?)`,
						deckID, sentenceID, token, pick(deckTotalsSurfaces), pick(deckTotalsWords), pick(deckTotalsPOS))
				}
			}
		}
		if r.Intn(2) == 0 {
			// Subscribed, whether or not the deck is still public.
			deckTotalsExec(t, db, `INSERT OR IGNORE INTO user_deck_subscriptions(user_id, deck_id) VALUES (?, ?)`, 1+r.Intn(users), deckID)
		}
	}
	for u := 1; u <= users; u++ {
		// From fewer to more listed words than a deck has rows.
		for i := r.Intn(4) * r.Intn(15); i > 0; i-- {
			deckTotalsExec(t, db, `INSERT OR IGNORE INTO user_known_lemmas(user_id, lang, lemma, pos, surface_norm) VALUES (?1, ?2, ?3, ?4, normalize_surface(?3))`,
				u, lang(), pick(deckTotalsWords), pick(deckTotalsPOS))
		}
		for i := r.Intn(6); i > 0; i-- {
			deckTotalsExec(t, db, `INSERT OR IGNORE INTO user_ignored_lemmas(user_id, lang, lemma, pos) VALUES (?, ?, ?, ?)`,
				u, lang(), pick(deckTotalsWords), pick(deckTotalsPOS))
		}
		for i := r.Intn(40); i > 0; i-- {
			var surface string
			if err := db.db.QueryRow(`SELECT normalize_surface(?)`, pick(append(deckTotalsSurfaces, deckTotalsWords...))).Scan(&surface); err != nil {
				t.Fatal(err)
			}
			deckTotalsExec(t, db, `INSERT OR IGNORE INTO cards(user_id, lang, surface_norm, lemma, pos) VALUES (?, ?, ?, ?, ?)`,
				u, lang(), surface, pick(deckTotalsWords), pick(deckTotalsPOS))
		}
	}
	// Cards for words that are in a deck, as saving one makes, for any account.
	deckTotalsExec(t, db, fmt.Sprintf(`INSERT OR IGNORE INTO cards(user_id, lang, surface_norm, lemma, pos)
		SELECT 1 + (o.rowid + %d) %% %d, d.lang, CASE WHEN o.surface <> '' THEN normalize_surface(o.surface) ELSE normalize_surface(o.lemma) END, o.lemma, o.pos
		  FROM occurrence o JOIN decks d ON d.id = o.deck_id WHERE (o.rowid + %d) %% 3 > 0`, r.Intn(users), users, r.Intn(3)))
	// New, introduced, answered; due by date, due without a date, not due.
	deckTotalsExec(t, db, `INSERT OR IGNORE INTO card_state(card_id) SELECT id FROM cards`)
	deckTotalsExec(t, db, `UPDATE card_state SET
		introduced_at = CASE WHEN card_id % 3 = 0 THEN '2026-01-01 00:00:00' END,
		last_answer_at = CASE WHEN card_id % 4 = 0 THEN '2026-01-01 00:00:00' END,
		next_due = CASE card_id % 5 WHEN 0 THEN '2999-01-01 00:00:00' WHEN 1 THEN NULL ELSE '2026-01-02 00:00:00' END`)
}

func quarantineAwkwardWords(t *testing.T, db *DB, r *rand.Rand) {
	t.Helper()
	statuses := []string{"quarantined", "quarantined", "open", "fixed", "reopened"}
	for i := r.Intn(6); i > 0; i-- {
		surface, lemma, pos := deckTotalsSurfaces[r.Intn(len(deckTotalsSurfaces))], "", ""
		if r.Intn(2) == 0 {
			// May leave one of the two empty, which hides nothing.
			lemma, pos = deckTotalsWords[r.Intn(len(deckTotalsWords))], deckTotalsPOS[r.Intn(len(deckTotalsPOS))]
		}
		deckTotalsExec(t, db, `INSERT OR IGNORE INTO correction_issues(lang, norm_surface, lemma, pos, status) VALUES (?, normalize_surface(?), ?, ?, ?)`,
			[]string{"FI", "ET"}[r.Intn(2)], surface, lemma, pos, statuses[r.Intn(len(statuses))])
	}
}

func TestDeckListsMatchAFullCount(t *testing.T) {
	var long, short, severalSenses, due, quarantined int
	for seed := int64(1); seed <= 30; seed++ {
		r := rand.New(rand.NewSource(seed))
		db := newTestDB(t)
		at := func(step string) string { return fmt.Sprintf("seed %d, %s", seed, step) }

		fillAwkwardDecks(t, db, r)
		requireCountedDeckNumbers(t, db, at("nothing stored"))

		if err := EnsureDeckTotals(db.db); err != nil {
			t.Fatal(err)
		}
		if n := uncountedDecks(t, db); n != 0 {
			t.Fatalf("%s: %d decks left uncounted", at("start"), n)
		}
		requireTrueTotals(t, db, at("start"))
		for _, d := range requireCountedDeckNumbers(t, db, at("all stored")) {
			due += d.Due
		}
		long += deckTotalsInt(t, db, `SELECT COUNT(*) FROM decks d WHERE occurrence_count > (SELECT COUNT(*) FROM user_known_lemmas WHERE user_id = d.user_id)`)
		short += deckTotalsInt(t, db, `SELECT COUNT(*) FROM decks d WHERE occurrence_count > 0 AND occurrence_count <= (SELECT COUNT(*) FROM user_known_lemmas WHERE user_id = d.user_id)`)
		severalSenses += deckTotalsInt(t, db, `SELECT COUNT(*) FROM decks WHERE occurrence_count > token_count`)

		quarantineAwkwardWords(t, db, r)
		quarantined += deckTotalsInt(t, db, `SELECT COUNT(*) FROM occurrence o JOIN decks d ON d.id = o.deck_id WHERE `+countedSuppressedOccurrence)
		requireCountedDeckNumbers(t, db, at("quarantine"))

		// Change words behind the store's back, in some decks only.
		deckTotalsExec(t, db, `DELETE FROM occurrence WHERE deck_id = 1 AND token_ix = 0`)
		deckTotalsExec(t, db, `UPDATE OR REPLACE occurrence SET lemma = 'kuu', pos = 'NOUN' WHERE deck_id = 2 AND token_ix = 1`)
		requireTrueTotals(t, db, at("raw changes"))
		requireCountedDeckNumbers(t, db, at("raw changes"))

		var owner int64
		if err := db.db.QueryRow(`SELECT user_id FROM decks WHERE id = 3`).Scan(&owner); err == nil {
			if err := db.DeleteDeck(owner, 3); err != nil {
				t.Fatal(err)
			}
		}
		requireCountedDeckNumbers(t, db, at("deck deleted"))
		if err := db.DeleteUserCascade(2); err != nil {
			t.Fatal(err)
		}
		requireTrueTotals(t, db, at("account deleted"))
		requireCountedDeckNumbers(t, db, at("account deleted"))
	}
	// The comparison proves nothing about cases the random data never reached.
	if long == 0 || short == 0 || severalSenses == 0 || due == 0 || quarantined == 0 {
		t.Fatalf("not covered: long=%d short=%d severalSenses=%d due=%d quarantined=%d", long, short, severalSenses, due, quarantined)
	}
}

// totalsDeck saves a deck of two sentences, four positions and three words.
func totalsDeck(t *testing.T, db *DB, userID int64) int64 {
	t.Helper()
	word := func(ix int, form, lemma string) DeckTokenInput {
		return DeckTokenInput{TokenIx: ix, Form: form, Lemma: lemma, POS: "NOUN"}
	}
	deckID, err := db.CreateDeckWithSentences(userID, "deck", "FI", []DeckSentenceInput{
		{Text: "Koira ja kissa.", Tokens: []DeckTokenInput{word(0, "Koira", "koira"), word(2, "kissa", "kissa")}},
		{Text: "Koiran maa.", Tokens: []DeckTokenInput{word(0, "Koiran", "koira"), word(1, "maa", "maa")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return deckID
}

// A published deck must promise the same studyable words as its detail
// and studying list. A surface quarantine may leave another form available.
func TestQuarantineMatchesAcrossDeckViews(t *testing.T) {
	db := newTestDB(t)
	owner := createTestUser(t, db, "owner@example.com")
	reader := createTestUser(t, db, "reader@example.com")
	deckID := totalsDeck(t, db, owner.ID)
	deckTotalsExec(t, db, `UPDATE decks SET is_public = 1`)
	deckTotalsExec(t, db, `INSERT INTO user_deck_subscriptions(user_id, deck_id) VALUES (?, ?)`, reader.ID, deckID)
	check := func(words, tokens int) {
		t.Helper()
		for _, user := range []int64{owner.ID, reader.ID} {
			personal, err := db.GetUserDeckStats(user)
			if err != nil {
				t.Fatal(err)
			}
			official, err := db.ListPublicDecksForUser(user)
			if err != nil {
				t.Fatal(err)
			}
			detail, err := db.GetDeckDetails(user, deckID)
			if err != nil {
				t.Fatal(err)
			}
			if personal[0].Unique != words || official[0].Unique != words || len(detail.Lemmas) != tokens || detail.TotalTokens != tokens {
				t.Errorf("user %d: own %d official %d detail %d in %d positions, want %d in %d", user, personal[0].Unique, official[0].Unique, len(detail.Lemmas), detail.TotalTokens, words, tokens)
			}
			if tokens == 2 {
				for _, item := range detail.Lemmas {
					if item.Lemma == "koira" && (!reflect.DeepEqual(item.Forms, []string{"Koiran"}) || item.ExampleSentence != "Koiran maa.") {
						t.Errorf("hidden example still shown: %+v", item)
					}
				}
			}
		}
	}

	check(3, 4)
	deckTotalsExec(t, db, `INSERT INTO correction_issues(lang, norm_surface, lemma, pos, status) VALUES ('FI', 'maa', 'maa', 'NOUN', 'quarantined')`)
	check(2, 3)
	deckTotalsExec(t, db, `INSERT INTO correction_issues(lang, norm_surface, lemma, pos, status) VALUES ('FI', 'koira', '', '', 'quarantined')`)
	check(2, 2)
	deckTotalsExec(t, db, `UPDATE correction_issues SET status = 'fixed'`)
	check(3, 4)
}

// Listing decks must not count their words again: that is the whole win. A
// total that is wrong on purpose can only be shown if it was read.
func TestDeckListsReadTheStoredTotals(t *testing.T) {
	db := newTestDB(t)
	user := createTestUser(t, db, "u@example.com")
	deckID := totalsDeck(t, db, user.ID)
	if n := deckTotalsInt(t, db, `SELECT word_count * 100 + token_count * 10 + occurrence_count FROM decks WHERE id = ?`, deckID); n != 344 {
		t.Fatalf("saving stored word/token/occurrence counts %d, want 3, 4, 4", n)
	}
	deckTotalsExec(t, db, `UPDATE decks SET word_count = 77, token_count = 88, occurrence_count = 88, is_public = 1`)

	list := func() (DeckStats, PublicDeckSummary) {
		stats, err := db.GetUserDeckStats(user.ID)
		if err != nil {
			t.Fatal(err)
		}
		public, err := db.ListPublicDecksForUser(user.ID)
		if err != nil {
			t.Fatal(err)
		}
		return stats[0], public[0]
	}
	stats, public := list()
	if stats.Unique != 77 || stats.TotalTokens != 88 || public.Unique != 77 {
		t.Fatalf("stored totals not used: words %d tokens %d public words %d", stats.Unique, stats.TotalTokens, public.Unique)
	}

	// Hidden words come off the stored totals when that is exact. Otherwise the
	// deck is counted, which gives its real numbers: 3 words in 4 places.
	for _, tc := range []struct {
		hidden, deck  string // correction issues as (lang, norm_surface, lemma, pos), and a change to the deck
		words, tokens int
	}{
		{"('ET', 'koira', '', ''), ('ET', 'koira', 'koira', 'NOUN')", "", 77, 88},
		{"('FI', 'x', 'koira', ''), ('FI', 'x', '', 'NOUN')", "", 77, 88},
		{"('FI', 'x', 'kuu', 'NOUN')", "", 77, 88},
		{"('FI', 'x', 'koira', 'NOUN'), ('FI', 'y', 'koira', 'NOUN')", "", 76, 86},
		{"('FI', 'x', 'koira', 'NOUN'), ('FI', 'x', 'maa', 'NOUN')", "", 75, 85},
		{"('FI', 'koira', '', '')", "", 3, 3},
		{"('FI', 'x', 'koira', 'NOUN')", "token_count = 87", 2, 2},
		// As many hidden words as rows: counting is no slower.
		{"('FI', 'x', 'koira', 'NOUN'), ('FI', 'x', 'a', 'X'), ('FI', 'x', 'b', 'X'), ('FI', 'x', 'c', 'X')", "token_count = 4, occurrence_count = 4", 2, 2},
	} {
		deckTotalsExec(t, db, `DELETE FROM correction_issues`)
		deckTotalsExec(t, db, `INSERT INTO correction_issues(lang, norm_surface, lemma, pos) VALUES `+tc.hidden)
		deckTotalsExec(t, db, `UPDATE correction_issues SET status = 'quarantined'`)
		deckTotalsExec(t, db, `UPDATE decks SET token_count = 88, occurrence_count = 88`)
		if tc.deck != "" {
			deckTotalsExec(t, db, `UPDATE decks SET `+tc.deck)
		}
		stats, public = list()
		if public.Unique != tc.words {
			t.Errorf("hiding %s, %s: %d official words, want %d", tc.hidden, tc.deck, public.Unique, tc.words)
		}
		if stats.Unique != tc.words || stats.TotalTokens != tc.tokens {
			t.Errorf("hiding %s, %s: %d words in %d places, want %d in %d", tc.hidden, tc.deck, stats.Unique, stats.TotalTokens, tc.words, tc.tokens)
		}
	}
}

// decksReadFromTotals tells which of an account's decks are listed from their
// stored totals: those whose number of words changes when the totals do.
func decksReadFromTotals(t *testing.T, db *DB, userID int64) map[int64]bool {
	t.Helper()
	read := map[int64]bool{}
	before, err := db.GetUserDeckStats(userID)
	if err != nil {
		t.Fatal(err)
	}
	deckTotalsExec(t, db, `UPDATE decks SET word_count = word_count + 1000`)
	after, err := db.GetUserDeckStats(userID)
	if err != nil {
		t.Fatal(err)
	}
	deckTotalsExec(t, db, `UPDATE decks SET word_count = word_count - 1000`)
	for i, d := range before {
		read[d.ID] = after[i].Unique != d.Unique
	}
	return read
}

// Words are hidden in every way there is, in random decks, and the lists are
// compared with the plain count. Taking a hidden word off the totals too often,
// not at all, or where that is not exact shows as a wrong number.
func TestHiddenWordsComeOffTheTotals(t *testing.T) {
	// A random word that is in a deck, and all the words of a random deck.
	const words = `SELECT d.lang, normalize_surface(o.surface) AS surface, o.lemma, o.pos FROM occurrence o JOIN decks d ON d.id = o.deck_id`
	const word = `(` + words + ` ORDER BY o.rowid * ?1 % 1009 LIMIT 1)`
	ways := []struct{ name, issues string }{ // lang, norm_surface, lemma, pos
		{"word", `SELECT * FROM ` + word},
		{"word reported for two surfaces", `SELECT lang, surface || n, lemma, pos FROM ` + word + `, (SELECT 1 AS n UNION SELECT 2)`},
		{"whole deck", words + ` WHERE d.id = (SELECT deck_id FROM occurrence ORDER BY rowid * ?1 % 1009 LIMIT 1)`},
		{"known words", `SELECT lang, 'x', lemma, pos FROM user_known_lemmas WHERE user_id = 1 + ?1 % 4`},
		{"ignored words", `SELECT lang, 'x', lemma, pos FROM user_ignored_lemmas WHERE user_id = 1 + ?1 % 4`},
		{"word no deck has", `SELECT lang, surface, 'none', 'NOUN' FROM ` + word},
		{"word in the other language", `SELECT CASE lang WHEN 'FI' THEN 'ET' ELSE 'FI' END, surface, lemma, pos FROM ` + word},
		{"lemma without pos", `SELECT lang, surface, lemma, '' FROM ` + word},
		{"pos without lemma", `SELECT lang, surface, '', pos FROM ` + word},
		{"surface", `SELECT lang, surface, '', '' FROM ` + word},
	}
	// What a listed deck (?1) can have in it for an account (?2).
	const hidden = ` FROM occurrence o JOIN decks d ON d.id = o.deck_id WHERE d.id = ?1 AND ?2 > 0 AND ` + countedSuppressedOccurrence
	onList := func(table string) string {
		return ` AND EXISTS (SELECT 1 FROM ` + table + ` u WHERE u.user_id = ?2 AND u.lang = d.lang AND u.lemma = o.lemma AND u.pos = o.pos)`
	}
	contents := map[string]string{
		"hidden word":          `SELECT COUNT(*)` + hidden,
		"no hidden word":       `SELECT COUNT(*) = 0` + hidden,
		"several hidden words": `SELECT COUNT(DISTINCT o.lemma || '/' || o.pos) > 1` + hidden,
		"repeated hidden word": `SELECT COUNT(*) FROM (SELECT 1` + hidden + ` GROUP BY o.lemma, o.pos HAVING COUNT(*) > 1)`,
		"word hidden twice": `SELECT COUNT(*)` + hidden + ` AND 1 < (SELECT COUNT(*) FROM correction_issues q
			WHERE q.status = 'quarantined' AND q.lang = d.lang AND q.lemma = o.lemma AND q.pos = o.pos)`,
		"only hidden words":        `SELECT COUNT(*) > 0 AND COUNT(*) = (SELECT COUNT(*) FROM occurrence WHERE deck_id = ?1)` + hidden,
		"known hidden word":        `SELECT COUNT(*)` + hidden + onList("user_known_lemmas"),
		"ignored hidden word":      `SELECT COUNT(*)` + hidden + onList("user_ignored_lemmas"),
		"several senses, a hidden": `SELECT COUNT(*)` + hidden + ` AND d.occurrence_count > d.token_count`,
		"no totals, a hidden word": `SELECT COUNT(*)` + hidden + ` AND d.occurrence_count IS NULL`,
		"no words":                 `SELECT NOT EXISTS (SELECT 1 FROM occurrence WHERE deck_id = ?1) AND ?2 > 0`,
	}

	seen := map[string]int{}
	for seed := int64(1); seed <= 20; seed++ {
		r := rand.New(rand.NewSource(seed))
		db := newTestDB(t)
		fillAwkwardDecks(t, db, r)
		// Every other deck repeats a few words, as books do.
		deckTotalsExec(t, db, `UPDATE OR REPLACE occurrence SET pos = 'NOUN',
			lemma = CASE token_ix % 3 WHEN 0 THEN 'koira' WHEN 1 THEN 'maa' ELSE 'kuu' END WHERE deck_id % 2 = 0`)
		if err := EnsureDeckTotals(db.db); err != nil {
			t.Fatal(err)
		}
		for round := 0; round < 6; round++ {
			when := fmt.Sprintf("seed %d, round %d", seed, round)
			deckTotalsExec(t, db, `UPDATE correction_issues SET status = 'fixed'`)
			for n := 1 + r.Intn(3); n > 0; n-- {
				way := ways[r.Intn(len(ways))]
				deckTotalsExec(t, db, `INSERT OR IGNORE INTO correction_issues(lang, norm_surface, lemma, pos, parser, status)
					SELECT *, ?1, 'quarantined' FROM (`+way.issues+`)`, r.Intn(1008)+1)
				when += ", " + way.name
				seen[way.name]++
			}
			if round == 5 {
				deckTotalsExec(t, db, `UPDATE decks SET word_count = NULL, token_count = NULL, occurrence_count = NULL WHERE id = 2`)
			}
			requireCountedDeckNumbers(t, db, when)

			for userID := int64(1); userID <= 4; userID++ {
				for deckID, fromTotals := range decksReadFromTotals(t, db, userID) {
					how := "counted: "
					if fromTotals {
						how = "from totals: "
					}
					for name, query := range contents {
						if deckTotalsInt(t, db, query, deckID, userID) > 0 {
							seen[how+name]++
						}
					}
				}
			}
		}
	}
	// The comparison proves nothing about cases the random data never reached.
	for _, way := range ways {
		if seen[way.name] == 0 {
			t.Errorf("never hidden: %s", way.name)
		}
	}
	for name := range contents {
		how := "from totals: "
		if strings.Contains(name, ", a hidden") {
			how = "counted: "
		}
		if seen[how+name] == 0 {
			t.Errorf("not covered, %s%s", how, name)
		}
	}
	t.Log(seen)
}

// Every occurrence lookup that grows with the learner's words must name the
// word, not walk the deck, and no table may be read end to end per deck.
func TestDeckListsLookWordsUpByIndex(t *testing.T) {
	db := newTestDB(t)
	for name, query := range map[string]string{"own": userDeckStatsQuery(), "public": publicDecksQuery} {
		// Both look up hidden words. My Decks also looks up listed senses once for both coverage and due stats.
		lookups := map[string]int{"own": 2, "public": 1}[name]
		rows, err := db.db.Query(`EXPLAIN QUERY PLAN `+query, 1)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		text := strings.Join(plan, "\n")
		if n := strings.Count(text, "(deck_id=? AND lemma=? AND pos=?)"); n != lookups {
			t.Errorf("%s: %d kinds of words are looked up in the deck by index, want %d\n%s", name, n, lookups, text)
		}
		for _, table := range []string{"o", "c", "cs", "u", "s", "i"} {
			for _, line := range plan {
				if line == "SCAN "+table || strings.HasPrefix(line, "SCAN "+table+" ") {
					t.Errorf("%s: reads a whole table: %s\n%s", name, line, text)
				}
			}
		}
	}
}

// Official counts exclude quarantined content, but must never read personal
// word lists. The compiled query can look up hidden words by index, or count
// visible occurrences when stored totals cannot give an exact result.
func TestPublicDeckListLeavesWordsAlone(t *testing.T) {
	db := newTestDB(t)
	tables := map[int]string{}
	rows, err := db.db.Query(`SELECT rootpage, tbl_name FROM sqlite_master WHERE rootpage > 0`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var page int
		var table string
		if err := rows.Scan(&page, &table); err != nil {
			t.Fatal(err)
		}
		tables[page] = table
	}
	rows.Close()

	// The compiled query names every table and index it opens, whatever the
	// aliases, which EXPLAIN QUERY PLAN does not.
	rows, err = db.db.Query(`EXPLAIN `+publicDecksQuery, 1)
	if err != nil {
		t.Fatal(err)
	}
	opened := map[string]int{}
	for rows.Next() {
		var addr, p1, p2, p3, p5 int
		var opcode string
		var p4, comment sql.NullString
		if err := rows.Scan(&addr, &opcode, &p1, &p2, &p3, &p4, &p5, &comment); err != nil {
			t.Fatal(err)
		}
		if opcode == "OpenRead" {
			opened[tables[p2]]++
		}
	}
	rows.Close()
	// SQLite can open both the table and an index for each issue lookup.
	if opened["correction_issues"] == 0 {
		t.Error("public query ignores quarantines")
	}
	delete(opened, "correction_issues")
	want := map[string]int{"decks": 1, "user_deck_subscriptions": 1, "occurrence": 3}
	if !reflect.DeepEqual(opened, want) {
		t.Errorf("the public list opens %v, want %v", opened, want)
	}
}

// A book is read by looking up the learner's words; a short text by looking up
// its own, or a thousand of them would each pay for the whole list. The numbers
// are the same either way, so only this notices the wrong choice.
func TestLongDecksAreReadByListedWord(t *testing.T) {
	db := newTestDB(t)
	user := createTestUser(t, db, "u@example.com")
	totalsDeck(t, db, user.ID) // four occurrences
	for listed, want := range map[int]int{3: 1, 4: 0} {
		if got := deckTotalsInt(t, db, `WITH RECURSIVE listed(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM listed WHERE n < ?)
			SELECT `+longDeckExpr+` FROM decks d`, listed); got != want {
			t.Errorf("%d listed words: long deck = %d, want %d", listed, got, want)
		}
	}
}

// Whoever changes a deck's words, its totals are dropped or right.
func TestAnyOccurrenceWriteDropsTheTotals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		write   string
		dropped string // decks left uncounted
	}{
		{"insert", `INSERT INTO occurrence SELECT 1, 1, 9, 'uusi', 'uusi', 'ADJ'`, "1"},
		{"insert already there", `INSERT OR IGNORE INTO occurrence SELECT * FROM occurrence`, ""},
		{"insert replacing", `INSERT OR REPLACE INTO occurrence SELECT 1, 1, 0, 'x', 'koira', 'NOUN'`, "1"},
		{"delete one", `DELETE FROM occurrence WHERE deck_id = 1 AND lemma = 'maa'`, "1"},
		{"delete all", `DELETE FROM occurrence`, "1,2"},
		{"change a word", `UPDATE occurrence SET lemma = 'kissa' WHERE deck_id = 2 AND lemma = 'maa'`, "2"},
		{"move to another deck", `UPDATE occurrence SET deck_id = 2 WHERE deck_id = 1 AND lemma = 'maa'`, "1,2"},
		{"unrelated", `UPDATE decks SET title = 'x', is_public = 1`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			user := createTestUser(t, db, "u@example.com")
			totalsDeck(t, db, user.ID)
			totalsDeck(t, db, user.ID)
			deckTotalsExec(t, db, tc.write)
			var dropped string
			if err := db.db.QueryRow(`SELECT COALESCE(group_concat(id), '') FROM (SELECT id FROM decks WHERE occurrence_count IS NULL ORDER BY id)`).Scan(&dropped); err != nil {
				t.Fatal(err)
			}
			if dropped != tc.dropped {
				t.Errorf("uncounted decks %q, want %q", dropped, tc.dropped)
			}
			requireTrueTotals(t, db, tc.name)
			requireCountedDeckNumbers(t, db, tc.name)
		})
	}
}

// Starting on a database from before the totals, or one left in any state an
// interrupted start, an older server or a table rebuild can leave behind.
func TestDeckTotalsUpgrade(t *testing.T) {
	const noTriggers = `DROP TRIGGER occurrence_insert_clears_deck_totals;
		DROP TRIGGER occurrence_delete_clears_deck_totals;
		DROP TRIGGER occurrence_update_clears_deck_totals;`
	const oldServerSave = `INSERT INTO decks(id, user_id, title, lang) VALUES (50, 1, 'old', 'FI');
		INSERT INTO sentences(id, deck_id, text, lang) VALUES (500, 50, 'Kuu.', 'FI');
		INSERT INTO occurrence VALUES (50, 500, 0, 'Kuu', 'kuu', 'NOUN'), (50, 500, 0, 'Kuu', 'kuu', 'PROPN');`
	for _, tc := range []struct{ name, before string }{
		{"before the totals", noTriggers + `ALTER TABLE decks DROP COLUMN word_count;
			ALTER TABLE decks DROP COLUMN token_count; ALTER TABLE decks DROP COLUMN occurrence_count;` + oldServerSave},
		{"stopped between columns", noTriggers + `ALTER TABLE decks DROP COLUMN token_count; ALTER TABLE decks DROP COLUMN occurrence_count;`},
		{"stopped before the triggers", noTriggers + `UPDATE decks SET word_count = NULL, token_count = NULL, occurrence_count = NULL;`},
		{"stopped before counting", `UPDATE decks SET word_count = NULL, token_count = NULL, occurrence_count = NULL;`},
		{"older server saved a deck", oldServerSave},
		// The totals look valid here, but rows changed while nothing watched.
		{"rows changed without triggers", noTriggers + `DELETE FROM occurrence WHERE lemma = 'maa';`},
		{"rows changed without one trigger", `DROP TRIGGER occurrence_delete_clears_deck_totals; DELETE FROM occurrence WHERE lemma = 'maa';`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "upgrade.db")
			db, err := NewDB(path)
			if err != nil {
				t.Fatal(err)
			}
			user := createTestUser(t, db, "u@example.com")
			totalsDeck(t, db, user.ID)
			totalsDeck(t, db, user.ID)
			db.Close()

			raw, err := sql.Open("sqlite3", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(tc.before); err != nil {
				t.Fatal(err)
			}
			raw.Close()

			for start := 1; start <= 2; start++ {
				db, err = NewDB(path)
				if err != nil {
					t.Fatal(err)
				}
				if n := uncountedDecks(t, db); n != 0 {
					t.Errorf("start %d left %d decks uncounted", start, n)
				}
				requireTrueTotals(t, db, tc.name)
				requireCountedDeckNumbers(t, db, tc.name)
				deckTotalsExec(t, db, `DELETE FROM occurrence WHERE deck_id = 1 AND lemma = 'kissa'`)
				requireTrueTotals(t, db, tc.name+", then a delete")
				db.Close()
			}
		})
	}
}

// Counting old decks is only a speed-up, so it must not stop the server from
// starting, and the lists must be right without it.
func TestStartSurvivesFailingToCountDecks(t *testing.T) {
	db := newTestDB(t)
	user := createTestUser(t, db, "u@example.com")
	totalsDeck(t, db, user.ID)
	deckTotalsExec(t, db, `UPDATE decks SET word_count = NULL, token_count = NULL, occurrence_count = NULL`)
	deckTotalsExec(t, db, `CREATE TRIGGER refuse BEFORE UPDATE ON decks BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	if err := EnsureDeckTotals(db.db); err != nil {
		t.Fatalf("start refused: %v", err)
	}
	if n := uncountedDecks(t, db); n != 1 {
		t.Fatalf("%d uncounted decks, want the count to have failed", n)
	}
	requireCountedDeckNumbers(t, db, "uncounted")
}

// The card numbers beside the deck list, each counted on its own over every
// card, as before they shared one walk and the new-card count stopped early.
func TestReviewNumbersMatchSeparateCounts(t *testing.T) {
	const reviewable = `
		  FROM cards c JOIN card_state cs ON cs.card_id = c.id
		 WHERE c.user_id = ?1 AND c.mwe_id IS NULL
		   AND NOT EXISTS (SELECT 1 FROM user_known_lemmas u
		        WHERE u.user_id = ?1 AND u.lang = c.lang AND u.lemma = c.lemma AND u.pos = c.pos
		          AND u.pending = 0 AND u.surface_norm = c.surface_norm)
		   AND NOT EXISTS (SELECT 1 FROM user_ignored_lemmas u
		        WHERE u.user_id = ?1 AND u.lang = c.lang AND u.lemma = c.lemma AND u.pos = c.pos)
		   AND NOT EXISTS (SELECT 1 FROM correction_issues ci
		        WHERE ci.status = 'quarantined' AND ci.lang = c.lang
		          AND ((ci.lemma <> '' AND ci.pos <> '' AND ci.lemma = c.lemma AND ci.pos = c.pos)
		            OR (ci.lemma = '' AND ci.pos = '' AND ci.norm_surface = c.surface_norm)))`
	const introduced = ` AND (cs.introduced_at IS NOT NULL OR cs.last_answer_at IS NOT NULL)`

	var dues, inReviews, capped, uncapped, usedUp int
	for seed := int64(1); seed <= 30; seed++ {
		r := rand.New(rand.NewSource(seed))
		db := newTestDB(t)
		fillAwkwardDecks(t, db, r)
		quarantineAwkwardWords(t, db, r)
		deckTotalsExec(t, db, `UPDATE cards SET mwe_id = 1 WHERE id % 11 = 0`)
		deckTotalsExec(t, db, `UPDATE card_state SET introduced_at = CURRENT_TIMESTAMP WHERE card_id % 13 = 0`)
		deckTotalsExec(t, db, `UPDATE users SET settings_json = '{"new_per_day": 3}' WHERE id % 2 = 0`)

		// The last account has no cards.
		none := createTestUser(t, db, "none@example.com")
		for userID := int64(1); userID <= none.ID; userID++ {
			due, inReview, err := db.CountReviewCards(userID)
			if err != nil {
				t.Fatal(err)
			}
			newCards, err := db.CountNewCards(userID)
			if err != nil {
				t.Fatal(err)
			}
			allNew := deckTotalsInt(t, db, `SELECT COUNT(*)`+reviewable+` AND cs.last_answer_at IS NULL`, userID)
			allowed := []int{3, 20}[userID%2] - deckTotalsInt(t, db, `SELECT COUNT(*) FROM cards c JOIN card_state cs ON cs.card_id = c.id
				WHERE c.user_id = ?1 AND c.mwe_id IS NULL AND date(cs.introduced_at) = date(CURRENT_TIMESTAMP)`, userID)
			got := [3]int{due, inReview, newCards}
			want := [3]int{
				deckTotalsInt(t, db, `SELECT COUNT(*)`+reviewable+introduced+` AND (cs.next_due IS NULL OR cs.next_due <= CURRENT_TIMESTAMP)`, userID),
				deckTotalsInt(t, db, `SELECT COUNT(*)`+reviewable+introduced, userID),
				max(0, min(allNew, allowed)),
			}
			if got != want {
				t.Fatalf("seed %d account %d: due, in review, new = %v, want %v", seed, userID, got, want)
			}
			dues, inReviews = dues+due, inReviews+inReview
			switch {
			case allowed <= 0:
				usedUp++
			case allNew > allowed:
				capped++
			case allNew > 0:
				uncapped++
			}
		}
	}
	if dues == 0 || inReviews <= dues || capped == 0 || uncapped == 0 || usedUp == 0 {
		t.Fatalf("not covered: due=%d inReview=%d capped=%d uncapped=%d usedUp=%d", dues, inReviews, capped, uncapped, usedUp)
	}
}

// Words are inserted in groups. Whatever the length, every word must arrive, in
// its own sentence, including the last, partly filled group.
func TestDeckSaveStoresEveryWord(t *testing.T) {
	db := newTestDB(t)
	userID := createTestUser(t, db, "u@example.com").ID

	for _, words := range []int{0, 1, 499, 500, 501, 1000, 1203} {
		var sentences []DeckSentenceInput
		var want []string
		for i := 0; i < words; i++ {
			if i%7 == 0 {
				sentences = append(sentences, DeckSentenceInput{Text: fmt.Sprintf("Lause %d.", i/7)})
			}
			s := &sentences[len(sentences)-1]
			lemma := fmt.Sprintf("sana%d", i%300)
			s.Tokens = append(s.Tokens, DeckTokenInput{TokenIx: i % 7, Form: lemma + "n", Lemma: lemma, POS: "NOUN"})
			want = append(want, fmt.Sprintf("%s|%d|%sn|%s|NOUN", s.Text, i%7, lemma, lemma))
		}
		if words > 0 { // the same reading twice is stored once, as before
			first := &sentences[0]
			first.Tokens = append(first.Tokens, first.Tokens[0])
		}
		deckID, err := db.CreateDeckWithSentences(userID, "Kirja", "FI", sentences)
		if err != nil {
			t.Fatalf("%d words: %v", words, err)
		}
		rows, err := db.db.Query(`
			SELECT s.text || '|' || o.token_ix || '|' || o.surface || '|' || o.lemma || '|' || o.pos
			  FROM occurrence o JOIN sentences s ON s.id = o.sentence_id AND s.deck_id = o.deck_id
			 WHERE o.deck_id = ? ORDER BY o.sentence_id, o.token_ix`, deckID)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var word string
			if err := rows.Scan(&word); err != nil {
				t.Fatal(err)
			}
			got = append(got, word)
		}
		rows.Close()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%d words: stored %d rows, want %d, or different ones", words, len(got), len(want))
		}
		requireTrueTotals(t, db, fmt.Sprintf("after saving %d words", words))
	}
	if n := uncountedDecks(t, db); n != 0 {
		t.Fatalf("%d saved decks have no totals", n)
	}
}
