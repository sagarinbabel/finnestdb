package api

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"finnestdb/internal/parsecore"
	"finnestdb/internal/store"
)

// limitRecorder notes every time a handler moves the limits of its connection.
type limitRecorder struct {
	*httptest.ResponseRecorder
	reads, writes []time.Time
}

func (l *limitRecorder) SetReadDeadline(t time.Time) error {
	l.reads = append(l.reads, t)
	return nil
}

func (l *limitRecorder) SetWriteDeadline(t time.Time) error {
	l.writes = append(l.writes, t)
	return nil
}

func analyzeNothing(_ *store.DB, lang, _, _ string) (*parsecore.ParseResult, error) {
	return &parsecore.ParseResult{Lang: lang, Parser: "basic"}, nil
}

func uploadBody(t *testing.T, text string) (body, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, err := form.CreateFormFile("file", "book.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(part, text)
	_ = form.Close()
	return buf.String(), form.FormDataContentType()
}

// TestOnlyBulkRoutesOfSignedInLearnersGetLongerLimits is the whole safety
// argument: whoever may hold a connection open for minutes is known by name,
// and does it on a route that carries a book or vocabulary list. A new route or a visitor on this
// list would open the server to anyone who wants to tie it up.
func TestOnlyBulkRoutesOfSignedInLearnersGetLongerLimits(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "slow-line-routes@example.com")
	deckID := createDeckAndReturnID(t, mux, cookies, "Kirja", "Koira juoksee.")
	api.analyze = analyzeNothing

	book := strings.Repeat("sana ", 3*slowLinePiece/5)
	upload, uploadType := uploadBody(t, book)
	words := largeKnownWordsList(t, api)
	tests := []struct {
		method, path, body string
		longer             bool
	}{
		{http.MethodPost, "/api/import/extract", upload, true},
		{http.MethodPost, "/api/parse", `{"lang":"FI","text":"` + book + `"}`, true},
		{http.MethodPost, "/api/decks", `{"lang":"FI","text":"` + book + `"}`, true},
		{http.MethodPost, "/api/parse/feedback", `{"lang":"FI","parser":"basic","surface":"sana","flag_only":true,"source_text":"` + book + `"}`, true},
		{http.MethodGet, fmt.Sprintf("/api/decks/%d", deckID), "", true},
		{http.MethodPatch, fmt.Sprintf("/api/decks/%d", deckID), `{"title":"` + book + `"}`, false},
		{http.MethodGet, "/api/decks", "", false},
		{http.MethodGet, "/api/me", "", false},
		{http.MethodPost, "/api/known-words", words, true},
		{http.MethodPut, "/api/known-words", words, true},
		{http.MethodGet, "/api/known-words?lang=FI", "", true},
		{http.MethodDelete, "/api/known-words?lang=FI", "", false},
		{http.MethodPost, "/api/lemma-state", `{"lang":"FI","lemma":"` + book + `"}`, false},
		{http.MethodPost, "/api/auth/login", `{"email":"` + book + `"}`, false},
	}
	server := &http.Server{ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second}
	for _, tc := range tests {
		for _, signedIn := range []bool{true, false} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req = req.WithContext(context.WithValue(req.Context(), http.ServerContextKey, server))
			if tc.path == "/api/import/extract" {
				req.Header.Set("Content-Type", uploadType)
			}
			if signedIn {
				for _, c := range cookies {
					req.AddCookie(c)
				}
			}
			rec := &limitRecorder{ResponseRecorder: httptest.NewRecorder()}
			mux.ServeHTTP(rec, req)

			want := signedIn && tc.longer
			if want && rec.Code != http.StatusOK {
				t.Errorf("%s %s: status=%d body=%q", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			if got := len(rec.writes) > 0; got != want {
				t.Errorf("%s %s signed in=%v: longer limit for the answer=%v want %v", tc.method, tc.path, signedIn, got, want)
			}
			if got := len(rec.reads) > 0; got != (want && tc.body != "") {
				t.Errorf("%s %s signed in=%v: longer limit for the body=%v want %v", tc.method, tc.path, signedIn, got, want)
			}
		}
	}
	if api.slowLines.all != 0 || len(api.slowLines.held) != 0 {
		t.Fatalf("places still taken after every request ended: %d, %v", api.slowLines.all, api.slowLines.held)
	}
}

// TestSlowLinePlacesRunOut: one account, or many together, can only hold so
// many connections for minutes. The next request is served with the server's
// own limits, not refused.
func TestSlowLinePlacesRunOut(t *testing.T) {
	server := &http.Server{ReadTimeout: time.Second, WriteTimeout: time.Second}
	s := newSlowLines()
	allowed := func(userID int64) (bool, func()) {
		req := httptest.NewRequest(http.MethodPost, "/api/parse", nil)
		req = req.WithContext(context.WithValue(req.Context(), http.ServerContextKey, server))
		rec := httptest.NewRecorder()
		w, done := s.allow(rec, req, &AuthContext{UserID: userID})
		return w != http.ResponseWriter(rec), done
	}
	var last func()
	taken := 0
	for user := int64(1); taken < slowLinesInAll; user++ {
		for i := 0; i < slowLinesPerAccount && taken < slowLinesInAll; i++ {
			ok, done := allowed(user)
			if !ok {
				t.Fatalf("account %d, request %d: no place although only %d are taken", user, i+1, taken)
			}
			last = done
			taken++
		}
		if ok, _ := allowed(user); ok {
			t.Fatalf("account %d got more than %d places", user, slowLinesPerAccount)
		}
	}
	if ok, _ := allowed(999); ok {
		t.Fatalf("more than %d places in all", slowLinesInAll)
	}
	last()
	if ok, _ := allowed(999); !ok {
		t.Fatal("a place that was given back should be free again")
	}
}

// A syscall or JSON encoder may split a piece at any byte. Give a learner
// credit for every completed piece, but never renew just for a small write.
func TestSlowLineProgressAcrossCalls(t *testing.T) {
	server := &http.Server{ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second}
	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(strings.Repeat("x", 3*slowLinePiece)))
	req = req.WithContext(context.WithValue(req.Context(), http.ServerContextKey, server))
	rec := &limitRecorder{ResponseRecorder: httptest.NewRecorder()}
	w, done := newSlowLines().allow(rec, req, &AuthContext{UserID: 1})
	defer done()
	buf := make([]byte, 3*slowLinePiece/4)
	for i := 0; i < 3; i++ {
		if _, err := io.ReadFull(req.Body, buf); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.reads) != 2 {
		t.Errorf("two complete pieces received across reads, got %d deadline changes", len(rec.reads))
	}
	for _, size := range []int{1, 1, slowLinePiece - 2, 1} {
		if _, err := w.Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.writes) != 2 {
		t.Errorf("one full piece and one byte sent, want two deadlines, got %d", len(rec.writes))
	}
}

const testLimit = 500 * time.Millisecond

// slowLineServer is a real server with short limits. ended gets the time each
// request took, which the client cannot see when its connection is cut.
func slowLineServer(t *testing.T, api *API, mux http.Handler) (addr string, ended chan time.Duration) {
	t.Helper()
	ended = make(chan time.Duration, 10)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		defer func() { ended <- time.Since(start) }()
		mux.ServeHTTP(w, r)
	}))
	srv.Config.ReadTimeout = testLimit
	srv.Config.WriteTimeout = testLimit
	srv.Config.ConnContext = SlowLineConnContext
	srv.Config.IdleTimeout = time.Minute
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), ended
}

type slowClient struct {
	net.Conn
	t       *testing.T
	in      *bufio.Reader
	cookies []*http.Cookie
}

const slowClientReadBuffer = 16 << 10

var slowClientDialer net.Dialer // Linux sets the buffer before connect in slow_line_linux_test.go.

func newSlowClient(t *testing.T, addr string, cookies []*http.Cookie) *slowClient {
	t.Helper()
	conn, err := slowClientDialer.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if slowClientDialer.Control == nil {
		if err := conn.(*net.TCPConn).SetReadBuffer(slowClientReadBuffer); err != nil {
			t.Fatal(err)
		}
	}
	return &slowClient{conn, t, bufio.NewReader(conn), cookies}
}

// send sends the head of a request at once and the body in pieces with a pause
// after each. It stops when the server has closed the connection.
func (c *slowClient) send(path, body string, piece int, pause time.Duration) {
	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n", path, len(body))
	for _, cookie := range c.cookies {
		head += "Cookie: " + cookie.Name + "=" + cookie.Value + "\r\n"
	}
	if _, err := io.WriteString(c, head+"\r\n"); err != nil {
		return
	}
	for len(body) > 0 {
		n := min(piece, len(body))
		if _, err := io.WriteString(c, body[:n]); err != nil {
			return
		}
		body = body[n:]
		time.Sleep(pause)
	}
}

// take reads the answer in pieces with a pause after each.
func (c *slowClient) take(piece int64, pause time.Duration) {
	for {
		if _, err := io.CopyN(io.Discard, c.in, piece); err != nil {
			return
		}
		time.Sleep(pause)
	}
}

func (c *slowClient) status() int {
	resp, err := http.ReadResponse(c.in, nil)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return 0
	}
	return resp.StatusCode
}

// TestSlowUploadFinishes sends a book over a line that needs three times the
// read limit for it. The learner's text must get through and, although the
// limits moved, be parsed after a wait longer than a limit. On the same
// connection the next request must work, with the server's own limits again. A
// visitor is cut off as before.
func TestSlowUploadFinishes(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = analyzeNothing
	api.parserLimiter = newParserLimiter(1, 10*testLimit)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "slow-line-upload@example.com")
	addr, ended := slowLineServer(t, api, mux)
	book := `{"lang":"FI","text":"` + strings.Repeat("a", 15*slowLinePiece) + `"}`

	visitor := newSlowClient(t, addr, nil)
	visitor.send("/api/parse", book, slowLinePiece, testLimit/5)
	if got := visitor.status(); got == http.StatusOK {
		t.Error("a visitor's slow upload got through; only signed-in learners may take longer")
	}

	release, _ := api.parserLimiter.acquire(context.Background(), false)
	learner := newSlowClient(t, addr, cookies)
	learner.send("/api/parse", book, slowLinePiece, testLimit/5)
	time.AfterFunc(2*testLimit, release) // the parser is busy for longer than the read limit
	if got := learner.status(); got != http.StatusOK {
		t.Fatalf("slow upload: status=%d want %d", got, http.StatusOK)
	}
	time.Sleep(2 * testLimit)
	learner.send("/api/parse", `{"lang":"FI","text":"hei"}`, 1000, 0)
	if got := learner.status(); got != http.StatusOK {
		t.Fatalf("next request on the same connection: status=%d want %d", got, http.StatusOK)
	}
	for i := 0; i < 3; i++ {
		<-ended
	}
	learner.send("/api/lemma-state", book, slowLinePiece, testLimit/5)
	if took := <-ended; took > 2*testLimit {
		t.Errorf("next request, to a route without books, could take %v; the server's limit is %v", took, testLimit)
	}
}

func largeKnownWordsList(t *testing.T, api *API) string {
	t.Helper()
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatal(err)
	}
	if err := api.store.UpsertForm("kissoja", "kissa", "NOUN", "FI"); err != nil {
		t.Fatal(err)
	}
	return `{"lang":"FI","words":[` + strings.Repeat(`"kissoja",`, 80_000) + `"kissoja"]}`
}

// A large list used to time out mid-upload even when every piece arrived
// promptly. Check the actual saved lemma as well as the HTTP response.
func TestSlowKnownWordsImportFinishes(t *testing.T) {
	api := newTestAPI(t)
	body := largeKnownWordsList(t, api)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "slow-word-list@example.test")
	addr, _ := slowLineServer(t, api, mux)
	client := newSlowClient(t, addr, cookies)
	client.send("/api/known-words", body, slowLinePiece, testLimit/5)
	if got := client.status(); got != http.StatusOK {
		t.Fatalf("slow word list: status=%d", got)
	}
	check := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	for _, cookie := range cookies {
		check.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, check)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"lemma":"kissa"`) {
		t.Fatalf("word list after slow import: %d %s", rec.Code, rec.Body.String())
	}
}

// TestSlowAnswerFinishes takes an answer over a line that needs three times
// the write limit for it.
func TestSlowAnswerFinishes(t *testing.T) {
	api := newTestAPI(t)
	mux := http.NewServeMux()
	answer := strings.Repeat("a", 24<<20)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		auth, _ := api.getCurrentUser(r)
		w, done := api.slowLines.allow(w, r, auth)
		defer done()
		writeJSON(w, http.StatusOK, answer)
	})
	cookies := loginAndReturnCookies(t, newTestMux(t, api), "slow-line-answer@example.com")
	addr, _ := slowLineServer(t, api, mux)

	take := func(cookies []*http.Cookie) int64 {
		c := newSlowClient(t, addr, cookies)
		c.send("/", "", 1, 0)
		resp, err := http.ReadResponse(c.in, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var got int64
		for {
			n, err := io.CopyN(io.Discard, resp.Body, int64(len(answer)/15))
			got += n
			if err != nil {
				return got
			}
			time.Sleep(testLimit / 5)
		}
	}
	if got := take(nil); got > int64(len(answer)) {
		t.Error("a visitor's slow download got through; only signed-in learners may take longer")
	}
	if got := take(cookies); got <= int64(len(answer)) {
		t.Errorf("slow download was cut after %d of %d bytes", got, len(answer))
	}
}

// TestSlowLineIsNotAnOpenDoor: a signed-in client that stands still or drips
// is cut when the server's own limit runs out, as everyone was before, and one
// that keeps going at a fair speed is cut at the total limit.
func TestSlowLineIsNotAnOpenDoor(t *testing.T) {
	api := newTestAPI(t)
	api.slowLines.most = 5 * testLimit
	// An answer too large for the buffers of the connection.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		auth, _ := api.getCurrentUser(r)
		w, done := api.slowLines.allow(w, r, auth)
		defer done()
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, strings.Repeat("a", 24<<20))
	})
	cookies := loginAndReturnCookies(t, newTestMux(t, api), "slow-line-abuse@example.com")
	addr, ended := slowLineServer(t, api, mux)

	big := strings.Repeat("a", 100*slowLinePiece)
	soon, late := [2]time.Duration{testLimit / 2, 3 * testLimit}, [2]time.Duration{4 * testLimit, 8 * testLimit}
	tests := []struct {
		name string
		run  func(c *slowClient)
		cut  [2]time.Duration
	}{
		{"sends one byte", func(c *slowClient) { c.send("/", big, 1, 9*testLimit) }, soon},
		{"stops sending half way", func(c *slowClient) { c.send("/", big, 2*slowLinePiece, 9*testLimit) }, soon},
		{"sends in drips", func(c *slowClient) { c.send("/", big, 100, testLimit/50) }, soon},
		{"sends for ever", func(c *slowClient) { c.send("/", big, slowLinePiece, testLimit/7) }, late},
		{"never reads", func(c *slowClient) { c.send("/", "", 1, 0) }, soon},
		{"reads in drips", func(c *slowClient) { c.send("/", "", 1, 0); c.take(100, testLimit/50) }, soon},
		{"reads for ever", func(c *slowClient) { c.send("/", "", 1, 0); c.take(2*slowLinePiece, testLimit/7) }, late},
	}
	for _, tc := range tests {
		c := newSlowClient(t, addr, cookies)
		go tc.run(c)
		select {
		case took := <-ended:
			if took < tc.cut[0] || took > tc.cut[1] {
				t.Errorf("client that %s was cut after %v, want between %v and %v", tc.name, took, tc.cut[0], tc.cut[1])
			}
		case <-time.After(20 * testLimit):
			t.Fatalf("client that %s was never cut", tc.name)
		}
		c.Close()
	}
}
