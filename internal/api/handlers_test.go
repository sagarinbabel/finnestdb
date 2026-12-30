package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"finnestdb/internal/parsecore"
	"finnestdb/internal/store"
)

func newTestAPI(t *testing.T) *API {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := store.NewDB(dbPath)
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}

	return NewAPI(db)
}

func newTestMux(t *testing.T, api *API) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	api.SetupRoutes(mux)
	return mux
}

func TestHandleParseRejectsInvalidRequests(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	tests := []struct {
		name       string
		method     string
		body       string
		wantStatus int
		wantBody   string
	}{
		{
			name:       "wrong method",
			method:     http.MethodGet,
			wantStatus: http.StatusMethodNotAllowed,
			wantBody:   "Method not allowed",
		},
		{
			name:       "invalid json",
			method:     http.MethodPost,
			body:       "{",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid request",
		},
		{
			name:       "invalid language",
			method:     http.MethodPost,
			body:       `{"lang":"SV","text":"hei"}`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Language must be FI or ET",
		},
		{
			name:       "missing text and chapters",
			method:     http.MethodPost,
			body:       `{"lang":"FI","text":""}`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Text or chapters is required",
		},
		{
			name:       "both text and chapters",
			method:     http.MethodPost,
			body:       `{"lang":"FI","text":"hi","chapters":[{"title":"A","text":"hello"}]}`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Provide either text or chapters, not both",
		},
		{
			name:       "unsupported parser",
			method:     http.MethodPost,
			body:       `{"lang":"FI","text":"kissa","parser":"bogus"}`,
			wantStatus: http.StatusBadRequest,
			wantBody:   `unsupported parser "bogus"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/api/parse", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()

			mux.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status=%d want %d", rec.Code, tt.wantStatus)
			}
			if !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Fatalf("body=%q does not contain %q", rec.Body.String(), tt.wantBody)
			}
		})
	}
}

func TestHandleParseRejectsOversizedJSONBeforeAnalyze(t *testing.T) {
	api := newTestAPI(t)
	called := false
	api.analyze = func(_ *store.DB, _, _, _ string) (*parsecore.ParseResult, error) {
		called = true
		return nil, fmt.Errorf("analyze should not run")
	}
	mux := newTestMux(t, api)

	body := `{"lang":"FI","text":"` + strings.Repeat("a", maxJSONBodyBytes) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(body))
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d", rec.Code, http.StatusBadRequest)
	}
	if called {
		t.Fatal("analyze was called for oversized request body")
	}
}

func TestHandleParseRateLimitRunsBeforeAnalyze(t *testing.T) {
	api := newTestAPI(t)
	api.rateLimits.parseIP = newFixedWindowRateLimiter(1, time.Hour)
	api.rateLimits.parseAccount = newFixedWindowRateLimiter(100, time.Hour)
	called := false
	api.analyze = func(_ *store.DB, _, _, _ string) (*parsecore.ParseResult, error) {
		called = true
		return nil, fmt.Errorf("analyze should not run")
	}
	mux := newTestMux(t, api)

	first := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{`))
	firstRec := httptest.NewRecorder()
	mux.ServeHTTP(firstRec, first)
	if firstRec.Code != http.StatusBadRequest {
		t.Fatalf("first status=%d want 400 body=%q", firstRec.Code, firstRec.Body.String())
	}

	second := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"kissa"}`))
	secondRec := httptest.NewRecorder()
	mux.ServeHTTP(secondRec, second)
	if secondRec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status=%d want 429 body=%q", secondRec.Code, secondRec.Body.String())
	}
	if called {
		t.Fatal("analyze was called after parse rate limit was exceeded")
	}
}

func TestHandleParseRateLimitIgnoresSpoofedForwardedFor(t *testing.T) {
	t.Setenv("FINNESTDB_TRUST_FORWARD_HEADERS", "")
	api := newTestAPI(t)
	api.rateLimits.parseIP = newFixedWindowRateLimiter(1, time.Hour)
	api.rateLimits.parseAccount = newFixedWindowRateLimiter(100, time.Hour)
	called := false
	api.analyze = func(_ *store.DB, _, _, _ string) (*parsecore.ParseResult, error) {
		called = true
		return nil, fmt.Errorf("analyze should not run")
	}
	mux := newTestMux(t, api)

	first := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{`))
	first.RemoteAddr = "198.51.100.20:1234"
	first.Header.Set("X-Forwarded-For", "203.0.113.10")
	firstRec := httptest.NewRecorder()
	mux.ServeHTTP(firstRec, first)
	if firstRec.Code != http.StatusBadRequest {
		t.Fatalf("first status=%d want 400 body=%q", firstRec.Code, firstRec.Body.String())
	}

	second := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"kissa"}`))
	second.RemoteAddr = "198.51.100.20:1234"
	second.Header.Set("X-Forwarded-For", "203.0.113.11")
	secondRec := httptest.NewRecorder()
	mux.ServeHTTP(secondRec, second)
	if secondRec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status=%d want 429 body=%q", secondRec.Code, secondRec.Body.String())
	}
	if called {
		t.Fatal("analyze was called after parse rate limit was exceeded")
	}
}

func TestHandleParseReturnsJSONResponse(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		if parser == "" {
			parser = "basic"
		}
		return &parsecore.ParseResult{
			Lang:            lang,
			Parser:          parser,
			TotalTokens:     3,
			ParseDurationNs: 17_000_000,
			Stats: parsecore.ParseStats{
				UniqueForms:      2,
				TotalSentences:   1,
				ResolvedTokens:   2,
				UnresolvedTokens: 1,
				SourceCounts: map[string]int{
					"dict": 2,
					"stub": 1,
				},
				Timings: parsecore.ParseTimings{
					AnalyzeNs:          5_000_000,
					LookupFormsNs:      4_000_000,
					LookupGlossesNs:    3_000_000,
					ResolveSentencesNs: 2_000_000,
					EnrichWordsNs:      1_000_000,
					TotalNs:            17_000_000,
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "kissa", POS: "NOUN", Forms: []string{"Kissa"}, Count: 1, Gloss: "cat"},
				{Lemma: "juosta", POS: "VERB", Forms: []string{"juoksee"}, Count: 1, Gloss: "run"},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"Kissa juoksee."}`))
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.Contains(got, "application/json") {
		t.Fatalf("content-type=%q want application/json", got)
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Lang != "FI" {
		t.Fatalf("lang=%q want FI", resp.Lang)
	}
	if resp.ParseID != nil {
		t.Fatalf("parse_id=%d want nil for anonymous parse", *resp.ParseID)
	}
	if resp.TotalTokens != 3 {
		t.Fatalf("total_tokens=%d want 3", resp.TotalTokens)
	}
	if resp.ParseDurationMs != 17 {
		t.Fatalf("parse_duration_ms=%v want 17", resp.ParseDurationMs)
	}
	if resp.Stats.UniqueForms != 2 {
		t.Fatalf("stats.unique_forms=%d want 2", resp.Stats.UniqueForms)
	}
	if resp.Stats.ResolvedTokens != 2 {
		t.Fatalf("stats.resolved_tokens=%d want 2", resp.Stats.ResolvedTokens)
	}
	if resp.Stats.Timings.TotalNs != 17_000_000 {
		t.Fatalf("stats.timings.total_ns=%d want 17_000_000", resp.Stats.Timings.TotalNs)
	}
	if len(resp.Words) != 2 {
		t.Fatalf("words=%d want 2", len(resp.Words))
	}
	if resp.Words[0].Lemma != "kissa" {
		t.Fatalf("first lemma=%q want kissa", resp.Words[0].Lemma)
	}
}

// TestHandleParseAnonymousCapRejectsOversizedTextBeforeAnalyze proves the
// stricter anonymous text-size cap is enforced before any parser work: an
// unauthenticated request over the cap gets a 400 naming the limit, and
// analyze never runs. This is a launch-gate abuse control - if it silently
// stopped enforcing, anonymous visitors could hammer the parser with
// signed-in-sized (1.5M) payloads.
func TestHandleParseAnonymousCapRejectsOversizedTextBeforeAnalyze(t *testing.T) {
	api := newTestAPI(t)
	api.anonMaxChars = 10
	called := false
	api.analyze = func(_ *store.DB, _, _, _ string) (*parsecore.ParseResult, error) {
		called = true
		return nil, fmt.Errorf("analyze should not run for over-cap anonymous parse")
	}
	mux := newTestMux(t, api)

	body := `{"lang":"FI","text":"` + strings.Repeat("a", 11) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if called {
		t.Fatal("analyze ran for an over-cap anonymous parse")
	}
	var resp struct {
		Error        string `json:"error"`
		AnonMaxChars int    `json:"anon_max_chars"`
		Chars        int    `json:"chars"`
	}
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if resp.AnonMaxChars != 10 {
		t.Fatalf("anon_max_chars=%d want 10", resp.AnonMaxChars)
	}
	if resp.Chars != 11 {
		t.Fatalf("chars=%d want 11", resp.Chars)
	}
	if !strings.Contains(resp.Error, "10 characters") || !strings.Contains(strings.ToLower(resp.Error), "sign up") {
		t.Fatalf("error=%q want it to name the 10-char limit and suggest signing up", resp.Error)
	}
}

// TestHandleParseAnonymousCapAllowsAtLimit confirms a request exactly at the
// cap is accepted (boundary check - off-by-one here would either over- or
// under-restrict every anonymous parse).
func TestHandleParseAnonymousCapAllowsAtLimit(t *testing.T) {
	api := newTestAPI(t)
	api.anonMaxChars = 10
	called := false
	api.analyze = func(_ *store.DB, lang, _, _ string) (*parsecore.ParseResult, error) {
		called = true
		return &parsecore.ParseResult{Lang: lang, Parser: "basic"}, nil
	}
	mux := newTestMux(t, api)

	body := `{"lang":"FI","text":"` + strings.Repeat("a", 10) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !called {
		t.Fatal("analyze should have run for an at-limit anonymous parse")
	}
}

// TestHandleParseAnonymousCapDoesNotApplyToSignedIn proves the anonymous cap
// leaves signed-in parsing at its 1.5M ceiling: a logged-in request far over
// the tiny anonymous cap still reaches analyze.
func TestHandleParseAnonymousCapDoesNotApplyToSignedIn(t *testing.T) {
	api := newTestAPI(t)
	api.anonMaxChars = 10
	called := false
	api.analyze = func(_ *store.DB, lang, _, _ string) (*parsecore.ParseResult, error) {
		called = true
		return &parsecore.ParseResult{Lang: lang, Parser: "custom"}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "anon-cap-signed-in@example.com")

	body := `{"lang":"FI","text":"` + strings.Repeat("a", 5000) + `","parser":"custom"}`
	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(body))
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !called {
		t.Fatal("analyze should have run for a signed-in parse over the anonymous cap")
	}
}

// TestHandleMeSurfacesAnonMaxChars confirms /api/me carries the cap so the
// landing parse form can render an accurate char counter for anonymous
// visitors without a dedicated config endpoint.
func TestHandleMeSurfacesAnonMaxChars(t *testing.T) {
	api := newTestAPI(t)
	api.anonMaxChars = 12345
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}
	var resp MeResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode /api/me: %v", err)
	}
	if resp.Authenticated {
		t.Fatal("expected anonymous /api/me response")
	}
	if resp.AnonMaxChars != 12345 {
		t.Fatalf("anon_max_chars=%d want 12345", resp.AnonMaxChars)
	}
}

func TestHandleParseChaptersPayloadReturnsPerChapterWordsAndState(t *testing.T) {
	api := newTestAPI(t)
	textCalled := 0
	api.analyze = func(_ *store.DB, _, _, _ string) (*parsecore.ParseResult, error) {
		textCalled++
		return nil, nil
	}
	idx := func(i int) *int { return &i }
	api.analyzeChapters = func(_ *store.DB, lang string, chapters []parsecore.ChapterInput, parser string) (*parsecore.ParseResult, error) {
		if parser == "" {
			parser = "custom"
		}
		// Two chapters, three sentences, two of which belong to chapter 0.
		// kissa appears in both chapters so the per-chapter Words split must
		// not just be a filter on whole-book Words.
		return &parsecore.ParseResult{
			Lang:            lang,
			Parser:          parser,
			TotalTokens:     5,
			ParseDurationNs: 12_000_000,
			Stats:           parsecore.ParseStats{},
			Sentences: []parsecore.SentenceResult{
				{
					Text:       "Kissa juoksee.",
					ChapterIdx: idx(0),
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN", Resolved: true},
						{Form: "juoksee", Lemma: "juosta", POS: "VERB", Resolved: true},
					},
				},
				{
					Text:       "Lisää kissoja.",
					ChapterIdx: idx(0),
					Tokens: []parsecore.TokenResult{
						{Form: "kissoja", Lemma: "kissa", POS: "NOUN", Resolved: true},
					},
				},
				{
					Text:       "Kissa nukkuu.",
					ChapterIdx: idx(1),
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN", Resolved: true},
						{Form: "nukkuu", Lemma: "nukkua", POS: "VERB", Resolved: true},
					},
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "kissa", POS: "NOUN", Forms: []string{"Kissa", "kissoja"}, Count: 3},
				{Lemma: "juosta", POS: "VERB", Forms: []string{"juoksee"}, Count: 1},
				{Lemma: "nukkua", POS: "VERB", Forms: []string{"nukkuu"}, Count: 1},
			},
			Chapters: []parsecore.ChapterResult{
				{Title: "First", CharCount: 30, SentenceCount: 2, TokenCount: 3, ResolvedTokens: 3},
				{Title: "Second", CharCount: 15, SentenceCount: 1, TokenCount: 2, ResolvedTokens: 2},
			},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "chapters-user@example.com")

	// Pre-mark kissa as known so we can verify learning_state propagates onto
	// the per-chapter Words too, not just the whole-book Words.
	markReq := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`))
	for _, c := range cookies {
		markReq.AddCookie(c)
	}
	if markRec := httptest.NewRecorder(); true {
		mux.ServeHTTP(markRec, markReq)
		if markRec.Code != http.StatusOK {
			t.Fatalf("mark kissa known: status=%d body=%q", markRec.Code, markRec.Body.String())
		}
	}

	body := `{"lang":"FI","parser":"custom","chapters":[{"title":"First","text":"Kissa juoksee. Lisää kissoja."},{"title":"Second","text":"Kissa nukkuu."}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(body))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	if textCalled != 0 {
		t.Fatalf("analyze (text path) was called %d times; chapters payload must not fall through to the text analyzer", textCalled)
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Chapters) != 2 {
		t.Fatalf("len(chapters)=%d want 2", len(resp.Chapters))
	}
	// Per-chapter Words must be populated by the handler's per-chapter
	// expansion pass - the mock doesn't pre-fill Words on Chapters[].
	if len(resp.Chapters[0].Words) == 0 {
		t.Fatalf("chapter 0 has no Words; handler should re-aggregate per chapter")
	}
	if len(resp.Chapters[1].Words) == 0 {
		t.Fatalf("chapter 1 has no Words; handler should re-aggregate per chapter")
	}
	// Kissa and kissoja share a lemma but must be separate actions.
	if resp.Chapters[0].LemmaCount != 2 || len(resp.Chapters[0].Words) != 3 {
		t.Fatalf("chapter 0 lemma_count=%d but len(words)=%d", resp.Chapters[0].LemmaCount, len(resp.Chapters[0].Words))
	}
	// kissa must appear in both chapters' Words (it's in both).
	kissaIn := func(words []WordEntry) bool {
		for _, w := range words {
			if w.Lemma == "kissa" && w.POS == "NOUN" {
				return true
			}
		}
		return false
	}
	if !kissaIn(resp.Chapters[0].Words) || !kissaIn(resp.Chapters[1].Words) {
		t.Fatalf("kissa missing from a chapter's words; ch0=%+v ch1=%+v", resp.Chapters[0].Words, resp.Chapters[1].Words)
	}
	// nukkua must appear ONLY in chapter 1, never in chapter 0.
	for _, w := range resp.Chapters[0].Words {
		if w.Lemma == "nukkua" {
			t.Fatalf("nukkua leaked into chapter 0; sentence subset is broken")
		}
	}
	// learning_state must apply to both whole-book and per-chapter kissa.
	wholeBookKissaKnown := false
	for _, w := range resp.Words {
		if w.Lemma == "kissa" && w.POS == "NOUN" && w.LearningState == "known" {
			wholeBookKissaKnown = true
		}
	}
	if !wholeBookKissaKnown {
		t.Fatalf("whole-book kissa missing learning_state=known: %+v", resp.Words)
	}
	for chIdx, ch := range resp.Chapters {
		gotKnown := false
		for _, w := range ch.Words {
			if w.Forms[0] == "kissoja" && w.LearningState != "" {
				t.Fatal("kissa must not cover kissoja")
			}
			if w.Lemma == "kissa" && w.POS == "NOUN" && w.LearningState == "known" {
				gotKnown = true
			}
		}
		if !gotKnown {
			t.Fatalf("chapter %d kissa missing learning_state=known: %+v", chIdx, ch.Words)
		}
	}
}

func TestHandleParseChaptersPayloadKeepsEmptyChapterWordsEmpty(t *testing.T) {
	api := newTestAPI(t)
	idx := func(i int) *int { return &i }
	api.analyzeChapters = func(_ *store.DB, lang string, chapters []parsecore.ChapterInput, parser string) (*parsecore.ParseResult, error) {
		if parser == "" {
			parser = "custom"
		}
		return &parsecore.ParseResult{
			Lang:            lang,
			Parser:          parser,
			TotalTokens:     1,
			ParseDurationNs: 4_000_000,
			Sentences: []parsecore.SentenceResult{
				{
					Text:       "Kissa.",
					ChapterIdx: idx(0),
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN", Resolved: true},
					},
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "kissa", POS: "NOUN", Forms: []string{"Kissa"}, Count: 1, ExampleSentence: "whole-book parser entry"},
			},
			Chapters: []parsecore.ChapterResult{
				{
					Title: "Cat", Words: []parsecore.WordEntry{
						{Lemma: "kissa", POS: "NOUN", Forms: []string{"Kissa"}, Count: 1, ExampleSentence: "chapter parser entry"},
					},
				},
				{Title: "Empty"},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	body := `{"lang":"FI","parser":"custom","chapters":[{"title":"Cat","text":"Kissa."},{"title":"Empty","text":"   "}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Chapters) != 2 {
		t.Fatalf("len(chapters)=%d want 2", len(resp.Chapters))
	}
	if got := resp.Chapters[1].Words; len(got) != 0 {
		t.Fatalf("empty chapter words=%+v, want empty instead of whole-book fallback", got)
	}
	if resp.Chapters[1].LemmaCount != 0 {
		t.Fatalf("empty chapter lemma_count=%d want 0", resp.Chapters[1].LemmaCount)
	}
	if len(resp.Chapters[0].Words) == 0 || resp.Chapters[0].Words[0].ExampleSentence != "chapter parser entry" {
		t.Fatalf("chapter parser metadata not preserved: %+v", resp.Chapters[0].Words)
	}
}

func TestHandleParseDoesNotPersistForAuthenticatedUser(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		if parser == "" {
			parser = "custom"
		}
		return &parsecore.ParseResult{
			Lang:            lang,
			Parser:          parser,
			TotalTokens:     2,
			ParseDurationNs: 11_000_000,
			Stats:           parsecore.ParseStats{},
			Words: []parsecore.WordEntry{
				{Lemma: "kissa", POS: "NOUN", Forms: []string{"kissa"}, Count: 1},
			},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "parse-user@example.com")

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"kissa","parser":"custom"}`))
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	// /api/parse is no longer persisting - feedback flow lazily creates the
	// parse_session at submit time, deck save creates one too. A bare parse
	// press should leave parse_sessions untouched.
	if resp.ParseID != nil {
		t.Fatalf("expected parse_id to be nil (parse is ephemeral), got %v", resp.ParseID)
	}
}

func TestHandleParseHydratesLemmaStateForAuthenticatedUser(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, _, parser string) (*parsecore.ParseResult, error) {
		if parser == "" {
			parser = "custom"
		}
		return &parsecore.ParseResult{
			Lang:            lang,
			Parser:          parser,
			TotalTokens:     2,
			ParseDurationNs: 11_000_000,
			Stats:           parsecore.ParseStats{},
			Words: []parsecore.WordEntry{
				{Lemma: "kissa", POS: "NOUN", Forms: []string{"kissa"}, Count: 1},
				{Lemma: "juosta", POS: "VERB", Forms: []string{"juoksen"}, Count: 1},
			},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "parse-state@example.com")

	markKnownReq := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`))
	for _, cookie := range cookies {
		markKnownReq.AddCookie(cookie)
	}
	markKnownRec := httptest.NewRecorder()
	mux.ServeHTTP(markKnownRec, markKnownReq)
	if markKnownRec.Code != http.StatusOK {
		t.Fatalf("mark known status=%d want %d body=%q", markKnownRec.Code, http.StatusOK, markKnownRec.Body.String())
	}

	markIgnoredReq := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"juosta","pos":"VERB","status":"ignored"}`))
	for _, cookie := range cookies {
		markIgnoredReq.AddCookie(cookie)
	}
	markIgnoredRec := httptest.NewRecorder()
	mux.ServeHTTP(markIgnoredRec, markIgnoredReq)
	if markIgnoredRec.Code != http.StatusOK {
		t.Fatalf("mark ignored status=%d want %d body=%q", markIgnoredRec.Code, http.StatusOK, markIgnoredRec.Body.String())
	}

	parseReq := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"kissa juoksen","parser":"custom"}`))
	for _, cookie := range cookies {
		parseReq.AddCookie(cookie)
	}
	parseRec := httptest.NewRecorder()
	mux.ServeHTTP(parseRec, parseReq)
	if parseRec.Code != http.StatusOK {
		t.Fatalf("parse status=%d want %d body=%q", parseRec.Code, http.StatusOK, parseRec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(parseRec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode parse response: %v", err)
	}
	byLemma := map[string]WordEntry{}
	for _, word := range resp.Words {
		byLemma[word.Lemma] = word
	}
	if byLemma["kissa"].LearningState != "known" {
		t.Fatalf("kissa learning_state=%q want known", byLemma["kissa"].LearningState)
	}
	if byLemma["juosta"].LearningState != "ignored" {
		t.Fatalf("juosta learning_state=%q want ignored", byLemma["juosta"].LearningState)
	}
}

// TestHandleParseCarriesCoverageRevealInputs pins the contract the post-parse
// coverage reveal (aha #1) depends on: /api/parse must return, per word, the
// token Count and the LearningState ('known'/'ignored'/empty) so the client can
// compute token-weighted coverage the SAME way store.DeckComprehension does -
// a token position counts as covered when its (lemma, pos) is known OR ignored,
// weighted by token mass. If this contract regresses (Count dropped, ignored no
// longer surfaced), the reveal would fabricate or mis-state the "% you already
// know" figure, so this test guards the numbers, not the animation.
func TestHandleParseCarriesCoverageRevealInputs(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, _, parser string) (*parsecore.ParseResult, error) {
		if parser == "" {
			parser = "custom"
		}
		// Distinct token masses so the coverage arithmetic can't accidentally
		// pass on equal weights: known=3, ignored=1, unknown=6 → total 10.
		return &parsecore.ParseResult{
			Lang:            lang,
			Parser:          parser,
			TotalTokens:     10,
			ParseDurationNs: 11_000_000,
			Words: []parsecore.WordEntry{
				{Lemma: "kissa", POS: "NOUN", Forms: []string{"kissa"}, Count: 3},
				{Lemma: "nimi", POS: "PROPN", Forms: []string{"Nimi"}, Count: 1},
				{Lemma: "juosta", POS: "VERB", Forms: []string{"juoksen"}, Count: 6},
			},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "reveal-inputs@example.com")

	mark := func(body string) {
		req := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(body))
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("lemma-state %s: status=%d body=%q", body, rec.Code, rec.Body.String())
		}
	}
	// kissa known; nimi ignored (proper name) - both count as covered mass.
	mark(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`)
	mark(`{"lang":"FI","lemma":"nimi","pos":"PROPN","status":"ignored"}`)

	parseReq := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"kissa Nimi juoksen","parser":"custom"}`))
	for _, c := range cookies {
		parseReq.AddCookie(c)
	}
	parseRec := httptest.NewRecorder()
	mux.ServeHTTP(parseRec, parseReq)
	if parseRec.Code != http.StatusOK {
		t.Fatalf("parse status=%d body=%q", parseRec.Code, parseRec.Body.String())
	}

	var resp ParseResponse
	if err := json.Unmarshal(parseRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Reproduce the client's token-mass coverage formula from the wire fields.
	var total, covered int
	for _, w := range resp.Words {
		if w.Count <= 0 {
			t.Fatalf("word %s/%s has non-positive Count %d; reveal weights by Count", w.Lemma, w.POS, w.Count)
		}
		total += w.Count
		if w.LearningState == "known" || w.LearningState == "ignored" {
			covered += w.Count
		}
	}
	if total != 10 {
		t.Fatalf("total token mass = %d, want 10", total)
	}
	// known(3) + ignored(1) = 4 of 10 = 40%. Ignored MUST count as covered,
	// matching DeckComprehension's "ignore means don't-study, still covered".
	if covered != 4 {
		t.Fatalf("covered token mass = %d, want 4 (known 3 + ignored 1)", covered)
	}
	pct := covered * 100 / total
	if pct != 40 {
		t.Fatalf("token-weighted coverage = %d%%, want 40%%", pct)
	}
}

// TestHandleParseUsesParserChoiceForAmbiguousSurface proves that a raw
// dictionary homonym does not silently add an unrelated learner-facing row.
func TestHandleParseUsesParserChoiceForAmbiguousSurface(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("joon", "NOUN", "line", "ET"); err != nil {
		t.Fatalf("UpsertLemma joon: %v", err)
	}
	if err := api.store.UpsertLemma("jooma", "VERB", "drink", "ET"); err != nil {
		t.Fatalf("UpsertLemma jooma: %v", err)
	}
	for _, r := range [][4]string{
		{"joon", "joon", "NOUN", "ET"},
		{"joon", "jooma", "VERB", "ET"},
	} {
		if err := api.store.UpsertForm(r[0], r[1], r[2], r[3]); err != nil {
			t.Fatalf("UpsertForm %v: %v", r, err)
		}
	}

	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang:        lang,
			Parser:      "custom",
			TotalTokens: 3,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Ma joon vett.",
					Tokens: []parsecore.TokenResult{
						{Form: "Ma", Lemma: "mina", POS: "PRON"},
						{Form: "joon", Lemma: "jooma", POS: "VERB"},
						{Form: "vett", Lemma: "vesi", POS: "NOUN"},
						{Form: ".", POS: "PUNCT"},
					},
				},
			},
			// Parser's pick: only one entry for "joon" (jooma/VERB).
			Words: []parsecore.WordEntry{
				{Lemma: "mina", POS: "PRON", Forms: []string{"Ma"}, Count: 1},
				{Lemma: "jooma", POS: "VERB", Forms: []string{"joon"}, Count: 1, Gloss: "drink"},
				{Lemma: "vesi", POS: "NOUN", Forms: []string{"vett"}, Count: 1},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"ET","text":"Ma joon vett."}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Words) != 3 {
		t.Fatalf("len(words)=%d want 3 parser-selected lemmas: %+v", len(resp.Words), resp.Words)
	}
	byKey := map[string]parsecore.WordEntry{}
	for _, w := range resp.Words {
		byKey[w.Lemma+"/"+w.POS] = w
	}
	if _, ok := byKey["joon/NOUN"]; ok {
		t.Fatalf("unexpected joon/NOUN alternate in parser-selected words: %+v", resp.Words)
	}

	// Order contract matches parsecore.enrichWords / GetDeckDetails: count
	// desc, lemma asc. Map iteration in expandParsedWords would otherwise
	// produce non-deterministic ordering and silently drift the API contract.
	for i := 1; i < len(resp.Words); i++ {
		prev, cur := resp.Words[i-1], resp.Words[i]
		if cur.Count > prev.Count {
			t.Errorf("words[%d..%d] not count-desc: %s(count=%d) before %s(count=%d)",
				i-1, i, prev.Lemma, prev.Count, cur.Lemma, cur.Count)
		}
		if cur.Count == prev.Count && cur.Lemma < prev.Lemma {
			t.Errorf("words[%d..%d] tie not lemma-asc: %s before %s",
				i-1, i, prev.Lemma, cur.Lemma)
		}
	}
	// Forms within each entry are alphabetical (parsecore.enrichWords:729 +
	// GetDeckDetails:1223 contract).
	for _, w := range resp.Words {
		for j := 1; j < len(w.Forms); j++ {
			if w.Forms[j-1] > w.Forms[j] {
				t.Errorf("%s/%s forms not sorted: %v", w.Lemma, w.POS, w.Forms)
				break
			}
		}
	}
}

func TestHandleParseUsesLexOverlayWhenExpandingWords(t *testing.T) {
	tests := []struct {
		name       string
		lang       string
		text       string
		lemmas     [][4]string
		forms      [][4]string
		tokens     []parsecore.TokenResult
		words      []parsecore.WordEntry
		wantKeys   []string
		rejectKeys []string
	}{
		{
			name: "FI overlay beats raw dict traps",
			lang: "FI",
			text: "varsin vuotta",
			lemmas: [][4]string{
				{"varsin", "ADV", "quite", "FI"},
				{"vuosi", "NOUN", "year", "FI"},
				{"varsi", "NOUN", "stalk", "FI"},
				{"vuo", "NOUN", "stream", "FI"},
			},
			forms: [][4]string{
				{"varsin", "varsi", "NOUN", "FI"},
				{"vuotta", "vuo", "NOUN", "FI"},
			},
			tokens: []parsecore.TokenResult{
				{Form: "varsin", Lemma: "varsin", POS: "ADV", Source: "lex-overlay", Resolved: true},
				{Form: "vuotta", Lemma: "vuosi", POS: "NOUN", Source: "lex-overlay", Resolved: true},
			},
			words: []parsecore.WordEntry{
				{Lemma: "varsin", POS: "ADV", Forms: []string{"varsin"}, Count: 1, Gloss: "quite"},
				{Lemma: "vuosi", POS: "NOUN", Forms: []string{"vuotta"}, Count: 1, Gloss: "year"},
			},
			wantKeys:   []string{"varsin/ADV", "vuosi/NOUN"},
			rejectKeys: []string{"varsi/NOUN", "vuo/NOUN"},
		},
		{
			name: "ET overlay beats raw dict traps",
			lang: "ET",
			text: "Ta välja peale sisse veel jaoks",
			lemmas: [][4]string{
				{"tema", "PRON", "he; she", "ET"},
				{"välja", "ADV", "out", "ET"},
				{"peale", "ADP", "on", "ET"},
				{"sisse", "ADV", "in", "ET"},
				{"veel", "ADV", "still", "ET"},
				{"jaoks", "ADP", "for", "ET"},
				{"TA", "NOUN", "technical abbreviation", "ET"},
				{"Ta", "X", "raw symbol", "ET"},
				{"tema", "NOUN", "his or her", "ET"},
				{"väli", "NOUN", "field", "ET"},
				{"väljama", "VERB", "raw verb", "ET"},
				{"pea", "NOUN", "head", "ET"},
				{"siss", "NOUN", "ranger", "ET"},
				{"vesi", "NOUN", "water", "ET"},
				{"jagu", "NOUN", "part", "ET"},
			},
			forms: [][4]string{
				{"ta", "TA", "NOUN", "ET"},
				{"ta", "Ta", "X", "ET"},
				{"ta", "tema", "NOUN", "ET"},
				{"välja", "väli", "NOUN", "ET"},
				{"välja", "väljama", "VERB", "ET"},
				{"peale", "pea", "NOUN", "ET"},
				{"sisse", "siss", "NOUN", "ET"},
				{"veel", "vesi", "NOUN", "ET"},
				{"jaoks", "jagu", "NOUN", "ET"},
			},
			tokens: []parsecore.TokenResult{
				{Form: "Ta", Lemma: "tema", POS: "PRON", Source: "lex-overlay", Resolved: true},
				{Form: "välja", Lemma: "välja", POS: "ADV", Source: "lex-overlay", Resolved: true},
				{Form: "peale", Lemma: "peale", POS: "ADP", Source: "lex-overlay", Resolved: true},
				{Form: "sisse", Lemma: "sisse", POS: "ADV", Source: "lex-overlay", Resolved: true},
				{Form: "veel", Lemma: "veel", POS: "ADV", Source: "lex-overlay", Resolved: true},
				{Form: "jaoks", Lemma: "jaoks", POS: "ADP", Source: "lex-overlay", Resolved: true},
			},
			words: []parsecore.WordEntry{
				{Lemma: "tema", POS: "PRON", Forms: []string{"Ta"}, Count: 1, Gloss: "he; she"},
				{Lemma: "välja", POS: "ADV", Forms: []string{"välja"}, Count: 1, Gloss: "out"},
				{Lemma: "peale", POS: "ADP", Forms: []string{"peale"}, Count: 1, Gloss: "on"},
				{Lemma: "sisse", POS: "ADV", Forms: []string{"sisse"}, Count: 1, Gloss: "in"},
				{Lemma: "veel", POS: "ADV", Forms: []string{"veel"}, Count: 1, Gloss: "still"},
				{Lemma: "jaoks", POS: "ADP", Forms: []string{"jaoks"}, Count: 1, Gloss: "for"},
			},
			wantKeys: []string{
				"tema/PRON", "välja/ADV", "peale/ADP", "sisse/ADV", "veel/ADV", "jaoks/ADP",
			},
			rejectKeys: []string{
				"TA/NOUN", "Ta/X", "tema/NOUN", "väli/NOUN", "väljama/VERB", "pea/NOUN",
				"siss/NOUN", "vesi/NOUN", "jagu/NOUN",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newTestAPI(t)
			for _, r := range tt.lemmas {
				if err := api.store.UpsertLemma(r[0], r[1], r[2], r[3]); err != nil {
					t.Fatalf("UpsertLemma %v: %v", r, err)
				}
			}
			for _, r := range tt.forms {
				if err := api.store.UpsertForm(r[0], r[1], r[2], r[3]); err != nil {
					t.Fatalf("UpsertForm %v: %v", r, err)
				}
			}
			api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
				return &parsecore.ParseResult{
					Lang:        lang,
					Parser:      "custom",
					TotalTokens: len(tt.tokens),
					Stats: parsecore.ParseStats{SourceCounts: map[string]int{
						"lex-overlay": len(tt.tokens),
					}},
					Sentences: []parsecore.SentenceResult{{
						Text:   text,
						Tokens: tt.tokens,
					}},
					Words: tt.words,
				}, nil
			}
			mux := newTestMux(t, api)

			req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(fmt.Sprintf(`{"lang":%q,"text":%q,"parser":"custom"}`, tt.lang, tt.text)))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
			}

			var resp ParseResponse
			if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			byKey := map[string]parsecore.WordEntry{}
			for _, w := range resp.Words {
				byKey[w.Lemma+"/"+w.POS] = w
			}
			for _, key := range tt.wantKeys {
				if _, ok := byKey[key]; !ok {
					t.Fatalf("%s missing from words: %+v", key, resp.Words)
				}
			}
			for _, key := range tt.rejectKeys {
				if _, ok := byKey[key]; ok {
					t.Fatalf("%s leaked into words: %+v", key, resp.Words)
				}
			}
		})
	}
}

func TestHandleParseBasicModeDoesNotUseLexOverlayWhenExpandingWords(t *testing.T) {
	api := newTestAPI(t)
	for _, r := range [][4]string{
		{"varsin", "ADV", "quite", "FI"},
		{"varsi", "NOUN", "stalk", "FI"},
	} {
		if err := api.store.UpsertLemma(r[0], r[1], r[2], r[3]); err != nil {
			t.Fatalf("UpsertLemma %v: %v", r, err)
		}
	}
	if err := api.store.UpsertForm("varsin", "varsi", "NOUN", "FI"); err != nil {
		t.Fatalf("UpsertForm varsin: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang:        lang,
			Parser:      "basic",
			TotalTokens: 1,
			Sentences: []parsecore.SentenceResult{{
				Text: text,
				Tokens: []parsecore.TokenResult{
					{Form: "varsin", Lemma: "varsi", POS: "NOUN", Source: "dict", Resolved: true},
				},
			}},
			Words: []parsecore.WordEntry{
				{Lemma: "varsi", POS: "NOUN", Forms: []string{"varsin"}, Count: 1, Gloss: "stalk"},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"varsin","parser":"basic"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Words) != 1 || resp.Words[0].Lemma != "varsi" || resp.Words[0].POS != "NOUN" {
		t.Fatalf("words=%+v want basic raw dict varsi/NOUN", resp.Words)
	}
}

func TestHandleParseSuppressesGlosslessAlternativeWhenSurfaceHasGlossedCandidate(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("liiga", "ADV", "too", "ET"); err != nil {
		t.Fatalf("UpsertLemma liiga/ADV: %v", err)
	}
	if err := api.store.UpsertLemma("liiga", "X", "", "ET"); err != nil {
		t.Fatalf("UpsertLemma liiga/X: %v", err)
	}
	for _, r := range [][4]string{
		{"liiga", "liiga", "ADV", "ET"},
		{"liiga", "liiga", "X", "ET"},
	} {
		if err := api.store.UpsertForm(r[0], r[1], r[2], r[3]); err != nil {
			t.Fatalf("UpsertForm %v: %v", r, err)
		}
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang:   lang,
			Parser: "custom",
			Sentences: []parsecore.SentenceResult{
				{
					Text: "liiga",
					Tokens: []parsecore.TokenResult{
						{Form: "liiga", Lemma: "liiga", POS: "ADV", Resolved: true},
					},
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "liiga", POS: "ADV", Forms: []string{"liiga"}, Count: 1, Gloss: "too"},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"ET","text":"liiga","parser":"custom"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Words) != 1 {
		t.Fatalf("len(words)=%d want 1; words=%+v", len(resp.Words), resp.Words)
	}
	if got := resp.Words[0]; got.Lemma != "liiga" || got.POS != "ADV" || got.Gloss != "too" {
		t.Fatalf("word=%+v want liiga/ADV with gloss", got)
	}
}

func TestHandleParseSuppressesInflectedFormGlossWhenSurfaceHasLexicalCandidate(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("olema", "VERB", "be", "ET"); err != nil {
		t.Fatalf("UpsertLemma olema/VERB: %v", err)
	}
	if err := api.store.UpsertLemma("olen", "VERB", "first-person singular present indicative of olema", "ET"); err != nil {
		t.Fatalf("UpsertLemma olen/VERB: %v", err)
	}
	for _, r := range [][4]string{
		{"olen", "olema", "VERB", "ET"},
		{"olen", "olen", "VERB", "ET"},
	} {
		if err := api.store.UpsertForm(r[0], r[1], r[2], r[3]); err != nil {
			t.Fatalf("UpsertForm %v: %v", r, err)
		}
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang:   lang,
			Parser: "custom",
			Sentences: []parsecore.SentenceResult{
				{
					Text: "olen",
					Tokens: []parsecore.TokenResult{
						{Form: "olen", Lemma: "olema", POS: "VERB", Resolved: true},
					},
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "olema", POS: "VERB", Forms: []string{"olen"}, Count: 1, Gloss: "be"},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"ET","text":"olen","parser":"custom"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Words) != 1 {
		t.Fatalf("len(words)=%d want 1; words=%+v", len(resp.Words), resp.Words)
	}
	if got := resp.Words[0]; got.Lemma != "olema" || got.POS != "VERB" || got.Gloss != "be" {
		t.Fatalf("word=%+v want olema/VERB with lexical gloss", got)
	}
}

func TestHandleParseKeepsParserProtectedLemmaWhenRawDictHasTrap(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("tuskin", "ADV", "hardly", "FI"); err != nil {
		t.Fatalf("UpsertLemma tuskin/ADV: %v", err)
	}
	if err := api.store.UpsertLemma("tuska", "NOUN", "pain", "FI"); err != nil {
		t.Fatalf("UpsertLemma tuska/NOUN: %v", err)
	}
	if err := api.store.UpsertForm("tuskin", "tuska", "NOUN", "FI"); err != nil {
		t.Fatalf("UpsertForm tuskin->tuska: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang:   lang,
			Parser: "custom",
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Tuskin.",
					Tokens: []parsecore.TokenResult{
						{Form: "Tuskin", Lemma: "tuskin", POS: "ADV", Source: "lex-overlay", Resolved: true},
						{Form: ".", POS: "PUNCT"},
					},
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "tuskin", POS: "ADV", Forms: []string{"Tuskin"}, Count: 1, Gloss: "hardly"},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"Tuskin.","parser":"custom"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Words) != 1 {
		t.Fatalf("len(words)=%d want 1 protected parser lemma: %+v", len(resp.Words), resp.Words)
	}
	if got := resp.Words[0]; got.Lemma != "tuskin" || got.POS != "ADV" || got.Gloss != "hardly" {
		t.Fatalf("word=%+v want protected tuskin/ADV", got)
	}
}

func TestFilterLowValueAlternativesKeepsLexicalGlossesWithLooseMarkers(t *testing.T) {
	dict := map[string][]store.FormResolution{
		"vana": {
			{Lemma: "vana", POS: "ADJ"},
			{Lemma: "vana", POS: "NOUN"},
		},
		"vanad": {
			{Lemma: "vana", POS: "ADJ"},
			{Lemma: "vana", POS: "NOUN"},
		},
		"oma": {
			{Lemma: "oma", POS: "ADJ"},
			{Lemma: "oma", POS: "NOUN"},
		},
	}
	glosses := map[store.LemmaKey]string{
		{Lemma: "vana", POS: "ADJ"}:  "old; out of order; past",
		{Lemma: "vana", POS: "NOUN"}: "old person",
		{Lemma: "oma", POS: "ADJ"}:   "own; one of a kind; singular",
		{Lemma: "oma", POS: "NOUN"}:  "property",
	}

	got := filterLowValueAlternatives(dict, glosses)
	for form, candidates := range got {
		seen := map[string]bool{}
		for _, candidate := range candidates {
			seen[candidate.Lemma+"/"+candidate.POS] = true
		}
		switch form {
		case "vana", "vanad":
			if !seen["vana/ADJ"] || !seen["vana/NOUN"] {
				t.Fatalf("%s candidates=%+v want both lexical ADJ and NOUN retained", form, candidates)
			}
		case "oma":
			if !seen["oma/ADJ"] || !seen["oma/NOUN"] {
				t.Fatalf("%s candidates=%+v want both lexical ADJ and NOUN retained", form, candidates)
			}
		default:
			t.Fatalf("unexpected form %q", form)
		}
	}
}

func TestFilterLowValueAlternativesKeepsFormOfWhenNoLexicalCandidate(t *testing.T) {
	dict := map[string][]store.FormResolution{
		"olen": {{Lemma: "olen", POS: "VERB"}},
	}
	glosses := map[store.LemmaKey]string{
		{Lemma: "olen", POS: "VERB"}: "first-person singular present indicative of olema",
	}

	got := filterLowValueAlternatives(dict, glosses)
	candidates := got["olen"]
	if len(candidates) != 1 || candidates[0].Lemma != "olen" || candidates[0].POS != "VERB" {
		t.Fatalf("candidates=%+v want form-of candidate retained when no lexical base exists", candidates)
	}
}

func TestFilterLowValueAlternativesSuppressesSlashAndConnegativeFormOfAlternatives(t *testing.T) {
	dict := map[string][]store.FormResolution{
		"aega": {
			{Lemma: "aeg", POS: "NOUN"},
			{Lemma: "aega", POS: "NOUN"},
		},
		"menne": {
			{Lemma: "mennä", POS: "VERB"},
			{Lemma: "menne", POS: "VERB"},
		},
	}
	glosses := map[store.LemmaKey]string{
		{Lemma: "aeg", POS: "NOUN"}:   "time",
		{Lemma: "aega", POS: "NOUN"}:  "genitive/partitive/illative singular of aeg",
		{Lemma: "mennä", POS: "VERB"}: "go",
		{Lemma: "menne", POS: "VERB"}: "connegative potential of mennä",
	}

	got := filterLowValueAlternatives(dict, glosses)
	if candidates := got["aega"]; len(candidates) != 1 || candidates[0].Lemma != "aeg" || candidates[0].POS != "NOUN" {
		t.Fatalf("aega candidates=%+v want only lexical aeg/NOUN", candidates)
	}
	if candidates := got["menne"]; len(candidates) != 1 || candidates[0].Lemma != "mennä" || candidates[0].POS != "VERB" {
		t.Fatalf("menne candidates=%+v want only lexical mennä/VERB", candidates)
	}
}

func TestFilterLowValueAlternativesSuppressesDefinitionFallbackAndAcronymHomonyms(t *testing.T) {
	dict := map[string][]store.FormResolution{
		"ei": {
			{Lemma: "ei", POS: "ADV"},
			{Lemma: "ei", POS: "INTJ"},
			{Lemma: "ei", POS: "NOUN"},
			{Lemma: "ei", POS: "X"},
		},
		"ta": {
			{Lemma: "ta", POS: "PRON"},
			{Lemma: "TA", POS: "NOUN"},
			{Lemma: "Ta", POS: "X"},
		},
		"ja": {
			{Lemma: "ja", POS: "CCONJ"},
			{Lemma: "ja", POS: "X"},
		},
	}
	glosses := map[store.LemmaKey]string{
		{Lemma: "ei", POS: "ADV"}:   "not; no",
		{Lemma: "ei", POS: "INTJ"}:  "[ET] esineb rõõmu väljendavates lausetes",
		{Lemma: "ei", POS: "NOUN"}:  "[ET] ei-sõna, ei-otsus",
		{Lemma: "ei", POS: "X"}:     "[ET] kogu lause v öeldu kohta",
		{Lemma: "ta", POS: "PRON"}:  "he; she",
		{Lemma: "TA", POS: "NOUN"}:  "R&D",
		{Lemma: "Ta", POS: "X"}:     "[ET] keemiline element",
		{Lemma: "ja", POS: "CCONJ"}: "and",
		{Lemma: "ja", POS: "X"}:     "and",
	}

	got := filterLowValueAlternatives(dict, glosses)
	assertOnlyCandidate := func(form, lemma, pos string) {
		t.Helper()
		candidates := got[form]
		if len(candidates) != 1 || candidates[0].Lemma != lemma || candidates[0].POS != pos {
			t.Fatalf("%s candidates=%+v want only %s/%s", form, candidates, lemma, pos)
		}
	}
	assertOnlyCandidate("ei", "ei", "ADV")
	assertOnlyCandidate("ta", "ta", "PRON")
	assertOnlyCandidate("ja", "ja", "CCONJ")
}

func TestExpandParsedWordsKeepsParserSelectedPOS(t *testing.T) {
	api := newTestAPI(t)
	parsed := &parsecore.ParseResult{
		Lang: "ET",
		Sentences: []parsecore.SentenceResult{
			{
				Text: "joon",
				Tokens: []parsecore.TokenResult{
					{Form: "joon", Lemma: "joon", POS: "NOUN"},
				},
			},
		},
	}
	dict := map[string][]store.FormResolution{
		"joon": {
			{Lemma: "joon", POS: "VERB"},
			{Lemma: "joon", POS: "NOUN"},
		},
	}

	got := api.expandParsedWords(parsed, dict, nil, nil)
	if len(got) != 1 {
		t.Fatalf("len=%d want 1 parser-selected word: %+v", len(got), got)
	}
	if got[0].Lemma != "joon" || got[0].POS != "NOUN" {
		t.Fatalf("first=%s/%s want joon/NOUN: %+v", got[0].Lemma, got[0].POS, got)
	}
}

func TestExpandParsedWordsUsesPreloadedGlosses(t *testing.T) {
	api := newTestAPI(t)
	parsed := &parsecore.ParseResult{
		Lang: "ET",
		Sentences: []parsecore.SentenceResult{
			{
				Text: "joon",
				Tokens: []parsecore.TokenResult{
					{Form: "joon", Lemma: "joon", POS: "NOUN"},
				},
			},
		},
	}
	dict := map[string][]store.FormResolution{
		"joon": {{Lemma: "joon", POS: "NOUN"}},
	}
	key := store.LemmaKey{Lemma: "joon", POS: "NOUN"}

	got := api.expandParsedWords(parsed, dict, map[store.LemmaKey]string{key: "line"}, map[store.LemmaKey]struct{}{key: {}})
	if len(got) != 1 {
		t.Fatalf("len=%d want 1: %+v", len(got), got)
	}
	if got[0].Gloss != "line" {
		t.Fatalf("gloss=%q want line", got[0].Gloss)
	}
}

func TestExpandParsedWordsKeepsGrammarOnParserSelectedForm(t *testing.T) {
	api := newTestAPI(t)
	parsed := &parsecore.ParseResult{
		Lang: "ET",
		Sentences: []parsecore.SentenceResult{
			{
				Text: "Meile ja ma.",
				Tokens: []parsecore.TokenResult{
					{Form: "Meile", Lemma: "me", POS: "PRON"},
					{Form: "ma", Lemma: "mina", POS: "PRON"},
				},
			},
		},
		Words: []parsecore.WordEntry{
			{Lemma: "me", POS: "PRON", Forms: []string{"Meile"}, Count: 1, GrammarLabel: "allative", Feats: "Case=All|Number=Plur"},
		},
	}
	dict := map[string][]store.FormResolution{
		"Meile": {{Lemma: "me", POS: "PRON"}},
		"ma": {
			{Lemma: "mina", POS: "PRON"},
			{Lemma: "me", POS: "PRON"},
		},
	}

	got := api.expandParsedWords(parsed, dict, nil, nil)
	var selected *parsecore.WordEntry
	for i := range got {
		if got[i].Lemma == "me" && got[i].POS == "PRON" {
			selected = &got[i]
			break
		}
	}
	if selected == nil {
		t.Fatalf("me/PRON missing from parser-selected words: %+v", got)
	}
	if selected.GrammarLabel != "allative" || selected.Feats != "Case=All|Number=Plur" {
		t.Fatalf("selected grammar=(%q,%q), want allative for forms=%v", selected.GrammarLabel, selected.Feats, selected.Forms)
	}
}

func TestHandleParseMapsAnalyzerValidationErrorsToBadRequest(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, _, _, _ string) (*parsecore.ParseResult, error) {
		return nil, fmt.Errorf("text exceeds 1500000 character limit")
	}
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"x"}`))
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d", rec.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rec.Body.String(), "text exceeds 1500000 character limit") {
		t.Fatalf("body=%q missing analyzer error", rec.Body.String())
	}
}

func TestHandleParseRejectsLabParserModes(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse", strings.NewReader(`{"lang":"FI","text":"kissa","parser":"omorfi"}`))
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d", rec.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rec.Body.String(), `unsupported parser "omorfi"`) {
		t.Fatalf("body=%q missing unsupported parser error", rec.Body.String())
	}
}

func TestAuthenticatedReviewNextReturnsNoContentWithoutDueCards(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	cookies := loginAndReturnCookies(t, mux, "test@example.com")

	reviewReq := httptest.NewRequest(http.MethodGet, "/api/review/next", nil)
	for _, cookie := range cookies {
		reviewReq.AddCookie(cookie)
	}
	reviewRec := httptest.NewRecorder()
	mux.ServeHTTP(reviewRec, reviewReq)
	if reviewRec.Code != http.StatusNoContent {
		t.Fatalf("review next status=%d want %d body=%q", reviewRec.Code, http.StatusNoContent, reviewRec.Body.String())
	}
}

func TestHandleRegisterReturnsAuthIdentity(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	body := fmt.Sprintf(`{"email":"alice@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(body))
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != "session_token" || cookies[0].Value == "" {
		t.Fatalf("expected register to set a non-empty session_token cookie, got %+v", cookies)
	}

	var resp LoginResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	if !resp.Authenticated {
		t.Fatal("expected authenticated register response")
	}
	if resp.User == nil || resp.User.Email != "alice@example.com" {
		t.Fatalf("expected alice@example.com user, got %+v", resp.User)
	}
	if resp.User.IsAdmin {
		t.Fatal("expected fresh register to be non-admin")
	}
}

func TestHandleLoginVerifiesPassword(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	loginAndReturnCookies(t, mux, "alice@example.com") // registers

	// Wrong password is rejected.
	wrongBody := `{"email":"alice@example.com","password":"wrong-password-123"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(wrongBody))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status=%d want 401 body=%q", rec.Code, rec.Body.String())
	}

	// Correct password succeeds.
	rightBody := fmt.Sprintf(`{"email":"alice@example.com","password":%q}`, testPassword)
	req = httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(rightBody))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct password status=%d want 200 body=%q", rec.Code, rec.Body.String())
	}
}

func TestHandleLoginRejectsUnknownEmail(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	body := fmt.Sprintf(`{"email":"ghost@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401 body=%q", rec.Code, rec.Body.String())
	}
}

func TestHandleRegisterRejectsDuplicateEmail(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	loginAndReturnCookies(t, mux, "alice@example.com") // first registration

	body := fmt.Sprintf(`{"email":"alice@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d want 409 body=%q", rec.Code, rec.Body.String())
	}
}

func TestHandleRegisterRejectsWeakPassword(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(`{"email":"weak@example.com","password":"short"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400 body=%q", rec.Code, rec.Body.String())
	}
}

func TestHandleRegisterRateLimit(t *testing.T) {
	api := newTestAPI(t)
	api.rateLimits.registerIP = newFixedWindowRateLimiter(1, time.Hour)
	api.rateLimits.registerEmail = newFixedWindowRateLimiter(100, time.Hour)
	mux := newTestMux(t, api)

	body := fmt.Sprintf(`{"email":"first@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first status=%d want 200 body=%q", rec.Code, rec.Body.String())
	}

	body = fmt.Sprintf(`{"email":"second@example.com","password":%q}`, testPassword)
	req = httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status=%d want 429 body=%q", rec.Code, rec.Body.String())
	}
}

func TestHandleLoginRateLimit(t *testing.T) {
	api := newTestAPI(t)
	api.rateLimits.loginIP = newFixedWindowRateLimiter(1, time.Hour)
	api.rateLimits.loginEmail = newFixedWindowRateLimiter(100, time.Hour)
	mux := newTestMux(t, api)

	body := fmt.Sprintf(`{"email":"ghost@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("first status=%d want 401 body=%q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status=%d want 429 body=%q", rec.Code, rec.Body.String())
	}
}

func TestHandleLoginRejectsExistingAccountWithoutPassword(t *testing.T) {
	// Legacy alpha accounts with empty password_hash must not be claimable
	// through the public login form. They need an explicit migration/reset path.
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	if _, err := api.store.GetOrCreateUser("legacy@example.com"); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}

	body := fmt.Sprintf(`{"email":"legacy@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401 body=%q", rec.Code, rec.Body.String())
	}
	user, err := api.store.GetUserByEmail("legacy@example.com")
	if err != nil {
		t.Fatalf("GetUserByEmail: %v", err)
	}
	if user.PasswordHash != "" {
		t.Fatal("login wrote a password hash for an empty-hash legacy account")
	}
}

func TestHistoryLoginMarkerIsSeparateFromAuthentication(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "history-marker@example.com")
	var token, marker *http.Cookie
	for _, c := range cookies {
		switch c.Name {
		case "session_token":
			token = c
		case "history_view":
			marker = c
		}
	}
	if token == nil || !token.HttpOnly || marker == nil || marker.HttpOnly ||
		marker.Value == "" || token.Value == marker.Value || token.MaxAge != marker.MaxAge {
		t.Fatal("tabs need an independent change marker, never the session credential")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/parse/sessions", nil)
	req.AddCookie(marker)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("marker alone returned status %d, want unauthorized", rec.Code)
	}
}

func TestHandleLogoutClearsSessionCookieAndDropsAuth(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "alice@example.com")

	logoutReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	for _, c := range cookies {
		logoutReq.AddCookie(c)
	}
	logoutRec := httptest.NewRecorder()
	mux.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout status=%d want %d body=%q", logoutRec.Code, http.StatusOK, logoutRec.Body.String())
	}

	var clearing *http.Cookie
	markerCleared := false
	for _, c := range logoutRec.Result().Cookies() {
		if c.Name == "history_view" && c.MaxAge < 0 && c.Value == "" {
			markerCleared = true
		}
		if c.Name == "session_token" {
			clearing = c
		}
	}
	if !markerCleared {
		t.Fatal("logout must invalidate previews in other tabs")
	}
	if clearing == nil {
		t.Fatal("expected logout response to set the session_token cookie")
	}
	if clearing.MaxAge >= 0 {
		t.Fatalf("expected session_token cookie to be expired (MaxAge<0), got MaxAge=%d", clearing.MaxAge)
	}
	if clearing.Value != "" {
		t.Fatalf("expected cleared cookie value, got %q", clearing.Value)
	}

	// The original session token must also be revoked server-side, so replaying
	// the original cookies on /api/me should report unauthenticated.
	meReq := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	for _, c := range cookies {
		meReq.AddCookie(c)
	}
	meRec := httptest.NewRecorder()
	mux.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("me status=%d want %d", meRec.Code, http.StatusOK)
	}
	var meResp MeResponse
	if err := json.NewDecoder(bytes.NewReader(meRec.Body.Bytes())).Decode(&meResp); err != nil {
		t.Fatalf("decode /api/me response: %v", err)
	}
	if meResp.Authenticated {
		t.Fatal("expected /api/me to be unauthenticated after logout (session must be revoked server-side)")
	}
}

func TestHandleMeDeleteDeletesAccountAndClearsSession(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "delete-me@example.com")

	req := httptest.NewRequest(http.MethodDelete, "/api/me", nil)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d want 200 body=%q", rec.Code, rec.Body.String())
	}
	cleared := false
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == "session_token" && cookie.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("delete response did not clear session cookie: %+v", rec.Result().Cookies())
	}
	if _, err := api.store.GetUserByEmail("delete-me@example.com"); err != sql.ErrNoRows {
		t.Fatalf("GetUserByEmail err=%v want sql.ErrNoRows", err)
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	for _, cookie := range cookies {
		meReq.AddCookie(cookie)
	}
	meRec := httptest.NewRecorder()
	mux.ServeHTTP(meRec, meReq)
	var me MeResponse
	if err := json.NewDecoder(bytes.NewReader(meRec.Body.Bytes())).Decode(&me); err != nil {
		t.Fatalf("decode /api/me: %v", err)
	}
	if me.Authenticated {
		t.Fatal("deleted user's old session still authenticates")
	}
}

func TestHandleLogoutRejectsGet(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodGet, "/api/auth/logout", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status=%d want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestHandleMeReturnsAnonymousStateWithoutCookie(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp MeResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode /api/me response: %v", err)
	}
	if resp.Authenticated {
		t.Fatal("expected anonymous response")
	}
	if resp.User != nil {
		t.Fatalf("expected nil user for anonymous response, got %+v", resp.User)
	}
	if resp.Dashboard != nil {
		t.Fatal("expected no dashboard payload for anonymous response")
	}
}

func TestHandleMeTreatsUnknownCookieUserAsAnonymous(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "not-a-real-token"})
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp MeResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode /api/me response: %v", err)
	}
	if resp.Authenticated {
		t.Fatal("expected unknown-cookie user to be treated as anonymous")
	}
	if resp.User != nil {
		t.Fatalf("expected nil user for unknown-cookie response, got %+v", resp.User)
	}
}

func TestHandleMeReturnsAdminState(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "admin@example.com")

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp MeResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode /api/me response: %v", err)
	}
	if !resp.Authenticated || resp.User == nil {
		t.Fatalf("expected authenticated admin response, got %+v", resp)
	}
	if !resp.User.IsAdmin {
		t.Fatal("expected admin user")
	}
}

func TestRequireAuthRejectsAnonymousUser(t *testing.T) {
	api := newTestAPI(t)
	handler := api.requireAuth(func(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Authentication required") {
		t.Fatalf("body=%q missing auth error", rec.Body.String())
	}
}

func TestRequireAdminRejectsNonAdminUser(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "user@example.com")

	handler := api.requireAdmin(func(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusForbidden, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Admin access required") {
		t.Fatalf("body=%q missing admin error", rec.Body.String())
	}
}

func TestKnownWordsRequiresAuthentication(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
}

func TestKnownWordsImportListAndDelete(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma: %v", err)
	}
	if err := api.store.UpsertForm("kissoja", "kissa", "NOUN", "FI"); err != nil {
		t.Fatalf("UpsertForm: %v", err)
	}
	if err := api.store.UpsertLemma("juosta", "VERB", "run", "FI"); err != nil {
		t.Fatalf("UpsertLemma: %v", err)
	}
	if err := api.store.UpsertForm("juoksen", "juosta", "VERB", "FI"); err != nil {
		t.Fatalf("UpsertForm: %v", err)
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "known@example.com")

	// "qwerty123" is the deliberately-unresolvable element: it's not in the
	// dictionary or Voikko's FST. (Earlier the test used "tuntematon", but
	// that's a real Finnish word ("unknown" / negative-passive participle of
	// "tuntea") and the VFST step in BatchLookupForms now resolves it.)
	importReq := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissoja","juoksen","qwerty123","juoksen"]}`))
	for _, cookie := range cookies {
		importReq.AddCookie(cookie)
	}
	importRec := httptest.NewRecorder()
	mux.ServeHTTP(importRec, importReq)

	if importRec.Code != http.StatusOK {
		t.Fatalf("import status=%d want %d body=%q", importRec.Code, http.StatusOK, importRec.Body.String())
	}

	var importResp KnownWordsResponse
	if err := json.NewDecoder(bytes.NewReader(importRec.Body.Bytes())).Decode(&importResp); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if len(importResp.Imported) != 2 {
		t.Fatalf("imported=%d want 2 (%+v)", len(importResp.Imported), importResp.Imported)
	}
	if len(importResp.Unresolved) != 1 || importResp.Unresolved[0] != "qwerty123" {
		t.Fatalf("unexpected unresolved payload: %+v", importResp.Unresolved)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	for _, cookie := range cookies {
		listReq.AddCookie(cookie)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)

	if listRec.Code != http.StatusOK {
		t.Fatalf("list status=%d want %d body=%q", listRec.Code, http.StatusOK, listRec.Body.String())
	}

	var listResp KnownWordsListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listResp.KnownWords) != 2 {
		t.Fatalf("known_words=%d want 2 (%+v)", len(listResp.KnownWords), listResp.KnownWords)
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/known-words?lang=FI&lemma=kissa&pos=NOUN&surface=kissoja", nil)
	for _, cookie := range cookies {
		deleteReq.AddCookie(cookie)
	}
	deleteRec := httptest.NewRecorder()
	mux.ServeHTTP(deleteRec, deleteReq)

	if deleteRec.Code != http.StatusOK {
		t.Fatalf("delete status=%d want %d body=%q", deleteRec.Code, http.StatusOK, deleteRec.Body.String())
	}

	listAgainReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	for _, cookie := range cookies {
		listAgainReq.AddCookie(cookie)
	}
	listAgainRec := httptest.NewRecorder()
	mux.ServeHTTP(listAgainRec, listAgainReq)

	var listAgainResp KnownWordsListResponse
	if err := json.NewDecoder(bytes.NewReader(listAgainRec.Body.Bytes())).Decode(&listAgainResp); err != nil {
		t.Fatalf("decode second list response: %v", err)
	}
	if len(listAgainResp.KnownWords) != 1 {
		t.Fatalf("known_words=%d want 1 (%+v)", len(listAgainResp.KnownWords), listAgainResp.KnownWords)
	}
	if listAgainResp.KnownWords[0].Lemma != "juosta" {
		t.Fatalf("remaining lemma=%q want juosta", listAgainResp.KnownWords[0].Lemma)
	}
}

func TestKnownWordsDeleteAll(t *testing.T) {
	api := newTestAPI(t)
	// Seed FI and ET lemmas so we can prove the bulk delete is scoped per
	// language: wiping FI must NOT remove ET rows for the same user.
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma FI: %v", err)
	}
	if err := api.store.UpsertForm("kissa", "kissa", "NOUN", "FI"); err != nil {
		t.Fatalf("UpsertForm FI: %v", err)
	}
	if err := api.store.UpsertLemma("juosta", "VERB", "run", "FI"); err != nil {
		t.Fatalf("UpsertLemma FI verb: %v", err)
	}
	if err := api.store.UpsertForm("juosta", "juosta", "VERB", "FI"); err != nil {
		t.Fatalf("UpsertForm FI verb: %v", err)
	}
	if err := api.store.UpsertLemma("kass", "NOUN", "cat", "ET"); err != nil {
		t.Fatalf("UpsertLemma ET: %v", err)
	}
	if err := api.store.UpsertForm("kass", "kass", "NOUN", "ET"); err != nil {
		t.Fatalf("UpsertForm ET: %v", err)
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "deleteall@example.com")

	importFI := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissa","juosta"]}`))
	for _, c := range cookies {
		importFI.AddCookie(c)
	}
	importFIRec := httptest.NewRecorder()
	mux.ServeHTTP(importFIRec, importFI)
	if importFIRec.Code != http.StatusOK {
		t.Fatalf("import FI status=%d body=%q", importFIRec.Code, importFIRec.Body.String())
	}
	importET := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"ET","words":["kass"]}`))
	for _, c := range cookies {
		importET.AddCookie(c)
	}
	importETRec := httptest.NewRecorder()
	mux.ServeHTTP(importETRec, importET)
	if importETRec.Code != http.StatusOK {
		t.Fatalf("import ET status=%d body=%q", importETRec.Code, importETRec.Body.String())
	}

	// all=1 combined with lemma/pos must be rejected so accidental clients
	// can't wipe a whole language by also passing per-row args.
	bad := httptest.NewRequest(http.MethodDelete, "/api/known-words?lang=FI&all=1&lemma=kissa&pos=NOUN", nil)
	for _, c := range cookies {
		bad.AddCookie(c)
	}
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, bad)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("all=1+lemma status=%d want 400 body=%q", badRec.Code, badRec.Body.String())
	}

	// all=1 without lang must still 400.
	noLang := httptest.NewRequest(http.MethodDelete, "/api/known-words?all=1", nil)
	for _, c := range cookies {
		noLang.AddCookie(c)
	}
	noLangRec := httptest.NewRecorder()
	mux.ServeHTTP(noLangRec, noLang)
	if noLangRec.Code != http.StatusBadRequest {
		t.Fatalf("all=1 no lang status=%d want 400", noLangRec.Code)
	}

	// Happy path: wipe FI.
	wipeFI := httptest.NewRequest(http.MethodDelete, "/api/known-words?lang=FI&all=1", nil)
	for _, c := range cookies {
		wipeFI.AddCookie(c)
	}
	wipeRec := httptest.NewRecorder()
	mux.ServeHTTP(wipeRec, wipeFI)
	if wipeRec.Code != http.StatusOK {
		t.Fatalf("wipe FI status=%d body=%q", wipeRec.Code, wipeRec.Body.String())
	}
	var wipeResp struct {
		Status  string `json:"status"`
		Deleted int64  `json:"deleted"`
	}
	if err := json.NewDecoder(bytes.NewReader(wipeRec.Body.Bytes())).Decode(&wipeResp); err != nil {
		t.Fatalf("decode wipe response: %v", err)
	}
	if wipeResp.Deleted != 2 {
		t.Fatalf("deleted=%d want 2", wipeResp.Deleted)
	}

	// FI list is empty.
	fiReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	for _, c := range cookies {
		fiReq.AddCookie(c)
	}
	fiRec := httptest.NewRecorder()
	mux.ServeHTTP(fiRec, fiReq)
	var fiList KnownWordsListResponse
	_ = json.NewDecoder(bytes.NewReader(fiRec.Body.Bytes())).Decode(&fiList)
	if len(fiList.KnownWords) != 0 {
		t.Fatalf("FI after wipe=%d want 0 (%+v)", len(fiList.KnownWords), fiList.KnownWords)
	}

	// ET is untouched - the wipe is language-scoped.
	etReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=ET", nil)
	for _, c := range cookies {
		etReq.AddCookie(c)
	}
	etRec := httptest.NewRecorder()
	mux.ServeHTTP(etRec, etReq)
	var etList KnownWordsListResponse
	_ = json.NewDecoder(bytes.NewReader(etRec.Body.Bytes())).Decode(&etList)
	if len(etList.KnownWords) != 1 {
		t.Fatalf("ET after FI wipe=%d want 1 (%+v)", len(etList.KnownWords), etList.KnownWords)
	}

	// A second wipe with nothing to delete still 200s and returns 0.
	wipeAgain := httptest.NewRequest(http.MethodDelete, "/api/known-words?lang=FI&all=1", nil)
	for _, c := range cookies {
		wipeAgain.AddCookie(c)
	}
	wipeAgainRec := httptest.NewRecorder()
	mux.ServeHTTP(wipeAgainRec, wipeAgain)
	if wipeAgainRec.Code != http.StatusOK {
		t.Fatalf("second wipe status=%d body=%q", wipeAgainRec.Code, wipeAgainRec.Body.String())
	}
}

func TestKnownWordsReplaceDiffs(t *testing.T) {
	// Seed three lemmas in both languages so we can verify both diff
	// semantics and language scoping in one pass.
	api := newTestAPI(t)
	for _, l := range []struct{ lemma, pos, gloss, lang string }{
		{"kissa", "NOUN", "cat", "FI"},
		{"koira", "NOUN", "dog", "FI"},
		{"juosta", "VERB", "run", "FI"},
		{"kala", "NOUN", "fish", "FI"},
		{"kass", "NOUN", "cat", "ET"},
	} {
		if err := api.store.UpsertLemma(l.lemma, l.pos, l.gloss, l.lang); err != nil {
			t.Fatalf("UpsertLemma %s: %v", l.lemma, err)
		}
		if err := api.store.UpsertForm(l.lemma, l.lemma, l.pos, l.lang); err != nil {
			t.Fatalf("UpsertForm %s: %v", l.lemma, err)
		}
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "replace@example.com")

	// Seed FI vocab via POST tagged as Anki-sourced so the default-scope
	// PUT diff (which only touches source='anki' rows) can remove them.
	// The manual-preservation case is exercised by a separate test below.
	importReq := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissa","koira","juosta"],"source":"anki"}`))
	for _, c := range cookies {
		importReq.AddCookie(c)
	}
	importRec := httptest.NewRecorder()
	mux.ServeHTTP(importRec, importReq)
	if importRec.Code != http.StatusOK {
		t.Fatalf("seed status=%d body=%q", importRec.Code, importRec.Body.String())
	}

	// Also seed ET so we can prove it's untouched.
	importET := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"ET","words":["kass"],"source":"anki"}`))
	for _, c := range cookies {
		importET.AddCookie(c)
	}
	importETRec := httptest.NewRecorder()
	mux.ServeHTTP(importETRec, importET)
	if importETRec.Code != http.StatusOK {
		t.Fatalf("seed ET status=%d body=%q", importETRec.Code, importETRec.Body.String())
	}

	// PUT a new FI set: kissa (kept), kala (new), juoksen (unresolvable).
	// koira and juosta should be removed; kissa should not be re-touched.
	replaceReq := httptest.NewRequest(http.MethodPut, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissa","kala","juoksen-no-such-form"]}`))
	for _, c := range cookies {
		replaceReq.AddCookie(c)
	}
	replaceRec := httptest.NewRecorder()
	mux.ServeHTTP(replaceRec, replaceReq)
	if replaceRec.Code != http.StatusOK {
		t.Fatalf("replace status=%d body=%q", replaceRec.Code, replaceRec.Body.String())
	}
	var resp KnownWordsReplaceResponse
	if err := json.NewDecoder(bytes.NewReader(replaceRec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode replace: %v", err)
	}
	addedLemmas := lemmaSet(resp.Added)
	removedLemmas := lemmaSet(resp.Removed)
	if !addedLemmas["kala/NOUN"] || len(addedLemmas) != 1 {
		t.Fatalf("added=%v want {kala/NOUN}", addedLemmas)
	}
	if !removedLemmas["koira/NOUN"] || !removedLemmas["juosta/VERB"] || len(removedLemmas) != 2 {
		t.Fatalf("removed=%v want {koira/NOUN, juosta/VERB}", removedLemmas)
	}
	if len(resp.Unresolved) != 1 || resp.Unresolved[0] != "juoksen-no-such-form" {
		t.Fatalf("unresolved=%v want [juoksen-no-such-form]", resp.Unresolved)
	}

	// Verify state via GET - FI is now exactly {kissa, kala}.
	got := listKnownWordsForLang(t, mux, cookies, "FI")
	if !got["kissa/NOUN"] || !got["kala/NOUN"] || len(got) != 2 {
		t.Fatalf("FI list after replace=%v want {kissa/NOUN, kala/NOUN}", got)
	}

	// ET untouched.
	gotET := listKnownWordsForLang(t, mux, cookies, "ET")
	if !gotET["kass/NOUN"] || len(gotET) != 1 {
		t.Fatalf("ET list after FI replace=%v want {kass/NOUN}", gotET)
	}

	// Empty words list clears the language.
	clearReq := httptest.NewRequest(http.MethodPut, "/api/known-words", strings.NewReader(`{"lang":"FI","words":[]}`))
	for _, c := range cookies {
		clearReq.AddCookie(c)
	}
	clearRec := httptest.NewRecorder()
	mux.ServeHTTP(clearRec, clearReq)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%q", clearRec.Code, clearRec.Body.String())
	}
	var clearResp KnownWordsReplaceResponse
	if err := json.NewDecoder(bytes.NewReader(clearRec.Body.Bytes())).Decode(&clearResp); err != nil {
		t.Fatalf("decode clear: %v", err)
	}
	if len(clearResp.Added) != 0 {
		t.Fatalf("clear added=%v want []", clearResp.Added)
	}
	if len(clearResp.Removed) != 2 {
		t.Fatalf("clear removed=%d want 2", len(clearResp.Removed))
	}

	// Missing words key (not just empty array) is a 400 - keeps clients
	// from accidentally clearing on a malformed payload.
	bad := httptest.NewRequest(http.MethodPut, "/api/known-words", strings.NewReader(`{"lang":"FI"}`))
	for _, c := range cookies {
		bad.AddCookie(c)
	}
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, bad)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("missing words status=%d want 400", badRec.Code)
	}

	// Replacing with the same set as current is a no-op: zero added, zero
	// removed.
	seedAgain := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissa"]}`))
	for _, c := range cookies {
		seedAgain.AddCookie(c)
	}
	mux.ServeHTTP(httptest.NewRecorder(), seedAgain)
	noopReq := httptest.NewRequest(http.MethodPut, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissa"]}`))
	for _, c := range cookies {
		noopReq.AddCookie(c)
	}
	noopRec := httptest.NewRecorder()
	mux.ServeHTTP(noopRec, noopReq)
	var noopResp KnownWordsReplaceResponse
	if err := json.NewDecoder(bytes.NewReader(noopRec.Body.Bytes())).Decode(&noopResp); err != nil {
		t.Fatalf("decode noop: %v", err)
	}
	if len(noopResp.Added) != 0 || len(noopResp.Removed) != 0 {
		t.Fatalf("noop add=%d remove=%d want 0/0", len(noopResp.Added), len(noopResp.Removed))
	}
}

func TestKnownWordsReplaceRejectsAllUnresolvedInput(t *testing.T) {
	api := newTestAPI(t)
	for _, l := range []struct{ lemma, pos, lang string }{
		{"kissa", "NOUN", "FI"},
		{"koira", "NOUN", "FI"},
	} {
		if err := api.store.UpsertLemma(l.lemma, l.pos, "x", l.lang); err != nil {
			t.Fatalf("UpsertLemma %s: %v", l.lemma, err)
		}
		if err := api.store.UpsertForm(l.lemma, l.lemma, l.pos, l.lang); err != nil {
			t.Fatalf("UpsertForm %s: %v", l.lemma, err)
		}
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "replace-unresolved@example.com")

	seed := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissa","koira"],"source":"anki"}`))
	for _, c := range cookies {
		seed.AddCookie(c)
	}
	seedRec := httptest.NewRecorder()
	mux.ServeHTTP(seedRec, seed)
	if seedRec.Code != http.StatusOK {
		t.Fatalf("seed status=%d body=%q", seedRec.Code, seedRec.Body.String())
	}

	replace := httptest.NewRequest(http.MethodPut, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["not-a-finnish-word-123","still-unresolved-456"]}`))
	for _, c := range cookies {
		replace.AddCookie(c)
	}
	replaceRec := httptest.NewRecorder()
	mux.ServeHTTP(replaceRec, replace)
	if replaceRec.Code != http.StatusBadRequest {
		t.Fatalf("replace status=%d want 400 body=%q", replaceRec.Code, replaceRec.Body.String())
	}
	if !strings.Contains(replaceRec.Body.String(), store.ErrKnownWordsReplaceNoResolvedWords.Error()) {
		t.Fatalf("replace body=%q missing unresolved guard", replaceRec.Body.String())
	}

	got := listKnownWordsForLang(t, mux, cookies, "FI")
	if !got["kissa/NOUN"] || !got["koira/NOUN"] || len(got) != 2 {
		t.Fatalf("FI list after rejected replace=%v want {kissa/NOUN, koira/NOUN}", got)
	}

	blankOnly := httptest.NewRequest(http.MethodPut, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["   ","\n\t"]}`))
	for _, c := range cookies {
		blankOnly.AddCookie(c)
	}
	blankOnlyRec := httptest.NewRecorder()
	mux.ServeHTTP(blankOnlyRec, blankOnly)
	if blankOnlyRec.Code != http.StatusBadRequest {
		t.Fatalf("blank-only replace status=%d want 400 body=%q", blankOnlyRec.Code, blankOnlyRec.Body.String())
	}
	if !strings.Contains(blankOnlyRec.Body.String(), store.ErrKnownWordsReplaceNoResolvedWords.Error()) {
		t.Fatalf("blank-only replace body=%q missing unresolved guard", blankOnlyRec.Body.String())
	}

	got = listKnownWordsForLang(t, mux, cookies, "FI")
	if !got["kissa/NOUN"] || !got["koira/NOUN"] || len(got) != 2 {
		t.Fatalf("FI list after rejected blank-only replace=%v want {kissa/NOUN, koira/NOUN}", got)
	}
}

func TestKnownWordsReplacePreservesManualSourceByDefault(t *testing.T) {
	// Verifies the per-row source tagging: rows imported as 'manual' (via the
	// textbox / file flow, or via /api/lemma-state from the inspect page)
	// survive an Anki sync's default scope='anki' diff. Only with scope='all'
	// can a sync drop them.
	api := newTestAPI(t)
	for _, l := range []struct{ lemma, pos, lang string }{
		{"kissa", "NOUN", "FI"},
		{"koira", "NOUN", "FI"},
		{"juosta", "VERB", "FI"},
		{"kala", "NOUN", "FI"},
		{"hauki", "NOUN", "FI"},
	} {
		if err := api.store.UpsertLemma(l.lemma, l.pos, "x", l.lang); err != nil {
			t.Fatalf("UpsertLemma %s: %v", l.lemma, err)
		}
		if err := api.store.UpsertForm(l.lemma, l.lemma, l.pos, l.lang); err != nil {
			t.Fatalf("UpsertForm %s: %v", l.lemma, err)
		}
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "preserve@example.com")

	// Manual rows (textbox/file flow): kissa, koira.
	postReq := func(body string) {
		req := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(body))
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s status=%d body=%q", body, rec.Code, rec.Body.String())
		}
	}
	// No explicit source → defaults to 'manual'.
	postReq(`{"lang":"FI","words":["kissa","koira"]}`)
	// Anki additive: juosta, kala.
	postReq(`{"lang":"FI","words":["juosta","kala"],"source":"anki"}`)

	// PUT default scope (anki): new target is {kissa, hauki}.
	//   - kissa: already exists as manual. Cannot be re-tagged. NOT in
	//     scope='anki' current set, so it's invisible to the diff; INSERT OR
	//     IGNORE is a no-op → not in `added`.
	//   - hauki: new, gets source='anki' → in `added`.
	//   - juosta, kala: were source='anki' but missing from new target →
	//     `removed`.
	//   - koira: source='manual', not in new target, but invisible to the
	//     diff at scope='anki' → preserved.
	put := func(body string) KnownWordsReplaceResponse {
		req := httptest.NewRequest(http.MethodPut, "/api/known-words", strings.NewReader(body))
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s status=%d body=%q", body, rec.Code, rec.Body.String())
		}
		var resp KnownWordsReplaceResponse
		if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
			t.Fatalf("decode PUT %s: %v", body, err)
		}
		return resp
	}

	resp := put(`{"lang":"FI","words":["kissa","hauki"]}`)
	addedKeys := lemmaSet(resp.Added)
	removedKeys := lemmaSet(resp.Removed)
	if !addedKeys["hauki/NOUN"] || len(addedKeys) != 1 {
		t.Fatalf("added=%v want {hauki/NOUN}", addedKeys)
	}
	if !removedKeys["juosta/VERB"] || !removedKeys["kala/NOUN"] || len(removedKeys) != 2 {
		t.Fatalf("removed=%v want {juosta/VERB, kala/NOUN}", removedKeys)
	}

	got := listKnownWordsForLang(t, mux, cookies, "FI")
	// Manual rows (kissa, koira) survive. Anki re-confirmed (kissa not added
	// again since it was already present as manual). New anki row: hauki.
	if !got["kissa/NOUN"] || !got["koira/NOUN"] || !got["hauki/NOUN"] || len(got) != 3 {
		t.Fatalf("after default-scope PUT got=%v want {kissa/NOUN, koira/NOUN, hauki/NOUN}", got)
	}

	// Now scope='all': koira should be removed (it's manual but in scope).
	resp2 := put(`{"lang":"FI","words":["kissa","hauki"],"scope":"all"}`)
	removed2 := lemmaSet(resp2.Removed)
	if !removed2["koira/NOUN"] || len(removed2) != 1 {
		t.Fatalf("scope=all removed=%v want {koira/NOUN}", removed2)
	}
	got2 := listKnownWordsForLang(t, mux, cookies, "FI")
	if !got2["kissa/NOUN"] || !got2["hauki/NOUN"] || len(got2) != 2 {
		t.Fatalf("after scope=all got=%v want {kissa/NOUN, hauki/NOUN}", got2)
	}

	// Invalid scope is a 400.
	badScope := httptest.NewRequest(http.MethodPut, "/api/known-words", strings.NewReader(`{"lang":"FI","words":[],"scope":"bogus"}`))
	for _, c := range cookies {
		badScope.AddCookie(c)
	}
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badScope)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("scope=bogus status=%d want 400 body=%q", badRec.Code, badRec.Body.String())
	}

	// Invalid source is a 400.
	badSrc := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissa"],"source":"bogus"}`))
	for _, c := range cookies {
		badSrc.AddCookie(c)
	}
	badSrcRec := httptest.NewRecorder()
	mux.ServeHTTP(badSrcRec, badSrc)
	if badSrcRec.Code != http.StatusBadRequest {
		t.Fatalf("source=bogus status=%d want 400", badSrcRec.Code)
	}
}

func lemmaSet(lemmas []store.KnownLemma) map[string]bool {
	out := make(map[string]bool, len(lemmas))
	for _, l := range lemmas {
		out[l.Lemma+"/"+l.POS] = true
	}
	return out
}

func listKnownWordsForLang(t *testing.T, mux http.Handler, cookies []*http.Cookie, lang string) map[string]bool {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/known-words?lang="+lang, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var resp KnownWordsListResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode list %s: %v", lang, err)
	}
	return lemmaSet(resp.KnownWords)
}

func TestLemmaStateMarksKnownAndIgnored(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "lemma-state@example.com")
	user, err := api.store.GetOrCreateUser("lemma-state@example.com")
	if err != nil {
		t.Fatalf("GetOrCreateUser: %v", err)
	}

	markKnownReq := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`))
	for _, cookie := range cookies {
		markKnownReq.AddCookie(cookie)
	}
	markKnownRec := httptest.NewRecorder()
	mux.ServeHTTP(markKnownRec, markKnownReq)
	if markKnownRec.Code != http.StatusOK {
		t.Fatalf("mark known status=%d want %d body=%q", markKnownRec.Code, http.StatusOK, markKnownRec.Body.String())
	}

	isKnownOrIgnored, err := api.store.IsKnownOrIgnored(user.ID, "FI", "kissa", "NOUN")
	if err != nil {
		t.Fatalf("IsKnownOrIgnored: %v", err)
	}
	if !isKnownOrIgnored {
		t.Fatalf("expected kissa/NOUN to be known or ignored")
	}

	markIgnoredReq := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"ignored"}`))
	for _, cookie := range cookies {
		markIgnoredReq.AddCookie(cookie)
	}
	markIgnoredRec := httptest.NewRecorder()
	mux.ServeHTTP(markIgnoredRec, markIgnoredReq)
	if markIgnoredRec.Code != http.StatusOK {
		t.Fatalf("mark ignored status=%d want %d body=%q", markIgnoredRec.Code, http.StatusOK, markIgnoredRec.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	for _, cookie := range cookies {
		listReq.AddCookie(cookie)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	var listResp KnownWordsListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode known words: %v", err)
	}
	if len(listResp.KnownWords) != 0 {
		t.Fatalf("known_words=%d want 0 after ignore (%+v)", len(listResp.KnownWords), listResp.KnownWords)
	}
}

func TestAuthenticatedMutationRejectsForeignOrigin(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "csrf@example.com")
	user, err := api.store.GetOrCreateUser("csrf@example.com")
	if err != nil {
		t.Fatalf("GetOrCreateUser: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`))
	req.Header.Set("Origin", "https://evil.example")
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d want 403 body=%q", rec.Code, rec.Body.String())
	}

	state, err := api.store.BatchLemmaStates(user.ID, "FI", []store.LemmaKey{{Lemma: "kissa", POS: "NOUN"}})
	if err != nil {
		t.Fatalf("BatchLemmaStates: %v", err)
	}
	if got := state[store.LemmaKey{Lemma: "kissa", POS: "NOUN"}]; got != "" {
		t.Fatalf("foreign-origin mutation persisted state=%q", got)
	}
}

func TestAuthenticatedMutationAllowsSameOrigin(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "same-origin@example.com")

	req := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`))
	req.Header.Set("Origin", "http://example.com")
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%q", rec.Code, rec.Body.String())
	}
}

func TestHandleHealth(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("body=%q want status ok", rec.Body.String())
	}

	post := httptest.NewRequest(http.MethodPost, "/api/health", nil)
	postRec := httptest.NewRecorder()
	mux.ServeHTTP(postRec, post)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d want 405", postRec.Code)
	}
}

func TestRegisterRejectsForeignOrigin(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	body := fmt.Sprintf(`{"email":"register-csrf@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(body))
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d want 403 body=%q", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatalf("foreign-origin register set cookies: %+v", rec.Result().Cookies())
	}
	if user, err := api.store.GetUserByEmail("register-csrf@example.com"); err == nil && user != nil {
		t.Fatal("foreign-origin register created a user")
	}
}

func TestLoginRejectsForeignOrigin(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	loginAndReturnCookies(t, mux, "login-csrf@example.com")

	body := fmt.Sprintf(`{"email":"login-csrf@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d want 403 body=%q", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatalf("foreign-origin login set cookies: %+v", rec.Result().Cookies())
	}
}

func TestLoginAllowsSameOrigin(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	loginAndReturnCookies(t, mux, "login-same-origin@example.com")

	body := fmt.Sprintf(`{"email":"login-same-origin@example.com","password":%q}`, testPassword)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%q", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) == 0 {
		t.Fatal("same-origin login did not set a session cookie")
	}
}

func TestHandleParseFeedbackRateLimit(t *testing.T) {
	api := newTestAPI(t)
	api.rateLimits.feedbackIP = newFixedWindowRateLimiter(1, time.Hour)
	api.rateLimits.feedbackAccount = newFixedWindowRateLimiter(100, time.Hour)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "feedback-limit@example.com")

	req := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{`))
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("first status=%d want 400 body=%q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{`))
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status=%d want 429 body=%q", rec.Code, rec.Body.String())
	}
}

func TestLemmaStateRequiresAuthentication(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
}

func TestLemmaStatesBatchLookupReturnsCurrentStates(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "lemma-state-batch@example.com")

	for _, body := range []string{
		`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`,
		`{"lang":"FI","lemma":"juosta","pos":"VERB","status":"ignored"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(body))
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("seed state status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/lemma-states", strings.NewReader(`{
		"lang":"FI",
		"lemmas":[
			{"lemma":"kissa","pos":"NOUN"},
			{"lemma":"juosta","pos":"VERB"},
			{"lemma":"talo","pos":"NOUN"},
			{"lemma":"kissa","pos":"NOUN"}
		]
	}`))
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp LemmaStateLookupResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := map[string]string{}
	for _, state := range resp.States {
		got[state.Lemma+"/"+state.POS] = state.Status
	}
	if got["kissa/NOUN"] != "known" {
		t.Fatalf("kissa/NOUN=%q want known (states=%+v)", got["kissa/NOUN"], resp.States)
	}
	if got["juosta/VERB"] != "ignored" {
		t.Fatalf("juosta/VERB=%q want ignored (states=%+v)", got["juosta/VERB"], resp.States)
	}
	if _, ok := got["talo/NOUN"]; ok {
		t.Fatalf("neutral talo/NOUN should be omitted from response: %+v", resp.States)
	}
}

func TestKnownWordsImportReturnsUnresolvedWithoutCreatingRows(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "unknown@example.com")

	// "qwerty123" and "asdfg" are deliberately unresolvable - neither in the
	// dictionary nor in Voikko's FST. (The earlier inputs "tuntematon" and
	// "mysteeri" both resolve via the VFST step now: tuntematon → tuntea/ADJ,
	// mysteeri → mysteeri/NOUN.)
	importReq := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["qwerty123","asdfg"]}`))
	for _, cookie := range cookies {
		importReq.AddCookie(cookie)
	}
	importRec := httptest.NewRecorder()
	mux.ServeHTTP(importRec, importReq)

	if importRec.Code != http.StatusOK {
		t.Fatalf("import status=%d want %d body=%q", importRec.Code, http.StatusOK, importRec.Body.String())
	}

	var importResp KnownWordsResponse
	if err := json.NewDecoder(bytes.NewReader(importRec.Body.Bytes())).Decode(&importResp); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if len(importResp.Imported) != 0 {
		t.Fatalf("imported=%d want 0 (%+v)", len(importResp.Imported), importResp.Imported)
	}
	if len(importResp.Unresolved) != 2 {
		t.Fatalf("unresolved=%d want 2 (%+v)", len(importResp.Unresolved), importResp.Unresolved)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	for _, cookie := range cookies {
		listReq.AddCookie(cookie)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)

	var listResp KnownWordsListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listResp.KnownWords) != 0 {
		t.Fatalf("known_words=%d want 0 (%+v)", len(listResp.KnownWords), listResp.KnownWords)
	}
}

func TestKnownWordsAreIsolatedByLanguage(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma FI: %v", err)
	}
	if err := api.store.UpsertForm("kissoja", "kissa", "NOUN", "FI"); err != nil {
		t.Fatalf("UpsertForm FI: %v", err)
	}
	if err := api.store.UpsertLemma("kass", "NOUN", "cat", "ET"); err != nil {
		t.Fatalf("UpsertLemma ET: %v", err)
	}
	if err := api.store.UpsertForm("kasse", "kass", "NOUN", "ET"); err != nil {
		t.Fatalf("UpsertForm ET: %v", err)
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "bilingual@example.com")

	for _, body := range []string{
		`{"lang":"FI","words":["kissoja"]}`,
		`{"lang":"ET","words":["kasse"]}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(body))
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("import status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
		}
	}

	fiReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	etReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=ET", nil)
	for _, req := range []*http.Request{fiReq, etReq} {
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
	}

	fiRec := httptest.NewRecorder()
	mux.ServeHTTP(fiRec, fiReq)
	etRec := httptest.NewRecorder()
	mux.ServeHTTP(etRec, etReq)

	var fiResp KnownWordsListResponse
	if err := json.NewDecoder(bytes.NewReader(fiRec.Body.Bytes())).Decode(&fiResp); err != nil {
		t.Fatalf("decode FI list response: %v", err)
	}
	if len(fiResp.KnownWords) != 1 || fiResp.KnownWords[0].Lang != "FI" || fiResp.KnownWords[0].Lemma != "kissa" {
		t.Fatalf("unexpected FI known words: %+v", fiResp.KnownWords)
	}

	var etResp KnownWordsListResponse
	if err := json.NewDecoder(bytes.NewReader(etRec.Body.Bytes())).Decode(&etResp); err != nil {
		t.Fatalf("decode ET list response: %v", err)
	}
	if len(etResp.KnownWords) != 1 || etResp.KnownWords[0].Lang != "ET" || etResp.KnownWords[0].Lemma != "kass" {
		t.Fatalf("unexpected ET known words: %+v", etResp.KnownWords)
	}
}

func TestCreateDeckSkipsKnownWordsWhenSeedingCards(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma: %v", err)
	}
	if err := api.store.UpsertForm("kissa", "kissa", "NOUN", "FI"); err != nil {
		t.Fatalf("UpsertForm: %v", err)
	}

	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Kissa juoksee.",
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
						{Form: "juoksee", Lemma: "juosta", POS: "VERB"},
						{Form: ".", POS: "PUNCT"},
					},
				},
			},
		}, nil
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "deck@example.com")

	importReq := httptest.NewRequest(http.MethodPost, "/api/known-words", strings.NewReader(`{"lang":"FI","words":["kissa"]}`))
	for _, cookie := range cookies {
		importReq.AddCookie(cookie)
	}
	importRec := httptest.NewRecorder()
	mux.ServeHTTP(importRec, importReq)
	if importRec.Code != http.StatusOK {
		t.Fatalf("known-word import status=%d want %d body=%q", importRec.Code, http.StatusOK, importRec.Body.String())
	}

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Test deck","lang":"FI","text":"Kissa juoksee."}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)

	if createRec.Code != http.StatusOK {
		t.Fatalf("create deck status=%d want %d body=%q", createRec.Code, http.StatusOK, createRec.Body.String())
	}

	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	if err != nil {
		t.Fatalf("getCurrentUser: %v", err)
	}
	if auth == nil {
		t.Fatal("expected authenticated user")
	}

	cardCount, err := api.store.CountCards(auth.UserID, "FI")
	if err != nil {
		t.Fatalf("CountCards: %v", err)
	}
	if cardCount != 1 {
		t.Fatalf("card_count=%d want 1", cardCount)
	}
}

// TestCreateDeckDerivesTitleWhenBlank covers the API-contract side of smart
// paste titles: the save modal prefills a client-side suggestion, but a
// blank title in the request body (a cleared field, or a scripted caller)
// must still produce a good deck name rather than a 400 or a useless
// placeholder. The server falls back to the same deterministic derivation
// History uses for parse-session display titles (store.DeriveTitle).
func TestCreateDeckDerivesTitleWhenBlank(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: text,
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
					},
				},
			},
		}, nil
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "blank-title@example.com")

	body := `{"title":"","lang":"FI","text":"Kissa istuu ikkunalla. Se katselee ulos."}`
	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(body))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create deck status=%d want %d body=%q", createRec.Code, http.StatusOK, createRec.Body.String())
	}

	var createResp CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&createResp); err != nil {
		t.Fatalf("decode create deck response: %v", err)
	}

	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	if err != nil || auth == nil {
		t.Fatal("expected authenticated user")
	}
	details, err := api.store.GetDeckDetails(auth.UserID, createResp.DeckID)
	if err != nil {
		t.Fatalf("GetDeckDetails: %v", err)
	}
	wantTitle := "Kissa istuu ikkunalla."
	if details.Title != wantTitle {
		t.Fatalf("deck title=%q want %q (derived from source text, not a placeholder)", details.Title, wantTitle)
	}
}

// TestClearLemmaStateEnsuresCardWhenDeckSkippedSeeding covers both ways a
// deck-create can skip ensureCard for a lemma - the lemma was already known,
// or already ignored - and verifies that clearing the state via /api/lemma-state
// seeds a card so the lemma becomes reviewable. Both paths share the same
// ClearLemmaState body, but parallel coverage guards against a future
// regression that would split them.
func TestClearLemmaStateEnsuresCardWhenDeckSkippedSeeding(t *testing.T) {
	cases := []struct {
		name        string
		preState    string // "known" or "ignored" - applied before deck create
		emailSuffix string
	}{
		{name: "known", preState: "known", emailSuffix: "known"},
		{name: "ignored", preState: "ignored", emailSuffix: "ignored"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newTestAPI(t)
			if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
				t.Fatalf("UpsertLemma: %v", err)
			}
			if err := api.store.UpsertForm("kissa", "kissa", "NOUN", "FI"); err != nil {
				t.Fatalf("UpsertForm: %v", err)
			}

			api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
				return &parsecore.ParseResult{
					Lang: lang,
					Sentences: []parsecore.SentenceResult{
						{
							Text: "Kissa juoksee.",
							Tokens: []parsecore.TokenResult{
								{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
								{Form: "juoksee", Lemma: "juosta", POS: "VERB"},
								{Form: ".", POS: "PUNCT"},
							},
						},
					},
				}, nil
			}

			mux := newTestMux(t, api)
			cookies := loginAndReturnCookies(t, mux, "clear-card-"+tc.emailSuffix+"@example.com")

			// Mark kissa with the pre-state via /api/lemma-state, mirroring the
			// existing real-user flows (known-word import for "known", trash-
			// icon button on a parse result for "ignored").
			preReq := httptest.NewRequest(http.MethodPost, "/api/lemma-state",
				strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"`+tc.preState+`"}`))
			for _, cookie := range cookies {
				preReq.AddCookie(cookie)
			}
			preRec := httptest.NewRecorder()
			mux.ServeHTTP(preRec, preReq)
			if preRec.Code != http.StatusOK {
				t.Fatalf("pre-state mark status=%d body=%q", preRec.Code, preRec.Body.String())
			}

			createReq := httptest.NewRequest(http.MethodPost, "/api/decks",
				strings.NewReader(`{"title":"Test deck","lang":"FI","text":"Kissa juoksee."}`))
			for _, cookie := range cookies {
				createReq.AddCookie(cookie)
			}
			createRec := httptest.NewRecorder()
			mux.ServeHTTP(createRec, createReq)
			if createRec.Code != http.StatusOK {
				t.Fatalf("create deck status=%d body=%q", createRec.Code, createRec.Body.String())
			}

			auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
			if err != nil || auth == nil {
				t.Fatal("expected authenticated user")
			}

			// Pre-condition: only juosta has a card; kissa was skipped because
			// it was already known/ignored at deck-create time.
			if cardCount, _ := api.store.CountCards(auth.UserID, "FI"); cardCount != 1 {
				t.Fatalf("pre-clear card_count=%d want 1", cardCount)
			}

			// Clear via the API - the user "marks as unknown" / "stops ignoring".
			clearReq := httptest.NewRequest(http.MethodPost, "/api/lemma-state",
				strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":""}`))
			for _, cookie := range cookies {
				clearReq.AddCookie(cookie)
			}
			clearRec := httptest.NewRecorder()
			mux.ServeHTTP(clearRec, clearReq)
			if clearRec.Code != http.StatusOK {
				t.Fatalf("clear status=%d body=%q", clearRec.Code, clearRec.Body.String())
			}

			// Post-condition: kissa now has a card row, so it's reachable from
			// the review queue.
			cardCount, err := api.store.CountCards(auth.UserID, "FI")
			if err != nil {
				t.Fatalf("CountCards: %v", err)
			}
			if cardCount != 2 {
				t.Fatalf("post-clear card_count=%d want 2 (juosta + kissa now seeded)", cardCount)
			}
		})
	}
}

// TestCreateDeckUsesParserChoiceForAmbiguousToken verifies that one source
// token creates one default card. Learners can add an alternate sense only
// through the explicit SelectedSenses flow.
func TestCreateDeckUsesParserChoiceForAmbiguousToken(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("joon", "NOUN", "line", "ET"); err != nil {
		t.Fatalf("UpsertLemma joon: %v", err)
	}
	if err := api.store.UpsertLemma("jooma", "VERB", "drink", "ET"); err != nil {
		t.Fatalf("UpsertLemma jooma: %v", err)
	}
	for _, r := range [][4]string{
		{"joon", "joon", "NOUN", "ET"},
		{"joon", "jooma", "VERB", "ET"},
	} {
		if err := api.store.UpsertForm(r[0], r[1], r[2], r[3]); err != nil {
			t.Fatalf("UpsertForm %v: %v", r, err)
		}
	}

	// Parser picks the verbal sense of the ambiguous surface "joon".
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Ma joon vett.",
					Tokens: []parsecore.TokenResult{
						{Form: "Ma", Lemma: "mina", POS: "PRON"},
						{Form: "joon", Lemma: "jooma", POS: "VERB"},
						{Form: "vett", Lemma: "vesi", POS: "NOUN"},
						{Form: ".", POS: "PUNCT"},
					},
				},
			},
		}, nil
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "joon@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Joon test","lang":"ET","text":"Ma joon vett."}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)

	if createRec.Code != http.StatusOK {
		t.Fatalf("create deck status=%d want %d body=%q", createRec.Code, http.StatusOK, createRec.Body.String())
	}

	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	if err != nil || auth == nil {
		t.Fatal("expected authenticated user")
	}

	// Cards: mina (PRON), jooma (VERB), and vesi (NOUN). PUNCT is dropped.
	cardCount, err := api.store.CountCards(auth.UserID, "ET")
	if err != nil {
		t.Fatalf("CountCards: %v", err)
	}
	if cardCount != 3 {
		t.Fatalf("card_count=%d want 3 parser-selected cards", cardCount)
	}

	// Deck stats count the parser-selected (lemma, pos) pairs, one per token.
	stats, err := api.store.GetUserDeckStats(auth.UserID)
	if err != nil {
		t.Fatalf("GetUserDeckStats: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("got %d deck stats rows, want 1", len(stats))
	}
	if stats[0].Unique != 3 {
		t.Errorf("Unique=%d want 3 parser-selected lemmas", stats[0].Unique)
	}
}

func TestCreateDeckKeepsParserProtectedLemmaWhenRawDictHasTrap(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("tuskin", "ADV", "hardly", "FI"); err != nil {
		t.Fatalf("UpsertLemma tuskin/ADV: %v", err)
	}
	if err := api.store.UpsertLemma("tuska", "NOUN", "pain", "FI"); err != nil {
		t.Fatalf("UpsertLemma tuska/NOUN: %v", err)
	}
	if err := api.store.UpsertForm("tuskin", "tuska", "NOUN", "FI"); err != nil {
		t.Fatalf("UpsertForm tuskin->tuska: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang:        lang,
			Parser:      "custom",
			TotalTokens: 1,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Tuskin.",
					Tokens: []parsecore.TokenResult{
						{Form: "Tuskin", Lemma: "tuskin", POS: "ADV", Source: "lex-overlay", Resolved: true},
						{Form: ".", POS: "PUNCT"},
					},
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "tuskin", POS: "ADV", Forms: []string{"Tuskin"}, Count: 1, Gloss: "hardly"},
			},
		}, nil
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "tuskin@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Tuskin","lang":"FI","text":"Tuskin."}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create deck status=%d body=%q", createRec.Code, createRec.Body.String())
	}

	var createResp CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&createResp); err != nil {
		t.Fatalf("decode create deck response: %v", err)
	}
	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	if err != nil || auth == nil {
		t.Fatal("expected authenticated user")
	}
	details, err := api.store.GetDeckDetails(auth.UserID, createResp.DeckID)
	if err != nil {
		t.Fatalf("GetDeckDetails: %v", err)
	}
	if len(details.Lemmas) != 1 {
		t.Fatalf("deck lemmas=%+v want only protected parser lemma", details.Lemmas)
	}
	if got := details.Lemmas[0]; got.Lemma != "tuskin" || got.POS != "ADV" || got.Gloss != "hardly" {
		t.Fatalf("deck lemma=%+v want tuskin/ADV", got)
	}
}

func TestCreateDeckSuppressesGlosslessAlternativeWhenSurfaceHasGlossedCandidate(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("liiga", "ADV", "too", "ET"); err != nil {
		t.Fatalf("UpsertLemma liiga/ADV: %v", err)
	}
	if err := api.store.UpsertLemma("liiga", "X", "", "ET"); err != nil {
		t.Fatalf("UpsertLemma liiga/X: %v", err)
	}
	for _, r := range [][4]string{
		{"liiga", "liiga", "ADV", "ET"},
		{"liiga", "liiga", "X", "ET"},
	} {
		if err := api.store.UpsertForm(r[0], r[1], r[2], r[3]); err != nil {
			t.Fatalf("UpsertForm %v: %v", r, err)
		}
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang:        lang,
			Parser:      "custom",
			TotalTokens: 1,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "liiga",
					Tokens: []parsecore.TokenResult{
						{Form: "liiga", Lemma: "liiga", POS: "ADV", Resolved: true},
					},
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "liiga", POS: "ADV", Forms: []string{"liiga"}, Count: 1, Gloss: "too"},
			},
		}, nil
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "liiga@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Liiga","lang":"ET","text":"liiga"}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create deck status=%d body=%q", createRec.Code, createRec.Body.String())
	}

	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	if err != nil || auth == nil {
		t.Fatal("expected authenticated user")
	}
	cardCount, err := api.store.CountCards(auth.UserID, "ET")
	if err != nil {
		t.Fatalf("CountCards: %v", err)
	}
	if cardCount != 1 {
		t.Fatalf("card_count=%d want 1; glossless X alternative should not create a card", cardCount)
	}
}

func TestCreateDeckSuppressesInflectedFormGlossWhenSurfaceHasLexicalCandidate(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("olema", "VERB", "be", "ET"); err != nil {
		t.Fatalf("UpsertLemma olema/VERB: %v", err)
	}
	if err := api.store.UpsertLemma("olen", "VERB", "first-person singular present indicative of olema", "ET"); err != nil {
		t.Fatalf("UpsertLemma olen/VERB: %v", err)
	}
	for _, r := range [][4]string{
		{"olen", "olema", "VERB", "ET"},
		{"olen", "olen", "VERB", "ET"},
	} {
		if err := api.store.UpsertForm(r[0], r[1], r[2], r[3]); err != nil {
			t.Fatalf("UpsertForm %v: %v", r, err)
		}
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang:        lang,
			Parser:      "custom",
			TotalTokens: 1,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "olen",
					Tokens: []parsecore.TokenResult{
						{Form: "olen", Lemma: "olema", POS: "VERB", Resolved: true},
					},
				},
			},
			Words: []parsecore.WordEntry{
				{Lemma: "olema", POS: "VERB", Forms: []string{"olen"}, Count: 1, Gloss: "be"},
			},
		}, nil
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "olen@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Olen","lang":"ET","text":"olen"}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create deck status=%d body=%q", createRec.Code, createRec.Body.String())
	}

	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	if err != nil || auth == nil {
		t.Fatal("expected authenticated user")
	}
	cardCount, err := api.store.CountCards(auth.UserID, "ET")
	if err != nil {
		t.Fatalf("CountCards: %v", err)
	}
	if cardCount != 1 {
		t.Fatalf("card_count=%d want 1; inflected-form gloss alternative should not create a card", cardCount)
	}
}

// TestCreateDeckSilentDictKeepsParserPick verifies that when the dict has no
// candidates for a surface form, the parser's lemma is used (no expansion).
func TestCreateDeckSilentDictKeepsParserPick(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Kassakaaperdaja kõnnib.",
					Tokens: []parsecore.TokenResult{
						{Form: "Kassakaaperdaja", Lemma: "kassakaaperdaja", POS: "NOUN"},
						{Form: "kõnnib", Lemma: "kõndima", POS: "VERB"},
						{Form: ".", POS: "PUNCT"},
					},
				},
			},
		}, nil
	}

	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "silent@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Silent","lang":"ET","text":"Kassakaaperdaja kõnnib."}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create deck status=%d body=%q", createRec.Code, createRec.Body.String())
	}

	auth, err := api.getCurrentUser(requestWithCookies(httptest.NewRequest(http.MethodGet, "/api/me", nil), cookies))
	if err != nil || auth == nil {
		t.Fatal("expected authenticated user")
	}
	cardCount, err := api.store.CountCards(auth.UserID, "ET")
	if err != nil {
		t.Fatalf("CountCards: %v", err)
	}
	if cardCount != 2 {
		t.Errorf("card_count=%d want 2 (no dict expansion)", cardCount)
	}
}

func TestExpandTokenLemmasKeepsParserPickWhenDictHasManyCandidates(t *testing.T) {
	dict := map[string][]store.FormResolution{
		"sa": {
			{Lemma: "mina", POS: "PRON", Source: "dict"},
			{Lemma: "nemad", POS: "PRON", Source: "dict"},
			{Lemma: "sa", POS: "PRON", Source: "dict"},
			{Lemma: "sina", POS: "NOUN", Source: "dict"},
			{Lemma: "sina", POS: "PRON", Source: "dict"},
			{Lemma: "teie", POS: "PRON", Source: "dict"},
		},
	}
	got := expandTokenLemmas(parsecore.TokenResult{Form: "sa", Lemma: "sa", POS: "PRON"}, dict)
	if len(got) != 1 || got[0] != (tokenLemma{Lemma: "sa", POS: "PRON"}) {
		t.Fatalf("got %+v, want only parser-selected sa/PRON", got)
	}
}

func TestExpandTokenLemmasKeepsParserPickWhenDictDoesNotContainIt(t *testing.T) {
	dict := map[string][]store.FormResolution{
		"olen": {{Lemma: "olen", POS: "VERB", Source: "dict"}},
	}

	got := expandTokenLemmas(parsecore.TokenResult{
		Form:   "olen",
		Lemma:  "olema",
		POS:    "VERB",
		Source: "fst",
	}, dict)

	if len(got) != 1 || got[0] != (tokenLemma{Lemma: "olema", POS: "VERB"}) {
		t.Fatalf("got %+v, want parser-selected olema/VERB instead of raw dict candidate", got)
	}
}

func TestExpandTokenLemmasKeepsParserPickWhenLowValueFilterRemovedIt(t *testing.T) {
	rawDict := map[string][]store.FormResolution{
		"olen": {
			{Lemma: "olema", POS: "VERB", Source: "dict"},
			{Lemma: "olen", POS: "VERB", Source: "dict"},
		},
	}
	glosses := map[store.LemmaKey]string{
		{Lemma: "olema", POS: "VERB"}: "be",
		{Lemma: "olen", POS: "VERB"}:  "first-person singular present indicative of olema",
	}
	filtered := filterLowValueAlternatives(rawDict, glosses)

	got := expandTokenLemmas(parsecore.TokenResult{
		Form:  "olen",
		Lemma: "olen",
		POS:   "VERB",
	}, filtered)

	if len(got) != 1 || got[0] != (tokenLemma{Lemma: "olen", POS: "VERB"}) {
		t.Fatalf("got %+v, want parser-selected olen/VERB after low-value filter removed it", got)
	}
}

func TestExpandTokenLemmasKeepsLexOverlayPickEvenIfDictContainsIt(t *testing.T) {
	dict := map[string][]store.FormResolution{
		"varsin": {
			{Lemma: "varsin", POS: "ADV", Source: "dict"},
			{Lemma: "varsi", POS: "NOUN", Source: "dict"},
		},
	}

	got := expandTokenLemmas(parsecore.TokenResult{
		Form:   "varsin",
		Lemma:  "varsin",
		POS:    "ADV",
		Source: "lex-overlay",
	}, dict)

	if len(got) != 1 || got[0] != (tokenLemma{Lemma: "varsin", POS: "ADV"}) {
		t.Fatalf("got %+v, want overlay-selected varsin/ADV only", got)
	}
}

func TestExpandTokenLemmasFallsBackToParserPickWhenDictSilent(t *testing.T) {
	got := expandTokenLemmas(
		parsecore.TokenResult{Form: "kassakaaperdaja", Lemma: "kassakaaperdaja", POS: "NOUN"},
		map[string][]store.FormResolution{},
	)
	if len(got) != 1 || got[0] != (tokenLemma{Lemma: "kassakaaperdaja", POS: "NOUN"}) {
		t.Errorf("got %+v, want single parser pick", got)
	}
}

func TestExpandTokenLemmasDropsPunctAndEmptyLemmaTokens(t *testing.T) {
	if got := expandTokenLemmas(parsecore.TokenResult{Form: "?", POS: "PUNCT"}, nil); len(got) != 0 {
		t.Errorf("PUNCT: got %+v, want empty", got)
	}
	if got := expandTokenLemmas(parsecore.TokenResult{Form: "", Lemma: "", POS: "NOUN"}, nil); len(got) != 0 {
		t.Errorf("empty form: got %+v, want empty", got)
	}
}

func TestDeckComprehensionEndpoint(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Kissa juoksee.",
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
						{Form: "juoksee", Lemma: "juosta", POS: "VERB"},
					},
				},
			},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "deck-coverage@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Coverage","lang":"FI","text":"Kissa juoksee."}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%q", createRec.Code, createRec.Body.String())
	}
	var created CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}

	markReq := httptest.NewRequest(http.MethodPost, "/api/lemma-state", strings.NewReader(`{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`))
	for _, cookie := range cookies {
		markReq.AddCookie(cookie)
	}
	markRec := httptest.NewRecorder()
	mux.ServeHTTP(markRec, markReq)
	if markRec.Code != http.StatusOK {
		t.Fatalf("mark known status=%d body=%q", markRec.Code, markRec.Body.String())
	}

	compURL := fmt.Sprintf("/api/decks/%d/comprehension", created.DeckID)
	compReq := httptest.NewRequest(http.MethodGet, compURL, nil)
	for _, cookie := range cookies {
		compReq.AddCookie(cookie)
	}
	compRec := httptest.NewRecorder()
	mux.ServeHTTP(compRec, compReq)
	if compRec.Code != http.StatusOK {
		t.Fatalf("comprehension status=%d body=%q", compRec.Code, compRec.Body.String())
	}
	var comp DeckComprehensionResponse
	if err := json.NewDecoder(bytes.NewReader(compRec.Body.Bytes())).Decode(&comp); err != nil {
		t.Fatalf("decode comprehension: %v", err)
	}
	if comp.TotalTokens != 2 || comp.KnownTokens != 1 || comp.CoveragePct != 50 {
		t.Fatalf("comprehension=%+v want 2 tokens, 1 known, 50%%", comp)
	}
	if len(comp.TopUnlocks) != 1 || comp.TopUnlocks[0].Lemma != "juosta" || comp.TopUnlocks[0].GainPct != 50 {
		t.Fatalf("top_unlocks=%+v want juosta at 50%% gain", comp.TopUnlocks)
	}

	// The deck list carries the same headline number.
	listReq := httptest.NewRequest(http.MethodGet, "/api/decks", nil)
	for _, cookie := range cookies {
		listReq.AddCookie(cookie)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	var listResp DeckListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Decks) != 1 || listResp.Decks[0].ComprehensionPct == nil || *listResp.Decks[0].ComprehensionPct != 50 {
		t.Fatalf("deck list=%+v want comprehension_pct=50", listResp.Decks)
	}

	// Another user cannot see a private deck's coverage.
	otherCookies := loginAndReturnCookies(t, mux, "deck-coverage-other@example.com")
	foreignReq := httptest.NewRequest(http.MethodGet, compURL, nil)
	for _, cookie := range otherCookies {
		foreignReq.AddCookie(cookie)
	}
	foreignRec := httptest.NewRecorder()
	mux.ServeHTTP(foreignRec, foreignReq)
	if foreignRec.Code != http.StatusNotFound {
		t.Fatalf("foreign comprehension status=%d want 404", foreignRec.Code)
	}
}

func TestDeckListRenameAndDeleteFlow(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Kissa juoksee.",
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
						{Form: "juoksee", Lemma: "juosta", POS: "VERB"},
					},
				},
			},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "deck-flow@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Original","lang":"FI","text":"Kissa juoksee."}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d want %d body=%q", createRec.Code, http.StatusOK, createRec.Body.String())
	}

	var created CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/decks", nil)
	for _, cookie := range cookies {
		listReq.AddCookie(cookie)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status=%d want %d body=%q", listRec.Code, http.StatusOK, listRec.Body.String())
	}

	var listResp DeckListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listResp.Decks) != 1 || listResp.Decks[0].Title != "Original" {
		t.Fatalf("unexpected decks payload: %+v", listResp.Decks)
	}

	renameReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(`{"title":"Renamed"}`))
	for _, cookie := range cookies {
		renameReq.AddCookie(cookie)
	}
	renameRec := httptest.NewRecorder()
	mux.ServeHTTP(renameRec, renameReq)
	if renameRec.Code != http.StatusOK {
		t.Fatalf("rename status=%d want %d body=%q", renameRec.Code, http.StatusOK, renameRec.Body.String())
	}

	listAgainReq := httptest.NewRequest(http.MethodGet, "/api/decks", nil)
	for _, cookie := range cookies {
		listAgainReq.AddCookie(cookie)
	}
	listAgainRec := httptest.NewRecorder()
	mux.ServeHTTP(listAgainRec, listAgainReq)
	var listAgainResp DeckListResponse
	if err := json.NewDecoder(bytes.NewReader(listAgainRec.Body.Bytes())).Decode(&listAgainResp); err != nil {
		t.Fatalf("decode second list response: %v", err)
	}
	if len(listAgainResp.Decks) != 1 || listAgainResp.Decks[0].Title != "Renamed" {
		t.Fatalf("unexpected second decks payload: %+v", listAgainResp.Decks)
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/decks/%d", created.DeckID), nil)
	for _, cookie := range cookies {
		deleteReq.AddCookie(cookie)
	}
	deleteRec := httptest.NewRecorder()
	mux.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusOK {
		t.Fatalf("delete status=%d want %d body=%q", deleteRec.Code, http.StatusOK, deleteRec.Body.String())
	}

	finalListReq := httptest.NewRequest(http.MethodGet, "/api/decks", nil)
	for _, cookie := range cookies {
		finalListReq.AddCookie(cookie)
	}
	finalListRec := httptest.NewRecorder()
	mux.ServeHTTP(finalListRec, finalListReq)
	var finalListResp DeckListResponse
	if err := json.NewDecoder(bytes.NewReader(finalListRec.Body.Bytes())).Decode(&finalListResp); err != nil {
		t.Fatalf("decode final list response: %v", err)
	}
	if len(finalListResp.Decks) != 0 {
		t.Fatalf("decks=%d want 0 (%+v)", len(finalListResp.Decks), finalListResp.Decks)
	}
}

func TestGetDeckDetail(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma kissa: %v", err)
	}
	if err := api.store.UpsertLemma("juosta", "VERB", "to run", "FI"); err != nil {
		t.Fatalf("UpsertLemma juosta: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Kissa juoksee.",
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
						{Form: "juoksee", Lemma: "juosta", POS: "VERB"},
					},
				},
				{
					Text: "Kissa nukkuu.",
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
						{Form: "nukkuu", Lemma: "nukkua", POS: "VERB"},
					},
				},
			},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "deck-detail@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Detail deck","lang":"FI","text":"Kissa juoksee. Kissa nukkuu."}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d want %d body=%q", createRec.Code, http.StatusOK, createRec.Body.String())
	}
	var created CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}

	getReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/decks/%d", created.DeckID), nil)
	for _, cookie := range cookies {
		getReq.AddCookie(cookie)
	}
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get status=%d want %d body=%q", getRec.Code, http.StatusOK, getRec.Body.String())
	}

	var detail DeckDetailResponse
	if err := json.NewDecoder(bytes.NewReader(getRec.Body.Bytes())).Decode(&detail); err != nil {
		t.Fatalf("decode detail response: %v", err)
	}
	if detail.ID != created.DeckID {
		t.Errorf("ID=%d want %d", detail.ID, created.DeckID)
	}
	if detail.Title != "Detail deck" {
		t.Errorf("Title=%q want %q", detail.Title, "Detail deck")
	}
	if detail.Lang != "FI" {
		t.Errorf("Lang=%q want FI", detail.Lang)
	}
	if detail.Parser != "custom" {
		t.Errorf("Parser=%q want custom", detail.Parser)
	}
	if detail.ParseID == nil || *detail.ParseID <= 0 {
		t.Errorf("ParseID=%v want non-nil positive", detail.ParseID)
	}
	if detail.TotalTokens != 4 {
		t.Errorf("TotalTokens=%d want 4 (2 sentences × 2 tokens)", detail.TotalTokens)
	}
	wordsByLemma := map[string]WordEntry{}
	for _, w := range detail.Words {
		wordsByLemma[w.Lemma] = w
	}
	kissa, ok := wordsByLemma["kissa"]
	if !ok {
		t.Fatalf("kissa missing from words: %+v", detail.Words)
	}
	if kissa.Count != 2 {
		t.Errorf("kissa count=%d want 2", kissa.Count)
	}
	if kissa.Gloss != "cat" {
		t.Errorf("kissa gloss=%q want cat", kissa.Gloss)
	}
	if got := strings.Join(kissa.Forms, ","); got != "Kissa" {
		t.Errorf("kissa forms=%v want [Kissa]", kissa.Forms)
	}
	if kissa.ExampleSentence == "" {
		t.Errorf("kissa example sentence empty")
	}
	juosta, ok := wordsByLemma["juosta"]
	if !ok {
		t.Errorf("juosta missing from words: %+v", detail.Words)
	} else if got := strings.Join(juosta.Forms, ","); got != "juoksee" {
		t.Errorf("juosta forms=%v want [juoksee]", juosta.Forms)
	}

	// 404 for someone else's deck.
	otherCookies := loginAndReturnCookies(t, mux, "other-user@example.com")
	otherReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/decks/%d", created.DeckID), nil)
	for _, cookie := range otherCookies {
		otherReq.AddCookie(cookie)
	}
	otherRec := httptest.NewRecorder()
	mux.ServeHTTP(otherRec, otherReq)
	if otherRec.Code != http.StatusNotFound {
		t.Errorf("other-user GET status=%d want 404 body=%q", otherRec.Code, otherRec.Body.String())
	}
}

// A deck opened again is only sent again if something in it changed. The tag must
// therefore follow every change a learner can see, and must never stand in for
// the check of who is asking.
func TestGetDeckUnchangedNeedsNoBody(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{Lang: lang, Sentences: []parsecore.SentenceResult{{
			Text:   "Kissa nukkuu.",
			Tokens: []parsecore.TokenResult{{Form: "Kissa", Lemma: "kissa", POS: "NOUN"}},
		}}}, nil
	}
	mux := newTestMux(t, api)
	owner := loginAndReturnCookies(t, mux, "deck-tag-owner@example.com")
	other := loginAndReturnCookies(t, mux, "deck-tag-other@example.com")
	deckID := createDeckAndReturnID(t, mux, owner, "Tagged deck", "Kissa nukkuu.")
	path := fmt.Sprintf("/api/decks/%d", deckID)

	send := func(cookies []*http.Cookie, method, path, tag, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if tag != "" {
			req.Header.Set("If-None-Match", tag)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, requestWithCookies(req, cookies))
		return rec
	}

	first := send(owner, http.MethodGet, path, "", "")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" {
		t.Fatalf("first open status=%d tag=%q, want 200 and a tag", first.Code, tag)
	}

	// The last three are what a compressing proxy may make of the tag.
	hash := strings.Trim(tag, `W/"`)
	for _, sent := range []string{tag, `"` + hash + `"`, `"` + hash + `-gzip"`, `W/"` + hash + `-gzip"`} {
		again := send(owner, http.MethodGet, path, sent, "")
		if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
			t.Fatalf("tag %s: status=%d with %d bytes, want 304 without a body", sent, again.Code, again.Body.Len())
		}
	}
	if rec := send(other, http.MethodGet, path, tag, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("another learner with the owner's tag: status=%d want 404", rec.Code)
	}
	if rec := send(nil, http.MethodGet, path, tag, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed out with the owner's tag: status=%d want 401", rec.Code)
	}
	// Without no-store a browser may keep the learner's text on the disk after sign-out.
	for _, rec := range []*httptest.ResponseRecorder{first, send(owner, http.MethodGet, path, tag, "")} {
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("status %d: Cache-Control=%q want no-store", rec.Code, got)
		}
	}

	changes := []struct {
		name   string
		change func() *httptest.ResponseRecorder
	}{
		{"renamed", func() *httptest.ResponseRecorder {
			return send(owner, http.MethodPatch, path, "", `{"title":"Another name"}`)
		}},
		{"word marked known", func() *httptest.ResponseRecorder {
			return send(owner, http.MethodPost, "/api/lemma-state", "", `{"lang":"FI","lemma":"kissa","pos":"NOUN","status":"known"}`)
		}},
		{"definition corrected", func() *httptest.ResponseRecorder {
			if err := api.store.UpsertLemma("kissa", "NOUN", "cat, tomcat", "FI"); err != nil {
				t.Fatalf("UpsertLemma: %v", err)
			}
			return &httptest.ResponseRecorder{Code: http.StatusOK}
		}},
		{"source text deleted", func() *httptest.ResponseRecorder {
			return send(owner, http.MethodDelete, "/api/parse/sessions", "", "")
		}},
	}
	for _, c := range changes {
		if rec := c.change(); rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%q", c.name, rec.Code, rec.Body.String())
		}
		got := send(owner, http.MethodGet, path, tag, "")
		plain := send(owner, http.MethodGet, path, "", "")
		if got.Code != http.StatusOK || got.Body.String() != plain.Body.String() {
			t.Fatalf("%s: old tag answered with status=%d, want 200 and the whole new deck", c.name, got.Code)
		}
		if tag = got.Header().Get("ETag"); tag == "" {
			t.Fatalf("%s: no tag", c.name)
		}
	}
}

func TestPublicDeckCreationRequiresAdmin(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{{
				Text: "Kissa juoksee.",
				Tokens: []parsecore.TokenResult{
					{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
				},
			}},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "regular-user@example.com")

	req := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Sneaky","lang":"FI","text":"Kissa juoksee.","is_public":true}`))
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusForbidden, rec.Body.String())
	}
}

func TestPublicDeckLifecycleAdminCreateAndSubscribe(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{{
				Text: "Kissa juoksee.",
				Tokens: []parsecore.TokenResult{
					{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
				},
			}},
		}, nil
	}
	mux := newTestMux(t, api)

	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")
	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Beginner Finnish","lang":"FI","text":"Kissa juoksee.","is_public":true}`))
	for _, cookie := range adminCookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d want %d body=%q", createRec.Code, http.StatusOK, createRec.Body.String())
	}
	var created CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	userCookies := loginAndReturnCookies(t, mux, "learner@example.com")

	// Learner should see the official deck in the catalog, unsubscribed.
	catalogReq := httptest.NewRequest(http.MethodGet, "/api/decks/public", nil)
	for _, cookie := range userCookies {
		catalogReq.AddCookie(cookie)
	}
	catalogRec := httptest.NewRecorder()
	mux.ServeHTTP(catalogRec, catalogReq)
	if catalogRec.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%q", catalogRec.Code, catalogRec.Body.String())
	}
	var catalog PublicDeckListResponse
	if err := json.NewDecoder(bytes.NewReader(catalogRec.Body.Bytes())).Decode(&catalog); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if len(catalog.Decks) != 1 || catalog.Decks[0].ID != created.DeckID {
		t.Fatalf("catalog=%+v want one deck id=%d", catalog.Decks, created.DeckID)
	}
	if catalog.Decks[0].Subscribed {
		t.Fatal("expected unsubscribed by default")
	}
	if !catalog.Decks[0].IsPublic {
		t.Fatal("expected is_public=true")
	}
	if catalog.Decks[0].IsOwner {
		t.Fatal("learner should not be marked as owner of admin's deck")
	}

	// Admin (the owner) also sees their own deck in the catalog so they can
	// verify what other users will see - but marked as is_owner so the UI
	// can suppress the subscribe button.
	adminCatalogReq := httptest.NewRequest(http.MethodGet, "/api/decks/public", nil)
	for _, cookie := range adminCookies {
		adminCatalogReq.AddCookie(cookie)
	}
	adminCatalogRec := httptest.NewRecorder()
	mux.ServeHTTP(adminCatalogRec, adminCatalogReq)
	var adminCatalog PublicDeckListResponse
	if err := json.NewDecoder(bytes.NewReader(adminCatalogRec.Body.Bytes())).Decode(&adminCatalog); err != nil {
		t.Fatalf("decode admin catalog: %v", err)
	}
	if len(adminCatalog.Decks) != 1 || adminCatalog.Decks[0].ID != created.DeckID {
		t.Fatalf("admin catalog=%+v want one deck id=%d", adminCatalog.Decks, created.DeckID)
	}
	if !adminCatalog.Decks[0].IsOwner {
		t.Fatal("expected is_owner=true for the admin viewing their own publication")
	}

	// Read-only GET of the public deck succeeds for the learner.
	getReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/decks/%d", created.DeckID), nil)
	for _, cookie := range userCookies {
		getReq.AddCookie(cookie)
	}
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("learner GET status=%d body=%q", getRec.Code, getRec.Body.String())
	}
	var detail DeckDetailResponse
	if err := json.NewDecoder(bytes.NewReader(getRec.Body.Bytes())).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if !detail.IsPublic || detail.IsOwner || detail.Subscribed {
		t.Fatalf("detail flags wrong: %+v", detail)
	}

	// Rename + delete are owner-only; learner gets 404 for both.
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		var body string
		if method == http.MethodPatch {
			body = `{"title":"hijack"}`
		}
		req := httptest.NewRequest(method, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(body))
		for _, cookie := range userCookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s as learner status=%d want 404 body=%q", method, rec.Code, rec.Body.String())
		}
	}

	// Subscribe: seeds cards for the user.
	subReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/decks/%d/subscribe", created.DeckID), nil)
	for _, cookie := range userCookies {
		subReq.AddCookie(cookie)
	}
	subRec := httptest.NewRecorder()
	mux.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusOK {
		t.Fatalf("subscribe status=%d body=%q", subRec.Code, subRec.Body.String())
	}

	// Catalog now shows subscribed=true.
	catalog2Rec := httptest.NewRecorder()
	catalog2Req := httptest.NewRequest(http.MethodGet, "/api/decks/public", nil)
	for _, cookie := range userCookies {
		catalog2Req.AddCookie(cookie)
	}
	mux.ServeHTTP(catalog2Rec, catalog2Req)
	var catalog2 PublicDeckListResponse
	if err := json.NewDecoder(bytes.NewReader(catalog2Rec.Body.Bytes())).Decode(&catalog2); err != nil {
		t.Fatalf("decode catalog2: %v", err)
	}
	if len(catalog2.Decks) != 1 || !catalog2.Decks[0].Subscribed {
		t.Fatalf("catalog2 not subscribed: %+v", catalog2.Decks)
	}

	// The whole reply: it must not offer a "known" count, which nobody counts.
	for _, tc := range []struct {
		who, flags string
		rec        *httptest.ResponseRecorder
	}{
		{"new learner", ``, catalogRec},
		{"owner", `,"is_owner":true`, adminCatalogRec},
		{"subscriber", `,"subscribed":true`, catalog2Rec},
	} {
		want := fmt.Sprintf(`{"decks":[{"id":%d,"title":"Beginner Finnish","lang":"FI","unique":1,"due":0,"is_public":true%s}]}`, created.DeckID, tc.flags)
		if got := strings.TrimSpace(tc.rec.Body.String()); got != want {
			t.Errorf("%s got %s\nwant %s", tc.who, got, want)
		}
	}

	// Subscribed deck appears in the learner's "/api/decks" listing too.
	myReq := httptest.NewRequest(http.MethodGet, "/api/decks", nil)
	for _, cookie := range userCookies {
		myReq.AddCookie(cookie)
	}
	myRec := httptest.NewRecorder()
	mux.ServeHTTP(myRec, myReq)
	var myList DeckListResponse
	if err := json.NewDecoder(bytes.NewReader(myRec.Body.Bytes())).Decode(&myList); err != nil {
		t.Fatalf("decode my list: %v", err)
	}
	if len(myList.Decks) != 1 || !myList.Decks[0].Subscribed || !myList.Decks[0].IsPublic {
		t.Fatalf("my list: %+v", myList.Decks)
	}

	// Review queue surfaces the seeded card.
	reviewReq := httptest.NewRequest(http.MethodGet, "/api/review/next", nil)
	for _, cookie := range userCookies {
		reviewReq.AddCookie(cookie)
	}
	reviewRec := httptest.NewRecorder()
	mux.ServeHTTP(reviewRec, reviewReq)
	if reviewRec.Code != http.StatusOK {
		t.Fatalf("review status=%d body=%q", reviewRec.Code, reviewRec.Body.String())
	}

	// Unsubscribe.
	unsubReq := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/decks/%d/subscribe", created.DeckID), nil)
	for _, cookie := range userCookies {
		unsubReq.AddCookie(cookie)
	}
	unsubRec := httptest.NewRecorder()
	mux.ServeHTTP(unsubRec, unsubReq)
	if unsubRec.Code != http.StatusOK {
		t.Fatalf("unsubscribe status=%d body=%q", unsubRec.Code, unsubRec.Body.String())
	}

	// Subscription removed from listing.
	myFinalReq := httptest.NewRequest(http.MethodGet, "/api/decks", nil)
	for _, cookie := range userCookies {
		myFinalReq.AddCookie(cookie)
	}
	myFinalRec := httptest.NewRecorder()
	mux.ServeHTTP(myFinalRec, myFinalReq)
	var myFinal DeckListResponse
	if err := json.NewDecoder(bytes.NewReader(myFinalRec.Body.Bytes())).Decode(&myFinal); err != nil {
		t.Fatalf("decode my final list: %v", err)
	}
	if len(myFinal.Decks) != 0 {
		t.Fatalf("expected empty deck list after unsubscribe, got %+v", myFinal.Decks)
	}
}

// TestUnpublishGrandfathersExistingSubscribers verifies that when an admin
// unpublishes an official deck, learners who had already added it to their
// studying list keep working access. Without grandfathering, GetUserDeckStats
// still listed the deck (via the subscription join) while GetDeckDetails
// 404'd on click - a "ghost row" bug. See review item #1.
func TestUnpublishGrandfathersExistingSubscribers(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{{
				Text: "Kissa juoksee.",
				Tokens: []parsecore.TokenResult{
					{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
				},
			}},
		}, nil
	}
	mux := newTestMux(t, api)

	// Admin creates a public deck.
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")
	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Beginner","lang":"FI","text":"Kissa juoksee.","is_public":true}`))
	for _, c := range adminCookies {
		createReq.AddCookie(c)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%q", createRec.Code, createRec.Body.String())
	}
	var created CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Learner subscribes.
	learnerCookies := loginAndReturnCookies(t, mux, "grandfathered@example.com")
	subReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/decks/%d/subscribe", created.DeckID), nil)
	for _, c := range learnerCookies {
		subReq.AddCookie(c)
	}
	subRec := httptest.NewRecorder()
	mux.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusOK {
		t.Fatalf("subscribe status=%d body=%q", subRec.Code, subRec.Body.String())
	}

	// Admin unpublishes.
	unpubReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(`{"is_public":false}`))
	for _, c := range adminCookies {
		unpubReq.AddCookie(c)
	}
	unpubRec := httptest.NewRecorder()
	mux.ServeHTTP(unpubRec, unpubReq)
	if unpubRec.Code != http.StatusOK {
		t.Fatalf("unpublish status=%d body=%q", unpubRec.Code, unpubRec.Body.String())
	}

	// Catalog now hides the deck from new visitors (correct).
	newcomerCookies := loginAndReturnCookies(t, mux, "newcomer@example.com")
	catReq := httptest.NewRequest(http.MethodGet, "/api/decks/public", nil)
	for _, c := range newcomerCookies {
		catReq.AddCookie(c)
	}
	catRec := httptest.NewRecorder()
	mux.ServeHTTP(catRec, catReq)
	var catalog PublicDeckListResponse
	if err := json.NewDecoder(bytes.NewReader(catRec.Body.Bytes())).Decode(&catalog); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if len(catalog.Decks) != 0 {
		t.Fatalf("expected catalog empty after unpublish, got %+v", catalog.Decks)
	}

	// Grandfathered learner still sees the deck in their listing AND can
	// open the detail page (used to 404 - listing/detail disagreed).
	listReq := httptest.NewRequest(http.MethodGet, "/api/decks", nil)
	for _, c := range learnerCookies {
		listReq.AddCookie(c)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	var list DeckListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Decks) != 1 || list.Decks[0].ID != created.DeckID {
		t.Fatalf("expected grandfathered deck in learner listing, got %+v", list.Decks)
	}

	detailReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/decks/%d", created.DeckID), nil)
	for _, c := range learnerCookies {
		detailReq.AddCookie(c)
	}
	detailRec := httptest.NewRecorder()
	mux.ServeHTTP(detailRec, detailReq)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("grandfathered detail status=%d want 200 body=%q", detailRec.Code, detailRec.Body.String())
	}
	var detail DeckDetailResponse
	if err := json.NewDecoder(bytes.NewReader(detailRec.Body.Bytes())).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.IsPublic {
		t.Fatal("deck should report is_public=false after unpublish")
	}

	// A user who never subscribed must still get 404 on the now-private deck.
	stranger404Req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/decks/%d", created.DeckID), nil)
	for _, c := range newcomerCookies {
		stranger404Req.AddCookie(c)
	}
	stranger404Rec := httptest.NewRecorder()
	mux.ServeHTTP(stranger404Rec, stranger404Req)
	if stranger404Rec.Code != http.StatusNotFound {
		t.Fatalf("non-subscriber detail status=%d want 404 body=%q", stranger404Rec.Code, stranger404Rec.Body.String())
	}
}

// TestDeckPatchNonOwnerWithTitleAndIsPublic verifies that an admin
// PATCHing both title and is_public on a deck they don't own is rejected
// BEFORE either mutation runs. The previous handler applied is_public
// first and then 404'd on the title update, leaving the visibility
// flipped without telling the caller. See review item #2.
func TestDeckPatchNonOwnerWithTitleAndIsPublic(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{{
				Text: "Kissa juoksee.",
				Tokens: []parsecore.TokenResult{
					{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
				},
			}},
		}, nil
	}
	mux := newTestMux(t, api)

	// User creates a private deck.
	userCookies := loginAndReturnCookies(t, mux, "owner@example.com")
	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Private","lang":"FI","text":"Kissa juoksee."}`))
	for _, c := range userCookies {
		createReq.AddCookie(c)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%q", createRec.Code, createRec.Body.String())
	}
	var created CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Admin (not the owner) PATCHes both fields. The title update would
	// fail the owner check, so the whole PATCH must abort before is_public
	// commits.
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")
	body := fmt.Sprintf(`{"title":"Hijacked","is_public":true}`)
	patchReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(body))
	for _, c := range adminCookies {
		patchReq.AddCookie(c)
	}
	patchRec := httptest.NewRecorder()
	mux.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusForbidden {
		t.Fatalf("PATCH status=%d want 403 body=%q", patchRec.Code, patchRec.Body.String())
	}

	// Verify is_public did NOT change, AND the title did NOT change.
	detailReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/decks/%d", created.DeckID), nil)
	for _, c := range userCookies {
		detailReq.AddCookie(c)
	}
	detailRec := httptest.NewRecorder()
	mux.ServeHTTP(detailRec, detailReq)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("owner detail status=%d body=%q", detailRec.Code, detailRec.Body.String())
	}
	var detail DeckDetailResponse
	if err := json.NewDecoder(bytes.NewReader(detailRec.Body.Bytes())).Decode(&detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if detail.IsPublic {
		t.Fatal("is_public must not have flipped when title update was disallowed")
	}
	if detail.Title != "Private" {
		t.Fatalf("title=%q want 'Private'", detail.Title)
	}

	// Admin can still patch just is_public on the non-owned deck - the
	// pre-check only blocks combined PATCHes that include a title.
	patchPublicReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(`{"is_public":true}`))
	for _, c := range adminCookies {
		patchPublicReq.AddCookie(c)
	}
	patchPublicRec := httptest.NewRecorder()
	mux.ServeHTTP(patchPublicRec, patchPublicReq)
	if patchPublicRec.Code != http.StatusOK {
		t.Fatalf("is_public-only PATCH status=%d body=%q", patchPublicRec.Code, patchPublicRec.Body.String())
	}
}

func TestDeckPatchTogglesIsPublicAdminOnly(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{{
				Text: "Kissa juoksee.",
				Tokens: []parsecore.TokenResult{
					{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
				},
			}},
		}, nil
	}
	mux := newTestMux(t, api)

	// A regular user creates a private deck.
	userCookies := loginAndReturnCookies(t, mux, "owner@example.com")
	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"My private","lang":"FI","text":"Kissa juoksee."}`))
	for _, cookie := range userCookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%q", createRec.Code, createRec.Body.String())
	}
	var created CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(createRec.Body.Bytes())).Decode(&created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Non-admin owner tries to publish their own deck → 403.
	patchByOwnerReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(`{"is_public":true}`))
	for _, cookie := range userCookies {
		patchByOwnerReq.AddCookie(cookie)
	}
	patchByOwnerRec := httptest.NewRecorder()
	mux.ServeHTTP(patchByOwnerRec, patchByOwnerReq)
	if patchByOwnerRec.Code != http.StatusForbidden {
		t.Fatalf("non-admin patch status=%d want 403 body=%q", patchByOwnerRec.Code, patchByOwnerRec.Body.String())
	}

	// Confirm the deck is still private.
	verifyReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/decks/%d", created.DeckID), nil)
	for _, cookie := range userCookies {
		verifyReq.AddCookie(cookie)
	}
	verifyRec := httptest.NewRecorder()
	mux.ServeHTTP(verifyRec, verifyReq)
	var detail DeckDetailResponse
	if err := json.NewDecoder(bytes.NewReader(verifyRec.Body.Bytes())).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.IsPublic {
		t.Fatal("deck is_public should still be false after 403")
	}

	// Admin publishes the deck (admin doesn't own it - that's fine).
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")
	patchByAdminReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(`{"is_public":true}`))
	for _, cookie := range adminCookies {
		patchByAdminReq.AddCookie(cookie)
	}
	patchByAdminRec := httptest.NewRecorder()
	mux.ServeHTTP(patchByAdminRec, patchByAdminReq)
	if patchByAdminRec.Code != http.StatusOK {
		t.Fatalf("admin publish status=%d body=%q", patchByAdminRec.Code, patchByAdminRec.Body.String())
	}

	// Deck now appears in the public catalog for a different learner.
	learnerCookies := loginAndReturnCookies(t, mux, "learner-toggle@example.com")
	catReq := httptest.NewRequest(http.MethodGet, "/api/decks/public", nil)
	for _, cookie := range learnerCookies {
		catReq.AddCookie(cookie)
	}
	catRec := httptest.NewRecorder()
	mux.ServeHTTP(catRec, catReq)
	var catalog PublicDeckListResponse
	if err := json.NewDecoder(bytes.NewReader(catRec.Body.Bytes())).Decode(&catalog); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if len(catalog.Decks) != 1 || catalog.Decks[0].ID != created.DeckID || !catalog.Decks[0].IsPublic {
		t.Fatalf("catalog after publish: %+v", catalog.Decks)
	}

	// Admin unpublishes. Catalog goes back to empty for new learners.
	unpublishReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(`{"is_public":false}`))
	for _, cookie := range adminCookies {
		unpublishReq.AddCookie(cookie)
	}
	unpublishRec := httptest.NewRecorder()
	mux.ServeHTTP(unpublishRec, unpublishReq)
	if unpublishRec.Code != http.StatusOK {
		t.Fatalf("admin unpublish status=%d body=%q", unpublishRec.Code, unpublishRec.Body.String())
	}
	catAfterReq := httptest.NewRequest(http.MethodGet, "/api/decks/public", nil)
	for _, cookie := range learnerCookies {
		catAfterReq.AddCookie(cookie)
	}
	catAfterRec := httptest.NewRecorder()
	mux.ServeHTTP(catAfterRec, catAfterReq)
	var catalogAfter PublicDeckListResponse
	if err := json.NewDecoder(bytes.NewReader(catAfterRec.Body.Bytes())).Decode(&catalogAfter); err != nil {
		t.Fatalf("decode catalog after: %v", err)
	}
	if len(catalogAfter.Decks) != 0 {
		t.Fatalf("catalog after unpublish should be empty, got %+v", catalogAfter.Decks)
	}

	// Empty PATCH body (no title, no is_public) → 400.
	emptyReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/decks/%d", created.DeckID), strings.NewReader(`{}`))
	for _, cookie := range adminCookies {
		emptyReq.AddCookie(cookie)
	}
	emptyRec := httptest.NewRecorder()
	mux.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusBadRequest {
		t.Fatalf("empty patch status=%d want 400 body=%q", emptyRec.Code, emptyRec.Body.String())
	}
}

// The page shows the card in "after" as soon as this one is answered, and keeps
// it if the next reply is, letter for letter, the same card.
func TestReviewNextNamesTheCardThatFollows(t *testing.T) {
	api := newTestAPI(t)
	words := []string{"kissa", "koira", "talo"}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		result := &parsecore.ParseResult{Lang: lang}
		for _, w := range words {
			result.Sentences = append(result.Sentences, parsecore.SentenceResult{
				Text:   "Tämä on " + w + ".",
				Tokens: []parsecore.TokenResult{{Form: w, Lemma: w, POS: "NOUN"}},
			})
		}
		return result, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "after@example.com")
	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(http.MethodPost, "/api/decks", `{"title":"Deck","lang":"FI","text":"Tämä on kissa."}`); rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%q", rec.Code, rec.Body.String())
	}

	named := ""
	for i := range words {
		rec := send(http.MethodGet, "/api/review/next?lang=FI", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("card %d: status=%d body=%q", i, rec.Code, rec.Body.String())
		}
		body := strings.TrimSpace(rec.Body.String())
		var card struct {
			CardID string          `json:"card_id"`
			After  json.RawMessage `json:"after"`
		}
		if err := json.Unmarshal([]byte(body), &card); err != nil {
			t.Fatal(err)
		}
		if last := i == len(words)-1; last != (card.After == nil) {
			t.Fatalf("card %d of %d: after = %s", i+1, len(words), card.After)
		}
		if alone := strings.Replace(body, `,"after":`+string(card.After), "", 1); i > 0 && alone != named {
			t.Fatalf("card %d:\nnamed %s\n came %s", i+1, named, alone)
		}
		named = string(card.After)
		if rec := send(http.MethodPost, "/api/review/answer", fmt.Sprintf(`{"card_id":%s,"rating":"good"}`, card.CardID)); rec.Code != http.StatusOK {
			t.Fatalf("answer %d: status=%d body=%q", i, rec.Code, rec.Body.String())
		}
	}
	if rec := send(http.MethodGet, "/api/review/next?lang=FI", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("after the last card: status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestReviewFlowAnswerAndMarkKnown(t *testing.T) {
	api := newTestAPI(t)
	if err := api.store.UpsertLemma("kissa", "NOUN", "cat", "FI"); err != nil {
		t.Fatalf("UpsertLemma: %v", err)
	}
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: "Kissa juoksee.",
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
					},
				},
			},
		}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "review@example.com")

	createReq := httptest.NewRequest(http.MethodPost, "/api/decks", strings.NewReader(`{"title":"Review deck","lang":"FI","text":"Kissa juoksee."}`))
	for _, cookie := range cookies {
		createReq.AddCookie(cookie)
	}
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d want %d body=%q", createRec.Code, http.StatusOK, createRec.Body.String())
	}

	reviewReq := httptest.NewRequest(http.MethodGet, "/api/review/next", nil)
	for _, cookie := range cookies {
		reviewReq.AddCookie(cookie)
	}
	reviewRec := httptest.NewRecorder()
	mux.ServeHTTP(reviewRec, reviewReq)
	if reviewRec.Code != http.StatusOK {
		t.Fatalf("review status=%d want %d body=%q", reviewRec.Code, http.StatusOK, reviewRec.Body.String())
	}

	var card CardResponse
	if err := json.NewDecoder(bytes.NewReader(reviewRec.Body.Bytes())).Decode(&card); err != nil {
		t.Fatalf("decode review card: %v", err)
	}
	cardID, err := strconv.ParseInt(card.CardID, 10, 64)
	if err != nil || cardID <= 0 {
		t.Fatalf("card_id=%q want positive integer", card.CardID)
	}

	answerReq := httptest.NewRequest(http.MethodPost, "/api/review/answer", strings.NewReader(fmt.Sprintf(`{"card_id":%d,"rating":"good"}`, cardID)))
	for _, cookie := range cookies {
		answerReq.AddCookie(cookie)
	}
	answerRec := httptest.NewRecorder()
	mux.ServeHTTP(answerRec, answerReq)
	if answerRec.Code != http.StatusOK {
		t.Fatalf("answer status=%d want %d body=%q", answerRec.Code, http.StatusOK, answerRec.Body.String())
	}

	nextReq := httptest.NewRequest(http.MethodGet, "/api/review/next", nil)
	for _, cookie := range cookies {
		nextReq.AddCookie(cookie)
	}
	nextRec := httptest.NewRecorder()
	mux.ServeHTTP(nextRec, nextReq)
	if nextRec.Code != http.StatusNoContent {
		t.Fatalf("next review status=%d want %d body=%q", nextRec.Code, http.StatusNoContent, nextRec.Body.String())
	}

	knownReq := httptest.NewRequest(http.MethodPost, "/api/card/known", strings.NewReader(fmt.Sprintf(`{"card_id":%d}`, cardID)))
	for _, cookie := range cookies {
		knownReq.AddCookie(cookie)
	}
	knownRec := httptest.NewRecorder()
	mux.ServeHTTP(knownRec, knownReq)
	if knownRec.Code != http.StatusOK {
		t.Fatalf("mark known status=%d want %d body=%q", knownRec.Code, http.StatusOK, knownRec.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/known-words?lang=FI", nil)
	for _, cookie := range cookies {
		listReq.AddCookie(cookie)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	var listResp KnownWordsListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode known words response: %v", err)
	}
	if len(listResp.KnownWords) != 1 || listResp.KnownWords[0].Lemma != "kissa" {
		t.Fatalf("unexpected known words payload: %+v", listResp.KnownWords)
	}
}

func TestReviewNextDeckFilterUsesOwnedDeckData(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		lemma := "kissa"
		form := "Kissa"
		if strings.HasPrefix(strings.ToLower(text), "koira") {
			lemma = "koira"
			form = "Koira"
		}
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: text,
					Tokens: []parsecore.TokenResult{
						{Form: form, Lemma: lemma, POS: "NOUN"},
					},
				},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	ownerEmail := "owner@example.com"
	otherEmail := "other@example.com"
	ownerCookies := loginAndReturnCookies(t, mux, ownerEmail)
	otherCookies := loginAndReturnCookies(t, mux, otherEmail)

	createDeckAndReturnID(t, mux, ownerCookies, "Owner seed deck", "Koira bumps the deck id.")
	createDeckAndReturnID(t, mux, otherCookies, "Other deck", "Kissa from the other deck.")
	ownerDeckID := createDeckAndReturnID(t, mux, ownerCookies, "Owner deck", "Kissa from the owner deck.")

	ownerUser, err := api.store.GetOrCreateUser(ownerEmail)
	if err != nil {
		t.Fatalf("GetOrCreateUser(owner): %v", err)
	}
	if ownerDeckID == ownerUser.ID {
		t.Fatalf("test setup invalid: owner deck id %d matches owner user id %d", ownerDeckID, ownerUser.ID)
	}

	reviewReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/review/next?deck_id=%d", ownerDeckID), nil)
	for _, cookie := range ownerCookies {
		reviewReq.AddCookie(cookie)
	}
	reviewRec := httptest.NewRecorder()
	mux.ServeHTTP(reviewRec, reviewReq)
	if reviewRec.Code != http.StatusOK {
		t.Fatalf("review status=%d want %d body=%q", reviewRec.Code, http.StatusOK, reviewRec.Body.String())
	}

	var card CardResponse
	if err := json.NewDecoder(bytes.NewReader(reviewRec.Body.Bytes())).Decode(&card); err != nil {
		t.Fatalf("decode review card: %v", err)
	}
	if card.Front.Text != "Kissa from the owner deck." {
		t.Fatalf("front text=%q want owner sentence", card.Front.Text)
	}
	if len(card.Back.Examples) != 1 {
		t.Fatalf("examples=%d want 1 (%+v)", len(card.Back.Examples), card.Back.Examples)
	}
	if card.Back.Examples[0].Text != "Kissa from the owner deck." {
		t.Fatalf("example text=%q want owner sentence", card.Back.Examples[0].Text)
	}
	if card.Back.Examples[0].SourceDeck != "Owner deck" {
		t.Fatalf("source deck=%q want Owner deck", card.Back.Examples[0].SourceDeck)
	}
}

func TestReviewNextDeckFilterRejectsForeignDeck(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{
			Lang: lang,
			Sentences: []parsecore.SentenceResult{
				{
					Text: text,
					Tokens: []parsecore.TokenResult{
						{Form: "Kissa", Lemma: "kissa", POS: "NOUN"},
					},
				},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	ownerCookies := loginAndReturnCookies(t, mux, "owner@example.com")
	otherCookies := loginAndReturnCookies(t, mux, "other@example.com")
	otherDeckID := createDeckAndReturnID(t, mux, otherCookies, "Other deck", "Kissa from the other deck.")

	reviewReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/review/next?deck_id=%d", otherDeckID), nil)
	for _, cookie := range ownerCookies {
		reviewReq.AddCookie(cookie)
	}
	reviewRec := httptest.NewRecorder()
	mux.ServeHTTP(reviewRec, reviewReq)
	if reviewRec.Code != http.StatusNotFound {
		t.Fatalf("review status=%d want %d body=%q", reviewRec.Code, http.StatusNotFound, reviewRec.Body.String())
	}
	if !strings.Contains(reviewRec.Body.String(), "Deck not found") {
		t.Fatalf("body=%q missing deck-not-found error", reviewRec.Body.String())
	}
}

func TestParseFeedbackRequiresAuthentication(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)

	req := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{"parse_id":1,"lang":"FI","parser":"custom","surface":"kissa","proposed_lemma":"kissa","proposed_pos":"NOUN"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
}

func TestParseFeedbackRejectsWhitespaceOnlyRequiredFields(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "user@example.com")

	req := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{"parse_id":1,"lang":"FI","parser":"custom","surface":"   ","proposed_lemma":" ","proposed_pos":"NOUN"}`))
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestParseFeedbackRejectsUnknownParseSession(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "user@example.com")

	feedbackReq := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{
		"parse_id": 9999,
		"lang": "FI",
		"parser": "custom",
		"surface": "kissa",
		"proposed_lemma": "kissa",
		"proposed_pos": "NOUN"
	}`))
	for _, cookie := range userCookies {
		feedbackReq.AddCookie(cookie)
	}
	feedbackRec := httptest.NewRecorder()
	mux.ServeHTTP(feedbackRec, feedbackReq)

	if feedbackRec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d body=%q", feedbackRec.Code, http.StatusBadRequest, feedbackRec.Body.String())
	}
}

func TestParseFeedbackRejectsInlinePathWithoutSourceText(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "inline-empty@example.com")

	// No parse_id AND no source_text → the handler can't create or attach
	// a session, so it 400s with a clear message.
	req := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{
		"lang": "FI",
		"parser": "custom",
		"surface": "kissa",
		"proposed_lemma": "kissa",
		"proposed_pos": "NOUN"
	}`))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "source_text") {
		t.Fatalf("expected error mentioning source_text, got %q", rec.Body.String())
	}
}

func TestParseFeedbackLazilyCreatesParseSession(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin-lazy@example.com")

	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "inline-lazy@example.com")
	adminCookies := loginAndReturnCookies(t, mux, "admin-lazy@example.com")

	body := `{
		"lang": "FI",
		"parser": "custom",
		"source_text": "kissa juoksee",
		"total_tokens": 2,
		"unique_lemma_count": 2,
		"surface": "kissa",
		"original_lemma": "kissa",
		"original_pos": "NOUN",
		"proposed_lemma": "kissa",
		"proposed_pos": "PROPN"
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(body))
	for _, c := range userCookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Pull the feedback row via admin listing; the lazily-created session
	// is referenced by parse_session_id. GetParseSession exposes its
	// source_text so we can verify the inline text landed.
	listReq := httptest.NewRequest(http.MethodGet, "/api/admin/parse-feedback?status=submitted", nil)
	for _, c := range adminCookies {
		listReq.AddCookie(c)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("admin list status=%d body=%q", listRec.Code, listRec.Body.String())
	}
	var listResp ParseFeedbackListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(listResp.Feedback) != 1 {
		t.Fatalf("feedback count = %d, want 1", len(listResp.Feedback))
	}
	sess, err := api.store.GetParseSession(listResp.Feedback[0].ParseSessionID)
	if err != nil {
		t.Fatalf("GetParseSession: %v", err)
	}
	if sess.SourceText != "kissa juoksee" {
		t.Fatalf("lazy session source_text=%q, want %q", sess.SourceText, "kissa juoksee")
	}
}

func TestHandleParseSessionsListAndDeleteOne(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "history@example.com")
	otherCookies := loginAndReturnCookies(t, mux, "history-other@example.com")

	user, err := api.store.GetUserByEmail("history@example.com")
	if err != nil {
		t.Fatalf("GetUserByEmail user: %v", err)
	}
	other, err := api.store.GetUserByEmail("history-other@example.com")
	if err != nil {
		t.Fatalf("GetUserByEmail other: %v", err)
	}
	parseID, err := api.store.CreateParseSession(&user.ID, "FI", "custom", "Kissa juoksee.", 2, 2)
	if err != nil {
		t.Fatalf("CreateParseSession user: %v", err)
	}
	if _, err := api.store.CreateParseFeedback(store.ParseFeedback{
		ParseSessionID: parseID,
		UserID:         user.ID,
		Lang:           "FI",
		Parser:         "custom",
		Surface:        "Kissa",
		OriginalLemma:  "kissa",
		OriginalPOS:    "NOUN",
		ProposedLemma:  "kissa",
		ProposedPOS:    "NOUN",
	}); err != nil {
		t.Fatalf("CreateParseFeedback: %v", err)
	}
	otherParseID, err := api.store.CreateParseSession(&other.ID, "ET", "custom", "Koer jookseb.", 2, 2)
	if err != nil {
		t.Fatalf("CreateParseSession other: %v", err)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/parse/sessions", nil)
	for _, cookie := range cookies {
		listReq.AddCookie(cookie)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status=%d want %d body=%q", listRec.Code, http.StatusOK, listRec.Body.String())
	}
	var listResp ParseSessionsResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listResp.Sessions) != 1 {
		t.Fatalf("sessions=%d want 1: %+v", len(listResp.Sessions), listResp.Sessions)
	}
	if got := listResp.Sessions[0]; got.ID != parseID || got.FeedbackCount != 1 || !strings.Contains(got.SourcePreview, "Kissa") {
		t.Fatalf("unexpected parse session summary: %+v", got)
	}

	foreignReq := httptest.NewRequest(http.MethodDelete, "/api/parse/sessions/"+strconv.FormatInt(parseID, 10), nil)
	foreignReq.Header.Set("Origin", "https://evil.example")
	for _, cookie := range cookies {
		foreignReq.AddCookie(cookie)
	}
	foreignRec := httptest.NewRecorder()
	mux.ServeHTTP(foreignRec, foreignReq)
	if foreignRec.Code != http.StatusForbidden {
		t.Fatalf("foreign-origin delete status=%d want %d body=%q", foreignRec.Code, http.StatusForbidden, foreignRec.Body.String())
	}

	crossUserReq := httptest.NewRequest(http.MethodDelete, "/api/parse/sessions/"+strconv.FormatInt(parseID, 10), nil)
	for _, cookie := range otherCookies {
		crossUserReq.AddCookie(cookie)
	}
	crossUserRec := httptest.NewRecorder()
	mux.ServeHTTP(crossUserRec, crossUserReq)
	if crossUserRec.Code != http.StatusNotFound {
		t.Fatalf("cross-user delete status=%d want %d body=%q", crossUserRec.Code, http.StatusNotFound, crossUserRec.Body.String())
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/parse/sessions/"+strconv.FormatInt(parseID, 10), nil)
	for _, cookie := range cookies {
		deleteReq.AddCookie(cookie)
	}
	deleteRec := httptest.NewRecorder()
	mux.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusOK {
		t.Fatalf("delete status=%d want %d body=%q", deleteRec.Code, http.StatusOK, deleteRec.Body.String())
	}
	if _, err := api.store.GetParseSession(parseID); err != sql.ErrNoRows {
		t.Fatalf("GetParseSession deleted err=%v want sql.ErrNoRows", err)
	}
	if _, err := api.store.GetParseSession(otherParseID); err != nil {
		t.Fatalf("other parse session should remain: %v", err)
	}
}

func TestHandleParseSessionsBulkDelete(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "history-bulk@example.com")
	user, err := api.store.GetUserByEmail("history-bulk@example.com")
	if err != nil {
		t.Fatalf("GetUserByEmail: %v", err)
	}
	for _, source := range []string{"Kissa.", "Koira."} {
		if _, err := api.store.CreateParseSession(&user.ID, "FI", "custom", source, 1, 1); err != nil {
			t.Fatalf("CreateParseSession: %v", err)
		}
	}

	// Another tab has signed in since the list was displayed. A stale
	// confirmation must never delete the new learner's unseen sessions.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		stale := httptest.NewRequest(method, "/api/parse/sessions", nil)
		for _, cookie := range cookies {
			stale.AddCookie(cookie)
		}
		stale.Header.Set("X-History-Owner", strconv.FormatInt(user.ID+1, 10))
		blocked := httptest.NewRecorder()
		mux.ServeHTTP(blocked, stale)
		if blocked.Code != http.StatusConflict {
			t.Fatalf("changed learner %s: got %d, want conflict", method, blocked.Code)
		}
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/parse/sessions", nil)
	req.Header.Set("X-History-Owner", strconv.FormatInt(user.ID, 10))
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk delete status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}
	var resp DeleteParseSessionsResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode bulk delete response: %v", err)
	}
	if resp.Deleted != 2 {
		t.Fatalf("deleted=%d want 2", resp.Deleted)
	}
}

func TestHandleParseSessionsShowsPurgedSourceText(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "history-purged@example.com")
	user, err := api.store.GetUserByEmail("history-purged@example.com")
	if err != nil {
		t.Fatalf("GetUserByEmail: %v", err)
	}
	_, err = api.store.CreateParseSession(&user.ID, "FI", "custom", "Sensitive old source.", 3, 3)
	if err != nil {
		t.Fatalf("CreateParseSession: %v", err)
	}
	if _, err := api.store.PurgeParseSessionSourceText(time.Now().UTC().Add(time.Second)); err != nil {
		t.Fatalf("PurgeParseSessionSourceText: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/parse/sessions", nil)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}
	var resp ParseSessionsResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(resp.Sessions) != 1 {
		t.Fatalf("sessions=%d want 1: %+v", len(resp.Sessions), resp.Sessions)
	}
	if resp.Sessions[0].SourcePreview != "(source text purged)" {
		t.Fatalf("source preview=%q want purged marker", resp.Sessions[0].SourcePreview)
	}
}

func TestAdminAcceptRejectedByGoldGuardReturns409(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "gold-guard-admin@example.com")

	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "gold-guard-user@example.com")
	adminCookies := loginAndReturnCookies(t, mux, "gold-guard-admin@example.com")

	// Gold knows "voi" as voida/VERB twice; the proposal below contradicts it.
	if err := api.store.ReplaceGoldSurfaces("FI", []store.GoldSurface{
		{Surface: "voi", Lemma: "voida", POS: "VERB", CaseCount: 2},
	}); err != nil {
		t.Fatalf("ReplaceGoldSurfaces: %v", err)
	}

	feedbackReq := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{
		"lang": "FI",
		"parser": "custom",
		"source_text": "voi",
		"total_tokens": 1,
		"unique_lemma_count": 1,
		"surface": "voi",
		"original_lemma": "voida",
		"original_pos": "VERB",
		"proposed_lemma": "voi",
		"proposed_pos": "NOUN"
	}`))
	for _, cookie := range userCookies {
		feedbackReq.AddCookie(cookie)
	}
	feedbackRec := httptest.NewRecorder()
	mux.ServeHTTP(feedbackRec, feedbackReq)
	if feedbackRec.Code != http.StatusOK {
		t.Fatalf("feedback status=%d body=%q", feedbackRec.Code, feedbackRec.Body.String())
	}
	var feedbackResp ParseFeedbackResponse
	if err := json.NewDecoder(bytes.NewReader(feedbackRec.Body.Bytes())).Decode(&feedbackResp); err != nil {
		t.Fatalf("decode feedback response: %v", err)
	}

	reviewReq := httptest.NewRequest(http.MethodPatch,
		fmt.Sprintf("/api/admin/parse-feedback?id=%d", feedbackResp.FeedbackID),
		strings.NewReader(`{"status":"accepted","review_note":"trying anyway"}`))
	for _, cookie := range adminCookies {
		reviewReq.AddCookie(cookie)
	}
	reviewRec := httptest.NewRecorder()
	mux.ServeHTTP(reviewRec, reviewReq)
	if reviewRec.Code != http.StatusConflict {
		t.Fatalf("accept status=%d want 409 body=%q", reviewRec.Code, reviewRec.Body.String())
	}
	if !strings.Contains(reviewRec.Body.String(), "gold") {
		t.Fatalf("409 body=%q should explain the gold conflict", reviewRec.Body.String())
	}
}

func TestParseFeedbackSubmissionAndAdminReview(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, text, parser string) (*parsecore.ParseResult, error) {
		if parser == "" {
			parser = "custom"
		}
		return &parsecore.ParseResult{
			Lang:            lang,
			Parser:          parser,
			TotalTokens:     2,
			ParseDurationNs: 11_000_000,
			Stats:           parsecore.ParseStats{},
			Words: []parsecore.WordEntry{
				{Lemma: "kissa", POS: "NOUN", Forms: []string{"kissa"}, Count: 1},
			},
		}, nil
	}
	mux := newTestMux(t, api)

	userCookies := loginAndReturnCookies(t, mux, "user@example.com")
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")

	// /api/parse no longer persists, so the user submits feedback with the
	// inline source_text path. The handler lazily creates a parse_session
	// from it.
	feedbackReq := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{
		"lang": "FI",
		"parser": "custom",
		"source_text": "kissa",
		"total_tokens": 2,
		"unique_lemma_count": 1,
		"surface": "kissa",
		"occurrence": 1,
		"original_lemma": "kissa",
		"original_pos": "NOUN",
		"proposed_lemma": "kissa",
		"proposed_pos": "PROPN",
		"note": "should be proper noun in this context"
	}`))
	for _, cookie := range userCookies {
		feedbackReq.AddCookie(cookie)
	}
	feedbackRec := httptest.NewRecorder()
	mux.ServeHTTP(feedbackRec, feedbackReq)
	if feedbackRec.Code != http.StatusOK {
		t.Fatalf("feedback status=%d want %d body=%q", feedbackRec.Code, http.StatusOK, feedbackRec.Body.String())
	}

	var feedbackResp ParseFeedbackResponse
	if err := json.NewDecoder(bytes.NewReader(feedbackRec.Body.Bytes())).Decode(&feedbackResp); err != nil {
		t.Fatalf("decode feedback response: %v", err)
	}
	if feedbackResp.FeedbackID == 0 {
		t.Fatal("expected feedback_id from feedback response")
	}
	if feedbackResp.Status != "submitted" {
		t.Fatalf("status=%q want submitted", feedbackResp.Status)
	}

	// Seed a parse_session belonging to the original user, then verify a
	// different authenticated user can't submit feedback referencing that
	// session by ID (legacy parse_id path is still ownership-checked).
	userOwner, err := api.store.GetUserByEmail("user@example.com")
	if err != nil || userOwner == nil {
		t.Fatalf("lookup owner: %v", err)
	}
	seededID, err := api.store.CreateParseSession(&userOwner.ID, "FI", "custom", "kissa", 2, 1)
	if err != nil {
		t.Fatalf("seed parse session: %v", err)
	}

	otherUserCookies := loginAndReturnCookies(t, mux, "other@example.com")
	forbiddenReq := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(`{
		"parse_id": `+fmt.Sprintf("%d", seededID)+`,
		"lang": "FI",
		"parser": "custom",
		"surface": "kissa",
		"proposed_lemma": "kissa",
		"proposed_pos": "NOUN"
	}`))
	for _, cookie := range otherUserCookies {
		forbiddenReq.AddCookie(cookie)
	}
	forbiddenRec := httptest.NewRecorder()
	mux.ServeHTTP(forbiddenRec, forbiddenReq)
	if forbiddenRec.Code != http.StatusForbidden {
		t.Fatalf("cross-user feedback status=%d want %d body=%q", forbiddenRec.Code, http.StatusForbidden, forbiddenRec.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/admin/parse-feedback?status=submitted", nil)
	for _, cookie := range adminCookies {
		listReq.AddCookie(cookie)
	}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("admin list status=%d want %d body=%q", listRec.Code, http.StatusOK, listRec.Body.String())
	}

	var listResp ParseFeedbackListResponse
	if err := json.NewDecoder(bytes.NewReader(listRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode feedback list response: %v", err)
	}
	if len(listResp.Feedback) != 1 {
		t.Fatalf("feedback=%d want 1 (%+v)", len(listResp.Feedback), listResp.Feedback)
	}
	if listResp.Feedback[0].Status != "submitted" {
		t.Fatalf("queued feedback status=%q want submitted", listResp.Feedback[0].Status)
	}

	reviewReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/admin/parse-feedback?id=%d", feedbackResp.FeedbackID), strings.NewReader(`{"status":"accepted","review_note":"looks correct"}`))
	for _, cookie := range adminCookies {
		reviewReq.AddCookie(cookie)
	}
	reviewRec := httptest.NewRecorder()
	mux.ServeHTTP(reviewRec, reviewReq)
	if reviewRec.Code != http.StatusOK {
		t.Fatalf("admin review status=%d want %d body=%q", reviewRec.Code, http.StatusOK, reviewRec.Body.String())
	}

	listAcceptedReq := httptest.NewRequest(http.MethodGet, "/api/admin/parse-feedback?status=accepted", nil)
	for _, cookie := range adminCookies {
		listAcceptedReq.AddCookie(cookie)
	}
	listAcceptedRec := httptest.NewRecorder()
	mux.ServeHTTP(listAcceptedRec, listAcceptedReq)

	var acceptedResp ParseFeedbackListResponse
	if err := json.NewDecoder(bytes.NewReader(listAcceptedRec.Body.Bytes())).Decode(&acceptedResp); err != nil {
		t.Fatalf("decode accepted feedback response: %v", err)
	}
	if len(acceptedResp.Feedback) != 1 {
		t.Fatalf("accepted feedback=%d want 1 (%+v)", len(acceptedResp.Feedback), acceptedResp.Feedback)
	}
	if acceptedResp.Feedback[0].Status != "accepted" {
		t.Fatalf("accepted status=%q want accepted", acceptedResp.Feedback[0].Status)
	}
	if acceptedResp.Feedback[0].ReviewedByUserID == nil {
		t.Fatal("expected reviewer to be recorded")
	}
}

func TestAdminParseFeedbackRejectsUnknownFeedbackReviewTarget(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	mux := newTestMux(t, api)
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")

	req := httptest.NewRequest(http.MethodPatch, "/api/admin/parse-feedback?id=9999", strings.NewReader(`{"status":"accepted"}`))
	for _, cookie := range adminCookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}

func TestParseFeedbackFlagOnlyValidationMatrix(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "flagonly-user@example.com")

	cases := []struct {
		name     string
		body     string
		wantCode int
	}{
		{
			name:     "flag-only without proposed fields is accepted",
			body:     `{"lang":"FI","parser":"custom","source_text":"koirat","surface":"koirat","original_lemma":"koira","original_pos":"NOUN","flag_only":true}`,
			wantCode: http.StatusOK,
		},
		{
			name:     "non-flag without proposed lemma/POS is rejected",
			body:     `{"lang":"FI","parser":"custom","source_text":"koirat","surface":"koirat"}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "non-flag with proposed lemma/POS is accepted",
			body:     `{"lang":"FI","parser":"custom","source_text":"koirat","surface":"koirat","proposed_lemma":"koira","proposed_pos":"NOUN"}`,
			wantCode: http.StatusOK,
		},
		{
			name:     "missing surface is rejected even when flag-only",
			body:     `{"lang":"FI","parser":"custom","source_text":"koirat","surface":"  ","flag_only":true}`,
			wantCode: http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(tc.body))
			for _, cookie := range userCookies {
				req.AddCookie(cookie)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status=%d want %d body=%q", rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestFlagOnlyFeedbackListedAndFilteredByAdmin(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "user@example.com")
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")

	submit := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(body))
		for _, cookie := range userCookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("submit status=%d body=%q", rec.Code, rec.Body.String())
		}
	}
	submit(`{"lang":"FI","parser":"custom","source_text":"koirat","surface":"koirat","original_lemma":"koira","original_pos":"NOUN","flag_only":true}`)
	submit(`{"lang":"FI","parser":"custom","source_text":"kissat","surface":"kissat","proposed_lemma":"kissa","proposed_pos":"NOUN"}`)

	list := func(query string) []store.ParseFeedback {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/parse-feedback"+query, nil)
		for _, cookie := range adminCookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("list%s status=%d body=%q", query, rec.Code, rec.Body.String())
		}
		var resp ParseFeedbackListResponse
		if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
			t.Fatalf("decode list%s: %v", query, err)
		}
		return resp.Feedback
	}

	if got := list(""); len(got) != 2 {
		t.Fatalf("unfiltered list=%d want 2", len(got))
	}
	flagged := list("?flag_only=true")
	if len(flagged) != 1 || !flagged[0].FlagOnly {
		t.Fatalf("flag_only=true list=%+v want exactly one flag-only row", flagged)
	}
	concrete := list("?flag_only=false")
	if len(concrete) != 1 || concrete[0].FlagOnly {
		t.Fatalf("flag_only=false list=%+v want exactly one concrete row", concrete)
	}

	// Invalid flag_only value is rejected.
	badReq := httptest.NewRequest(http.MethodGet, "/api/admin/parse-feedback?flag_only=maybe", nil)
	for _, cookie := range adminCookies {
		badReq.AddCookie(cookie)
	}
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("flag_only=maybe status=%d want %d", badRec.Code, http.StatusBadRequest)
	}
}

func TestAdminAcceptFlagOnlyWithSuppliedCorrection(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "user@example.com")
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")

	// Submit a flag-only report.
	submitReq := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(
		`{"lang":"FI","parser":"custom","source_text":"koirat","surface":"koirat","original_lemma":"oldkoira","original_pos":"NOUN","flag_only":true}`))
	for _, cookie := range userCookies {
		submitReq.AddCookie(cookie)
	}
	submitRec := httptest.NewRecorder()
	mux.ServeHTTP(submitRec, submitReq)
	if submitRec.Code != http.StatusOK {
		t.Fatalf("submit status=%d body=%q", submitRec.Code, submitRec.Body.String())
	}
	var submitResp ParseFeedbackResponse
	if err := json.NewDecoder(bytes.NewReader(submitRec.Body.Bytes())).Decode(&submitResp); err != nil {
		t.Fatalf("decode submit: %v", err)
	}

	// Accepting a flag-only row with only a status must write no override.
	acceptURL := fmt.Sprintf("/api/admin/parse-feedback?id=%d", submitResp.FeedbackID)
	plainReq := httptest.NewRequest(http.MethodPatch, acceptURL, strings.NewReader(`{"status":"accepted","review_note":"confirmed wrong"}`))
	for _, cookie := range adminCookies {
		plainReq.AddCookie(cookie)
	}
	plainRec := httptest.NewRecorder()
	mux.ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusOK {
		t.Fatalf("plain accept status=%d body=%q", plainRec.Code, plainRec.Body.String())
	}
	if hasCustomOverride(api, "koirat") {
		t.Fatal("flag-only accept without a correction must not write a custom_overrides row")
	}

	// Now supply a concrete correction: it converts and writes the override.
	convertReq := httptest.NewRequest(http.MethodPatch, acceptURL, strings.NewReader(
		`{"status":"accepted","review_note":"lemma is koira","proposed_lemma":"koira","proposed_pos":"NOUN"}`))
	for _, cookie := range adminCookies {
		convertReq.AddCookie(cookie)
	}
	convertRec := httptest.NewRecorder()
	mux.ServeHTTP(convertRec, convertReq)
	if convertRec.Code != http.StatusOK {
		t.Fatalf("convert accept status=%d body=%q", convertRec.Code, convertRec.Body.String())
	}
	got := api.store.BatchLookupForms([]string{"koirat"}, "FI", "custom")["koirat"]
	if got.Lemma != "koira" || got.POS != "NOUN" {
		t.Fatalf("after supplied correction lookup got %s/%s, want koira/NOUN", got.Lemma, got.POS)
	}
}

func TestAdminAcceptCorrectionRequiresBothLemmaAndPOS(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "user@example.com")
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")

	submitReq := httptest.NewRequest(http.MethodPost, "/api/parse/feedback", strings.NewReader(
		`{"lang":"FI","parser":"custom","source_text":"koirat","surface":"koirat","flag_only":true}`))
	for _, cookie := range userCookies {
		submitReq.AddCookie(cookie)
	}
	submitRec := httptest.NewRecorder()
	mux.ServeHTTP(submitRec, submitReq)
	if submitRec.Code != http.StatusOK {
		t.Fatalf("submit status=%d body=%q", submitRec.Code, submitRec.Body.String())
	}
	var submitResp ParseFeedbackResponse
	if err := json.NewDecoder(bytes.NewReader(submitRec.Body.Bytes())).Decode(&submitResp); err != nil {
		t.Fatalf("decode submit: %v", err)
	}

	req := httptest.NewRequest(http.MethodPatch,
		fmt.Sprintf("/api/admin/parse-feedback?id=%d", submitResp.FeedbackID),
		strings.NewReader(`{"status":"accepted","proposed_lemma":"koira"}`))
	for _, cookie := range adminCookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("partial correction status=%d want %d body=%q", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

// hasCustomOverride reports whether any candidate for the surface resolves via
// a custom_overrides row (source string starts with the override source).
func hasCustomOverride(api *API, surface string) bool {
	for _, f := range api.store.BatchLookupAllForms([]string{surface}, "FI", "custom")[surface] {
		if strings.HasPrefix(f.Source, store.SourceCustomOverrides) {
			return true
		}
	}
	return false
}

func TestAdminParseFeedbackRejectsInvalidStatus(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	mux := newTestMux(t, api)
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")

	req := httptest.NewRequest(http.MethodPatch, "/api/admin/parse-feedback?id=1", strings.NewReader(`{"status":"approved"}`))
	for _, cookie := range adminCookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestAdminParseFeedbackRejectsInvalidStatusQuery(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")

	api := newTestAPI(t)
	mux := newTestMux(t, api)
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")

	req := httptest.NewRequest(http.MethodGet, "/api/admin/parse-feedback?status=pending_review", nil)
	for _, cookie := range adminCookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestAdminParseFeedbackRejectsNonAdminUser(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "user@example.com")

	req := httptest.NewRequest(http.MethodGet, "/api/admin/parse-feedback", nil)
	for _, cookie := range userCookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d want %d body=%q", rec.Code, http.StatusForbidden, rec.Body.String())
	}
}

// testPassword is the password every test user uses. Real auth requires a
// password ≥ 8 chars; tests register-then-keep cookies from the response.
const testPassword = "test-pass-123"

func loginAndReturnCookies(t *testing.T, mux *http.ServeMux, email string) []*http.Cookie {
	t.Helper()

	body := fmt.Sprintf(`{"email":%q,"password":%q}`, email, testPassword)
	// Try register first; if the email already exists, fall back to login.
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code == http.StatusConflict {
		req = httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("auth status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}

	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected auth to set cookies")
	}
	return cookies
}

func createDeckAndReturnID(t *testing.T, mux *http.ServeMux, cookies []*http.Cookie, title, text string) int64 {
	t.Helper()

	req := httptest.NewRequest(
		http.MethodPost,
		"/api/decks",
		strings.NewReader(fmt.Sprintf(`{"title":%q,"lang":"FI","text":%q}`, title, text)),
	)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("create deck status=%d want %d body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}

	var created CreateDeckResponse
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&created); err != nil {
		t.Fatalf("decode create deck response: %v", err)
	}
	return created.DeckID
}

func requestWithCookies(req *http.Request, cookies []*http.Cookie) *http.Request {
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	return req
}

// seedIssueViaFeedback creates a report through the store so a correction issue
// exists to act on in admin tests. Returns (issueID).
func seedIssueViaFeedback(t *testing.T, api *API, userID int64, lang, surface, lemma, pos string) int64 {
	t.Helper()
	sessionID, err := api.store.CreateParseSession(&userID, lang, "custom", "ctx "+surface, 1, 1)
	if err != nil {
		t.Fatalf("CreateParseSession: %v", err)
	}
	fbID, err := api.store.CreateParseFeedback(store.ParseFeedback{
		ParseSessionID: sessionID,
		UserID:         userID,
		Lang:           lang,
		Parser:         "custom",
		Surface:        surface,
		ProposedLemma:  lemma,
		ProposedPOS:    pos,
		FlagOnly:       lemma == "" && pos == "",
	})
	if err != nil {
		t.Fatalf("CreateParseFeedback: %v", err)
	}
	issueID, ok, err := api.store.CorrectionIssueIDForFeedback(fbID)
	if err != nil || !ok {
		t.Fatalf("CorrectionIssueIDForFeedback ok=%v err=%v", ok, err)
	}
	return issueID
}

func TestAdminCorrectionIssuesRejectsNonAdmin(t *testing.T) {
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	userCookies := loginAndReturnCookies(t, mux, "user@example.com")

	for _, method := range []string{http.MethodGet, http.MethodPatch} {
		req := httptest.NewRequest(method, "/api/admin/correction-issues?id=1", strings.NewReader(`{"action":"restore"}`))
		req = requestWithCookies(req, userCookies)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s status=%d want %d body=%q", method, rec.Code, http.StatusForbidden, rec.Body.String())
		}
	}
}

func TestAdminCorrectionIssuesQuarantineRequiresReason(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")
	reporter := createTestUserForAPI(t, api, "reporter@example.com")

	issueID := seedIssueViaFeedback(t, api, reporter.ID, "FI", "koira", "koira", "NOUN")

	// Triage first so class is not the blocker.
	patchIssue(t, mux, adminCookies, issueID, `{"action":"triage","alpha_class":"parser_issue"}`, http.StatusOK)
	// Quarantine with empty reason -> 400.
	patchIssue(t, mux, adminCookies, issueID, `{"action":"quarantine","reason":"   "}`, http.StatusBadRequest)
}

func TestAdminCorrectionIssuesQuarantineNeedsClass(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")
	reporter := createTestUserForAPI(t, api, "reporter@example.com")

	issueID := seedIssueViaFeedback(t, api, reporter.ID, "FI", "koira", "koira", "NOUN")

	// Quarantine with a reason but no class -> 400 (ErrIssueNeedsClass).
	patchIssue(t, mux, adminCookies, issueID, `{"action":"quarantine","reason":"bad"}`, http.StatusBadRequest)
}

// TestAdminCorrectionIssuesQuarantineFlow drives the full alpha admin flow over
// HTTP: list issues, triage-then-quarantine, and confirm the learner's review
// queue stops serving the quarantined card.
func TestAdminCorrectionIssuesQuarantineFlow(t *testing.T) {
	t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")
	api := newTestAPI(t)
	mux := newTestMux(t, api)
	adminCookies := loginAndReturnCookies(t, mux, "admin@example.com")

	// A learner with a single-word deck so the only review card is the one we
	// quarantine (the parser lowercases the lemma and, without dict/FST tables
	// in tests, assigns NOUN).
	learnerCookies := loginAndReturnCookies(t, mux, "learner@example.com")
	createDeckAndReturnID(t, mux, learnerCookies, "Animals", "Koira.")
	learner := createTestUserForAPI(t, api, "learner@example.com")

	// Before quarantine the learner is served a review card.
	if code := reviewNextStatus(t, mux, learnerCookies); code != http.StatusOK {
		t.Fatalf("review/next before quarantine status=%d want 200", code)
	}

	issueID := seedIssueViaFeedback(t, api, learner.ID, "FI", "koira", "koira", "NOUN")

	// List issues (GET) - the issue is present and untriaged.
	req := httptest.NewRequest(http.MethodGet, "/api/admin/correction-issues", nil)
	req = requestWithCookies(req, adminCookies)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list issues status=%d body=%q", rec.Code, rec.Body.String())
	}
	var list CorrectionIssueListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode issue list: %v", err)
	}
	if len(list.Issues) != 1 || list.Issues[0].ID != issueID {
		t.Fatalf("issue list=%+v want single issue id=%d", list.Issues, issueID)
	}

	// Classify then quarantine in one call (UI submits both).
	patchIssue(t, mux, adminCookies, issueID,
		`{"action":"quarantine","alpha_class":"parser_issue","reason":"parser identity is wrong"}`,
		http.StatusOK)

	// The learner's review queue no longer serves the card (204 No Content).
	if code := reviewNextStatus(t, mux, learnerCookies); code != http.StatusNoContent {
		t.Fatalf("review/next after quarantine status=%d want 204", code)
	}

	// Restore puts it back.
	patchIssue(t, mux, adminCookies, issueID, `{"action":"restore","fix_note":"fixed"}`, http.StatusOK)
	if code := reviewNextStatus(t, mux, learnerCookies); code != http.StatusOK {
		t.Fatalf("review/next after restore status=%d want 200", code)
	}
}

func patchIssue(t *testing.T, mux *http.ServeMux, cookies []*http.Cookie, issueID int64, body string, wantStatus int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPatch,
		fmt.Sprintf("/api/admin/correction-issues?id=%d", issueID), strings.NewReader(body))
	req = requestWithCookies(req, cookies)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		t.Fatalf("patch %q status=%d want %d body=%q", body, rec.Code, wantStatus, rec.Body.String())
	}
}

func reviewNextStatus(t *testing.T, mux *http.ServeMux, cookies []*http.Cookie) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/review/next", nil)
	req = requestWithCookies(req, cookies)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code
}

// createTestUserForAPI returns the user row for an email that has already been
// registered through the auth flow (loginAndReturnCookies), so store-level test
// seeding can reference its id.
func createTestUserForAPI(t *testing.T, api *API, email string) *store.User {
	t.Helper()
	user, err := api.store.GetOrCreateUser(email)
	if err != nil {
		t.Fatalf("GetOrCreateUser: %v", err)
	}
	return user
}

func TestInspectTracksInflectionsIndependently(t *testing.T) {
	api := newTestAPI(t)
	api.analyze = func(_ *store.DB, lang, _, parser string) (*parsecore.ParseResult, error) {
		return &parsecore.ParseResult{Lang: lang, Parser: parser, TotalTokens: 3, Sentences: []parsecore.SentenceResult{
			{Text: "Kissa.", Tokens: []parsecore.TokenResult{{Form: "Kissa", Lemma: "kissa", POS: "NOUN"}}},
			{Text: "Kissan kissan.", Tokens: []parsecore.TokenResult{{Form: "Kissan", Lemma: "kissa", POS: "NOUN"}, {Form: "kissan", Lemma: "kissa", POS: "NOUN"}}},
		}}, nil
	}
	mux := newTestMux(t, api)
	cookies := loginAndReturnCookies(t, mux, "exact@example.com")
	call := func(method, path, data string, out any) {
		t.Helper()
		req := requestWithCookies(httptest.NewRequest(method, path, strings.NewReader(data)), cookies)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	call("POST", "/api/lemma-state", `{"lang":"FI","lemma":"kissa","pos":"NOUN","surface":"kissan","status":"known"}`, nil)
	var parsed ParseResponse
	call("POST", "/api/parse", `{"lang":"FI","text":"Kissa. Kissan kissan."}`, &parsed)
	if len(parsed.Words) != 2 || parsed.Words[0].Count != 2 || parsed.Words[0].LearningState != "known" || parsed.Words[1].LearningState != "" || parsed.Words[1].ExampleSentence != "Kissa." {
		t.Fatalf("expected only the two genitive occurrences known: %+v", parsed.Words)
	}
	call("POST", "/api/lemma-state", `{"lang":"FI","lemma":"kissa","pos":"NOUN","surface":"Kissa","status":"known"}`, nil)
	call("DELETE", "/api/known-words?lang=FI&lemma=kissa&pos=NOUN&surface=kissan", "", nil)
	var states LemmaStateLookupResponse
	call("POST", "/api/lemma-states", `{"lang":"FI","lemmas":[{"lemma":"kissa","pos":"NOUN","surface":"kissa"},{"lemma":"kissa","pos":"NOUN","surface":"kissan"}]}`, &states)
	if len(states.States) != 1 || states.States[0].Status != "known" || states.States[0].Surface != "kissa" {
		t.Fatalf("deleting one form must leave its sibling known: %+v", states)
	}
}
