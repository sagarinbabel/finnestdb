package store

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// historyPlan returns SQLite's plan for the query ListUserParseSessions runs.
func historyPlan(t *testing.T, db *DB) []string {
	t.Helper()
	rows, err := db.db.Query(`EXPLAIN QUERY PLAN `+listUserParseSessionsQuery, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan
}

// assertHistoryCountsUseIndexes fails if counting one saved text's decks (d)
// or corrections (pf) reads more than that text's own rows.
func assertHistoryCountsUseIndexes(t *testing.T, db *DB) {
	t.Helper()
	plan := historyPlan(t, db)
	for _, table := range []string{"d", "pf"} {
		found := false
		for _, step := range plan {
			found = found || strings.HasPrefix(step, "SEARCH "+table+" ") &&
				strings.Contains(step, "parse_session_id=?") && strings.Contains(step, "user_id=?")
		}
		if !found {
			t.Errorf("the count over %q has no index on both columns; the History page would read every "+
				"user's rows once per saved text\nplan:\n%s", table, strings.Join(plan, "\n"))
		}
	}
}

func dropHistoryIndexes(t *testing.T, db *DB) {
	t.Helper()
	for _, index := range []string{"idx_decks_parse_session_user", "idx_parse_feedback_session_user"} {
		if _, err := db.db.Exec(`DROP INDEX ` + index); err != nil {
			t.Fatal(err)
		}
	}
}

// The History page lists up to 200 saved texts and counts decks and corrections
// for each. A count that scans its table makes the page slower with every deck
// and correction anyone saves, for every user.
func TestHistoryCountsUseIndexes(t *testing.T) {
	assertHistoryCountsUseIndexes(t, invariantTestDB(t))
}

// decks.parse_session_id was added to existing databases later, so the index on
// it has to be created after that column. Otherwise an old database would not
// open at all.
func TestHistoryIndexesOnDatabaseWithoutParseSessionColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	dropHistoryIndexes(t, db)
	if _, err := db.db.Exec(`ALTER TABLE decks DROP COLUMN parse_session_id`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db, err = NewDB(path)
	if err != nil {
		t.Fatalf("open a database from before decks.parse_session_id: %v", err)
	}
	defer db.Close()
	assertHistoryCountsUseIndexes(t, db)
}

// Each count covers one user's rows for one saved text. Rows of other users
// must not leak in, even where they point at the same saved text: the indexes
// lead with the text, so those rows sit right next to the counted ones.
func TestHistoryCountsWithSeveralOwners(t *testing.T) {
	db := invariantTestDB(t)
	anna := createTestUser(t, db, "anna@example.com")
	bert := createTestUser(t, db, "bert@example.com")

	session := func(u *User) int64 {
		t.Helper()
		id, err := db.CreateParseSession(&u.ID, "FI", ParserCustom, "Koira juoksi.", 2, 2)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	annaBusy, annaEmpty, bertBusy := session(anna), session(anna), session(bert)

	// Written directly: SetDeckParseSession refuses another user's text, but
	// the count must not rely on that.
	add := func(u *User, sessionID any, decks, corrections int) {
		t.Helper()
		for i := 0; i < decks; i++ {
			if _, err := db.db.Exec(
				`INSERT INTO decks (user_id, title, lang, parse_session_id) VALUES (?, 'Deck', 'FI', ?)`,
				u.ID, sessionID); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < corrections; i++ {
			if _, err := db.CreateParseFeedback(ParseFeedback{
				ParseSessionID: sessionID.(int64), UserID: u.ID, Lang: "FI", Parser: ParserCustom,
				Surface: "koira", ProposedLemma: "koira", ProposedPOS: "NOUN",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(anna, annaBusy, 2, 3)
	add(bert, annaBusy, 4, 1)
	add(bert, bertBusy, 1, 2)
	add(anna, nil, 5, 0) // decks that belong to no saved text

	type counts struct{ decks, corrections int }
	list := func(u *User) map[int64]counts {
		t.Helper()
		items, err := db.ListUserParseSessions(u.ID)
		if err != nil {
			t.Fatal(err)
		}
		got := map[int64]counts{}
		for _, item := range items {
			got[item.ID] = counts{item.DeckCount, item.FeedbackCount}
		}
		return got
	}
	check := func(when string) {
		t.Helper()
		if got, want := list(anna), (map[int64]counts{annaBusy: {2, 3}, annaEmpty: {0, 0}}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: anna's history = %v, want %v", when, got, want)
		}
		if got, want := list(bert), (map[int64]counts{bertBusy: {1, 2}}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: bert's history = %v, want %v", when, got, want)
		}
	}
	check("with indexes")
	dropHistoryIndexes(t, db)
	check("without indexes")
}

// GetUserDecks and FindOfficialDeckByTitle do not say which of several equal
// decks comes first; they return the oldest because they read the table in id
// order. cmd/seedcolddeck replaces the deck it finds, so an index that changed
// the order would make it replace a different one.
func TestHistoryIndexesKeepDeckOrder(t *testing.T) {
	db := invariantTestDB(t)
	u := createTestUser(t, db, "owner@example.com")
	var want []int64
	for i := int64(0); i < 3; i++ {
		// Later decks point at earlier texts, so text order is not id order.
		res, err := db.db.Exec(
			`INSERT INTO decks (user_id, title, lang, is_public, parse_session_id, created_at)
			 VALUES (?, 'Starter', 'FI', 1, ?, '2026-01-01 10:00:00')`, u.ID, 30-i)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, id)
	}

	decks, err := db.GetUserDecks(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, d := range decks {
		got = append(got, d.ID)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GetUserDecks order = %v, want %v", got, want)
	}
	found, err := db.FindOfficialDeckByTitle(u.ID, "Starter", "FI")
	if err != nil {
		t.Fatal(err)
	}
	if found != want[0] {
		t.Errorf("FindOfficialDeckByTitle = %d, want the oldest, %d", found, want[0])
	}
}
