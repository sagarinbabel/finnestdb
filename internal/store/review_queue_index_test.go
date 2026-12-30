package store

import (
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// GetNextReviewCard walks idx_card_state_queue and stops at the first card that
// fits; remainingNewCardsToday reads idx_card_state_user_introduced. Both rely
// on card_state's copy of the card's user_id and lang. These tests hold them to
// the queries they replaced, and to the rule that no row lacks its copy: such a
// card would never come up for review again, and nothing would say so.

// oldIntroducedToday is the count as it was before the index.
func oldIntroducedToday(t *testing.T, db *DB, userID int64) int {
	t.Helper()
	return countRows(t, db, `SELECT COUNT(*)
		   FROM cards c
		   JOIN card_state cs ON cs.card_id = c.id
		  WHERE c.user_id = ?
		    AND c.mwe_id IS NULL
		    AND cs.introduced_at IS NOT NULL
		    AND date(cs.introduced_at) = date(CURRENT_TIMESTAMP)`, userID)
}

func oldRemainingNewCards(t *testing.T, db *DB, userID int64) int {
	t.Helper()
	left := mustInt(t, db.userNewCardsPerDay, userID) - oldIntroducedToday(t, db, userID)
	if left < 0 {
		return 0
	}
	return left
}

// assertEveryStateHasItsOwner fails if any card could be missing from its
// learner's queue.
func assertEveryStateHasItsOwner(t *testing.T, db *DB, when string) {
	t.Helper()
	if n := countRows(t, db, `SELECT COUNT(*) FROM cards c LEFT JOIN card_state cs ON cs.card_id = c.id
		WHERE cs.user_id IS NOT c.user_id OR cs.lang IS NOT c.lang`); n != 0 {
		t.Fatalf("%s: %d card(s) would never come up for review", when, n)
	}
}

// comparePicks checks every deck and language against the old full sort and
// returns how many cards were compared, and how many of those with no new cards
// left for today.
func comparePicks(t *testing.T, db *DB, users, decks []int64) (cards, limited int, err error) {
	t.Helper()
	for _, user := range users {
		remaining := oldRemainingNewCards(t, db, user)
		if got := mustInt(t, db.remainingNewCardsToday, user); got != remaining {
			return 0, 0, fmt.Errorf("user %d: %d new cards left today, old query says %d", user, got, remaining)
		}
		for d := -1; d < len(decks); d++ {
			var deckID *int64
			if d >= 0 {
				deckID = &decks[d]
			}
			for _, lang := range []string{"", "FI", "ET"} {
				got, err := db.GetNextReviewCard(user, deckID, lang)
				if err != nil {
					return 0, 0, err
				}
				var gotID, wantID int64
				if got != nil {
					gotID = got.CardID
					cards++
					if remaining == 0 {
						limited++
					}
				}
				query, args := oldNextReviewCardQuery(user, deckID, lang, remaining)
				err = db.db.QueryRow(`SELECT id FROM (`+strings.Replace(query, "c.id,", "c.id AS id,", 1)+`)`, args...).Scan(&wantID)
				if err != nil && err != sql.ErrNoRows {
					return 0, 0, err
				}
				if gotID != wantID {
					return 0, 0, fmt.Errorf("user %d deck %d lang %q remaining %d: got card %d, old query gives %d", user, d, lang, remaining, gotID, wantID)
				}
			}
		}
	}
	return cards, limited, nil
}

// TestQueueWalkMatchesFullSortOnAwkwardDates repeats the comparison on states
// that ordinary play does not produce: empty and tied due times, zone suffixes,
// new cards with a due time, a daily limit of 0 (read as the default 20), and
// most words known.
func TestQueueWalkMatchesFullSortOnAwkwardDates(t *testing.T) {
	cards, limited := 0, 0
	for seed := int64(100); seed < 112; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		db := newFileTestDB(t)
		users, decks := seedRandomReviewData(t, db, rnd)
		setNewPerDay(t, db, users[0], 0)

		now := time.Now().UTC()
		dues := []any{
			nil, "", "1970-01-01 00:00:00", "1969-12-31 23:59:59", "2026-03-01", "2026-03-01 08:00:00",
			"2026-03-01 08:00:00+00:00", "2026-03-01T08:00:00Z", "2026-03-01 08:00:00.5", 0, 2461000.5,
			now.Add(-time.Hour), now.Add(48 * time.Hour), sqliteTime(now.Add(-48 * time.Hour)), "9999-12-31 00:00:00",
		}
		answers := []any{nil, nil, "", "2026-02-01 08:00:00", now.Add(-24 * time.Hour)}
		for _, id := range queryIDs(t, db, `SELECT id FROM cards`) {
			if rnd.Intn(3) > 0 {
				mustExec(t, db, `UPDATE card_state SET next_due = ?, last_answer_at = ? WHERE card_id = ?`,
					dues[rnd.Intn(len(dues))], answers[rnd.Intn(len(answers))], id)
			}
		}
		if seed%3 == 0 {
			mustExec(t, db, `INSERT OR IGNORE INTO user_known_lemmas (user_id, lang, lemma, pos, surface_norm)
				SELECT user_id, lang, lemma, pos, surface_norm FROM cards WHERE lemma <> 'talo'`)
		}
		for _, analyzed := range []bool{false, true} {
			if analyzed {
				mustExec(t, db, `ANALYZE`)
			}
			withinOneUTCDay(t, func() error {
				n, m, err := comparePicks(t, db, users, decks)
				cards, limited = cards+n, limited+m
				if err != nil {
					return fmt.Errorf("seed %d analyzed %v: %w", seed, analyzed, err)
				}
				return nil
			})
		}
	}
	if cards < 500 || limited < 100 {
		t.Fatalf("weak data: %d cards compared, %d with the daily limit reached", cards, limited)
	}
}

func queryIDs(t *testing.T, db *DB, query string, args ...any) []int64 {
	t.Helper()
	rows, err := db.db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestIntroducedTodayCountsEveryTimeFormat: this count is the daily limit. The
// app writes "2006-01-02 15:04:05" in UTC, but the Go driver writes a time.Time
// with its zone, where the local date can be a day off the UTC one.
func TestIntroducedTodayCountsEveryTimeFormat(t *testing.T) {
	db := newFileTestDB(t)
	user := createTestUser(t, db, "formats@example.test").ID
	other := createTestUser(t, db, "other@example.test").ID
	setNewPerDay(t, db, user, 1000)
	card := 0
	introduce := func(userID int64, at any) {
		card++
		id, err := db.EnsureCard(userID, "FI", fmt.Sprintf("sana%d", card), fmt.Sprintf("sana%d", card), "NOUN")
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `UPDATE card_state SET introduced_at = ? WHERE card_id = ?`, at, id)
	}
	withinOneUTCDay(t, func() error {
		mustExec(t, db, `UPDATE card_state SET introduced_at = NULL`)
		y, m, d := time.Now().UTC().Date()
		midnight := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		want := 0
		for _, moment := range []struct {
			at    time.Time
			today bool
		}{
			{midnight.Add(-time.Second), false},
			{midnight, true},
			{midnight.Add(24*time.Hour - time.Second), true},
			{midnight.Add(24 * time.Hour), false},
			{midnight.AddDate(0, 0, -40), false},
		} {
			var forms []any
			for _, hours := range []int{-12, -5, 0, 3, 14} {
				local := moment.at.In(time.FixedZone("", hours*3600))
				forms = append(forms, local, local.Add(time.Millisecond), local.Format(time.RFC3339), local.Format("2006-01-02 15:04:05-07:00"))
			}
			julian := float64(moment.at.Unix())/86400 + 2440587.5 + 0.1/86400
			forms = append(forms, sqliteTime(moment.at), moment.at.Format("2006-01-02T15:04:05"), moment.at.Format("2006-01-02 15:04"), julian)
			for _, form := range forms {
				introduce(user, form)
				introduce(other, form)
				if moment.today {
					want++
				}
			}
		}
		for _, junk := range []any{"", "not a time", 0, -1} {
			introduce(user, junk)
		}
		old := oldIntroducedToday(t, db, user)
		got := 1000 - mustInt(t, db.remainingNewCardsToday, user)
		if got != old || got != want {
			return fmt.Errorf("%d cards introduced today, old query says %d, want %d", got, old, want)
		}
		return nil
	})
}

// TestQueueQueriesStopEarly guards the speed without timing anything: no sort,
// and only this learner's rows, in the queries really sent, whatever SQLite
// knows about the data.
func TestQueueQueriesStopEarly(t *testing.T) {
	rec := &recorder{dsn: filepath.Join(t.TempDir(), "review.db") + "?_foreign_keys=on"}
	raw := sql.OpenDB(rec)
	t.Cleanup(func() { raw.Close() })
	db := &DB{db: raw}
	if err := db.initSchema(); err != nil {
		t.Fatal(err)
	}
	users, decks := seedRandomReviewData(t, db, rand.New(rand.NewSource(7)))
	// One card introduced today, on either side of midnight, uses up a limit of 1.
	for i, at := range []string{"now", "+1 day"} {
		mustExec(t, db, `UPDATE card_state SET introduced_at = datetime('now', ?)
			WHERE card_id = (SELECT id FROM cards WHERE user_id = ? AND mwe_id IS NULL ORDER BY id LIMIT 1 OFFSET ?)`, at, users[0], i)
	}

	problem := func(q recordedQuery) string {
		plan := queryPlan(t, db, q)
		walk := -1 // the step that the walk of the learner's index belongs to
		for _, s := range plan {
			switch {
			case strings.HasPrefix(s.detail, "SEARCH cs USING COVERING INDEX idx_card_state_queue (user_id=?"),
				strings.HasPrefix(s.detail, "SEARCH cs USING INDEX idx_card_state_user_introduced (user_id=?"),
				strings.HasPrefix(s.detail, "SEARCH cs USING COVERING INDEX idx_card_state_user_introduced (user_id=?"):
				walk = s.parent
			case strings.HasPrefix(s.detail+" ", "SCAN c "), strings.HasPrefix(s.detail, "SCAN cs"):
				return "reads every learner's cards: " + s.detail
			}
		}
		if walk < 0 {
			return "does not use the learner's index"
		}
		for _, s := range plan {
			if s.parent == walk && strings.Contains(s.detail, "TEMP B-TREE") {
				return "sorts the queue: " + s.detail
			}
		}
		return ""
	}
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			mustExec(t, db, `ANALYZE`)
		}
		for _, limit := range []int{1, 1000} {
			setNewPerDay(t, db, users[0], limit)
			for _, deck := range []*int64{nil, &decks[0]} {
				for _, lang := range []string{"", "FI"} {
					rec.queries = nil
					if _, err := db.GetNextReviewCard(users[0], deck, lang); err != nil {
						t.Fatal(err)
					}
					if _, err := db.GetReviewCardAfter(users[0], deck, lang, 1); err != nil {
						t.Fatal(err)
					}
					seen := 0
					for _, q := range rec.queries {
						if !strings.Contains(q.sql, "card_state cs") {
							continue
						}
						seen++
						if p := problem(q); p != "" {
							t.Errorf("analyzed %v limit %d deck %v lang %q: %s", analyzed, limit, deck != nil, lang, p)
						}
					}
					if seen != 4 {
						t.Fatalf("saw %d card_state queries, want the daily count and the pick, twice", seen)
					}
					remaining := mustInt(t, db.remainingNewCardsToday, users[0])
					if (remaining == 0) != (limit == 1) {
						t.Fatalf("limit %d leaves %d new cards", limit, remaining)
					}
					oldSQL, oldArgs := oldNextReviewCardQuery(users[0], deck, lang, remaining)
					if problem(recordedQuery{oldSQL, oldArgs}) == "" {
						t.Fatal("the plan check accepts the old query, so it proves nothing")
					}
				}
			}
		}
	}
}

// TestEveryWriterFillsTheQueueOwner goes through each way a card_state row is
// made, including raw SQL from tools and a trigger that has gone missing.
func TestEveryWriterFillsTheQueueOwner(t *testing.T) {
	db := newFileTestDB(t)
	owner := createTestUser(t, db, "owner@example.test").ID
	learner := createTestUser(t, db, "learner@example.test").ID

	deck := createSingleTokenDeck(t, db, owner, "FI", "Kissat.", "kissat", "kissa", "NOUN")
	assertEveryStateHasItsOwner(t, db, "saving a deck")
	mustExec(t, db, `UPDATE decks SET is_public = 1 WHERE id = ?`, deck)
	if err := db.SubscribeUserToPublicDeck(learner, deck); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM card_state WHERE user_id = ?`, learner); n == 0 {
		t.Fatal("subscribing made no cards")
	}
	assertEveryStateHasItsOwner(t, db, "subscribing to a public deck")
	if _, err := db.EnsureCard(learner, "ET", "koerad", "koer", "NOUN"); err != nil {
		t.Fatal(err)
	}
	assertEveryStateHasItsOwner(t, db, "adding one card")

	mustExec(t, db, `INSERT INTO cards (user_id, lang, surface_norm, lemma, pos) VALUES (?, 'ET', 'majad', 'maja', 'NOUN')`, learner)
	assertEveryStateHasItsOwner(t, db, "raw card insert")

	// The inserts name the owner themselves too, so they do not need the trigger.
	mustExec(t, db, `DROP TRIGGER cards_seed_card_state`)
	createSingleTokenDeck(t, db, owner, "FI", "Koiran.", "koiran", "koira", "NOUN")
	second := createSingleTokenDeck(t, db, owner, "FI", "Talossa.", "talossa", "talo", "NOUN")
	assertEveryStateHasItsOwner(t, db, "saving a deck without the trigger")
	mustExec(t, db, `UPDATE decks SET is_public = 1 WHERE id = ?`, second)
	if err := db.SubscribeUserToPublicDeck(learner, second); err != nil {
		t.Fatal(err)
	}
	assertEveryStateHasItsOwner(t, db, "subscribing without the trigger")

	// Rows that something else put in without an owner are filled at the next start.
	mustExec(t, db, `DELETE FROM card_state`)
	mustExec(t, db, `INSERT INTO card_state (card_id) SELECT id FROM cards`)
	if err := db.initSchema(); err != nil {
		t.Fatal(err)
	}
	assertEveryStateHasItsOwner(t, db, "states added by hand")
}

// TestCutShortUpgradeIsFinishedAtTheNextStart undoes the upgrade one step at a
// time, lets an older server add and answer cards on what is left, and opens the
// file again. After six steps it is a database that never had the upgrade, after
// seven also one whose cards table was just rebuilt, which drops the trigger.
func TestCutShortUpgradeIsFinishedAtTheNextStart(t *testing.T) {
	undo := []string{
		`DROP INDEX idx_card_state_user_introduced`,
		`DROP INDEX idx_card_state_queue`,
		`UPDATE card_state SET user_id = NULL, lang = NULL`,
		`DROP TRIGGER cards_seed_card_state;
		 CREATE TRIGGER cards_seed_card_state AFTER INSERT ON cards
		 BEGIN
			INSERT OR IGNORE INTO card_state (card_id, fsrs_json, next_due, last_answer_at)
			VALUES (new.id, NULL, NULL, NULL);
		 END`,
		`ALTER TABLE card_state DROP COLUMN lang`,
		`ALTER TABLE card_state DROP COLUMN user_id`,
		`DROP TRIGGER cards_seed_card_state`,
	}
	for steps := 0; steps <= len(undo); steps++ {
		path := filepath.Join(t.TempDir(), "review.db")
		db, err := NewDB(path)
		if err != nil {
			t.Fatal(err)
		}
		users, decks := seedRandomReviewData(t, db, rand.New(rand.NewSource(int64(steps)+40)))
		for _, stmt := range undo[:steps] {
			mustExec(t, db, stmt)
		}
		// What the server before this change does for a saved word and an answer.
		mustExec(t, db, `INSERT INTO cards (user_id, lang, surface_norm, lemma, pos) VALUES (?, 'FI', 'uusi', 'uusi', 'ADJ')`, users[0])
		mustExec(t, db, `INSERT OR IGNORE INTO card_state (card_id, fsrs_json, next_due, last_answer_at) SELECT MAX(id), NULL, NULL, NULL FROM cards`)
		mustExec(t, db, `UPDATE card_state SET fsrs_json = '{}', next_due = '2026-01-01 00:00:00', last_answer_at = '2025-12-31 00:00:00', introduced_at = COALESCE(introduced_at, '2025-12-31 00:00:00')
			WHERE card_id = (SELECT MIN(id) FROM cards)`)
		before := countRows(t, db, `SELECT COUNT(*) FROM card_state`)
		db.Close()

		for _, start := range []string{"first start", "second start"} {
			when := fmt.Sprintf("%d steps undone, %s", steps, start)
			db, err = NewDB(path)
			if err != nil {
				t.Fatalf("%s: %v", when, err)
			}
			assertEveryStateHasItsOwner(t, db, when)
			if after := countRows(t, db, `SELECT COUNT(*) FROM card_state`); after != before {
				t.Fatalf("%s: %d card states, had %d", when, after, before)
			}
			if n := countRows(t, db, `SELECT COUNT(*) FROM sqlite_master
				WHERE name IN ('idx_card_state_queue', 'idx_card_state_user_introduced')
				   OR (name = 'cards_seed_card_state' AND sql LIKE '%new.user_id, new.lang%')`); n != 3 {
				t.Fatalf("%s: upgrade not finished, %d of 3 parts exist", when, n)
			}
			withinOneUTCDay(t, func() error {
				_, _, err := comparePicks(t, db, users, decks)
				return err
			})
			db.Close()
		}
	}
}

// TestOldestDatabaseGetsQueueOwners opens a file from before cards had a
// language or a surface, so both rebuilds of cards and card_state run first.
func TestOldestDatabaseGetsQueueOwners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT, email TEXT UNIQUE,
		   email_verified INTEGER DEFAULT 0, settings_json TEXT DEFAULT '{}')`,
		`CREATE TABLE cards (id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL,
		   lemma TEXT NOT NULL, pos TEXT NOT NULL, mwe_id INTEGER, UNIQUE(user_id, lemma, pos, mwe_id))`,
		`CREATE TABLE card_state (card_id INTEGER PRIMARY KEY, fsrs_json TEXT, next_due DATETIME, last_answer_at DATETIME)`,
		`INSERT INTO users (id, email) VALUES (1, 'a@example.test'), (2, 'b@example.test')`,
		`INSERT INTO cards (id, user_id, lemma, pos) VALUES (1, 1, 'kissa', 'NOUN'), (2, 2, 'talo', 'NOUN'), (3, 2, 'koira', 'NOUN')`,
		// Card 3 has no state row at all: the start-up backfill must add it.
		`INSERT INTO card_state (card_id, next_due, last_answer_at) VALUES
		   (1, '2026-01-01 00:00:00', '2025-12-31 00:00:00'), (2, '2026-01-01 00:00:00', '2025-12-31 00:00:00')`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("%q: %v", stmt, err)
		}
	}
	raw.Close()

	for _, start := range []string{"first start", "second start"} {
		db, err := NewDB(path)
		if err != nil {
			t.Fatalf("%s: %v", start, err)
		}
		assertEveryStateHasItsOwner(t, db, start)
		for user, want := range map[int64]int64{1: 1, 2: 3} {
			card, err := db.GetNextReviewCard(user, nil, "FI")
			if err != nil || card == nil || card.CardID != want {
				t.Errorf("%s: user %d gets %+v (%v), want card %d", start, user, card, err, want)
			}
		}
		db.Close()
	}
}

// TestQueueNeverShowsAnotherLearnersCard: the copy decides where to look, but
// whose card it is still comes from the card itself.
func TestQueueNeverShowsAnotherLearnersCard(t *testing.T) {
	db := newFileTestDB(t)
	owner := createTestUser(t, db, "owner@example.test").ID
	other := createTestUser(t, db, "other@example.test").ID
	id, err := db.EnsureCard(owner, "FI", "kissat", "kissa", "NOUN")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE card_state SET user_id = ?, introduced_at = CURRENT_TIMESTAMP WHERE card_id = ?`, other, id)
	if card, err := db.GetNextReviewCard(other, nil, ""); err != nil || card != nil {
		t.Fatalf("got %+v (%v), want no card", card, err)
	}
	if left, all := mustInt(t, db.remainingNewCardsToday, other), mustInt(t, db.userNewCardsPerDay, other); left != all {
		t.Fatalf("%d of %d new cards left: another learner's card was counted", left, all)
	}
}
