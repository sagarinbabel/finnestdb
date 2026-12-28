package store

import (
	"path/filepath"
	"testing"
)

// A crashed process loses its in-memory state. The next process must be
// able to return the same result without advancing the schedule a second time.
func TestReceiptsSurviveRestartAndLeaveWithLearner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retry.db")
	db, err := NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	u := createTestUser(t, db, "restart@example.com")
	key := WriteKey{Key: "one"}
	session := ParseSession{Lang: "FI", Parser: "custom", SourceText: "Kissa."}
	sentences := []DeckSentenceInput{{Text: "Kissa.", Tokens: []DeckTokenInput{{Form: "Kissa", Lemma: "kissa", POS: "NOUN"}}}}
	save := func() (int64, error) { return db.SaveParsedDeck(u.ID, "Pets", false, sentences, session, key) }
	if _, err := db.db.Exec(`CREATE TRIGGER reject_test BEFORE INSERT ON occurrence BEGIN SELECT RAISE(ABORT,'disk error'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := save(); err == nil {
		t.Fatal("expected interrupted save")
	}
	for _, table := range []string{"write_receipts", "decks", "parse_sessions", "cards"} {
		if countRows(t, db, "SELECT COUNT(*) FROM "+table) != 0 {
			t.Fatalf("interrupted save left rows in %s", table)
		}
	}
	if _, err := db.db.Exec("DROP TRIGGER reject_test"); err != nil {
		t.Fatal(err)
	}
	id, err := save()
	if err != nil {
		t.Fatal(err)
	}
	card, err := db.GetNextReviewCard(u.ID, nil, "FI")
	if err != nil || card == nil {
		t.Fatalf("expected a review card: %v", err)
	}
	answer := func() error { return db.RecordReviewAnswerOnce(u.ID, card.CardID, "good", key) }
	if err := answer(); err != nil {
		t.Fatal(err)
	}
	before := readCardState(t, db, card.CardID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if next, err := save(); err != nil || next != id {
		t.Fatalf("replayed deck = %d, want %d, error %v", next, id, err)
	}
	if err := answer(); err != nil {
		t.Fatal(err)
	}
	if before != readCardState(t, db, card.CardID) || countRows(t, db, "SELECT COUNT(*) FROM review_log") != 1 {
		t.Error("one retry changed the schedule or log")
	}
	if err := db.DeleteDeck(u.ID, id); err != nil {
		t.Fatal(err)
	}
	if countRows(t, db, "SELECT COUNT(*) FROM write_receipts WHERE action='deck' AND length(digest)>0") != 0 {
		t.Fatal("deck fingerprint survived deletion")
	}
	if err := db.DeleteUserCascade(u.ID); err != nil {
		t.Fatal(err)
	}
	if countRows(t, db, "SELECT COUNT(*) FROM write_receipts") != 0 {
		t.Fatal("receipts survived account deletion")
	}
}
