package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// The next review card finds "decks I own or subscribe to" through an index on
// decks(user_id). These tests hold the two things that could be lost: the card
// must stay the one the earlier OR/EXISTS condition gave, and picking it must
// not read every learner's decks again.

// byOwnerOldCondition is the condition the IN list replaced. It takes the user
// twice.
const byOwnerOldCondition = `(d.user_id = ? OR EXISTS (
	SELECT 1 FROM user_deck_subscriptions s WHERE s.user_id = ? AND s.deck_id = d.id))`

func byOwnerExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// byOwnerDeck stores a deck that uses each word up to three times.
func byOwnerDeck(t *testing.T, db *DB, rng *rand.Rand, userID int64, title, lang, createdAt string, public bool, words []string) int64 {
	t.Helper()
	id, err := db.CreateDeckWithSentences(userID, title, lang, nil)
	if err != nil {
		t.Fatal(err)
	}
	byOwnerExec(t, db, `UPDATE decks SET is_public = ?, created_at = ? WHERE id = ?`, public, createdAt, id)
	for _, word := range words {
		for n := rng.Intn(4); n > 0; n-- {
			byOwnerExec(t, db, `INSERT INTO sentences (deck_id, text, lang) VALUES (?, ?, ?)`,
				id, fmt.Sprintf("%s in deck %d, %d left", word, id, n), lang)
			byOwnerExec(t, db, `INSERT INTO occurrence (deck_id, sentence_id, token_ix, surface, lemma, pos)
				SELECT ?, MAX(id), 0, ?, ?, 'NOUN' FROM sentences`, id, strings.ToUpper(word[:1])+word[1:], word)
		}
	}
	return id
}

// byOwnerWant fills in the parts of a card that come from decks, using the
// earlier condition.
func byOwnerWant(t *testing.T, db *DB, userID int64, deckID *int64, cardID int64) *ReviewCard {
	t.Helper()
	want := &ReviewCard{CardID: cardID}
	if err := db.db.QueryRow(`SELECT lang, surface_norm, lemma, pos FROM cards WHERE id = ?`, cardID).
		Scan(&want.Lang, &want.Surface, &want.Lemma, &want.POS); err != nil {
		t.Fatal(err)
	}
	from := ` FROM occurrence o
		JOIN decks d ON d.id = o.deck_id
		JOIN sentences s ON s.id = o.sentence_id
		WHERE ` + byOwnerOldCondition + ` AND d.lang = ? AND o.lemma = ? AND o.pos = ?
		  AND ` + occurrenceSurfaceNormExpr("o") + ` = ?`
	args := []any{userID, userID, want.Lang, want.Lemma, want.POS, want.Surface}
	oneDeck, oneArgs := "", args
	if deckID != nil {
		oneDeck, oneArgs = ` AND o.deck_id = ?`, append(append([]any{}, args...), *deckID)
	}
	for query, into := range map[string]*string{
		`SELECT s.text` + from + oneDeck + ` ORDER BY s.id LIMIT 1`:                          &want.SentenceText,
		`SELECT d.title` + from + oneDeck + ` ORDER BY d.created_at DESC, d.id DESC LIMIT 1`: &want.SourceDeck,
	} {
		if err := db.db.QueryRow(query, oneArgs...).Scan(into); err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
	}
	rows, err := db.db.Query(`SELECT d.title, COUNT(*)`+from+`
		GROUP BY d.id, d.title ORDER BY d.created_at DESC, d.id DESC`, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var title, count string
		if err := rows.Scan(&title, &count); err != nil {
			t.Fatal(err)
		}
		want.DeckCounts = append(want.DeckCounts, [2]string{title, count})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return want
}

// byOwnerQueue lists the waiting cards in the order they must be shown.
func byOwnerQueue(t *testing.T, db *DB, userID int64, deckID *int64, lang string) []int64 {
	t.Helper()
	rows, err := db.db.Query(`SELECT c.id FROM cards c JOIN card_state cs ON cs.card_id = c.id
		WHERE c.user_id = ?1 AND (?2 = '' OR c.lang = ?2)
		  AND (?3 IS NULL OR EXISTS (SELECT 1 FROM occurrence o JOIN decks d ON d.id = o.deck_id
		      WHERE o.deck_id = ?3 AND d.lang = c.lang AND o.lemma = c.lemma))
		ORDER BY cs.last_answer_at IS NOT NULL, COALESCE(cs.next_due, ''), c.id`, userID, lang, deckID)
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

func TestNextReviewCardUnchangedByDeckLookup(t *testing.T) {
	db, err := NewDB(filepath.Join(t.TempDir(), "review.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	rng := rand.New(rand.NewSource(1))

	words := map[string][]string{
		"FI": {"talo", "koira", "vesi", "metsä", "yö", "kirja"},
		"ET": {"maja", "koer", "vesi", "mets", "raamat"},
	}
	official := createTestUser(t, db, "official@example.test")
	stranger := createTestUser(t, db, "stranger@example.test")
	both := createTestUser(t, db, "both@example.test")             // own and official decks
	subscriber := createTestUser(t, db, "subscriber@example.test") // official decks only
	nothing := createTestUser(t, db, "nothing@example.test")       // cards, but no deck left

	const same, later = "2026-01-01 00:00:00", "2026-02-01 00:00:00"
	deck := func(u *User, title, lang, at string, public bool) int64 {
		return byOwnerDeck(t, db, rng, u.ID, title, lang, at, public, words[lang])
	}
	decks := []int64{
		deck(official, "Official", "FI", later, true),
		deck(official, "Twin title", "FI", same, true),
		deck(official, "Now private", "FI", later, true),
		deck(official, "Now deleted", "FI", later, true),
		deck(official, "Official Estonian", "ET", same, true),
		deck(official, "Nobody subscribed", "FI", later, true),
		deck(stranger, "Someone's private deck", "FI", later, false),
		deck(stranger, "Someone's private deck", "ET", later, false),
		deck(both, "Twin title", "FI", same, false),
		deck(both, "Own and subscribed", "FI", same, true),
		deck(both, "Own Estonian", "ET", same, false),
	}
	nowPrivate, nowDeleted, ownAndSubscribed := decks[2], decks[3], decks[9]
	for _, u := range []*User{both, subscriber} {
		for _, id := range decks[:5] {
			if err := db.SubscribeUserToPublicDeck(u.ID, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	byOwnerExec(t, db, `INSERT INTO user_deck_subscriptions (user_id, deck_id) VALUES (?, ?)`, both.ID, ownAndSubscribed)
	byOwnerExec(t, db, `UPDATE decks SET is_public = 0 WHERE id = ?`, nowPrivate)
	if err := db.DeleteDeck(official.ID, nowDeleted); err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, u := range []*User{both, subscriber, nothing} {
		setNewPerDay(t, db, u.ID, 1000)
		for _, lang := range []string{"FI", "ET"} {
			for i, word := range words[lang] {
				id, err := db.EnsureCard(u.ID, lang, word, word, "NOUN")
				if err != nil {
					t.Fatal(err)
				}
				if i > 1 { // two new cards, the rest due, most at the same moment
					byOwnerExec(t, db, `UPDATE card_state SET last_answer_at = '2026-01-01 00:00:00',
						introduced_at = '2026-01-01 00:00:00', next_due = ? WHERE card_id = ?`,
						[]string{same, later}[i/4], id)
				}
			}
		}

		choices := []*int64{nil}
		for i := range decks {
			choices = append(choices, &decks[i])
		}
		for _, lang := range []string{"", "FI", "ET"} {
			for _, choice := range choices {
				name := fmt.Sprintf("%s, language %q, all decks", u.Email, lang)
				if choice != nil {
					name = fmt.Sprintf("%s, language %q, deck %d", u.Email, lang, *choice)
				}
				byOwnerExec(t, db, `CREATE TABLE before_walk AS SELECT card_id, next_due FROM card_state`)
				// Set each card aside once it is seen, so all of them get compared.
				for _, id := range byOwnerQueue(t, db, u.ID, choice, lang) {
					got, err := db.GetNextReviewCard(u.ID, choice, lang)
					if err != nil {
						t.Fatal(err)
					}
					want := byOwnerWant(t, db, u.ID, choice, id)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s:\n got %+v\nwant %+v", name, got, want)
					}
					for _, c := range got.DeckCounts {
						seen[c[0]] = true
					}
					seen["no example"] = seen["no example"] || got.SentenceText == ""
					byOwnerExec(t, db, `UPDATE card_state SET next_due = '2999-01-01 00:00:00' WHERE card_id = ?`, id)
				}
				if got, err := db.GetNextReviewCard(u.ID, choice, lang); err != nil || got != nil {
					t.Fatalf("%s: after the last card got %+v, %v", name, got, err)
				}
				byOwnerExec(t, db, `UPDATE card_state SET next_due =
					(SELECT b.next_due FROM before_walk b WHERE b.card_id = card_state.card_id)`)
				byOwnerExec(t, db, `DROP TABLE before_walk`)
			}
		}
	}

	// The data must really have exercised these, and never another's deck.
	for title, want := range map[string]bool{
		"Official": true, "Twin title": true, "Now private": true, "Official Estonian": true,
		"Own and subscribed": true, "Own Estonian": true, "no example": true,
		"Now deleted": false, "Nobody subscribed": false, "Someone's private deck": false,
	} {
		if seen[title] != want {
			t.Errorf("%q shown = %v, want %v", title, seen[title], want)
		}
	}
}

// byOwnerRecorder opens SQLite connections that keep the queries sent.
type byOwnerRecorder struct {
	dsn     string
	queries []string
	args    [][]any
}

type byOwnerConn struct {
	*sqlite3.SQLiteConn
	rec *byOwnerRecorder
}

func (r *byOwnerRecorder) Driver() driver.Driver { return storeDriver }

func (r *byOwnerRecorder) Connect(context.Context) (driver.Conn, error) {
	conn, err := r.Driver().Open(r.dsn)
	if err != nil {
		return nil, err
	}
	return byOwnerConn{conn.(*sqlite3.SQLiteConn), r}, nil
}

func (c byOwnerConn) QueryContext(ctx context.Context, query string, named []driver.NamedValue) (driver.Rows, error) {
	args := make([]any, len(named))
	for i, a := range named {
		args[i] = a.Value
	}
	c.rec.queries = append(c.rec.queries, query)
	c.rec.args = append(c.rec.args, args)
	return c.SQLiteConn.QueryContext(ctx, query, named)
}

// byOwnerPlan returns the steps SQLite takes for a query.
func byOwnerPlan(t *testing.T, db *DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return steps
}

// byOwnerScan matches a step that walks all decks, occurrences or
// subscriptions, by table name or by the short name the queries give it.
var byOwnerScan = regexp.MustCompile(`^SCAN (decks|d|occurrence|o|user_deck_subscriptions|s)\b`)

func TestNextReviewCardReadsOnlyTheLearnersDecks(t *testing.T) {
	rec := &byOwnerRecorder{dsn: filepath.Join(t.TempDir(), "review.db") + "?_foreign_keys=on"}
	raw := sql.OpenDB(rec)
	t.Cleanup(func() { raw.Close() })
	db := &DB{db: raw}
	if err := db.initSchema(); err != nil {
		t.Fatal(err)
	}
	learner := createTestUser(t, db, "learner@example.test")
	deckID := createSingleTokenDeck(t, db, learner.ID, "FI", "Talo.", "Talo", "talo", "NOUN")
	if _, err := db.EnsureCard(learner.ID, "FI", "talo", "talo", "NOUN"); err != nil {
		t.Fatal(err)
	}

	check := func(when string) {
		t.Helper()
		for _, chosen := range []*int64{nil, &deckID} {
			rec.queries, rec.args = nil, nil
			card, err := db.GetNextReviewCard(learner.ID, chosen, "FI")
			if err != nil {
				t.Fatal(err)
			}
			if card == nil || card.SentenceText != "Talo." || len(card.DeckCounts) != 1 {
				t.Fatalf("%s: unexpected card %+v", when, card)
			}
			checked := 0
			for i, query := range rec.queries {
				if !strings.Contains(query, "user_deck_subscriptions") {
					continue
				}
				checked++
				for _, step := range byOwnerPlan(t, db, query, rec.args[i]...) {
					if byOwnerScan.MatchString(step) {
						t.Errorf("%s: %q reads every learner's rows in\n%s", when, step, query)
					}
				}
			}
			if checked != 2 { // the card itself, and the counts per deck
				t.Errorf("%s: checked %d queries that look for studied decks, want 2", when, checked)
			}
		}
	}
	check("without statistics")

	// SQLite plans differently once it has counted the rows.
	for i := 0; i < 200; i++ {
		other := createTestUser(t, db, fmt.Sprintf("other%d@example.test", i))
		createSingleTokenDeck(t, db, other.ID, "FI", "Talo.", "Talo", "talo", "NOUN")
	}
	byOwnerExec(t, db, `ANALYZE`)
	check("with statistics")
}

// Two lookups of a learner's decks do not say how equal decks are ordered, so
// they follow the table. The new index must not change that.
func TestDeckIndexKeepsOrderOfEqualDecks(t *testing.T) {
	db := newTestDB(t)
	learner := createTestUser(t, db, "learner@example.test")
	other := createTestUser(t, db, "other@example.test")
	for i := 0; i < 24; i++ {
		owner := learner
		if i%5 == 0 {
			owner = other
		}
		id, err := db.CreateDeckWithSentences(owner.ID, "Same title", "FI", nil)
		if err != nil {
			t.Fatal(err)
		}
		// Later decks look older, and several share each moment.
		byOwnerExec(t, db, `UPDATE decks SET is_public = 1, created_at = ? WHERE id = ?`,
			fmt.Sprintf("2026-01-%02d 00:00:00", 28-i/6), id)
	}
	type result struct {
		List  []Deck
		Stats []DeckStats
		Found int64
	}
	read := func() (r result) {
		t.Helper()
		var err error
		if r.List, err = db.GetUserDecks(learner.ID); err != nil {
			t.Fatal(err)
		}
		if r.Stats, err = db.GetUserDeckStats(learner.ID); err != nil {
			t.Fatal(err)
		}
		if r.Found, err = db.FindOfficialDeckByTitle(learner.ID, "Same title", "FI"); err != nil {
			t.Fatal(err)
		}
		return r
	}

	with := read()
	plan := byOwnerPlan(t, db, `SELECT id FROM decks WHERE user_id = ?`, learner.ID)
	if got := strings.Join(plan, "; "); !strings.Contains(got, "idx_decks_user (user_id=?)") {
		t.Fatalf("a learner's decks are found by %q, want idx_decks_user", got)
	}
	byOwnerExec(t, db, `DROP INDEX idx_decks_user`)
	if without := read(); !reflect.DeepEqual(with, without) {
		t.Errorf("order changed by the index:\n   with %+v\nwithout %+v", with, without)
	}
	if len(with.List) != 19 || len(with.Stats) != 19 {
		t.Errorf("listed %d and %d decks, want 19", len(with.List), len(with.Stats))
	}
}
