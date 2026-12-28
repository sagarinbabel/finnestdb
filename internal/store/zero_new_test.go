package store

import "testing"

func TestZeroNewCardsKeepsDueReviews(t *testing.T) {
	db := newTestDB(t)
	user := createTestUser(t, db, "zero@example.com")
	if _, err := db.db.Exec("UPDATE users SET settings_json='{}' WHERE id=?", user.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := db.userNewCardsPerDay(user.ID); err != nil || n != 20 {
		t.Fatalf("missing limit = %d, %v", n, err)
	}
	id, err := db.EnsureCard(user.ID, "FI", "", "kissa", "NOUN")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureCard(user.ID, "FI", "", "koira", "NOUN"); err != nil {
		t.Fatal(err)
	}
	setNewPerDay(t, db, user.ID, 0)
	if n, err := db.CountNewCards(user.ID); err != nil || n != 0 {
		t.Errorf("dashboard should offer zero new cards, got %d: %v", n, err)
	}
	if next, err := db.GetNextReviewCard(user.ID, nil, "FI"); err != nil || next != nil {
		t.Errorf("paused queue offered a new card: %v %v", next, err)
	}
	if _, err := db.db.Exec("UPDATE card_state SET last_answer_at='2025-01-01',next_due='2025-01-02' WHERE card_id=?", id); err != nil {
		t.Fatal(err)
	}
	if next, err := db.GetNextReviewCard(user.ID, nil, "FI"); err != nil || next == nil || next.CardID != id {
		t.Errorf("pause must still allow due reviews: %v %v", next, err)
	}
	if next, err := db.GetReviewCardAfter(user.ID, nil, "FI", id); err != nil || next != nil {
		t.Errorf("preview must not leak a new card: %v %v", next, err)
	}
}
