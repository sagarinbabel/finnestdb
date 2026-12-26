package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

// GetNextReviewCard picks a card first and only then looks up its example
// sentence and deck title. The old... functions below are the queries as they
// were before that change, kept as the reference: the learner must get the same
// card, with the same fields, in the same order.

func oldRemainingNewCardsToday(t *testing.T, db *DB, userID int64) int {
	t.Helper()
	newPerDay, err := db.userNewCardsPerDay(userID)
	if err != nil {
		t.Fatalf("userNewCardsPerDay: %v", err)
	}
	var introducedToday int
	if err := db.db.QueryRow(
		`SELECT COUNT(*)
		   FROM cards c
		   JOIN card_state cs ON cs.card_id = c.id
		  WHERE c.user_id = ?
		    AND c.mwe_id IS NULL
		    AND cs.introduced_at IS NOT NULL
		    AND date(cs.introduced_at) = date(CURRENT_TIMESTAMP)`,
		userID,
	).Scan(&introducedToday); err != nil {
		t.Fatalf("old introduced-today count: %v", err)
	}
	return max(newPerDay-introducedToday, 0)
}

func oldCountNewCards(t *testing.T, db *DB, userID int64) int {
	t.Helper()
	var count int
	if err := db.db.QueryRow(
		`SELECT COUNT(*)
		   FROM cards c
		   JOIN card_state cs ON cs.card_id = c.id
		  WHERE c.user_id = ?
		    AND c.mwe_id IS NULL
		    AND cs.last_answer_at IS NULL
		    AND NOT EXISTS (
		        SELECT 1 FROM user_known_lemmas uk
		         WHERE uk.user_id = c.user_id AND uk.lang = c.lang AND uk.lemma = c.lemma AND uk.pos = c.pos
		    )
		    AND NOT EXISTS (
		        SELECT 1 FROM user_ignored_lemmas ui
		         WHERE ui.user_id = c.user_id AND ui.lang = c.lang AND ui.lemma = c.lemma AND ui.pos = c.pos
		    )
		    AND NOT `+suppressedCardPredicate("c"),
		userID,
	).Scan(&count); err != nil {
		t.Fatalf("old new-card count: %v", err)
	}
	return min(count, oldRemainingNewCardsToday(t, db, userID))
}

func oldNextReviewCardQuery(userID int64, deckID *int64, lang string, remainingNewCards int) (string, []any) {
	deckFilter, deckOccurrenceFilter, newCardFilter, langFilter := "", "", "", ""
	if deckID != nil {
		deckFilter = ` AND EXISTS (
			SELECT 1 FROM occurrence o
			WHERE o.deck_id = ? AND o.lemma = c.lemma AND o.pos = c.pos
			  AND ` + occurrenceSurfaceNormExpr("o") + ` = c.surface_norm
		)`
		deckOccurrenceFilter = ` AND o.deck_id = ?`
	}
	if lang != "" {
		langFilter = ` AND c.lang = ?`
	}
	if remainingNewCards == 0 {
		newCardFilter = ` AND cs.last_answer_at IS NOT NULL`
	}
	studiedDeckClause := `(d.user_id = c.user_id
		OR EXISTS (SELECT 1 FROM user_deck_subscriptions s
		            WHERE s.user_id = c.user_id AND s.deck_id = d.id))`

	query := `SELECT c.id, c.lang, c.surface_norm, c.lemma, c.pos, COALESCE(l.gloss, ''),
	                 COALESCE((
	                     SELECT s.text
	                       FROM occurrence o
	                       JOIN sentences s ON s.id = o.sentence_id
	                       JOIN decks d ON d.id = o.deck_id
	                      WHERE ` + studiedDeckClause + `
	                        AND d.lang = c.lang
	                        AND o.lemma = c.lemma AND o.pos = c.pos
	                        AND ` + occurrenceSurfaceNormExpr("o") + ` = c.surface_norm` + deckOccurrenceFilter + `
	                      ORDER BY s.id ASC
	                      LIMIT 1
	                 ), ''),
	                 COALESCE((
	                     SELECT d.title
	                       FROM occurrence o
	                       JOIN decks d ON d.id = o.deck_id
	                      WHERE ` + studiedDeckClause + `
	                        AND d.lang = c.lang
	                        AND o.lemma = c.lemma
	                        AND o.pos = c.pos
	                        AND ` + occurrenceSurfaceNormExpr("o") + ` = c.surface_norm` + deckOccurrenceFilter + `
	                      ORDER BY d.created_at DESC, d.id DESC
	                      LIMIT 1
	                 ), '')
	            FROM cards c
	            JOIN card_state cs ON cs.card_id = c.id
	       LEFT JOIN lemmas l
	              ON l.lang = c.lang AND l.lemma = c.lemma AND l.pos = c.pos
	           WHERE c.user_id = ?
	             AND c.mwe_id IS NULL
	             AND NOT EXISTS (
	                 SELECT 1 FROM user_known_lemmas uk
	                  WHERE uk.user_id = c.user_id AND uk.lang = c.lang AND uk.lemma = c.lemma AND uk.pos = c.pos
	             )
	             AND NOT EXISTS (
	                 SELECT 1 FROM user_ignored_lemmas ui
	                  WHERE ui.user_id = c.user_id AND ui.lang = c.lang AND ui.lemma = c.lemma AND ui.pos = c.pos
	             )
	             AND NOT ` + suppressedCardPredicate("c") + `
	             AND (cs.next_due IS NULL OR cs.next_due <= CURRENT_TIMESTAMP)` + newCardFilter + deckFilter + langFilter + `
	        ORDER BY CASE WHEN cs.last_answer_at IS NULL THEN 0 ELSE 1 END,
	                 COALESCE(cs.next_due, '1970-01-01 00:00:00') ASC,
	                 c.id ASC
	           LIMIT 1`

	args := []any{userID}
	if deckID != nil {
		args = []any{*deckID, *deckID, userID, *deckID}
	}
	if lang != "" {
		args = append(args, lang)
	}
	return query, args
}

// oldNextReviewCard returns the fields the main query is responsible for, or
// nil when nothing is due.
func oldNextReviewCard(t *testing.T, db *DB, userID int64, deckID *int64, lang string) *ReviewCard {
	t.Helper()
	query, args := oldNextReviewCardQuery(userID, deckID, lang, oldRemainingNewCardsToday(t, db, userID))
	var card ReviewCard
	err := db.db.QueryRow(query, args...).Scan(
		&card.CardID, &card.Lang, &card.Surface, &card.Lemma, &card.POS,
		&card.Gloss, &card.SentenceText, &card.SourceDeck,
	)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		t.Fatalf("old next-card query: %v", err)
	}
	key := LemmaKey{Lemma: card.Lemma, POS: card.POS}
	if gloss := db.BatchLookupGlosses([]LemmaKey{key}, card.Lang)[key]; gloss != "" {
		card.Gloss = gloss
	}
	return &card
}

// withinOneUTCDay fails the test on fn's error, but runs fn again if midnight
// UTC passed meanwhile: "introduced today" then meant two different days inside
// one comparison.
func withinOneUTCDay(t *testing.T, fn func() error) {
	t.Helper()
	for {
		day := time.Now().UTC().Format("2006-01-02")
		err := fn()
		if time.Now().UTC().Format("2006-01-02") != day {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		return
	}
}

// newFileTestDB opens a database on disk, as the app does. The in-memory one
// from newTestDB lacks the trigger that gives every new card its state row.
func newFileTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := NewDB(filepath.Join(t.TempDir(), "review.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// seedRandomReviewData fills db with a small, deliberately awkward world and
// returns its users and decks. Words are few so that known, ignored and
// quarantined entries, shared decks and equal due dates collide often.
func seedRandomReviewData(t *testing.T, db *DB, rnd *rand.Rand) (users, decks []int64) {
	t.Helper()
	tx, err := db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(query string, args ...any) int64 {
		res, err := tx.Exec(query, args...)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	pick := func(options ...any) any { return options[rnd.Intn(len(options))] }

	langs := []string{"FI", "ET"}
	// Ä/Ö words included: SQLite lower() leaves those capitals alone, so such a
	// card can miss its example. The two queries must at least miss alike.
	lemmas := []string{"olla", "talo", "äiti", "öljy", "koira", "kuusi", "vesi", "yö"}
	poses := []string{"NOUN", "VERB"}
	word := func() (string, string) { return lemmas[rnd.Intn(len(lemmas))], poses[rnd.Intn(len(poses))] }
	surfaceOf := func(lemma string) string {
		first := string([]rune(lemma)[:1])
		return pick("", lemma, strings.ToUpper(lemma), strings.ToUpper(first)+lemma[len(first):], lemma+"n", lemma+"ssa").(string)
	}

	for i := 0; i < 3; i++ {
		users = append(users, insert(
			`INSERT INTO users (email, settings_json) VALUES (?, ?)`,
			fmt.Sprintf("u%d@example.test", i), fmt.Sprintf(`{"new_per_day":%d}`, pick(1, 3, 6, 500)),
		))
	}
	for _, lang := range langs {
		for _, lemma := range lemmas {
			for _, pos := range poses {
				if rnd.Intn(3) > 0 {
					insert(`INSERT INTO lemmas (lemma, pos, gloss, lang) VALUES (?, ?, ?, ?)`,
						lemma, pos, "gloss "+lemma+pos+lang, lang)
				}
			}
		}
	}

	for i := 0; i < 9; i++ {
		lang := langs[rnd.Intn(2)]
		deck := insert(`INSERT INTO decks (user_id, title, lang, is_public, created_at) VALUES (?, ?, ?, ?, ?)`,
			users[rnd.Intn(len(users))], fmt.Sprintf("Deck %d", i), lang, rnd.Intn(2),
			pick("2026-01-01 00:00:00", "2026-02-01 00:00:00"))
		decks = append(decks, deck)
		for _, u := range users {
			if rnd.Intn(4) == 0 {
				insert(`INSERT INTO user_deck_subscriptions (user_id, deck_id) VALUES (?, ?)`, u, deck)
			}
		}
	}
	// Sentences are interleaved between decks so the lowest sentence id is not
	// always in the oldest deck.
	for i := 0; i < 70; i++ {
		deck := decks[rnd.Intn(len(decks))]
		sentence := insert(`INSERT INTO sentences (deck_id, text, lang) SELECT id, ?, lang FROM decks WHERE id = ?`,
			fmt.Sprintf("Sentence %d.", i), deck)
		for tok := 0; tok < 3; tok++ {
			lemma, pos := word()
			insert(`INSERT INTO occurrence (deck_id, sentence_id, token_ix, surface, lemma, pos) VALUES (?, ?, ?, ?, ?, ?)`,
				deck, sentence, tok, surfaceOf(lemma), lemma, pos)
		}
	}

	now := time.Now().UTC()
	today, yesterday := sqliteTime(now), sqliteTime(now.AddDate(0, 0, -1))
	due := func() any {
		return pick(nil, "2026-03-01 08:00:00", "2026-03-01 08:00:00", "2026-04-01 08:00:00", sqliteTime(now.AddDate(0, 1, 0)))
	}
	for _, u := range users {
		for i := 0; i < 60; i++ {
			lemma, pos := word()
			surface := surfaceOf(lemma)
			if surface == "" {
				surface = lemma
			}
			var mwe any
			if rnd.Intn(12) == 0 {
				mwe = i + 1
			}
			res, err := tx.Exec(
				`INSERT OR IGNORE INTO cards (user_id, lang, surface_norm, lemma, pos, mwe_id) VALUES (?, ?, ?, ?, ?, ?)`,
				u, langs[rnd.Intn(2)], NormalizeCardSurface(surface), lemma, pos, mwe)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			card, _ := res.LastInsertId()
			switch rnd.Intn(5) {
			case 0, 1: // reviewed before
				insert(`UPDATE card_state SET next_due = ?, last_answer_at = ?, introduced_at = ? WHERE card_id = ?`,
					due(), yesterday, pick(nil, yesterday), card)
			case 2: // first shown today
				if rnd.Intn(3) == 0 {
					insert(`UPDATE card_state SET next_due = ?, last_answer_at = ?, introduced_at = ? WHERE card_id = ?`,
						due(), today, today, card)
				}
			case 3: // never answered, but already carries a due date
				insert(`UPDATE card_state SET next_due = ? WHERE card_id = ?`, due(), card)
			}
		}
		for i := 0; i < 2; i++ {
			lemma, pos := word()
			insert(`INSERT OR IGNORE INTO user_known_lemmas (user_id, lang, lemma, pos) VALUES (?, ?, ?, ?)`, u, langs[i], lemma, pos)
			lemma, pos = word()
			insert(`INSERT OR IGNORE INTO user_ignored_lemmas (user_id, lang, lemma, pos) VALUES (?, ?, ?, ?)`, u, langs[i], lemma, pos)
		}
	}
	for i := 0; i < 4; i++ {
		lemma, pos := word()
		surface := NormalizeCardSurface(surfaceOf(lemma))
		if i%2 == 0 { // a surface-wide issue rather than one sense
			lemma, pos = "", ""
		}
		insert(`INSERT OR IGNORE INTO correction_issues (lang, norm_surface, lemma, pos, status) VALUES (?, ?, ?, ?, ?)`,
			langs[rnd.Intn(2)], surface, lemma, pos, pick("quarantined", "quarantined", "open"))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return users, decks
}

// TestNextReviewCardMatchesOldQuery plays random review sessions and checks
// every step against the old queries, for every deck and language filter.
func TestNextReviewCardMatchesOldQuery(t *testing.T) {
	var cards, none, withExample, limitReached, limitOpen int
	for seed := int64(1); seed <= 6; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		db := newFileTestDB(t)
		users, decks := seedRandomReviewData(t, db, rnd)

		for step := 0; step < 12; step++ {
			user := users[step%len(users)]
			var next *ReviewCard
			withinOneUTCDay(t, func() error {
				if got, want := mustInt(t, db.CountNewCards, user), oldCountNewCards(t, db, user); got != want {
					return fmt.Errorf("seed %d step %d user %d: CountNewCards = %d, old query says %d", seed, step, user, got, want)
				}
				remaining := oldRemainingNewCardsToday(t, db, user)
				if got := mustInt(t, db.remainingNewCardsToday, user); got != remaining {
					return fmt.Errorf("seed %d step %d user %d: remainingNewCardsToday = %d, old query says %d", seed, step, user, got, remaining)
				}
				if remaining == 0 {
					limitReached++
				} else {
					limitOpen++
				}
				// Every deck, including ones this user does not study.
				for d := -1; d < len(decks); d++ {
					var deckID *int64
					if d >= 0 {
						deckID = &decks[d]
					}
					for _, lang := range []string{"", "FI", "ET"} {
						got, err := db.GetNextReviewCard(user, deckID, lang)
						if err != nil {
							return err
						}
						want := oldNextReviewCard(t, db, user, deckID, lang)
						if (got == nil) != (want == nil) {
							return fmt.Errorf("seed %d step %d user %d deck %d lang %q: got %+v, old query gives %+v", seed, step, user, d, lang, got, want)
						}
						if got == nil {
							none++
							continue
						}
						if d < 0 && lang == "" {
							next = got
						}
						cards++
						if got.SentenceText != "" {
							withExample++
						}
						// Filled by later queries keyed on the card itself.
						main := *got
						main.HomographNote, main.DeckCounts = "", nil
						if fmt.Sprintf("%+v", main) != fmt.Sprintf("%+v", *want) {
							return fmt.Errorf("seed %d step %d user %d deck %d lang %q:\n got %+v\nwant %+v", seed, step, user, d, lang, main, *want)
						}
					}
				}
				return nil
			})
			if next == nil {
				continue
			}
			var err error
			switch rnd.Intn(6) {
			case 0:
				err = db.MarkCardKnown(user, next.CardID)
			case 1:
				err = db.MarkCardIgnored(user, next.CardID)
			default:
				err = db.RecordReviewAnswer(user, next.CardID, []string{"again", "hard", "good", "easy"}[rnd.Intn(4)])
			}
			if err != nil {
				t.Fatalf("act on card %d: %v", next.CardID, err)
			}
			// An "again" card is due in a minute. Move it on, so that no card can
			// fall due between the two queries of one comparison.
			mustExec(t, db, `UPDATE card_state SET next_due = datetime(next_due, '+1 day')
				WHERE next_due > CURRENT_TIMESTAMP AND next_due < datetime('now', '+1 hour')`)
		}
	}
	// The comparison proves nothing if the data stopped reaching these cases.
	if cards < 1000 || none < 30 || withExample < 300 || cards-withExample < 300 || limitReached < 15 || limitOpen < 15 {
		t.Fatalf("weak data: cards %d, none due %d, with example %d, limit reached %d, limit open %d",
			cards, none, withExample, limitReached, limitOpen)
	}
}

func mustInt(t *testing.T, fn func(int64) (int, error), userID int64) int {
	t.Helper()
	n, err := fn(userID)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestIntroducedTodayMatchesOldDateComparison checks the edges of the UTC day.
// The range compares text, which equals the old date() comparison only while
// introduced_at is stored as sqliteTime writes it, so that is pinned too.
func TestIntroducedTodayMatchesOldDateComparison(t *testing.T) {
	db := newFileTestDB(t)
	user := createTestUser(t, db, "midnight@example.test")
	setNewPerDay(t, db, user.ID, 5)
	card, err := db.EnsureCard(user.ID, "FI", "talo", "talo", "NOUN")
	if err != nil {
		t.Fatal(err)
	}

	withinOneUTCDay(t, func() error {
		midnight := time.Now().UTC().Truncate(24 * time.Hour)
		for _, tc := range []struct {
			at    time.Time
			today bool
		}{
			{midnight.AddDate(-1, 0, 0), false},
			{midnight.AddDate(0, 0, -1), false},
			{midnight.Add(-time.Second), false},
			{midnight, true},
			{midnight.Add(time.Second), true},
			{midnight.Add(24*time.Hour - time.Second), true},
			{midnight.Add(24 * time.Hour), false},
			{midnight.AddDate(0, 0, 2), false},
			// The same instants seen from far-away clocks.
			{midnight.In(time.FixedZone("", 14*3600)), true},
			{midnight.Add(-time.Second).In(time.FixedZone("", 14*3600)), false},
			{midnight.Add(24*time.Hour - time.Second).In(time.FixedZone("", -12*3600)), true},
		} {
			mustExec(t, db, `UPDATE card_state SET fsrs_json = NULL, next_due = NULL, last_answer_at = NULL, introduced_at = NULL WHERE card_id = ?`, card)
			if err := db.recordReviewAnswerAt(user.ID, card, "good", tc.at, true); err != nil {
				t.Fatal(err)
			}
			var stored string
			if err := db.db.QueryRow(
				`SELECT typeof(introduced_at) || ' ' || introduced_at FROM card_state WHERE card_id = ?`, card,
			).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if want := "text " + tc.at.UTC().Format("2006-01-02 15:04:05"); stored != want {
				t.Fatalf("introduced_at stored as %q, want %q: the text range needs this format", stored, want)
			}
			want := 5
			if tc.today {
				want = 4
			}
			got, old := mustInt(t, db.remainingNewCardsToday, user.ID), oldRemainingNewCardsToday(t, db, user.ID)
			if got != want || old != want {
				return fmt.Errorf("introduced at %v: remaining = %d, old query %d, want %d", tc.at, got, old, want)
			}
		}
		return nil
	})
}

// recorder opens SQLite connections that keep the queries sent through them and
// count calls to lower(), which the review queries make once for each
// occurrence of a word they look at.
type recorder struct {
	dsn        string
	queries    []recordedQuery
	lowerCalls int
}

type recordedQuery struct {
	sql  string
	args []any
}

type recordingConn struct {
	*sqlite3.SQLiteConn
	rec *recorder
}

func (r *recorder) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func (r *recorder) Connect(context.Context) (driver.Conn, error) {
	conn, err := r.Driver().Open(r.dsn)
	if err != nil {
		return nil, err
	}
	c := conn.(*sqlite3.SQLiteConn)
	return recordingConn{c, r}, c.RegisterFunc("lower", func(s string) string {
		r.lowerCalls++
		return strings.ToLower(s)
	}, true)
}

func (c recordingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := recordedQuery{sql: query}
	for _, a := range args {
		q.args = append(q.args, a.Value)
	}
	c.rec.queries = append(c.rec.queries, q)
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

type planStep struct {
	id, parent int
	detail     string
}

func queryPlan(t *testing.T, db *DB, q recordedQuery) []planStep {
	t.Helper()
	rows, err := db.db.Query("EXPLAIN QUERY PLAN "+q.sql, q.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []planStep
	for rows.Next() {
		var s planStep
		var unused int
		if err := rows.Scan(&s.id, &s.parent, &unused, &s.detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan
}

// slowPlanReason says why a plan would make the review queue slow, or "".
func slowPlanReason(plan []planStep) string {
	pick := 0
	for _, s := range plan {
		if s.detail == "MATERIALIZE pick" {
			pick = s.id
		}
	}
	for _, s := range plan {
		switch {
		case strings.HasPrefix(s.detail, "SCAN o"):
			return "reads every user's occurrences: " + s.detail
		case strings.HasPrefix(s.detail, "SCAN c"):
			return "reads every user's cards: " + s.detail
		// The learner's cards are walked once, to choose one. Anything looked
		// up next to that walk is looked up for many cards.
		case strings.HasPrefix(s.detail, "SEARCH c ") && strings.Contains(s.detail, "user_id=?") && (pick == 0 || s.parent != pick):
			return "walks the learner's cards outside the pick: " + s.detail
		case pick != 0 && s.parent == pick && strings.HasPrefix(s.detail, "SEARCH l "):
			return "looks up glosses inside the pick: " + s.detail
		}
	}
	return ""
}

// TestNextReviewCardLooksUpOnlyTheChosenCard guards the speed itself, without
// timing anything: the plan of the queries really sent, and the amount of
// example lookup work as the number of waiting cards grows.
func TestNextReviewCardLooksUpOnlyTheChosenCard(t *testing.T) {
	rec := &recorder{dsn: filepath.Join(t.TempDir(), "review.db") + "?_foreign_keys=on"}
	raw := sql.OpenDB(rec)
	t.Cleanup(func() { raw.Close() })
	db := &DB{db: raw}
	if err := db.initSchema(); err != nil {
		t.Fatal(err)
	}
	user := createTestUser(t, db, "queue@example.test")
	setNewPerDay(t, db, user.ID, 1000)
	deckID, err := db.CreateDeckWithSentences(user.ID, "Deck", "FI", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Each added card is due before all earlier ones, the order in which the
	// old query repeated its lookups for every card.
	addCards := func(from, to int) {
		for i := from; i < to; i++ {
			word := fmt.Sprintf("sana%04d", i)
			mustExec(t, db, `INSERT INTO sentences (deck_id, text, lang) VALUES (?, ?, 'FI')`, deckID, "Tämä on "+word+".")
			mustExec(t, db, `INSERT INTO occurrence (deck_id, sentence_id, token_ix, surface, lemma, pos)
				SELECT ?, MAX(id), 0, ?, ?, 'NOUN' FROM sentences`, deckID, word, word)
			card, err := db.EnsureCard(user.ID, "FI", word, word, "NOUN")
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `UPDATE card_state SET last_answer_at = '2026-01-01 00:00:00', next_due = datetime('2026-03-01', ?) WHERE card_id = ?`,
				fmt.Sprintf("-%d minutes", i), card)
		}
	}
	lowerCallsFor := func(fn func()) int {
		before := rec.lowerCalls
		fn()
		return rec.lowerCalls - before
	}
	next := func() {
		card, err := db.GetNextReviewCard(user.ID, nil, "")
		if err != nil || card == nil || card.SentenceText == "" {
			t.Fatalf("card = %+v, err = %v; want a card with an example", card, err)
		}
	}
	old := func() { oldNextReviewCard(t, db, user.ID, nil, "") }

	addCards(0, 5)
	fewNew, fewOld := lowerCallsFor(next), lowerCallsFor(old)
	addCards(5, 200)
	manyNew, manyOld := lowerCallsFor(next), lowerCallsFor(old)
	if fewNew == 0 || manyNew != fewNew {
		t.Errorf("example lookup work grew from %d to %d when waiting cards went from 5 to 200", fewNew, manyNew)
	}
	if manyOld < 10*fewOld {
		t.Fatalf("old query work went from %d to %d: this data no longer shows the problem", fewOld, manyOld)
	}

	for _, deck := range []*int64{nil, &deckID} {
		for _, lang := range []string{"", "FI"} {
			rec.queries = nil
			if _, err := db.GetNextReviewCard(user.ID, deck, lang); err != nil {
				t.Fatal(err)
			}
			var sawPick, sawIntroduced bool
			for _, q := range rec.queries {
				switch {
				case strings.Contains(q.sql, "next_due"):
					sawPick = true
					if reason := slowPlanReason(queryPlan(t, db, q)); reason != "" {
						t.Errorf("deck %v lang %q: %s", deck != nil, lang, reason)
					}
				case strings.Contains(q.sql, "introduced_at"):
					sawIntroduced = true
					if first := queryPlan(t, db, q)[0].detail; !strings.Contains(first, "idx_card_state_introduced_at (introduced_at>? AND introduced_at<?)") {
						t.Errorf("today's introductions are not found through their index: %s", first)
					}
				}
			}
			if !sawPick || !sawIntroduced {
				t.Fatalf("expected queries not seen: pick %v, introduced today %v", sawPick, sawIntroduced)
			}
			oldSQL, oldArgs := oldNextReviewCardQuery(user.ID, deck, lang, 1)
			if slowPlanReason(queryPlan(t, db, recordedQuery{oldSQL, oldArgs})) == "" {
				t.Fatalf("deck %v lang %q: the plan check accepts the old query, so it proves nothing", deck != nil, lang)
			}
		}
	}
}
