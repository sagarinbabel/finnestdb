package store

import (
	"database/sql"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// scannedForeignKeys lists the foreign keys that are allowed to have no index
// on the child column. Deleting a parent row then scans the child table once,
// so a column belongs here only if few parent rows go per delete and the child
// table stays small. Anything keyed by sentence, card or token does not.
//
// Checked on a database with 2,000 accounts, 101,000 parse sessions and 20,000
// reports: together these cost an ordinary account delete about 0.15 s of CPU,
// and an account with 1,050 parse sessions about 1.5 s.
var scannedForeignKeys = map[string]string{
	"decks(user_id)":                      "one user per account delete",
	"parse_sessions(user_id)":             "one user per account delete",
	"parse_feedback(user_id)":             "one user per account delete",
	"parse_feedback(reviewed_by_user_id)": "one user per account delete",
	"correction_issues(quarantined_by)":   "one user per account delete",
	"correction_issues(fixed_by)":         "one user per account delete",
	"parse_feedback(correction_issue_id)": "correction_issues rows are never deleted",
	"parse_feedback(parse_session_id)":    "few sessions per account, few reports in all",
	"user_deck_subscriptions(deck_id)":    "few decks per account",
}

// unindexedForeignKeys reads every foreign key from the schema and returns the
// ones whose child lookup is a table scan.
func unindexedForeignKeys(t *testing.T, db *DB) []string {
	t.Helper()
	rows, err := db.db.Query(`
		SELECT m.name, group_concat(f."from", ', '), group_concat(f."from" || ' = 1', ' AND ')
		  FROM sqlite_master m, pragma_foreign_key_list(m.name) f
		 WHERE m.type = 'table'
		 GROUP BY m.name, f.id`)
	if err != nil {
		t.Fatal(err)
	}
	lookups := map[string]string{}
	for rows.Next() {
		var table, cols, where string
		if err := rows.Scan(&table, &cols, &where); err != nil {
			t.Fatal(err)
		}
		lookups[table+"("+cols+")"] = `SELECT 1 FROM ` + table + ` WHERE ` + where
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if len(lookups) == 0 {
		t.Fatal("no foreign keys found in the schema")
	}

	var scanned []string
	for key, lookup := range lookups {
		var id, parent, notUsed int
		var detail string
		if err := db.db.QueryRow(`EXPLAIN QUERY PLAN `+lookup).Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if !strings.HasPrefix(detail, "SEARCH") {
			scanned = append(scanned, key)
		}
	}
	sort.Strings(scanned)
	return scanned
}

// Foreign keys are enforced, so SQLite looks for children of every parent row
// it deletes. Without an index on the child column that lookup reads the whole
// child table: deleting one book-sized deck took over three minutes, and other
// learners' saves failed on the write lock meanwhile.
func TestForeignKeysOnDeletePathsAreIndexed(t *testing.T) {
	db := invariantTestDB(t)
	for _, key := range unindexedForeignKeys(t, db) {
		if _, ok := scannedForeignKeys[key]; !ok {
			t.Errorf("foreign key %s has no usable index: every deleted parent row scans the whole table. "+
				"Add an index in initSchema, or list it in scannedForeignKeys with a measured reason", key)
		}
	}

	// The check has to notice a table that does not exist yet.
	if _, err := db.db.Exec(`CREATE TABLE future_child (card_id INTEGER REFERENCES cards(id))`); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, key := range unindexedForeignKeys(t, db) {
		found = found || key == "future_child(card_id)"
	}
	if !found {
		t.Error("a new table with an unindexed foreign key was not reported")
	}
}

// dumpTables returns every row of every table. A table named in only is dumped
// with that SELECT instead.
func dumpTables(t *testing.T, db *DB, only map[string]string) map[string][]string {
	t.Helper()
	rows, err := db.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name <> 'sqlite_sequence'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()

	dump := map[string][]string{}
	for _, table := range tables {
		query, ok := only[table]
		if !ok {
			query = `SELECT * FROM ` + table
		}
		rows, err := db.db.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		dump[table] = []string{}
		for rows.Next() {
			vals := make([]sql.NullString, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			dump[table] = append(dump[table], fmt.Sprintf("%v", vals))
		}
		rows.Close()
		sort.Strings(dump[table])
	}
	return dump
}

func diffDumps(t *testing.T, what string, want, got map[string][]string) {
	t.Helper()
	for table := range want {
		if !reflect.DeepEqual(want[table], got[table]) {
			t.Errorf("%s: %s differs\nwant %v\n got %v", what, table, want[table], got[table])
		}
	}
	if len(want) != len(got) {
		t.Errorf("%s: %d tables, want %d", what, len(got), len(want))
	}
}

// seedDeleteFixture creates two accounts whose rows are tangled together: each
// studies the other's public deck, both have review history and reports in the
// same correction issue, and the leaving user reviewed the other's report.
func seedDeleteFixture(t *testing.T, db *DB) (leaving, staying *User, deckID int64) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	leaving = createTestUser(t, db, "leaving@example.com")
	staying = createTestUser(t, db, "staying@example.com")

	// "Joon" carries two lemmas at one position, and the text repeats in
	// another deck, so rows cannot be told apart by sentence text or lemma.
	text := []DeckSentenceInput{
		{Text: "Joon vett.", Tokens: []DeckTokenInput{
			{TokenIx: 0, Form: "Joon", Lemma: "joon", POS: "NOUN"},
			{TokenIx: 0, Form: "Joon", Lemma: "jooma", POS: "VERB"},
			{TokenIx: 1, Form: "vett", Lemma: "vesi", POS: "NOUN"},
		}},
		{Text: "Joon vett.", Tokens: []DeckTokenInput{
			{TokenIx: 0, Form: "Joon", Lemma: "jooma", POS: "VERB"},
		}},
		{Text: "No tokens here."},
	}
	decks := map[int64][]int64{}
	for _, u := range []*User{leaving, staying, leaving} {
		id, err := db.CreateDeckWithSentences(u.ID, "Deck", "ET", text)
		must(err)
		must(db.SetDeckIsPublic(id, true))
		decks[u.ID] = append(decks[u.ID], id)
	}
	deckID = decks[leaving.ID][0]
	must(db.SubscribeUserToPublicDeck(staying.ID, deckID))
	must(db.SubscribeUserToPublicDeck(staying.ID, decks[leaving.ID][1]))
	must(db.SubscribeUserToPublicDeck(leaving.ID, decks[staying.ID][0]))

	var feedback []int64
	for _, u := range []*User{leaving, staying} {
		cardID, err := db.EnsureCard(u.ID, "ET", "vett", "vesi", "NOUN")
		must(err)
		must(db.RecordReviewAnswer(u.ID, cardID, RatingGood))
		must(db.RecordReviewAnswer(u.ID, cardID, RatingAgain))
		must(db.MarkLemmaKnown(u.ID, "ET", "maja", "NOUN"))
		must(db.CreateSession(u.ID, "hash-"+u.Email, time.Now().Add(time.Hour)))
		session, err := db.CreateParseSession(&u.ID, "ET", ParserCustom, "Joon vett.", 2, 2)
		must(err)
		id, err := db.CreateParseFeedback(ParseFeedback{
			ParseSessionID: session, UserID: u.ID, Lang: "ET", Parser: ParserCustom,
			Surface: "Joon", ProposedLemma: "jooma", ProposedPOS: "VERB",
		})
		must(err)
		feedback = append(feedback, id)
	}
	must(db.ReviewParseFeedback(feedback[1], leaving.ID, "rejected", "", nil))
	return leaving, staying, deckID
}

// The indexes must only make deletes faster. Run each delete, compare what is
// left with exactly the rows that should be left, and with what the same
// delete leaves on a copy without the indexes.
func TestDeletesLeaveTheSameRowsWithAndWithoutIndexes(t *testing.T) {
	without := func(where string, tables ...string) map[string]string {
		m := map[string]string{}
		for _, table := range tables {
			m[table] = fmt.Sprintf(`SELECT * FROM %s WHERE NOT (%s)`, table, where)
		}
		return m
	}

	for _, tc := range []struct {
		name string
		run  func(db *DB, leaving *User, deckID int64) error
		// left selects, before the delete, the rows that must survive it.
		// A table that is not listed must not change at all.
		left func(leaving *User, deckID int64) map[string]string
	}{
		{
			name: "deck",
			run:  func(db *DB, leaving *User, deckID int64) error { return db.DeleteDeck(leaving.ID, deckID) },
			left: func(_ *User, deckID int64) map[string]string {
				m := without(fmt.Sprintf(`deck_id = %d`, deckID), "sentences", "occurrence", "user_deck_subscriptions")
				m["decks"] = fmt.Sprintf(`SELECT * FROM decks WHERE id <> %d`, deckID)
				return m
			},
		},
		{
			name: "user",
			run:  func(db *DB, leaving *User, _ int64) error { return db.DeleteUserCascade(leaving.ID) },
			left: func(leaving *User, _ int64) map[string]string {
				id := leaving.ID
				ownDecks := fmt.Sprintf(`deck_id IN (SELECT id FROM decks WHERE user_id = %d)`, id)
				m := without(fmt.Sprintf(`user_id = %d`, id), "decks", "cards", "review_log",
					"user_known_lemmas", "user_ignored_lemmas", "user_sessions", "parse_sessions")
				for table, query := range without(ownDecks, "sentences", "occurrence") {
					m[table] = query
				}
				m["user_deck_subscriptions"] = fmt.Sprintf(
					`SELECT * FROM user_deck_subscriptions WHERE user_id <> %d AND NOT (%s)`, id, ownDecks)
				m["card_state"] = fmt.Sprintf(
					`SELECT * FROM card_state WHERE card_id NOT IN (SELECT id FROM cards WHERE user_id = %d)`, id)
				m["users"] = fmt.Sprintf(`SELECT * FROM users WHERE id <> %d`, id)
				return m
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := invariantTestDB(t)
			leaving, _, deckID := seedDeleteFixture(t, db)

			// The same database without the indexes: how deletes ran before.
			plainPath := t.TempDir() + "/plain.db"
			if _, err := db.db.Exec(`VACUUM INTO ?`, plainPath); err != nil {
				t.Fatal(err)
			}
			plain, err := NewDB(plainPath)
			if err != nil {
				t.Fatal(err)
			}
			defer plain.Close()
			for _, index := range []string{"idx_occurrence_sentence", "idx_sentences_deck", "idx_review_log_card"} {
				if _, err := plain.db.Exec(`DROP INDEX ` + index); err != nil {
					t.Fatal(err)
				}
			}
			before := dumpTables(t, db, nil)
			diffDumps(t, "copy before the delete", before, dumpTables(t, plain, nil))

			want := dumpTables(t, db, tc.left(leaving, deckID))
			for _, d := range []*DB{db, plain} {
				if err := tc.run(d, leaving, deckID); err != nil {
					t.Fatal(err)
				}
			}
			got := dumpTables(t, db, nil)
			diffDumps(t, "with and without indexes", dumpTables(t, plain, nil), got)

			if tc.name == "user" {
				// These two tables are edited as well as trimmed: the shared
				// issue is recounted and the reviewer's name is cleared.
				// TestDeleteUserCascadeIsComplete covers the values.
				for _, table := range []string{"parse_feedback", "correction_issues"} {
					if len(got[table]) != 1 {
						t.Errorf("%s: %d row(s) left, want the other user's 1", table, len(got[table]))
					}
					delete(want, table)
					delete(got, table)
				}
			}
			diffDumps(t, "rows left after the delete", want, got)
			if reflect.DeepEqual(before["occurrence"], got["occurrence"]) {
				t.Error("the delete removed no occurrences; the fixture is not testing anything")
			}

			var broken int
			if err := db.db.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&broken); err != nil {
				t.Fatal(err)
			}
			if broken != 0 {
				t.Errorf("%d row(s) point at a deleted parent", broken)
			}
		})
	}

	t.Run("someone else's deck", func(t *testing.T) {
		db := invariantTestDB(t)
		_, staying, deckID := seedDeleteFixture(t, db)
		before := dumpTables(t, db, nil)
		if err := db.DeleteDeck(staying.ID, deckID); err != sql.ErrNoRows {
			t.Fatalf("DeleteDeck by a non-owner: err=%v, want sql.ErrNoRows", err)
		}
		diffDumps(t, "refused delete", before, dumpTables(t, db, nil))
	})
}
