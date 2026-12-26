package api

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"finnestdb/internal/store"
)

// Why it matters: the browser drops its cookie a fixed time after login, while
// the server keeps its own expiry and may renew that late. If the server's ever
// came first, a learner with a valid cookie would be signed out mid-session.
func TestStoredSessionOutlivesTheBrowserCookie(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cookie.db")
	db, err := store.NewDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mux := newTestMux(t, NewAPI(db))
	raw, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	loginStarted := time.Now()
	var cookie *http.Cookie
	for _, c := range loginAndReturnCookies(t, mux, "cookie@example.com") {
		if c.Name == sessionCookieName {
			cookie = c
		}
	}
	if cookie == nil || cookie.MaxAge <= 0 {
		t.Fatalf("login set cookie %+v, want one with a lifetime", cookie)
	}
	cookieEnds := loginStarted.Add(time.Duration(cookie.MaxAge) * time.Second)

	check := func(when string) {
		t.Helper()
		var stored time.Time
		if err := raw.QueryRow(`SELECT expires_at FROM user_sessions ORDER BY id DESC LIMIT 1`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored.Before(cookieEnds) {
			t.Errorf("%s: the server forgets the session at %v, before the cookie ends at %v", when, stored, cookieEnds)
		}
	}
	check("after login")

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me = %d", rec.Code)
	}
	check("after a signed-in request")
}
