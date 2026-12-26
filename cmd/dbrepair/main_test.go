package main

import (
	"database/sql"
	"path/filepath"
	"testing"

	"finnestdb/internal/store"
)

// TestRepairedCardsComeUpForReview: a state row that the repair adds has to name
// its card's owner, or the card stays out of the review queue. A database from
// before card_state had an owner must still be repairable.
func TestRepairedCardsComeUpForReview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repair.db")
	db, err := store.NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser("learner@example.test", "hash")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.EnsureCard(user.ID, "FI", "kissat", "kissa", "NOUN")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	exec := func(stmt string) {
		t.Helper()
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("%q: %v", stmt, err)
		}
	}

	exec(`DELETE FROM card_state`)
	if err := repair(raw); err != nil {
		t.Fatal(err)
	}
	card, err := db.GetNextReviewCard(user.ID, nil, "FI")
	if err != nil || card == nil || card.CardID != id {
		t.Fatalf("got %+v (%v), want card %d", card, err, id)
	}

	for _, stmt := range []string{
		`DROP INDEX idx_card_state_queue`,
		`DROP INDEX idx_card_state_user_introduced`,
		`DROP TRIGGER cards_seed_card_state`,
		`ALTER TABLE card_state DROP COLUMN lang`,
		`ALTER TABLE card_state DROP COLUMN user_id`,
		`DELETE FROM card_state`,
	} {
		exec(stmt)
	}
	if err := repair(raw); err != nil {
		t.Fatalf("database without the owner columns: %v", err)
	}
	var states int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM card_state`).Scan(&states); err != nil || states != 1 {
		t.Fatalf("%d states (%v), want 1", states, err)
	}
}
