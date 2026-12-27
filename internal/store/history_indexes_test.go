package store

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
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
	for _, index := range []string{
		"idx_decks_parse_session_user", "idx_parse_feedback_session_user", "idx_parse_sessions_user_created",
	} {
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

// The list is one user's newest texts. Reading them must not cost more because
// other users saved texts, and needs no sort.
func TestHistoryListReadsOnlyItsOwner(t *testing.T) {
	plan := historyPlan(t, invariantTestDB(t))
	found, sorted := false, false
	for _, step := range plan {
		found = found || strings.HasPrefix(step, "SEARCH ps ") && strings.Contains(step, "user_id=?")
		sorted = sorted || strings.Contains(step, "TEMP B-TREE")
	}
	if !found || sorted {
		t.Errorf("the History list searches by owner: %v, sorts: %v; want true, false\nplan:\n%s",
			found, sorted, strings.Join(plan, "\n"))
	}
}

// Texts saved in the same second come newest id first, whichever way SQLite
// finds them.
func TestHistoryListOrder(t *testing.T) {
	db := invariantTestDB(t)
	anna := createTestUser(t, db, "anna@example.com")
	bert := createTestUser(t, db, "bert@example.com")
	var ids []int64
	for _, second := range []string{"02", "01", "02", "03", "01", "02"} {
		for _, u := range []*User{anna, bert} {
			id, err := db.CreateParseSession(&u.ID, "FI", ParserCustom, "Koira juoksi.", 2, 2)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.Exec(`UPDATE parse_sessions SET created_at = ? WHERE id = ?`,
				"2026-01-01 10:00:"+second, id); err != nil {
				t.Fatal(err)
			}
			if u == anna {
				ids = append(ids, id)
			}
		}
	}
	want := []int64{ids[3], ids[5], ids[2], ids[0], ids[4], ids[1]}
	check := func(when string) {
		t.Helper()
		items, err := db.ListUserParseSessions(anna.ID)
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, item := range items {
			got = append(got, item.ID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: order = %v, want %v", when, got, want)
		}
	}
	check("with indexes")
	dropHistoryIndexes(t, db)
	check("without indexes")
}

// The preview is the first 240 characters with line breaks shown as spaces.
// Cutting before replacing must give what replacing before cutting gave, also
// where the cut falls inside a line break or next to bytes that are not text.
func TestHistoryPreviewOnAwkwardTexts(t *testing.T) {
	db := invariantTestDB(t)
	u := createTestUser(t, db, "anna@example.com")
	a := func(n int) string { return strings.Repeat("a", n) }
	texts := map[string]string{
		"empty":                       "",
		"one line break":              "\n",
		"only line breaks":            strings.Repeat("\r\n", 300),
		"exactly 240":                 a(240),
		"CR is 240th, LF is 241st":    a(239) + "\r\nb",
		"LF is 240th":                 a(238) + "\r\nb",
		"CR LF just after the cut":    a(240) + "\r\nb",
		"line break every other sign": strings.Repeat("a\n", 300),
		"two-byte letters at the cut": a(239) + "ÄÖÕäöõ",
		"two-byte letters throughout": strings.Repeat("Äiti söi õuna.\r\n", 40),
		"emoji at the cut":            a(239) + "\U0001F600\U0001F600",
		"joined emoji at the cut":     a(238) + "\U0001F469\u200D\U0001F467 b",
		"accent cut from its letter":  a(239) + "e\u0301 b",
		"invalid bytes":               "\xff\xfe a\n\xc3",
		"invalid bytes at the cut":    a(239) + "\xc3\n\xf0\x9f\r" + a(9),
		"stray tail bytes at the cut": a(239) + "\x80\x80\n\x80b",
		"NUL first":                   "\x00a\nb",
		"NUL before the cut":          a(100) + "\n\x00\n" + a(300),
		"NUL at the cut":              a(239) + "\x00\n" + a(9),
	}
	names := map[int64]string{}
	for name, text := range texts {
		id, err := db.CreateParseSession(&u.ID, "FI", ParserCustom, text, 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		names[id] = name
	}

	check := func(purged bool) {
		t.Helper()
		items, err := db.ListUserParseSessions(u.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != len(texts) {
			t.Fatalf("listed %d texts, want %d", len(items), len(texts))
		}
		for _, item := range items {
			want := "(source text purged)"
			if name := names[item.ID]; !purged && name != "empty" {
				if err := db.db.QueryRow(`
					SELECT substr(replace(replace(source_text, char(10), ' '), char(13), ' '), 1, 240)
					  FROM parse_sessions WHERE id = ?`, item.ID).Scan(&want); err != nil {
					t.Fatal(err)
				}
			}
			if item.SourcePreview != want {
				t.Errorf("%s (purged: %v): preview = %q, want %q", names[item.ID], purged, item.SourcePreview, want)
			}
		}
	}
	check(false)
	if _, err := db.PurgeParseSessionSourceText(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	check(true)
}

// A saved text can be a book. With the cut on the outside, SQLite rewrites all
// of it to show 240 characters, so this counts what replace() is given.
func TestHistoryPreviewCutsBeforeReplacing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "long.db")
	db, err := NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	u := createTestUser(t, db, "anna@example.com")
	if _, err := db.CreateParseSession(&u.ID, "FI", ParserCustom, strings.Repeat("Koira.\r\n", 10000), 1, 1); err != nil {
		t.Fatal(err)
	}
	db.Close()

	calls, longest := 0, 0
	driver := "sqlite3 counting replace " + path // a name can be registered only once per process
	sql.Register(driver, &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
		return c.RegisterFunc("replace", func(s, from, to string) string {
			calls++
			longest = max(longest, len(s))
			return strings.ReplaceAll(s, from, to)
		}, true)
	}})
	counting, err := sql.Open(driver, path)
	if err != nil {
		t.Fatal(err)
	}
	defer counting.Close()
	items, err := (&DB{db: counting}).ListUserParseSessions(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || calls == 0 {
		t.Fatalf("listed %d texts with %d calls to replace(); the test no longer measures the preview", len(items), calls)
	}
	if longest > 240 {
		t.Errorf("replace() was given %d characters for a preview of 240; cut the text before replacing", longest)
	}
}
