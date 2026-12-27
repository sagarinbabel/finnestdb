package store

import (
	"context"
	"reflect"
	"testing"
)

// CountUserDecksByLang must count exactly the decks GetUserDeckStats lists.
//
// Why it matters: a language switch answers with the first and /api/me with the
// second. If they disagree, the "N decks" figure on the Languages page changes
// when the learner switches language, though no deck was added or removed.
func TestCountUserDecksByLangMatchesDeckList(t *testing.T) {
	db := invariantTestDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	user := func(email string) int64 {
		t.Helper()
		u, err := db.CreateUser(email, "hash")
		must(err)
		return u.ID
	}
	admin, me, other, nobody := user("admin@example.com"), user("me@example.com"), user("other@example.com"), user("nobody@example.com")

	words := []DeckSentenceInput{{Text: "Koira ja kissa.", Tokens: []DeckTokenInput{
		{TokenIx: 0, Form: "Koira", Lemma: "koira", POS: "NOUN"},
		{TokenIx: 2, Form: "kissa", Lemma: "kissa", POS: "NOUN"},
	}}}
	deck := func(owner int64, title, lang string, public bool, sentences []DeckSentenceInput) int64 {
		t.Helper()
		id, err := db.CreateDeckWithSentencesOptions(owner, title, lang, public, sentences)
		must(err)
		return id
	}
	subscribe := func(deckID int64) {
		t.Helper()
		must(db.SubscribeUserToPublicDeck(me, deckID))
	}

	// Mine: 4 FI, 1 ET, 1 in a language the app does not support.
	deck(me, "with words", "FI", false, words)
	deck(me, "no cards at all", "FI", false, nil)
	deck(me, "no cards, other language", "ET", false, nil)
	deck(me, "unsupported language", "SV", false, nil)

	// Every word hidden by an open correction issue: the deck still counts.
	deck(me, "all words quarantined", "FI", false, []DeckSentenceInput{{Text: "Hiiri.", Tokens: []DeckTokenInput{
		{TokenIx: 0, Form: "Hiiri", Lemma: "hiiri", POS: "NOUN"},
	}}})
	quarantineIssueForSurface(t, db, admin, me, "FI", "hiiri", "hiiri", "NOUN", AlphaClassParserIssue)

	// Mine AND subscribed. The app never writes this row, but an old database
	// can hold it; the deck must still count once.
	both := deck(me, "own and subscribed", "FI", true, words)
	_, err := db.db.Exec(`INSERT INTO user_deck_subscriptions (user_id, deck_id) VALUES (?, ?)`, me, both)
	must(err)

	// Subscribed: 2 ET, one of them unpublished afterwards (learners keep it).
	subscribe(deck(admin, "official", "ET", true, words))
	unpublished := deck(admin, "official, later unpublished", "ET", true, words)
	subscribe(unpublished)
	must(db.SetDeckIsPublic(unpublished, false))

	// None of these are mine.
	left := deck(admin, "subscribed, then left", "ET", true, words)
	subscribe(left)
	must(db.UnsubscribeUserFromPublicDeck(me, left))
	deck(admin, "official, never added", "FI", true, words)
	deck(other, "someone else's", "FI", false, words)
	must(db.SubscribeUserToPublicDeck(other, both))

	// A subscription to a deck that is gone, from before foreign keys were on.
	conn, err := db.db.Conn(context.Background())
	must(err)
	_, err = conn.ExecContext(context.Background(), `PRAGMA foreign_keys = OFF`)
	must(err)
	_, err = conn.ExecContext(context.Background(), `INSERT INTO user_deck_subscriptions (user_id, deck_id) VALUES (?, 987654)`, me)
	must(err)
	_, err = conn.ExecContext(context.Background(), `PRAGMA foreign_keys = ON`)
	must(err)
	must(conn.Close())

	for _, tc := range []struct {
		name   string
		userID int64
		want   map[string]int
	}{
		{"learner with every kind of deck", me, map[string]int{"FI": 4, "ET": 3, "SV": 1}},
		{"other learner", other, map[string]int{"FI": 2}},
		{"deck publisher", admin, map[string]int{"FI": 1, "ET": 3}},
		{"no decks", nobody, map[string]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listed, err := db.GetUserDeckStats(tc.userID)
			if err != nil {
				t.Fatal(err)
			}
			fromList := map[string]int{}
			for _, d := range listed {
				fromList[d.Lang]++
			}
			got, err := db.CountUserDecksByLang(tc.userID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("CountUserDecksByLang = %v, want %v", got, tc.want)
			}
			if !reflect.DeepEqual(got, fromList) {
				t.Errorf("CountUserDecksByLang = %v, but the deck list holds %v", got, fromList)
			}
		})
	}
}
