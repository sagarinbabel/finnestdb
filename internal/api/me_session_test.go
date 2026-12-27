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

// The page opens on /api/me?session=1 and asks for the full reply separately.
// These tests hold the session reply to its two promises: it never counts
// anything (counting is what made large accounts wait), and it says nothing the
// full reply does not already tell the same visitor.

func getMe(t *testing.T, mux *http.ServeMux, query string, cookies []*http.Cookie) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me"+query, nil), cookies))
	body := map[string]any{}
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode /api/me%s: %v", query, err)
		}
	}
	return rec.Code, body
}

func TestHandleMeSessionReplyMatchesTheFullOneWithoutCounting(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := store.NewDB(dbPath)
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	mux := newTestMux(t, NewAPI(db))
	cookies := loginAndReturnCookies(t, mux, "opener@example.com")
	patch := httptest.NewRequest(http.MethodPatch, "/api/me/languages", strings.NewReader(`{"learning":["ET","FI"],"active":"ET"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, requestWithCookies(patch, cookies))
	if rec.Code != http.StatusOK {
		t.Fatalf("set languages: status=%d body=%q", rec.Code, rec.Body.String())
	}

	_, full := getMe(t, mux, "", cookies)
	if full["dashboard"] == nil {
		t.Fatal("the full reply must keep its dashboard")
	}
	for _, query := range []string{"?session=0", "?session=", "?other=1"} {
		if _, other := getMe(t, mux, query, cookies); other["dashboard"] == nil {
			t.Errorf("/api/me%s must be the full reply", query)
		}
	}

	// Without the card table every count fails, so a reply proves none was made.
	raw, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`PRAGMA foreign_keys=OFF; ALTER TABLE cards RENAME TO cards_gone; ALTER TABLE decks RENAME TO decks_gone`); err != nil {
		t.Fatalf("take the card table away: %v", err)
	}
	if code, _ := getMe(t, mux, "", cookies); code != http.StatusInternalServerError {
		t.Fatalf("full reply without cards: status=%d, so this test proves nothing", code)
	}
	code, session := getMe(t, mux, "?session=1", cookies)
	if code != http.StatusOK {
		t.Fatalf("session reply counts something: status=%d", code)
	}

	// Missing counts must look missing, not zero.
	if _, ok := session["dashboard"]; ok {
		t.Error("session reply must not carry a dashboard")
	}
	languages := session["languages"].(map[string]any)
	if languages["stats"] != nil {
		t.Errorf("session reply carries language stats: %v", languages["stats"])
	}
	delete(full, "dashboard")
	full["languages"].(map[string]any)["stats"] = nil
	if !reflect.DeepEqual(session, full) {
		t.Errorf("session reply differs from the full one:\n got %v\nwant %v", session, full)
	}
}

func TestHandleMeSessionReplyKeepsSignedOutVisitorsOut(t *testing.T) {
	mux := newTestMux(t, newTestAPI(t))
	_, full := getMe(t, mux, "", nil)
	expired := []*http.Cookie{{Name: "session_token", Value: "not-a-real-token"}}
	for name, cookies := range map[string][]*http.Cookie{"no cookie": nil, "dead session": expired} {
		code, session := getMe(t, mux, "?session=1", cookies)
		if code != http.StatusOK || session["authenticated"] != false || !reflect.DeepEqual(session, full) {
			t.Errorf("%s: status=%d reply=%v, want the full signed-out reply %v", name, code, session, full)
		}
	}
}

func TestDeleteAccountIgnoresTheSessionParameter(t *testing.T) {
	mux := newTestMux(t, newTestAPI(t))
	cookies := loginAndReturnCookies(t, mux, "leaver@example.com")
	req := requestWithCookies(httptest.NewRequest(http.MethodDelete, "/api/me?session=1", nil), cookies)
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "deleted") {
		t.Fatalf("delete: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if _, me := getMe(t, mux, "?session=1", cookies); me["authenticated"] != false {
		t.Fatalf("deleted account still signed in: %v", me)
	}
}
