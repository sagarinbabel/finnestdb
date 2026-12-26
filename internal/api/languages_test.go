package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"finnestdb/internal/store"
)

func patchLanguages(t *testing.T, mux *http.ServeMux, cookies []*http.Cookie, body string) UserLanguages {
	t.Helper()
	req := requestWithCookies(httptest.NewRequest(http.MethodPatch, "/api/me/languages", strings.NewReader(body)), cookies)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/me/languages %s: status=%d body=%q", body, rec.Code, rec.Body.String())
	}
	var got UserLanguages
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// Switching language must report the same per-language figures as /api/me, and
// must do so without touching deck contents. The switch once recounted every
// word of every deck to learn each deck's language, which took seconds of CPU
// for a learner with many long decks.
//
// The second half takes the deck contents away, so any return to a recount
// (directly or through a helper) fails instead of just getting slow.
func TestLanguageSwitchReportsDeckCountsWithoutReadingDeckContents(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := store.NewDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	api := NewAPI(db)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "learner@example.com")
	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	if err != nil || auth == nil {
		t.Fatalf("getCurrentUser: %v", err)
	}
	publisher, err := db.CreateUser("publisher@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}

	words := []store.DeckSentenceInput{{Text: "Koira", Tokens: []store.DeckTokenInput{{Form: "Koira", Lemma: "koira", POS: "NOUN"}}}}
	deck := func(owner int64, lang string, public bool, sentences []store.DeckSentenceInput) int64 {
		t.Helper()
		id, err := db.CreateDeckWithSentencesOptions(owner, lang+" deck", lang, public, sentences)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	deck(auth.UserID, "FI", false, words)
	deck(auth.UserID, "FI", false, nil)
	deck(auth.UserID, "SV", false, nil) // not a supported language: never reported
	official := deck(publisher.ID, "ET", true, words)
	if err := db.SubscribeUserToPublicDeck(auth.UserID, official); err != nil {
		t.Fatal(err)
	}
	if err := db.SetDeckIsPublic(official, false); err != nil { // subscribers keep it
		t.Fatal(err)
	}
	if err := db.MarkLemmaKnown(auth.UserID, "FI", "koira", "NOUN"); err != nil {
		t.Fatal(err)
	}

	want := map[string]LanguageStats{
		"FI": {Decks: 2, KnownWords: 1},
		"ET": {Decks: 1, KnownWords: 0},
	}
	if got := patchLanguages(t, mux, cookies, `{"active":"ET"}`); !reflect.DeepEqual(got.Stats, want) || got.Active != "ET" {
		t.Errorf("language switch = %+v, want active ET and stats %+v", got, want)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	var me MeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me.Languages == nil {
		t.Fatalf("GET /api/me: status=%d err=%v body=%q", rec.Code, err, rec.Body.String())
	}
	if !reflect.DeepEqual(me.Languages.Stats, want) {
		t.Errorf("/api/me language stats = %+v, want %+v", me.Languages.Stats, want)
	}

	// A plain connection has foreign keys off, so the tables can be dropped.
	raw, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, table := range []string{"card_state", "cards", "occurrence", "sentences"} {
		if _, err := raw.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}
	if got := patchLanguages(t, mux, cookies, `{"active":"FI"}`); !reflect.DeepEqual(got.Stats, want) || got.Active != "FI" {
		t.Errorf("language switch = %+v, want active FI and stats %+v", got, want)
	}
}
