package store

import (
	"fmt"
	"testing"
)

func TestUnicodeSurfaceInDeckReview(t *testing.T) {
	for _, tc := range []struct{ lang, form, norm, lemma string }{
		{"FI", "ÄITI", "äiti", "äiti"}, {"FI", "ÖISSÄ", "öissä", "yö"},
		{"ET", "ÕUNAD", "õunad", "õun"}, {"ET", "ÜKSI", "üksi", "üksi"},
	} {
		t.Run(tc.form, func(t *testing.T) {
			db := newTestDB(t)
			owner := createTestUser(t, db, "owner@example.com")
			subscriber := createTestUser(t, db, "subscriber@example.com")
			deck := createSingleTokenDeck(t, db, owner.ID, tc.lang, tc.form+".", tc.form, tc.lemma, "NOUN")
			mustExec(t, db, `UPDATE decks SET is_public = 1 WHERE id = ?`, deck)
			if err := db.SubscribeUserToPublicDeck(subscriber.ID, deck); err != nil {
				t.Fatal(err)
			}
			for _, user := range []int64{owner.ID, subscriber.ID} {
				if keys := cardSurfaces(t, db, user, tc.lang, tc.lemma, "NOUN"); len(keys) != 1 || keys[0] != tc.norm {
					t.Errorf("card keys for user %d = %v, want [%s]", user, keys, tc.norm)
				}
				if card, err := db.GetNextReviewCard(user, &deck, tc.lang); err != nil || card == nil || card.Surface != tc.norm || card.SentenceText != tc.form+"." {
					t.Errorf("missing original surface in review for user %d: card=%+v err=%v", user, card, err)
				}
				mustExec(t, db, `UPDATE card_state SET introduced_at = CURRENT_TIMESTAMP, next_due = CURRENT_TIMESTAMP WHERE card_id IN (SELECT id FROM cards WHERE user_id = ?)`, user)
				if stats, err := db.GetUserDeckStats(user); err != nil || len(stats) != 1 || stats[0].Due != 1 {
					t.Errorf("due card missing for user %d: stats=%+v err=%v", user, stats, err)
				}
			}
			quarantineIssueForSurface(t, db, owner.ID, subscriber.ID, tc.lang, tc.norm, "", "", AlphaClassSourceIssue)
			if stats, err := db.GetUserDeckStats(owner.ID); err != nil || len(stats) != 1 || stats[0].TotalTokens != 0 {
				t.Errorf("quarantined surface still counted: stats=%+v err=%v", stats, err)
			}
		})
	}
}

func TestUnicodeSurfaceGoldCandidate(t *testing.T) {
	db := newTestDB(t)
	var id, reviewer int64
	for i := 0; i < GoldPromotionThreshold; i++ {
		user := createTestUser(t, db, fmt.Sprintf("report%d@example.com", i))
		reviewer = user.ID
		id = acceptForRetract(t, db, reviewer, retractCase{lang: "ET", surface: "ÕUNAD", lemma: "õun"}, true)
	}
	if got, err := db.ListGoldCandidates("pending"); err != nil || len(got) != 1 || got[0].Surface != "õunad" || got[0].SupporterCount != GoldPromotionThreshold {
		t.Errorf("missing consensus for uppercase surface: candidates=%+v err=%v", got, err)
	}
	if affected, err := db.RetractParseFeedbackOverride(id, reviewer, FeedbackStatusRejected, "incorrect"); err != nil || !affected {
		t.Errorf("missing warning for affected gold candidate: affected=%v err=%v", affected, err)
	}
}

// A legacy subscription used SQLite lower(), which left capital Ä/Õ in the
// stored key. Keep IDs and progress, even when both spellings already exist.
func TestUnicodeSurfaceLegacyCards(t *testing.T) {
	path := t.TempDir() + "/cards.db"
	db, err := NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner := createTestUser(t, db, "legacy@example.com")
	admin := createTestUser(t, db, "admin@example.com")
	deck := createSingleTokenDeck(t, db, owner.ID, "ET", "Õunad.", "Õunad", "õun", "NOUN")
	mustExec(t, db, `UPDATE cards SET surface_norm = 'Õunad'`)
	mustExec(t, db, `INSERT INTO cards(id,user_id,lang,surface_norm,lemma,pos) VALUES
		(2, ?, 'FI', 'Äiti', 'äiti', 'NOUN'), (3, ?, 'FI', 'äiti', 'äiti', 'NOUN')`, owner.ID, owner.ID)
	mustExec(t, db, `UPDATE card_state SET introduced_at = CURRENT_TIMESTAMP, fsrs_json = '{"saved":true}'`)
	mustExec(t, db, `DROP INDEX IF EXISTS idx_cards_user_lang_normalized_surface_lemma_pos`)
	mustExec(t, db, `CREATE UNIQUE INDEX IF NOT EXISTS idx_cards_user_lang_surface_lemma_pos_null_mwe ON cards(user_id, lang, surface_norm, lemma, pos) WHERE mwe_id IS NULL`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if key := cardSurfaceNorm(t, db, 1); key != "õunad" {
		t.Errorf("unambiguous key = %q, want õunad", key)
	}
	if card, err := db.GetNextReviewCard(owner.ID, &deck, "ET"); err != nil || card == nil || card.CardID != 1 || card.SentenceText != "Õunad." {
		t.Errorf("lost subscribed card: card=%+v err=%v", card, err)
	}
	createSingleTokenDeck(t, db, owner.ID, "ET", "Õunad.", "õunad", "õun", "NOUN")
	var total, saved int
	if err := db.db.QueryRow(`SELECT count(*), count(cs.fsrs_json) FROM cards c LEFT JOIN card_state cs ON cs.card_id = c.id`).Scan(&total, &saved); err != nil || total != 3 || saved != 3 {
		t.Errorf("progress lost or card duplicated: total=%d saved=%d err=%v", total, saved, err)
	}
	quarantineIssueForSurface(t, db, admin.ID, owner.ID, "FI", "äiti", "", "", AlphaClassSourceIssue)
	if card, err := db.GetNextReviewCard(owner.ID, nil, "FI"); err != nil || card != nil {
		t.Errorf("quarantined legacy card visible: card=%+v err=%v", card, err)
	}
}
