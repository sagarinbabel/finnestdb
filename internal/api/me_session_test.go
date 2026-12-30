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

// A partial cleanup is not a deletion receipt. The account has lost access,
// so the browser must still clear private views and both session cookies.
func TestDeleteAccountInterruptedAfterRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "interrupted.db")
	db, err := store.NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mux := newTestMux(t, NewAPI(db))
	cookies := loginAndReturnCookies(t, mux, "interrupted@example.com")
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i < 30000)
		INSERT INTO cards(user_id,lang,surface_norm,lemma,pos)
		SELECT (SELECT id FROM users WHERE email='interrupted@example.com'),'FI','sana'||i,'sana'||i,'NOUN' FROM seq;
		CREATE TRIGGER stop_delete BEFORE DELETE ON cards BEGIN SELECT RAISE(ABORT,'interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	req := requestWithCookies(httptest.NewRequest(http.MethodDelete, "/api/me", nil), cookies)
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || strings.TrimSpace(rec.Body.String()) != `{"status":"deleting"}` {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	cleared := rec.Result().Cookies()
	if len(cleared) != 2 {
		t.Fatalf("expired cookies=%d", len(cleared))
	}
	for _, c := range cleared {
		if c.MaxAge >= 0 || c.Value != "" {
			t.Errorf("%s not cleared", c.Name)
		}
	}
	if _, m := getMe(t, mux, "?session=1", cookies); m["authenticated"] != false {
		t.Error("original session still authenticated")
	}
}

// A confirmation belongs to one learner, even if its tab's cookie expires or
// another tab replaces it before DELETE arrives.
func TestDeleteAccountRequiresCurrentConfirmedLearner(t *testing.T) {
	mux := newTestMux(t, newTestAPI(t))
	alice := loginAndReturnCookies(t, mux, "confirmed@example.com")
	bob := loginAndReturnCookies(t, mux, "replacement@example.com")
	_, me := getMe(t, mux, "?session=1", alice)
	owner := me["user"].(map[string]any)["id"]
	for _, tc := range []struct {
		name    string
		cookies []*http.Cookie
		want    int
	}{
		{"expired", []*http.Cookie{{Name: "session_token", Value: "expired"}}, http.StatusUnauthorized},
		{"signed out", nil, http.StatusUnauthorized},
		{"replacement", bob, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := requestWithCookies(httptest.NewRequest(http.MethodDelete, "/api/me", nil), tc.cookies)
			req.Header.Set("Origin", "http://example.com")
			encoded, _ := json.Marshal(owner)
			req.Header.Set("X-Learner-ID", string(encoded))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
	for _, cookies := range [][]*http.Cookie{alice, bob} {
		if _, me := getMe(t, mux, "?session=1", cookies); me["authenticated"] != true {
			t.Errorf("refused deletion removed an account: %v", me)
		}
	}
}

// Browsers apply response cookies before JavaScript can discard a stale reply.
func TestSessionEndCannotExpireANewerLogin(t *testing.T) {
	for _, path := range []string{"/api/me", "/api/auth/logout"} {
		t.Run(path, func(t *testing.T) {
			mux := newTestMux(t, newTestAPI(t))
			cookies := loginAndReturnCookies(t, mux, "persist@example.com")
			var view string
			for _, c := range cookies {
				if c.Name == "history_view" {
					view = c.Value
				}
			}
			if view == "" {
				t.Fatal("missing login marker")
			}
			method := http.MethodPost
			if path == "/api/me" {
				method = http.MethodDelete
			}
			for _, expected := range []string{"stale", view} {
				req := requestWithCookies(httptest.NewRequest(method, path, nil), cookies)
				req.Header.Set("X-Session-View", expected)
				req.Header.Set("Origin", "http://example.com")
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				want := http.StatusConflict
				if expected == view {
					want = http.StatusOK
				}
				if rec.Code != want || len(rec.Header().Values("Set-Cookie")) != 0 {
					t.Fatalf("status=%d want %d with no cookie changes", rec.Code, want)
				}
				if _, m := getMe(t, mux, "?session=1", cookies); m["authenticated"] != (expected != view) {
					t.Fatal("only the confirmed login may be revoked")
				}
			}
		})
	}
}
