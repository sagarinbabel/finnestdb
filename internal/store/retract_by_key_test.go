package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// A retraction addresses the rows it deletes by primary key. The rule it has to
// honour is still "every custom_overrides row stamped with this report", so each
// test here states that rule directly instead of repeating the key: a key spelled
// differently from the one acceptance wrote would leave a wrong correction live.

// dictionaryRows dumps forms and lemmas, minus the override rows stamped with
// report `without` (0 leaves nothing out).
func dictionaryRows(t *testing.T, db *DB, without int64) string {
	t.Helper()
	rows, err := db.db.Query(
		`SELECT 'form ' || quote(form) || quote(lang) || quote(lemma) || quote(pos) || quote(source) ||
		        quote(source_priority) || quote(parse_feedback_id) || quote(feats)
		   FROM forms WHERE NOT (source = ?1 AND COALESCE(parse_feedback_id, 0) = ?2)
		 UNION ALL
		 SELECT 'lemma ' || quote(lemma) || quote(pos) || quote(lang) || quote(source) ||
		        quote(source_priority) || quote(parse_feedback_id) || quote(gloss)
		   FROM lemmas WHERE NOT (source = ?1 AND COALESCE(parse_feedback_id, 0) = ?2)
		 ORDER BY 1`, SourceCustomOverrides, without)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		out.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func seedRetractDictionary(t *testing.T, db *DB) (userID int64) {
	t.Helper()
	for _, w := range [][3]string{
		{"talossa", "talo", "FI"}, {"talo", "talo", "FI"}, {"öissä", "yö", "FI"},
		{"majas", "maja", "ET"}, {"õunad", "õun", "ET"},
	} {
		if err := db.InsertFormForTest(w[0], w[1], "NOUN", w[2]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.Exec(
			`INSERT OR IGNORE INTO lemmas (lemma, pos, gloss, lang) VALUES (?, 'NOUN', 'imported gloss', ?)`,
			w[1], w[2]); err != nil {
			t.Fatal(err)
		}
	}
	u, err := db.CreateUser("retract@example.test", "hash")
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

type retractCase struct {
	name, lang, surface, lemma string
	flagOnly                   bool
}

func acceptForRetract(t *testing.T, db *DB, userID int64, c retractCase, snapshot bool) int64 {
	t.Helper()
	psID, err := db.CreateParseSession(&userID, c.lang, ParserCustom, "x", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	pos := "NOUN"
	if c.flagOnly {
		pos = ""
	}
	id, err := db.CreateParseFeedback(ParseFeedback{
		ParseSessionID: psID, UserID: userID, Lang: c.lang, Parser: ParserCustom,
		Surface: c.surface, ProposedLemma: c.lemma, ProposedPOS: pos, FlagOnly: c.flagOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReviewParseFeedback(id, userID, FeedbackStatusAccepted, "ok", nil); err != nil {
		t.Fatal(err)
	}
	if !snapshot { // a correction accepted before the snapshot table existed
		if _, err := db.db.Exec(
			`DELETE FROM parse_feedback_override_backup WHERE parse_feedback_id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestRetractRemovesEveryRowTheAcceptanceStamped(t *testing.T) {
	cases := []retractCase{
		{"flag only", "FI", "Talossa", "", true},
		{"new word", "FI", "koiruus", "koiruus", false},
		{"new word", "ET", "koerus", "koerus", false},
		{"new form of an existing word", "FI", "talossakin", "talo", false},
		{"existing word", "FI", "talossa", "talo", false},
		{"existing word", "ET", "majas", "maja", false},
		{"existing word in capitals", "FI", "ÖISSÄ", "yö", false},
		{"existing word in capitals", "ET", "ÕUNAD", "õun", false},
		{"capitals SQL lower() misses", "FI", "ÄÖÅŠŽ", "Äöåšž", false},
		{"capitals SQL lower() misses", "ET", "ÕÄÖÜŠŽ", "Õäöüšž", false},
		{"spaces around and inside", "FI", "  Öinen Juna ", " öinen juna ", false},
		{"whitespace SQL trim() misses", "ET", "\tÜks\u00a0\n", "\u00a0üks\t", false},
	}
	for _, snapshot := range []bool{true, false} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("%s %s snapshot=%v", c.lang, c.name, snapshot), func(t *testing.T) {
				db := invariantTestDB(t)
				userID := seedRetractDictionary(t, db)
				before := dictionaryRows(t, db, 0)
				id := acceptForRetract(t, db, userID, c, snapshot)
				if changed := dictionaryRows(t, db, 0) != before; changed == c.flagOnly {
					t.Fatalf("acceptance changed the dictionary = %v, flag only = %v", changed, c.flagOnly)
				}
				// With a snapshot everything goes back; without one the stamped
				// rows go and nothing else does.
				want := before
				if !snapshot {
					want = dictionaryRows(t, db, id)
				}
				if _, err := db.RetractParseFeedbackOverride(id, userID, FeedbackStatusRejected, "undo"); err != nil {
					t.Fatal(err)
				}
				if got := dictionaryRows(t, db, 0); got != want {
					t.Errorf("dictionary after retraction:\n%swant:\n%s", got, want)
				}
			})
		}
	}
}

// Two reports made the same correction, so the newer one owns the rows. Taking
// back the older must not remove what the newer still stands for.
func TestRetractLeavesRowsAnotherReportOwns(t *testing.T) {
	db := invariantTestDB(t)
	userID := seedRetractDictionary(t, db)
	before := dictionaryRows(t, db, 0)
	c := retractCase{lang: "ET", surface: "Ööbik", lemma: "ööbik"}
	older := acceptForRetract(t, db, userID, c, false)
	newer := acceptForRetract(t, db, userID, c, false)

	owned := dictionaryRows(t, db, 0)
	if _, err := db.RetractParseFeedbackOverride(older, userID, FeedbackStatusRejected, ""); err != nil {
		t.Fatal(err)
	}
	if got := dictionaryRows(t, db, 0); got != owned {
		t.Errorf("retracting the older report changed rows the newer one owns:\n%swant:\n%s", got, owned)
	}
	if _, err := db.RetractParseFeedbackOverride(newer, userID, FeedbackStatusRejected, ""); err != nil {
		t.Fatal(err)
	}
	if got := dictionaryRows(t, db, 0); got != before {
		t.Errorf("dictionary after both retractions:\n%swant:\n%s", got, before)
	}
}

// recordingConnector opens sqlite3 connections that log the statements they were
// given. sql.OpenDB takes it directly: sql.Register would panic on the second run
// of a test in one process (go test -count=2), because names stay registered.
type recordingConnector struct {
	sqlite3.SQLiteDriver
	dsn string
	log *[]string
}

type recordingConn struct {
	*sqlite3.SQLiteConn
	log *[]string
}

func (c *recordingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.SQLiteDriver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &recordingConn{conn.(*sqlite3.SQLiteConn), c.log}, nil
}

func (c *recordingConnector) Driver() driver.Driver { return &c.SQLiteDriver }

func (c *recordingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	*c.log = append(*c.log, query)
	return c.SQLiteConn.ExecContext(ctx, query, args)
}

func (c *recordingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	*c.log = append(*c.log, query)
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

// Retraction holds SQLite's only write lock, so reading the whole dictionary in
// it (33 million forms in the real one) stalls every learner's save. Check the
// plan of each statement it really runs.
func TestRetractNeverScansTheDictionary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plans.db")
	db, err := NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	userID := seedRetractDictionary(t, db)

	var statements []string
	recorded := sql.OpenDB(&recordingConnector{dsn: path + "?_busy_timeout=5000&_foreign_keys=on", log: &statements})
	defer recorded.Close()

	for _, c := range []retractCase{
		{"flag only", "FI", "Talossa", "", true},
		{"new word", "FI", "koiruus", "koiruus", false},
		{"existing word", "FI", "talossa", "talo", false},
	} {
		for _, snapshot := range []bool{true, false} {
			id := acceptForRetract(t, db, userID, c, snapshot)
			statements = nil
			if _, err := (&DB{db: recorded}).RetractParseFeedbackOverride(id, userID, FeedbackStatusRejected, ""); err != nil {
				t.Fatal(err)
			}
			if len(statements) == 0 {
				t.Fatal("no statements recorded")
			}
			for _, statement := range statements {
				for _, step := range queryPlan(t, db, statement) {
					if strings.HasPrefix(step, "SCAN forms") || strings.HasPrefix(step, "SCAN lemmas") {
						t.Errorf("%s, snapshot=%v: %s in\n%s", c.name, snapshot, step, statement)
					}
				}
			}
		}
	}
}

func queryPlan(t *testing.T, db *DB, statement string) []string {
	t.Helper()
	// Unbound parameters read as NULL, which does not change the plan here.
	conn, err := db.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	args := make([]any, strings.Count(statement, "?"))
	rows, err := conn.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+statement, args...)
	if err != nil {
		t.Fatalf("explain %s: %v", statement, err)
	}
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
	}
	return steps
}
