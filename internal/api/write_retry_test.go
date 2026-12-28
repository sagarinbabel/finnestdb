package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"finnestdb/internal/parsecore"
	"finnestdb/internal/store"
)

// A reply can disappear after commit. A retry of that action must not create
// a second history item, deck, or scheduling event. New actions still work.
func TestLostWriteReplies(t *testing.T) {
	api := newTestAPI(t)
	defer api.store.Close()
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{Lang: lang, Parser: parser, Sentences: []parsecore.SentenceResult{
			{Text: text, Tokens: []parsecore.TokenResult{{Form: "Kissa", Lemma: "kissa", POS: "NOUN"}}},
		}}, nil
	}
	mux := newTestMux(t, api)
	alice := loginAndReturnCookies(t, mux, "alice-retry@example.com")
	bob := loginAndReturnCookies(t, mux, "bob-retry@example.com")
	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest("GET", "/api/me", nil), alice))
	if err != nil || auth == nil {
		t.Fatal("missing test session")
	}
	const key = "12ec85ad-4665-49f6-8fac-a2ef7bc10697"
	const another = "ca513abb-5293-4f20-a716-1076594b9bdb"
	const deck = `{"lang":"FI","title":"Animals","text":"Kissa."}`
	post := func(cookies []*http.Cookie, path, body, id string, want int) string {
		req := requestWithCookies(httptest.NewRequest("POST", path, strings.NewReader(body)), cookies)
		req.Header.Set("Idempotency-Key", id)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s status %d, want %d: %s", path, rec.Code, want, rec.Body.String())
		}
		return rec.Body.String()
	}
	twice := func(path, body string) {
		var wg sync.WaitGroup
		var results [2]string
		for i := range results {
			wg.Add(1)
			go func(i int) { defer wg.Done(); results[i] = post(alice, path, body, key, 200) }(i)
		}
		wg.Wait()
		if results[0] != results[1] {
			t.Errorf("overlapping retries disagree: %v", results)
		}
	}
	post(alice, "/api/decks", deck, strings.Repeat("x", 65), 400)
	stale := requestWithCookies(httptest.NewRequest("POST", "/api/decks", strings.NewReader(deck)), bob)
	stale.Header.Set("X-Learner-ID", fmt.Sprint(auth.UserID))
	stale.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, stale)
	if rec.Code != http.StatusConflict {
		t.Fatalf("changed account should refuse an old tab's save, got %d", rec.Code)
	}
	twice("/api/decks", deck)
	saved := post(alice, "/api/decks", deck, key, 200)
	sessions, err := api.store.ListUserParseSessions(auth.UserID)
	if err != nil || len(sessions) != 1 {
		t.Errorf("one save must retain one source, got %d: %v", len(sessions), err)
	}
	if other := post(bob, "/api/decks", deck, key, 200); other == saved {
		t.Error("another account received the first deck")
	}
	post(alice, "/api/decks", strings.Replace(deck, "Animals", "Other", 1), key, 409)
	if fresh := post(alice, "/api/decks", deck, another, 200); fresh == saved {
		t.Error("new action should allow a separate deck")
	}
	card, err := api.store.GetNextReviewCard(auth.UserID, nil, "FI")
	if err != nil || card == nil {
		t.Fatalf("expected a review card: %v", err)
	}
	answer := fmt.Sprintf(`{"card_id":%d,"rating":"good"}`, card.CardID)
	twice("/api/review/answer", answer)
	post(alice, "/api/review/answer", answer, key, 200)
	post(alice, "/api/review/answer", strings.Replace(answer, "good", "easy", 1), key, 409)
	post(bob, "/api/review/answer", answer, key, 404)
	post(alice, "/api/review/answer", answer, another, 200)
	days, err := api.store.ReviewActivity(auth.UserID, 1)
	if err != nil || len(days) != 1 || days[0].Count != 2 {
		t.Errorf("one answer plus a later rating should count twice: %v %v", days, err)
	}
	var created CreateDeckResponse
	if err := json.Unmarshal([]byte(saved), &created); err != nil {
		t.Fatal(err)
	}
	if err := api.store.DeleteDeck(auth.UserID, created.DeckID); err != nil {
		t.Fatal(err)
	}
	post(alice, "/api/decks", deck, key, 409) // a delayed packet must not resurrect a deleted deck
	if err := api.store.DeleteUserCascade(auth.UserID); err != nil {
		t.Fatal(err)
	}
}
