package store

import (
	"fmt"
	"math/rand"
	"testing"
)

// The page shows the card from GetReviewCardAfter before the server has saved
// the answer. If that were another card than the one the queue gives after the
// save, the card would change under the learner's eyes, or the daily limit on
// new cards would seem to be passed.

// TestReviewCardAfterIsTheNextCard plays random sessions and checks before each
// answer, for every deck and language filter, that the card named as following
// is the one that really comes, with the same text.
func TestReviewCardAfterIsTheNextCard(t *testing.T) {
	ratings := []string{"again", "hard", "good", "easy"}
	cards, none, limitReachedByAnswer := 0, 0, 0
	for seed := int64(1); seed <= 8; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		db := newFileTestDB(t)
		users, decks := seedRandomReviewData(t, db, rnd)

		for step := 0; step < 24; step++ {
			user := users[step%len(users)]
			current, err := db.GetNextReviewCard(user, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			if current == nil {
				continue
			}
			all := func(pick func(deckID *int64, lang string) (*ReviewCard, error)) (out []string) {
				for d := -1; d < len(decks); d++ {
					var deckID *int64
					if d >= 0 {
						deckID = &decks[d]
					}
					for _, lang := range []string{"", "FI", "ET"} {
						card, err := pick(deckID, lang)
						if err != nil {
							t.Fatal(err)
						}
						if card == nil {
							none++
							out = append(out, "none")
							continue
						}
						cards++
						out = append(out, fmt.Sprintf("%+v", *card))
					}
				}
				return out
			}

			withinOneUTCDay(t, func() error {
				// Run again after midnight, the card has been answered already. The
				// comparison still holds then: its answer changes nothing further.
				before := reviewDataDump(t, db)
				named := all(func(deckID *int64, lang string) (*ReviewCard, error) {
					return db.GetReviewCardAfter(user, deckID, lang, current.CardID)
				})
				if reviewDataDump(t, db) != before {
					return fmt.Errorf("seed %d step %d: asking for the card after changed the learner's data", seed, step)
				}
				hadNew := mustInt(t, db.remainingNewCardsToday, user) > 0
				if err := db.RecordReviewAnswer(user, current.CardID, ratings[rnd.Intn(4)]); err != nil {
					return err
				}
				if hadNew && mustInt(t, db.remainingNewCardsToday, user) == 0 {
					limitReachedByAnswer++
				}
				came := all(func(deckID *int64, lang string) (*ReviewCard, error) {
					return db.GetNextReviewCard(user, deckID, lang)
				})
				for i := range named {
					if named[i] != came[i] {
						return fmt.Errorf("seed %d step %d user %d filter %d, after card %d:\nnamed %s\n came %s",
							seed, step, user, i, current.CardID, named[i], came[i])
					}
				}
				return nil
			})
		}
	}
	// The comparison proves nothing if the data stopped reaching these cases.
	if cards < 1000 || none < 30 || limitReachedByAnswer < 5 {
		t.Fatalf("weak data: cards %d, none due %d, daily limit reached by the answer %d", cards, none, limitReachedByAnswer)
	}
}

// reviewDataDump is every value that a review could change.
func reviewDataDump(t *testing.T, db *DB) string {
	t.Helper()
	var dump string
	if err := db.db.QueryRow(`SELECT
		(SELECT COALESCE(group_concat(card_id || '|' || COALESCE(fsrs_json, '-') || '|' || COALESCE(next_due, '-') || '|' ||
			COALESCE(last_answer_at, '-') || '|' || COALESCE(introduced_at, '-')), '') FROM card_state)
		|| (SELECT COUNT(*) FROM cards) || '/' || (SELECT COUNT(*) FROM review_log)
		|| '/' || (SELECT COUNT(*) FROM user_known_lemmas) || '/' || (SELECT COUNT(*) FROM user_ignored_lemmas)`,
	).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	return dump
}
