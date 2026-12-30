package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A crash after revocation must neither expose a half-deleted account nor
// strand its books forever. The other learner subscribed to the same deck.
func TestInterruptedLargeAccountDeletion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retire.db")
	db, err := NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	leaving, staying, deck := seedDeleteFixture(t, db)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.db.Exec(query, args...)
		must(err)
	}
	exec(`WITH RECURSIVE seq(i) AS (VALUES (1) UNION ALL SELECT i+1 FROM seq WHERE i < 50000)
		INSERT INTO occurrence(deck_id,sentence_id,token_ix,surface,lemma,pos)
		SELECT ?1,(SELECT min(id) FROM sentences WHERE deck_id=?1),i+10,'vett','vesi','NOUN' FROM seq`, deck)
	// Stop after at least one batch. The next open has to discover the work.
	exec(`CREATE TRIGGER stop_delete BEFORE DELETE ON sentences BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
	if err := db.DeleteUserCascade(leaving.ID); !errors.Is(err, ErrDeletionPending) {
		t.Fatalf("expected a pending deletion after interruption, got %v", err)
	}
	var n int
	must(db.db.QueryRow("SELECT count(*) FROM occurrence WHERE deck_id=?", deck).Scan(&n))
	if n != 0 {
		t.Errorf("%d rows left: did not reach a committed batch", n)
	}
	if u, err := db.GetUserBySessionTokenHash("hash-"+leaving.Email, time.Hour); err != nil || u != nil {
		t.Errorf("old session still valid: %+v, %v", u, err)
	}
	if _, err := db.GetUserByEmail(leaving.Email); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("account still reachable by email: %v", err)
	}
	if _, err := db.GetUserByID(leaving.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("account still reachable by ID: %v", err)
	}
	users, err := db.ListUsers()
	must(err)
	if len(users) != 1 || users[0].ID != staying.ID {
		t.Error("account not hidden from user list")
	}
	if err := db.CreateSession(leaving.ID, "late", time.Now().Add(time.Hour)); err == nil {
		t.Error("a login in flight restored a session")
	}
	if _, err := db.GetDeckDetails(staying.ID, deck); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("former subscriber still sees the book: %v", err)
	}
	if err := db.SetDeckIsPublic(deck, true); err == nil {
		t.Error("admin could republish a book being erased")
	}
	if _, err := db.CreateDeckWithSentencesOptions(leaving.ID, "late", "FI", true, nil); err == nil {
		t.Error("a late save published a deck")
	}
	must(db.MarkLemmaKnown(staying.ID, "FI", "sana", "NOUN"))
	replacement, err := db.CreateUser(leaving.Email, "new")
	must(err)
	exec("DROP TRIGGER stop_delete")
	must(db.Close())
	db, err = NewDB(path)
	must(err)
	defer db.Close()
	for _, q := range []string{
		"SELECT COUNT(*) FROM users WHERE id=?",
		"SELECT COUNT(*) FROM decks WHERE user_id=?",
		"SELECT COUNT(*) FROM cards WHERE user_id=?",
		"SELECT COUNT(*) FROM user_sessions WHERE user_id=?",
		"SELECT COUNT(*) FROM parse_feedback WHERE user_id=?",
		"SELECT COUNT(*) FROM parse_sessions WHERE user_id=?",
		"SELECT COUNT(*) FROM review_log WHERE user_id=?",
	} {
		must(db.db.QueryRow(q, leaving.ID).Scan(&n))
		if n != 0 {
			t.Errorf("orphaned account: %s", q)
		}
	}
	must(db.db.QueryRow("SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&n))
	if n != 0 {
		t.Error("foreign keys broken")
	}
	if u, err := db.GetUserByEmail(leaving.Email); err != nil || u.ID != replacement.ID {
		t.Error("replacement account erased")
	}
	must(db.db.QueryRow("SELECT COUNT(*) FROM user_known_lemmas WHERE user_id=? AND lemma='sana'", staying.ID).Scan(&n))
	if n != 1 {
		t.Error("other learner's save did not survive cleanup")
	}
}
