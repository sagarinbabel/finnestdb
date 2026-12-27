package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"finnestdb/internal/parsecore"
	"finnestdb/internal/store"
)

// endsAfter is a request context that ends at its n-th check, so a test can
// stop a parse at every possible point instead of racing a timer.
type endsAfter struct {
	context.Context
	left int
}

func (c *endsAfter) Err() error {
	if c.left <= 0 {
		return context.Canceled
	}
	c.left--
	return nil
}

// seedAbandonedWords adds words that each have two meanings, so a signed-in
// parse goes through every lookup, and returns them.
func seedAbandonedWords(t *testing.T, api *API) []string {
	t.Helper()
	var words []string
	for i := 0; i < 12; i++ {
		w := fmt.Sprintf("zorb%c", 'a'+i)
		words = append(words, w)
		for _, pos := range []string{"NOUN", "VERB"} {
			seedForm(t, api, w, w, pos, "FI")
			seedLemma(t, api, w, pos, "gloss "+w+" "+pos, "FI")
		}
	}
	return words
}

// comparableParse decodes a reply without its timing, and with its word lists
// in a fixed order.
func comparableParse(t *testing.T, body []byte) ParseResponse {
	t.Helper()
	var resp ParseResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode parse: %v; body=%q", err, body)
	}
	resp.ParseDurationMs = 0
	resp.Stats.Timings = parsecore.ParseTimings{}
	order := func(ws []WordEntry) {
		sort.Slice(ws, func(i, j int) bool {
			return ws[i].Lemma+"/"+ws[i].POS < ws[j].Lemma+"/"+ws[j].POS
		})
	}
	order(resp.Words)
	for i := range resp.Chapters {
		order(resp.Chapters[i].Words)
	}
	return resp
}

func postParse(ctx context.Context, url, body string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/api/parse", strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// When the sender closes the connection mid-parse, the server must stop
// looking words up and give the slot to the next person, whose reply is whole.
func TestAbandonedParseStopsAndFreesItsSlot(t *testing.T) {
	api := newTestAPI(t)
	words := seedAbandonedWords(t, api)
	api.parserLimiter = newParserLimiter(1, 2*time.Second)
	srv := httptest.NewServer(newTestMux(t, api))
	defer srv.Close()
	body := fmt.Sprintf(`{"lang":"FI","text":%q}`, strings.Join(words, " ")+".")

	status, first, err := postParse(context.Background(), srv.URL, body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reference parse: status %d, err %v", status, err)
	}
	want := comparableParse(t, first)
	if len(want.Words) < len(words) {
		t.Fatalf("reference parse has %d words, want at least %d", len(want.Words), len(words))
	}

	type outcome struct {
		lookedUp int
		err      error
	}
	started, done := make(chan struct{}), make(chan outcome, 1)
	analyze := api.analyze
	api.analyze = func(db *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		close(started)
		// Stand in for a long parse: wait until the server has noticed.
		for deadline := time.Now().Add(3 * time.Second); db.RequestErr() == nil && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		res, err := analyze(db, lang, text, parser)
		done <- outcome{len(db.BatchLookupForms(words, lang, "custom")), err}
		return res, err
	}
	ctx, hangUp := context.WithCancel(context.Background())
	go func() { <-started; hangUp() }()
	if _, _, err := postParse(ctx, srv.URL, body); err == nil {
		t.Fatal("the abandoned request got a reply; it was meant to be cut off")
	}
	got := <-done
	if got.lookedUp != 0 || got.err == nil {
		t.Errorf("after the sender left, %d words were looked up and the parse returned err=%v; want 0 and an error", got.lookedUp, got.err)
	}

	api.analyze = analyze
	status, next, err := postParse(context.Background(), srv.URL, body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("parse after an abandoned one: status %d, err %v", status, err)
	}
	if !reflect.DeepEqual(comparableParse(t, next), want) {
		t.Error("parse after an abandoned one differs from the first")
	}
}

// Lookups that stop early return partial maps without an error, so the danger
// is a reply that looks fine but has words missing. End the request at every
// single check in turn: each must give either the whole reply or a failure,
// and give its slot back.
func TestParseIsNeverPartialWhereverTheRequestEnds(t *testing.T) {
	api := newTestAPI(t)
	words := seedAbandonedWords(t, api)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "abandoned@example.test")
	limit := newFixedWindowRateLimiter(1_000_000, time.Minute)
	api.rateLimits.parseIP, api.rateLimits.parseAccount = limit, limit
	api.parserLimiter = newParserLimiter(1, 20*time.Millisecond)

	text := strings.Join(words[:6], " ") + ". " + strings.Join(words[6:], " ") + "."
	for _, parser := range []string{"basic", "custom"} {
		for name, body := range map[string]string{
			"text":     fmt.Sprintf(`{"lang":"FI","parser":%q,"text":%q}`, parser, text),
			"chapters": fmt.Sprintf(`{"lang":"FI","parser":%q,"chapters":[{"title":"a","text":%q},{"title":"b","text":%q}]}`, parser, text, text),
		} {
			t.Run(parser+" "+name, func(t *testing.T) {
				parse := func(ctx context.Context) *httptest.ResponseRecorder {
					req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(body)).WithContext(ctx)
					req.Header.Set("Content-Type", "application/json")
					for _, c := range cookies {
						req.AddCookie(c)
					}
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, req)
					if n := len(api.parserLimiter.total); n != 0 {
						t.Fatalf("%d parser slots still held after the request returned", n)
					}
					return rec
				}
				want := comparableParse(t, parse(context.Background()).Body.Bytes())
				if len(want.AmbiguousSurfaces) != len(words) {
					t.Fatalf("reference parse has %d ambiguous words, want %d", len(want.AmbiguousSurfaces), len(words))
				}

				checks := 0
				for ; ; checks++ {
					rec := parse(&endsAfter{context.Background(), checks})
					if rec.Code == statusClientClosedRequest {
						continue
					}
					if rec.Code != http.StatusOK {
						t.Fatalf("ended at check %d: status %d body %q", checks, rec.Code, rec.Body.String())
					}
					if !reflect.DeepEqual(comparableParse(t, rec.Body.Bytes()), want) {
						t.Fatalf("ended at check %d: got a 200 with a partial reply", checks)
					}
					break
				}
				// Four passes over the words: forms, glosses, all forms, ambiguity.
				if checks < 4*len(words) {
					t.Errorf("parse looked at the request only %d times for %d words", checks, len(words))
				}
			})
		}
	}
}

// The server's read timeout covers the upload, not the parse. A client that is
// still waiting must get its reply however long the parse takes.
func TestSlowParseSurvivesTheReadTimeout(t *testing.T) {
	api := newTestAPI(t)
	words := seedAbandonedWords(t, api)
	analyze := api.analyze
	api.analyze = func(db *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		time.Sleep(400 * time.Millisecond)
		return analyze(db, lang, text, parser)
	}
	srv := httptest.NewUnstartedServer(newTestMux(t, api))
	srv.Config.ReadTimeout = 100 * time.Millisecond
	srv.Start()
	defer srv.Close()

	status, b, err := postParse(context.Background(), srv.URL, fmt.Sprintf(`{"lang":"FI","text":%q}`, strings.Join(words, " ")+"."))
	if err != nil || status != http.StatusOK {
		t.Fatalf("status %d, err %v, body %q", status, err, b)
	}
	if got := comparableParse(t, b); len(got.Words) < len(words) {
		t.Errorf("got %d words, want at least %d", len(got.Words), len(words))
	}
}
