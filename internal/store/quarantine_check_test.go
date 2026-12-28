package store

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// suppressedCardPerCardLookup is the rule suppressedCardPredicate replaced. It
// searched the quarantined issues again for every card, which made the review
// page and the dashboard slow in step with cards x corrections. Kept as the
// reference for what counts as suppressed.
const suppressedCardPerCardLookup = `EXISTS (
	SELECT 1 FROM correction_issues ci
	 WHERE ci.status = 'quarantined'
	   AND ci.lang = c.lang
	   AND (
	         (ci.lemma <> '' AND ci.pos <> ''
	          AND ci.lemma = c.lemma
	          AND ci.pos = c.pos)
	      OR (ci.lemma = '' AND ci.pos = ''
	          AND ci.norm_surface = normalize_surface(c.surface_norm))
	       )
)`

func quarantineCheckExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// A learner must be shown exactly the cards they were shown before: a card
// wrongly kept teaches a reading an admin has pulled, a card wrongly dropped
// disappears without a trace. The words mix empty lemma and pos, letter case,
// spaces and accents, both languages, and every issue status.
func TestQuarantineCheckAgreesWithPerCardLookup(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	pick := func(from ...string) string { return from[r.Intn(len(from))] }
	word := func() string {
		return pick("koira", "Koira", "äiti", "Äiti", "õun", "Õun", "olla", "olla ", " ", "", "NOUN", "FI")
	}
	pos := func() string { return pick("NOUN", "NOUN", "VERB", "noun", "") }
	lang := func() string { return pick("FI", "FI", "ET", "fi", "") }
	status := func() string {
		return pick(IssueStatusQuarantined, IssueStatusQuarantined, IssueStatusOpen, IssueStatusFixed, IssueStatusReopened)
	}

	suppressed, kept := 0, 0
	for round := 0; round < 40; round++ {
		db := newTestDB(t)
		user := createTestUser(t, db, "learner@example.com")
		for i := 0; i < 200; i++ {
			var mwe any
			if r.Intn(10) == 0 {
				mwe = i
			}
			quarantineCheckExec(t, db.db, `INSERT OR IGNORE INTO cards (user_id, lang, surface_norm, lemma, pos, mwe_id) VALUES (?, ?, ?, ?, ?, ?)`,
				user.ID, lang(), word(), word(), pos(), mwe)
		}
		// The schema forbids NULL here. The old rule read NULL as "not
		// suppressed"; a bare IN would turn NOT NULL into a dropped card.
		quarantineCheckExec(t, db.db, `CREATE TABLE cards_with_nulls AS SELECT id, lang, surface_norm, lemma, pos FROM cards`)
		for _, column := range []string{"lang", "surface_norm", "lemma", "pos"} {
			quarantineCheckExec(t, db.db, `UPDATE cards_with_nulls SET `+column+` = NULL WHERE id % 5 = ?`, r.Intn(5))
		}

		compare := func(when string) {
			t.Helper()
			for _, table := range []string{"cards", "cards_with_nulls"} {
				rows, err := db.db.Query(`SELECT ` + suppressedCardPerCardLookup + `, ` + suppressedCardPredicate("c") + `,
					c.lang, c.surface_norm, c.lemma, c.pos FROM ` + table + ` c`)
				if err != nil {
					t.Fatal(err)
				}
				for rows.Next() {
					var want int
					var got sql.NullInt64
					var lang, surface, lemma, pos sql.NullString
					if err := rows.Scan(&want, &got, &lang, &surface, &lemma, &pos); err != nil {
						t.Fatal(err)
					}
					if !got.Valid || int(got.Int64) != want {
						t.Fatalf("round %d, %s, %s: suppressed = %v, want %d for lang=%q surface=%q lemma=%q pos=%q",
							round, when, table, got, want, lang.String, surface.String, lemma.String, pos.String)
					}
					suppressed += want
					kept += 1 - want
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				rows.Close()
			}
		}

		compare("no issues")
		// Few in some rounds and many in others, so that both a lone match and
		// overlapping ones occur.
		for i := 0; i < 1+round/2; i++ {
			lemma, tag := word(), pos()
			if r.Intn(2) == 0 {
				lemma, tag = "", ""
			}
			quarantineCheckExec(t, db.db, `INSERT OR IGNORE INTO correction_issues (lang, parser, norm_surface, lemma, pos, status) VALUES (?, ?, ?, ?, ?, ?)`,
				lang(), pick("custom", "basic"), word(), lemma, tag, status())
		}
		compare("issues reported")
		rows, err := db.db.Query(`SELECT id FROM correction_issues`)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		for _, id := range ids {
			quarantineCheckExec(t, db.db, `UPDATE correction_issues SET status = ? WHERE id = ?`, status(), id)
		}
		compare("statuses changed")
		quarantineCheckExec(t, db.db, `UPDATE correction_issues SET status = 'fixed' WHERE status = 'quarantined'`)
		compare("all fixed")
	}
	if suppressed < 1000 || kept < 1000 {
		t.Fatalf("the made-up data tests little: %d suppressed, %d kept", suppressed, kept)
	}
}

// SQLite marks a subquery it must run again for each row as CORRELATED.
func TestQuarantineCheckReadsTheListOncePerStatement(t *testing.T) {
	db := newTestDB(t)
	plan := func(rule string) string {
		rows, err := db.db.Query(`EXPLAIN QUERY PLAN SELECT COUNT(*) FROM cards c WHERE c.user_id = 1 AND NOT ` + rule)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	if old := plan(suppressedCardPerCardLookup); !strings.Contains(old, "CORRELATED") {
		t.Fatalf("the per-card lookup is no longer recognisable in a plan, so this test proves nothing:\n%s", old)
	}
	got := plan(suppressedCardPredicate("c"))
	if strings.Contains(got, "CORRELATED") {
		t.Errorf("the quarantined issues are searched again for every card:\n%s", got)
	}
	if !strings.Contains(got, "idx_correction_issues_status") {
		t.Errorf("the quarantined issues are not found by status:\n%s", got)
	}
}

// Reading the list once is not enough: written as a bare NOT (... IN ...),
// SQLite still walks the whole list for every card that is not on it, and the
// plan does not show that. So count the text comparisons themselves.
func TestQuarantineCheckWorkDoesNotGrowWithCardsTimesIssues(t *testing.T) {
	const cards = 2000
	comparisons := func(rule string, issues int) int {
		db, err := sql.Open("finnest-sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1) // the collation and the data belong to one connection
		count := 0
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Raw(func(c any) error {
			type registrar interface {
				RegisterCollation(string, func(string, string) int) error
			}
			return c.(registrar).RegisterCollation("counted", func(a, b string) int {
				count++
				return strings.Compare(a, b)
			})
		}); err != nil {
			t.Fatal(err)
		}
		conn.Close()

		quarantineCheckExec(t, db, `CREATE TABLE cards (lang TEXT NOT NULL COLLATE counted, surface_norm TEXT NOT NULL COLLATE counted,
			lemma TEXT NOT NULL COLLATE counted, pos TEXT NOT NULL COLLATE counted)`)
		quarantineCheckExec(t, db, `CREATE TABLE correction_issues (lang TEXT NOT NULL COLLATE counted, norm_surface TEXT NOT NULL COLLATE counted,
			lemma TEXT NOT NULL COLLATE counted, pos TEXT NOT NULL COLLATE counted, status TEXT NOT NULL)`)
		quarantineCheckExec(t, db, `CREATE INDEX idx_correction_issues_status ON correction_issues(status)`)
		for i := 0; i < cards; i++ {
			quarantineCheckExec(t, db, `INSERT INTO cards VALUES ('FI', ?, ?, 'NOUN')`, fmt.Sprintf("s%d", i), fmt.Sprintf("l%d", i))
		}
		for i := 0; i < issues; i++ { // half by reading, half by spelling, none of them a learner's word
			lemma, pos := fmt.Sprintf("x%d", i), "NOUN"
			if i%2 == 0 {
				lemma, pos = "", ""
			}
			quarantineCheckExec(t, db, `INSERT INTO correction_issues VALUES ('FI', ?, ?, ?, 'quarantined')`, fmt.Sprintf("x%d", i), lemma, pos)
		}
		count = 0
		var kept int
		if err := db.QueryRow(`SELECT COUNT(*) FROM cards c WHERE NOT ` + rule).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if kept != cards {
			t.Fatalf("%d of %d cards kept", kept, cards)
		}
		return count
	}
	growth := func(rule string) float64 {
		few, many := comparisons(rule, 20), comparisons(rule, 640)
		t.Logf("comparisons for %d cards: %d with 20 issues, %d with 640", cards, few, many)
		return float64(many) / float64(few)
	}
	if old := growth(suppressedCardPerCardLookup); old < 16 {
		t.Fatalf("32 times the issues cost the per-card lookup only %.1f times the work, so this test proves nothing", old)
	}
	if got := growth(suppressedCardPredicate("c")); got > 4 {
		t.Errorf("32 times the issues cost %.1f times the work", got)
	}
}
