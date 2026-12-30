package api

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"finnestdb/internal/auth"
	"finnestdb/internal/glossfallback"
	"finnestdb/internal/parsecore"
	"finnestdb/internal/store"
)

const (
	sessionCookieName = "session_token"
	sessionLifetime   = 7 * 24 * time.Hour
	minPasswordLength = 8
	maxJSONBodyBytes  = 4 << 20
)

// defaultAnonMaxChars is the fallback anonymous /api/parse text-size cap when
// FINNESTDB_ANON_MAX_CHARS is unset. Anonymous parsing is intentionally capped
// well below the signed-in ceiling (parsecore.MaxTextChars = 1,500,000) so the
// demo stays cheap and abuse-resistant; longer texts require sign-in. Tune via
// the 1,000-concurrent load test (see docs/GO_LIVE_CHECKLIST.md).
const defaultAnonMaxChars = 300_000

type API struct {
	store           *store.DB
	analyze         func(*store.DB, string, string, string) (*parsecore.ParseResult, error)
	analyzeChapters func(*store.DB, string, []parsecore.ChapterInput, string) (*parsecore.ParseResult, error)
	rateLimits      *rateLimitSet
	// anonMaxChars caps unauthenticated /api/parse text length. Signed-in
	// parsing is unaffected and still bounded by parsecore.MaxTextChars.
	anonMaxChars int
	// parserLimiter bounds concurrent calls into the parser (analyze /
	// analyzeChapters), independent of rateLimits which bounds request rate.
	// See parser_limiter.go.
	parserLimiter *parserLimiter
	// slowLines lets signed-in learners on slow lines finish sending or
	// receiving a book. See slow_line.go.
	slowLines *slowLines
}

func NewAPI(store *store.DB) *API {
	return &API{
		store:           store,
		analyze:         parsecore.Analyze,
		analyzeChapters: parsecore.AnalyzeChapters,
		rateLimits:      newRateLimitSetFromEnv(),
		anonMaxChars:    envInt("FINNESTDB_ANON_MAX_CHARS", defaultAnonMaxChars),
		parserLimiter:   newParserLimiterFromEnv(),
		slowLines:       newSlowLines(),
	}
}

type LoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type LoginResponse struct {
	Authenticated bool         `json:"authenticated"`
	User          *SessionUser `json:"user"`
}

type DashboardData struct {
	KnownCount int `json:"known_count"`
	// DueCount is cards that were already introduced (have review history)
	// and are due now. It excludes never-introduced cards, which show up in
	// NewCapacityToday instead - otherwise a fresh account adding starter
	// decks reports thousands "due" before the learner has ever seen them.
	DueCount         int `json:"due_count"`
	NewCapacityToday int `json:"new_capacity_today"`
	CardsInReview    int `json:"cards_in_review"`
	ReviewsToday     int `json:"reviews_today"`
	// ReviewActivity is the trailing 14 days of answered reviews (UTC),
	// oldest first, zero-filled. Populated from review_log, which only
	// accumulates from the moment it shipped.
	ReviewActivity []ReviewActivityDay `json:"review_activity"`
	Decks          []DeckSummary       `json:"decks"`
}

type ReviewActivityDay struct {
	Day   string `json:"day"`
	Count int    `json:"count"`
}

type SessionUser struct {
	ID      int64  `json:"id"`
	Email   string `json:"email"`
	IsAdmin bool   `json:"is_admin"`
}

type MeResponse struct {
	Authenticated bool           `json:"authenticated"`
	User          *SessionUser   `json:"user"`
	Dashboard     *DashboardData `json:"dashboard,omitempty"`
	Languages     *UserLanguages `json:"languages,omitempty"`
	// AnonMaxChars is the anonymous /api/parse text-size cap. It is surfaced on
	// every /api/me response (authenticated or not) so the landing parse form
	// can render an accurate char counter without a dedicated config endpoint.
	AnonMaxChars int `json:"anon_max_chars"`
}

// UserLanguages is the per-user view of language settings sent to the client.
// `Learning` is the list of language codes the user is studying (closed set:
// "FI", "ET"). `Active` is the currently-selected language; it drives all
// list/filter views and the Inspect/Known-Words defaults. `Stats` carries
// vocab counts the Languages page renders next to each row; the key is the
// language code (e.g. "FI"). Languages with no decks/known words may be
// absent from the map - treat as zero.
type UserLanguages struct {
	Learning []string                 `json:"learning"`
	Active   string                   `json:"active"`
	Stats    map[string]LanguageStats `json:"stats"`
}

type LanguageStats struct {
	Decks      int `json:"decks"`
	KnownWords int `json:"known_words"`
}

// UpdateLanguagesRequest is the body for PATCH /api/me/languages. Either or
// both fields may be set; omitted fields leave the existing value alone.
type UpdateLanguagesRequest struct {
	Learning *[]string `json:"learning,omitempty"`
	Active   *string   `json:"active,omitempty"`
}

type DeckSummary struct {
	ID         int64  `json:"id"`
	Title      string `json:"title"`
	Lang       string `json:"lang"`
	Known      int    `json:"known"`
	Unique     int    `json:"unique"`
	Due        int    `json:"due"`
	IsPublic   bool   `json:"is_public"`
	IsOwner    bool   `json:"is_owner,omitempty"`
	Subscribed bool   `json:"subscribed,omitempty"`
	// Token-weighted coverage of the deck by the user's known/ignored
	// lemmas, 0–100 with one decimal. Null when the deck has no tokens.
	ComprehensionPct *float64 `json:"comprehension_pct,omitempty"`
}

// DeckComprehensionResponse is the payload of GET /api/decks/{id}/comprehension.
type DeckComprehensionResponse struct {
	CoveragePct float64           `json:"coverage_pct"`
	TotalTokens int               `json:"total_tokens"`
	KnownTokens int               `json:"known_tokens"`
	TopUnlocks  []DeckUnlockEntry `json:"top_unlocks"`
}

// DeckUnlockEntry is one "learn this next" candidate: an uncovered lemma
// ranked by the share of the deck's token mass it would unlock.
type DeckUnlockEntry struct {
	Lemma      string  `json:"lemma"`
	POS        string  `json:"pos"`
	TokenCount int     `json:"token_count"`
	GainPct    float64 `json:"gain_pct"`
}

type CreateDeckRequest struct {
	Title    string `json:"title"`
	Lang     string `json:"lang"`
	Text     string `json:"text"`
	IsPublic bool   `json:"is_public,omitempty"`
	// SelectedSenses carries meanings the learner explicitly chose to study from
	// the "Multiple possible meanings" flow. Automatic deck creation records
	// only the parser-selected sense, so an explicit "Study this meaning" choice
	// is the only way to add another supported candidate. Each entry is validated
	// against the server-side candidate set before injection so a crafted request
	// cannot inject an unsupported (lemma, pos).
	SelectedSenses []SelectedSense `json:"selected_senses,omitempty"`
}

// SelectedSense is one explicitly-chosen study meaning for an ambiguous surface.
type SelectedSense struct {
	Surface string `json:"surface"`
	Lemma   string `json:"lemma"`
	POS     string `json:"pos"`
}

type CreateDeckResponse struct {
	DeckID int64 `json:"deck_id"`
}

type DeckListResponse struct {
	Decks []DeckSummary `json:"decks"`
}

// PublicDeckSummary is one official deck. It has no "known" count, because
// nothing shows one; see publicDecksQuery in internal/store.
type PublicDeckSummary struct {
	ID         int64  `json:"id"`
	Title      string `json:"title"`
	Lang       string `json:"lang"`
	Unique     int    `json:"unique"`
	Due        int    `json:"due"`
	IsPublic   bool   `json:"is_public"`
	IsOwner    bool   `json:"is_owner,omitempty"`
	Subscribed bool   `json:"subscribed,omitempty"`
}

type PublicDeckListResponse struct {
	Decks []PublicDeckSummary `json:"decks"`
}

type UpdateDeckRequest struct {
	// Title is the new deck name. Empty / omitted means leave unchanged.
	// Updating the title still requires ownership.
	Title string `json:"title,omitempty"`
	// IsPublic toggles the official-deck flag. Pointer so the handler can
	// distinguish "omitted" (leave alone) from explicit false (unpublish).
	// Setting this field requires admin privileges.
	IsPublic *bool `json:"is_public,omitempty"`
}

type ReviewAnswerRequest struct {
	CardID int64  `json:"card_id"`
	Rating string `json:"rating"`
}

type ReviewCardMutationRequest struct {
	CardID int64 `json:"card_id"`
}

type KnownWordsRequest struct {
	Lang  string   `json:"lang"`
	Words []string `json:"words"`
	// Source tag for new rows on POST. Omit / empty → "manual".
	// Accepted: "manual" | "anki".
	Source string `json:"source,omitempty"`
	// Diff scope on PUT. Omit / empty → "anki" (preserve manual rows).
	// Accepted: "anki" | "all".
	Scope string `json:"scope,omitempty"`
}

type KnownWordsResponse struct {
	Imported   []store.KnownLemma `json:"imported"`
	Unresolved []string           `json:"unresolved"`
	// NeedsSenseConfirmation is how many imported surfaces have more than one
	// possible meaning. Import does NOT disambiguate upfront (srs-deck-spec.md
	// "Ambiguous imported known words"); the count backs the honest summary line
	// "N imported forms have more than one possible meaning. We'll confirm those
	// when they appear in context." Resolution is lazy, via Multiple possible
	// meanings when the surface later appears in a sentence.
	NeedsSenseConfirmation int `json:"needs_sense_confirmation"`
}

// KnownWordsReplaceResponse is returned by PUT /api/known-words. It mirrors
// the POST response shape but splits the result into adds/removes so the
// client can show the delta of an Anki "sync" import.
type KnownWordsReplaceResponse struct {
	Added      []store.KnownLemma `json:"added"`
	Removed    []store.KnownLemma `json:"removed"`
	Unresolved []string           `json:"unresolved"`
}

type KnownWordsListResponse struct {
	KnownWords []store.KnownLemma `json:"known_words"`
}

type LemmaStateRequest struct {
	Surface string `json:"surface,omitempty"`
	Lang    string `json:"lang"`
	Lemma   string `json:"lemma"`
	POS     string `json:"pos"`
	Status  string `json:"status"`
}

type LemmaStateResponse struct {
	Surface string `json:"surface,omitempty"`
	Lang    string `json:"lang"`
	Lemma   string `json:"lemma"`
	POS     string `json:"pos"`
	Status  string `json:"status"`
}

type LemmaStateLookupItem struct {
	Surface string `json:"surface,omitempty"`
	Lemma   string `json:"lemma"`
	POS     string `json:"pos"`
	Status  string `json:"status,omitempty"`
}

type LemmaStateLookupRequest struct {
	Lang   string                 `json:"lang"`
	Lemmas []LemmaStateLookupItem `json:"lemmas"`
}

type LemmaStateLookupResponse struct {
	States []LemmaStateLookupItem `json:"states"`
}

type ParseFeedbackRequest struct {
	// ParseID is the existing parse_sessions row to attribute this
	// feedback against. Optional: when 0 (the default after the eager
	// /api/parse persistence was removed), the handler creates a new
	// parse_session lazily from SourceText below. ParseID stays useful
	// for deck-detail feedback where the deck owns a real session row.
	ParseID int64 `json:"parse_id,omitempty"`
	// SourceText is required when ParseID is 0; it's the text the user
	// was viewing when they clicked "Suggest fix". The handler stores it
	// in the lazily-created parse_session so admin triage still has
	// context.
	SourceText           string `json:"source_text,omitempty"`
	TotalTokens          int    `json:"total_tokens,omitempty"`
	UniqueLemmaCount     int    `json:"unique_lemma_count,omitempty"`
	Lang                 string `json:"lang"`
	Parser               string `json:"parser"`
	Surface              string `json:"surface"`
	Occurrence           int    `json:"occurrence"`
	OriginalLemma        string `json:"original_lemma"`
	OriginalPOS          string `json:"original_pos"`
	OriginalGrammarLabel string `json:"original_grammar_label"`
	ProposedLemma        string `json:"proposed_lemma"`
	ProposedPOS          string `json:"proposed_pos"`
	ProposedGrammarLabel string `json:"proposed_grammar_label"`
	// FlagOnly is the "this analysis looks wrong, I don't know the fix"
	// path. When true, proposed lemma/POS are not required and no lexical
	// override is written until an admin later supplies a concrete
	// correction (see the admin review handler).
	FlagOnly bool   `json:"flag_only"`
	Note     string `json:"note"`
}

type ParseFeedbackReviewRequest struct {
	Status     string `json:"status"`
	ReviewNote string `json:"review_note"`
	// ProposedLemma/ProposedPOS/ProposedGrammarLabel let an admin attach a
	// concrete correction while accepting a flag-only report, converting it
	// into a normal parser-identity correction (USER_FLOWS §10 path b).
	// Only valid on flag-only rows; ignored when empty.
	ProposedLemma        string `json:"proposed_lemma"`
	ProposedPOS          string `json:"proposed_pos"`
	ProposedGrammarLabel string `json:"proposed_grammar_label"`
	// Retract takes back an ALREADY-ACCEPTED correction: it restores whatever
	// the acceptance displaced in the dictionary and then sets Status
	// (rejected or needs_follow_up). Accepting is otherwise one-way, because a
	// plain status change would leave the custom_overrides lexical row in
	// place at priority 100 and the parser would keep serving the analysis the
	// admin just rejected.
	Retract bool `json:"retract"`
}

type ParseSessionsResponse struct {
	Sessions []store.ParseSessionHistoryItem `json:"sessions"`
}

type DeleteParseSessionsResponse struct {
	Deleted int64 `json:"deleted"`
}

type ParseFeedbackResponse struct {
	FeedbackID int64  `json:"feedback_id"`
	Status     string `json:"status"`
}

type ParseFeedbackListResponse struct {
	Feedback []store.ParseFeedback `json:"feedback"`
}

type CardResponse struct {
	CardID     string     `json:"card_id"`
	Mode       string     `json:"mode"`
	DeckCounts [][]string `json:"deck_counts"`
	Front      CardFront  `json:"front"`
	Back       CardBack   `json:"back"`
	// After is the card that follows once this one is answered, so the page can
	// show it without waiting. It is a preview: the page still asks for the next
	// card after saving the answer, and that reply decides.
	After *CardResponse `json:"after,omitempty"`
}

type CardFront struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Highlight string `json:"highlight,omitempty"`
}

type CardBack struct {
	// Surface is the surface form the card represents - the primary review
	// identity. Lemma/POS/meaning are supporting sense metadata.
	Surface string `json:"surface,omitempty"`
	Lemma   string `json:"lemma"`
	// POS and Lang back the "None of these looks right" flag-only escape from
	// the card back (USER_FLOWS §9.4): the report attributes the original
	// identity being flagged and the correct language.
	POS     string `json:"pos,omitempty"`
	Lang    string `json:"lang,omitempty"`
	Meaning string `json:"meaning"`
	Grammar string `json:"grammar"`
	// HomographNote is a "same spelling, different word" contrast line when the
	// learner has another card sharing this surface under a different sense.
	HomographNote string        `json:"homograph_note,omitempty"`
	Examples      []CardExample `json:"examples"`
}

type CardExample struct {
	Text       string `json:"text"`
	SourceDeck string `json:"source_deck"`
}

type AuthContext struct {
	UserID  int64
	Email   string
	IsAdmin bool
}

func (a *API) getCurrentUser(r *http.Request) (*AuthContext, error) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil, nil
	}
	user, err := a.store.GetUserBySessionTokenHash(auth.HashToken(cookie.Value), sessionLifetime)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, nil
	}
	return &AuthContext{
		UserID:  user.ID,
		Email:   user.Email,
		IsAdmin: user.IsAdmin,
	}, nil
}

// issueSession creates a new server-side session for the user and writes the
// session_token cookie on the response. The raw token is only ever in the
// cookie; the database stores its SHA256 hash.
func (a *API) issueSession(w http.ResponseWriter, userID int64) error {
	token, err := auth.NewSessionToken()
	if err != nil {
		return err
	}
	// Independent, non-secret change marker. Other tabs can invalidate a
	// History preview without ever learning the HttpOnly session token.
	view, err := auth.NewSessionToken()
	if err != nil {
		return err
	}
	expiresAt := time.Now().UTC().Add(sessionLifetime)
	if err := a.store.CreateSession(userID, auth.HashToken(token), expiresAt); err != nil {
		return err
	}
	setSessionCookies(w, token, view, int(sessionLifetime.Seconds()))
	return nil
}

func setSessionCookies(w http.ResponseWriter, token, view string, maxAge int) {
	http.SetCookie(w, sessionCookie(token, maxAge))
	marker := sessionCookie(view, maxAge)
	marker.Name = "history_view"
	marker.HttpOnly = false
	http.SetCookie(w, marker)
}

func sessionCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     sessionCookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.EqualFold(os.Getenv("APP_ENV"), "production"),
		MaxAge:   maxAge,
	}
}

func normalizeAuthEmail(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func validateEmail(email string) error {
	if email == "" {
		return errBadRequest("Email is required")
	}
	if !strings.Contains(email, "@") || strings.HasPrefix(email, "@") || strings.HasSuffix(email, "@") {
		return errBadRequest("Email is invalid")
	}
	return nil
}

func validatePassword(pw string) error {
	if len(pw) < minPasswordLength {
		return errBadRequest("Password must be at least 8 characters")
	}
	return nil
}

type httpError struct {
	status  int
	message string
}

func (e *httpError) Error() string { return e.message }

func errBadRequest(msg string) error { return &httpError{status: http.StatusBadRequest, message: msg} }

func writeAuthError(w http.ResponseWriter, err error) {
	if he, ok := err.(*httpError); ok {
		http.Error(w, he.message, he.status)
		return
	}
	http.Error(w, "Internal error", http.StatusInternalServerError)
}

func (a *API) requireAuth(next func(http.ResponseWriter, *http.Request, *AuthContext)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, err := a.getCurrentUser(r)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		if auth == nil {
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		if !allowStateChangingRequest(w, r) {
			return
		}
		next(w, r, auth)
	}
}

func allowStateChangingRequest(w http.ResponseWriter, r *http.Request) bool {
	if !isStateChangingMethod(r.Method) {
		return true
	}
	if sameOrigin(r.Header.Get("Origin"), r) {
		return true
	}
	if sameOrigin(r.Header.Get("Referer"), r) {
		return true
	}
	if r.Header.Get("Origin") == "" && r.Header.Get("Referer") == "" {
		return true
	}
	http.Error(w, "Cross-origin request rejected", http.StatusForbidden)
	return false
}

func isStateChangingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func sameOrigin(raw string, r *http.Request) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	requestScheme := "http"
	if r.TLS != nil {
		requestScheme = "https"
	}
	if forwardedProto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); forwardedProto != "" {
		requestScheme = strings.ToLower(forwardedProto)
	}
	return strings.EqualFold(u.Scheme, requestScheme) && strings.EqualFold(u.Host, r.Host)
}

func (a *API) requireAdmin(next func(http.ResponseWriter, *http.Request, *AuthContext)) http.HandlerFunc {
	return a.requireAuth(func(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
		if !auth.IsAdmin {
			http.Error(w, "Admin access required", http.StatusForbidden)
			return
		}
		next(w, r, auth)
	})
}

func sessionUserFromAuth(auth *AuthContext) *SessionUser {
	if auth == nil {
		return nil
	}
	return &SessionUser{
		ID:      auth.UserID,
		Email:   auth.Email,
		IsAdmin: auth.IsAdmin,
	}
}

func (a *API) HandleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Login CSRF: a foreign-origin register/login must not be able to issue a
	// session cookie for an attacker-controlled account in the victim browser.
	if !allowStateChangingRequest(w, r) {
		return
	}

	var req LoginRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}

	email := normalizeAuthEmail(req.Email)
	if err := validateEmail(email); err != nil {
		writeAuthError(w, err)
		return
	}
	if err := validatePassword(req.Password); err != nil {
		writeAuthError(w, err)
		return
	}
	if !a.rateLimits.allowRegister(w, r, email) {
		return
	}

	if existing, err := a.store.GetUserByEmail(email); err == nil && existing != nil {
		http.Error(w, "Email already registered", http.StatusConflict)
		return
	} else if err != nil && err != sql.ErrNoRows {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		http.Error(w, "Unable to secure password", http.StatusInternalServerError)
		return
	}
	user, err := a.store.CreateUser(email, hash)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if err := a.issueSession(w, user.ID); err != nil {
		http.Error(w, "Unable to create session", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, LoginResponse{
		Authenticated: true,
		User: &SessionUser{
			ID:      user.ID,
			Email:   user.Email,
			IsAdmin: user.IsAdmin,
		},
	})
}

func (a *API) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	var req LoginRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}

	email := normalizeAuthEmail(req.Email)
	if err := validateEmail(email); err != nil {
		writeAuthError(w, err)
		return
	}
	if err := validatePassword(req.Password); err != nil {
		writeAuthError(w, err)
		return
	}
	if !a.rateLimits.allowLogin(w, r, email) {
		return
	}

	user, err := a.store.GetUserByEmail(email)
	if err != nil {
		if err == sql.ErrNoRows {
			// Charge unknown addresses too, so probing for valid accounts is
			// rate-limited the same way wrong passwords are.
			a.rateLimits.noteFailedLogin(email)
			http.Error(w, "Invalid email or password", http.StatusUnauthorized)
			return
		}
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	if user.PasswordHash == "" {
		a.rateLimits.noteFailedLogin(email)
		http.Error(w, "Invalid email or password", http.StatusUnauthorized)
		return
	}
	if !auth.VerifyPassword(req.Password, user.PasswordHash) {
		a.rateLimits.noteFailedLogin(email)
		http.Error(w, "Invalid email or password", http.StatusUnauthorized)
		return
	}

	if err := a.issueSession(w, user.ID); err != nil {
		http.Error(w, "Unable to create session", http.StatusInternalServerError)
		return
	}
	// Correct credentials clear the account's failed-attempt budget.
	a.rateLimits.clearLoginFailures(email)

	writeJSON(w, http.StatusOK, LoginResponse{
		Authenticated: true,
		User: &SessionUser{
			ID:      user.ID,
			Email:   user.Email,
			IsAdmin: user.IsAdmin,
		},
	})
}

// The view is only a change detector. Authentication always uses the HttpOnly token.
func sameSessionView(r *http.Request) bool {
	expected := r.Header.Get("X-Session-View")
	if expected == "" {
		return true
	}
	marker, err := r.Cookie("history_view")
	if err != nil {
		return expected == "none"
	}
	return marker.Value == expected
}

// A delayed Set-Cookie would evict a newer login before the app sees the reply.
// Guarded clients clear just their matching, non-secret marker after success.
// Older clients still rely on a cookie expiration in the response.
func expireLegacySession(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Session-View") == "" {
		setSessionCookies(w, "", "", -1)
	}
}

func (a *API) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	if !sameSessionView(r) {
		http.Error(w, "Sign-in changed. Reload before signing out.", http.StatusConflict)
		return
	}
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		if err := a.store.RevokeSessionByTokenHash(auth.HashToken(cookie.Value)); err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
	}
	expireLegacySession(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func (a *API) HandleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		if r.Method == http.MethodDelete {
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusOK, MeResponse{
			Authenticated: false,
			User:          nil,
			AnonMaxChars:  a.anonMaxChars,
		})
		return
	}
	if r.Method == http.MethodDelete {
		if !allowStateChangingRequest(w, r) {
			return
		}
		if owner := r.Header.Get("X-Learner-ID"); !sameSessionView(r) || (owner != "" && owner != strconv.FormatInt(auth.UserID, 10)) {
			http.Error(w, "Sign-in changed. Reload before deleting your account.", http.StatusConflict)
			return
		}
		if err := a.store.DeleteUserCascade(auth.UserID); err != nil {
			if errors.Is(err, store.ErrDeletionPending) {
				log.Print("account access revoked, cleanup interrupted; reopen database to resume")
				expireLegacySession(w, r)
				writeJSON(w, http.StatusAccepted, map[string]string{"status": "deleting"})
				return
			}
			if err == sql.ErrNoRows {
				http.Error(w, "User not found", http.StatusNotFound)
				return
			}
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		expireLegacySession(w, r)
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}

	user, err := a.store.GetUserByID(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Enough to open the page: the counts below take seconds on a large account,
	// and the page asks for them separately.
	if r.URL.Query().Get("session") == "1" {
		learning, active := store.UserLanguages(user.Settings)
		writeJSON(w, http.StatusOK, MeResponse{
			Authenticated: true,
			User:          sessionUserFromAuth(auth),
			AnonMaxChars:  a.anonMaxChars,
			Languages:     &UserLanguages{Learning: learning, Active: active},
		})
		return
	}

	decks, err := a.store.GetUserDeckStats(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	deckSummaries := make([]DeckSummary, len(decks))
	decksByLang := map[string]int{}
	for i, deck := range decks {
		decksByLang[deck.Lang]++
		deckSummaries[i] = DeckSummary{
			ID:               deck.ID,
			Title:            deck.Title,
			Lang:             deck.Lang,
			Known:            deck.Known,
			Unique:           deck.Unique,
			Due:              deck.Due,
			IsPublic:         deck.IsPublic,
			Subscribed:       deck.Subscribed,
			ComprehensionPct: coveragePct(deck.CoveredTokens, deck.TotalTokens),
		}
	}

	knownCount, err := a.store.CountKnownLemmas(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	dueCount, cardsInReview, err := a.store.CountReviewCards(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	newCount, err := a.store.CountNewCards(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	learning, active := store.UserLanguages(user.Settings)
	stats, err := a.buildLanguageStats(auth.UserID, decksByLang)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	activity, err := a.store.ReviewActivity(auth.UserID, 14)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	activityDays := make([]ReviewActivityDay, 0, len(activity))
	reviewsToday := 0
	for i, day := range activity {
		activityDays = append(activityDays, ReviewActivityDay{Day: day.Day, Count: day.Count})
		if i == len(activity)-1 {
			reviewsToday = day.Count
		}
	}

	writeJSON(w, http.StatusOK, MeResponse{
		Authenticated: true,
		User:          sessionUserFromAuth(auth),
		AnonMaxChars:  a.anonMaxChars,
		Dashboard: &DashboardData{
			KnownCount:       knownCount,
			DueCount:         dueCount,
			NewCapacityToday: newCount,
			CardsInReview:    cardsInReview,
			ReviewsToday:     reviewsToday,
			ReviewActivity:   activityDays,
			Decks:            deckSummaries,
		},
		Languages: &UserLanguages{
			Learning: learning,
			Active:   active,
			Stats:    stats,
		},
	})
}

// buildLanguageStats produces the per-language stat map sent to the client.
// `decksByLang` comes from the caller: /api/me tallies the deck list it already
// loaded, while a language switch only needs the cheap
// store.CountUserDecksByLang. The known-word counts come straight from the store.
// Languages with no decks AND no known words are still emitted with zeros
// so the UI can render a row for every supported language.
func (a *API) buildLanguageStats(userID int64, decksByLang map[string]int) (map[string]LanguageStats, error) {
	known, err := a.store.CountKnownLemmasByLang(userID)
	if err != nil {
		return nil, err
	}
	stats := map[string]LanguageStats{}
	for _, lang := range store.SupportedLanguages {
		stats[lang] = LanguageStats{Decks: decksByLang[lang], KnownWords: known[lang]}
	}
	return stats, nil
}

// HandleUserLanguages updates the user's learning_languages list and/or
// active_language. PATCH only; both fields are optional. Validation lives in
// store.UpdateUserLanguages (closed set, non-empty list, active must be in
// learning).
func (a *API) HandleUserLanguages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	var req UpdateLanguagesRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}

	user, err := a.store.GetUserByID(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	learning, active := store.UserLanguages(user.Settings)
	if req.Learning != nil {
		learning = *req.Learning
	}
	if req.Active != nil {
		active = *req.Active
	}

	if err := a.store.UpdateUserLanguages(auth.UserID, learning, active); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Re-read so the response reflects exactly what was persisted (dedup,
	// canonical order, fallback active).
	user, err = a.store.GetUserByID(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	persistedLearning, persistedActive := store.UserLanguages(user.Settings)
	decksByLang, err := a.store.CountUserDecksByLang(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	stats, err := a.buildLanguageStats(auth.UserID, decksByLang)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, UserLanguages{
		Learning: persistedLearning,
		Active:   persistedActive,
		Stats:    stats,
	})
}

func (a *API) HandleDecks(w http.ResponseWriter, r *http.Request) {
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	switch r.Method {
	case http.MethodGet:
		a.handleDecksList(w, auth)
	case http.MethodPost:
		a.handleCreateDeck(w, r, auth)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *API) handleDecksList(w http.ResponseWriter, auth *AuthContext) {
	decks, err := a.store.GetUserDeckStats(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	resp := DeckListResponse{Decks: make([]DeckSummary, 0, len(decks))}
	for _, deck := range decks {
		resp.Decks = append(resp.Decks, DeckSummary{
			ID:               deck.ID,
			Title:            deck.Title,
			Lang:             deck.Lang,
			Known:            deck.Known,
			Unique:           deck.Unique,
			Due:              deck.Due,
			IsPublic:         deck.IsPublic,
			Subscribed:       deck.Subscribed,
			ComprehensionPct: coveragePct(deck.CoveredTokens, deck.TotalTokens),
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

// coveragePct converts a covered/total token count into a display percentage
// rounded to one decimal, or nil for empty decks so the UI can render a dash
// instead of a misleading 0%.
func coveragePct(covered, total int) *float64 {
	if total <= 0 {
		return nil
	}
	pct := math.Round(float64(covered)/float64(total)*1000) / 10
	return &pct
}

// HandlePublicDecks lists every official deck the user does not already own.
// Each entry carries a "subscribed" flag so the UI can show
// "Add to studying list" vs "Remove" without an extra round-trip.
func (a *API) HandlePublicDecks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}

	decks, err := a.store.ListPublicDecksForUser(auth.UserID)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	resp := PublicDeckListResponse{Decks: make([]PublicDeckSummary, 0, len(decks))}
	for _, deck := range decks {
		resp.Decks = append(resp.Decks, PublicDeckSummary{
			ID:     deck.ID,
			Title:  deck.Title,
			Lang:   deck.Lang,
			Unique: deck.Unique,
			// Due not meaningful in the catalog - reviews are user-scoped and
			// the catalog row may not have any seeded cards yet.
			Due:        0,
			IsPublic:   true,
			IsOwner:    deck.IsOwner,
			Subscribed: deck.Subscribed,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

// tokenLemma is one (lemma, pos) candidate for a surface token.
type tokenLemma struct {
	Lemma string
	POS   string
}

// collectSurfaceForms returns the deduplicated set of non-empty surface forms
// across all tokens, used to batch-look-up homonym candidates from the dict.
func collectSurfaceForms(sentences []parsecore.SentenceResult) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, sent := range sentences {
		for _, token := range sent.Tokens {
			if token.POS == "PUNCT" || token.Form == "" {
				continue
			}
			lower := strings.ToLower(token.Form)
			if _, ok := seen[lower]; ok {
				continue
			}
			seen[lower] = struct{}{}
			out = append(out, token.Form)
		}
	}
	return out
}

// expandTokenLemmas resolves a parsed token to its selected (lemma, pos) pair.
// Dictionary alternatives are not expanded automatically: a raw surface can
// have many inflectional or dictionary candidates, and turning all of them
// into learner-facing words makes one token look like many unrelated words.
// The explicit Multiple possible meanings flow is the only route that adds a
// learner-selected alternate sense. PUNCT tokens and empty lemmas are dropped
// so callers do not write occurrence rows for them.
func expandTokenLemmas(token parsecore.TokenResult, _ map[string][]store.FormResolution) []tokenLemma {
	if token.POS == "PUNCT" {
		return nil
	}
	parserPick, hasParserPick := parserTokenLemma(token)
	if hasParserPick {
		return []tokenLemma{parserPick}
	}
	return nil
}

func parserTokenLemma(token parsecore.TokenResult) (tokenLemma, bool) {
	lemma := token.Lemma
	if lemma == "" {
		lemma = strings.ToLower(token.Form)
	}
	if lemma == "" || token.POS == "" {
		return tokenLemma{}, false
	}
	return tokenLemma{Lemma: lemma, POS: token.POS}, true
}

func (a *API) filterLowValueDictAlternatives(dict map[string][]store.FormResolution, lang string) (map[string][]store.FormResolution, map[store.LemmaKey]string, map[store.LemmaKey]struct{}) {
	keys := dictCandidateLemmaKeys(dict)
	if len(keys) == 0 {
		return dict, nil, nil
	}
	checkedKeys := lemmaKeySet(keys)
	glosses := a.store.BatchLookupGlosses(keys, lang)
	if len(glosses) == 0 {
		return dict, glosses, checkedKeys
	}
	return filterLowValueAlternatives(dict, glosses), glosses, checkedKeys
}

func dictCandidateLemmaKeys(dict map[string][]store.FormResolution) []store.LemmaKey {
	seen := map[store.LemmaKey]struct{}{}
	keys := make([]store.LemmaKey, 0)
	for _, candidates := range dict {
		for _, c := range candidates {
			if c.Lemma == "" || c.POS == "" {
				continue
			}
			k := store.LemmaKey{Lemma: c.Lemma, POS: c.POS}
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	return keys
}

func lemmaKeySet(keys []store.LemmaKey) map[store.LemmaKey]struct{} {
	out := make(map[store.LemmaKey]struct{}, len(keys))
	for _, k := range keys {
		out[k] = struct{}{}
	}
	return out
}

// filterLowValueAlternatives keeps real ambiguity, but suppresses learner-facing
// clutter: empty-gloss alternatives, and inflected-form glosses when a lexical
// gloss for the same surface is available.
func filterLowValueAlternatives(dict map[string][]store.FormResolution, glosses map[store.LemmaKey]string) map[string][]store.FormResolution {
	out := make(map[string][]store.FormResolution, len(dict))
	for form, candidates := range dict {
		hasGlossedCandidate := false
		hasLexicalCandidate := false
		hasEnglishGlossCandidate := false
		hasNonXEnglishCandidate := false
		hasLowercaseUsefulCandidate := false
		for _, c := range candidates {
			gloss := glosses[store.LemmaKey{Lemma: c.Lemma, POS: c.POS}]
			if gloss != "" {
				hasGlossedCandidate = true
				if !isDefinitionFallbackGloss(gloss) {
					hasEnglishGlossCandidate = true
					if c.POS != "X" {
						hasNonXEnglishCandidate = true
					}
					if startsLower(c.Lemma) {
						hasLowercaseUsefulCandidate = true
					}
				}
				if !isInflectionalFormCandidate(form, c, gloss) {
					hasLexicalCandidate = true
				}
			}
		}
		if !hasGlossedCandidate {
			out[form] = candidates
			continue
		}

		filtered := make([]store.FormResolution, 0, len(candidates))
		for _, c := range candidates {
			gloss := glosses[store.LemmaKey{Lemma: c.Lemma, POS: c.POS}]
			if gloss == "" {
				continue
			}
			if hasEnglishGlossCandidate && isDefinitionFallbackGloss(gloss) {
				continue
			}
			if hasNonXEnglishCandidate && c.POS == "X" {
				continue
			}
			if hasLowercaseUsefulCandidate && strings.EqualFold(strings.TrimSpace(form), strings.TrimSpace(c.Lemma)) && startsUpper(c.Lemma) {
				continue
			}
			if hasLexicalCandidate && isInflectionalFormCandidate(form, c, gloss) {
				continue
			}
			filtered = append(filtered, c)
		}
		if len(filtered) > 0 {
			out[form] = filtered
		}
	}
	return out
}

func isDefinitionFallbackGloss(gloss string) bool {
	return glossfallback.HasETPrefix(gloss)
}

func startsLower(s string) bool {
	for _, r := range s {
		return unicode.IsLower(r)
	}
	return false
}

func startsUpper(s string) bool {
	for _, r := range s {
		return unicode.IsUpper(r)
	}
	return false
}

func isInflectionalFormCandidate(form string, candidate store.FormResolution, gloss string) bool {
	if strings.TrimSpace(form) == "" || !strings.EqualFold(strings.TrimSpace(form), strings.TrimSpace(candidate.Lemma)) {
		return false
	}
	g := strings.ToLower(strings.TrimSpace(gloss))
	if strings.ContainsAny(g, ";,") {
		return false
	}
	before, target, ok := strings.Cut(g, " of ")
	if !ok {
		return false
	}
	target = strings.Trim(strings.TrimSpace(target), ".")
	if target == "" || strings.Contains(target, " ") {
		return false
	}
	before = strings.NewReplacer("-", " ", "/", " ").Replace(before)
	parts := strings.Fields(before)
	if len(parts) == 0 {
		return false
	}
	hasMorphTerm := false
	allowed := map[string]struct{}{
		"abessive":    {},
		"ablative":    {},
		"active":      {},
		"adessive":    {},
		"allative":    {},
		"comparative": {},
		"comitative":  {},
		"conditional": {},
		"connegative": {},
		"degree":      {},
		"elative":     {},
		"essive":      {},
		"first":       {},
		"form":        {},
		"genitive":    {},
		"gerund":      {},
		"illative":    {},
		"imperative":  {},
		"indicative":  {},
		"inessive":    {},
		"infinitive":  {},
		"inflected":   {},
		"inflection":  {},
		"nominative":  {},
		"participle":  {},
		"partitive":   {},
		"passive":     {},
		"past":        {},
		"person":      {},
		"plural":      {},
		"potential":   {},
		"present":     {},
		"second":      {},
		"singular":    {},
		"superlative": {},
		"terminative": {},
		"third":       {},
		"translative": {},
	}
	for _, part := range parts {
		if _, ok := allowed[part]; !ok {
			return false
		}
		if part != "form" {
			hasMorphTerm = true
		}
	}
	if hasMorphTerm {
		return true
	}
	return len(parts) == 1 && parts[0] == "form"
}

func mergeGlosses(dst, src map[store.LemmaKey]string) map[store.LemmaKey]string {
	if len(dst) == 0 {
		dst = make(map[store.LemmaKey]string, len(src))
	}
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func hasCheckedLemmaKey(checked map[store.LemmaKey]struct{}, key store.LemmaKey) bool {
	if checked == nil {
		return false
	}
	_, ok := checked[key]
	return ok
}

// expandParsedWords reapplies the parser-selected-token rule used by
// handleCreateDeck, producing one WordEntry per parsed token lemma. The result
// mirrors the deck's default (lemma, pos) shape, so the import overview and a
// subsequently saved deck agree on the unique-lemma count.
//
// For (lemma, pos) entries the parser also picked, GrammarLabel,
// ExampleSentence, and Gloss are inherited from the parser's WordEntry. For
// ExampleSentence and Gloss are derived from the first matching token's
// sentence and a dictionary lookup when the parser did not provide a gloss.
func (a *API) expandParsedWords(parsed *parsecore.ParseResult, dict map[string][]store.FormResolution, glosses map[store.LemmaKey]string, checkedGlossKeys map[store.LemmaKey]struct{}) []parsecore.WordEntry {
	return a.expandSentencesToWords(parsed.Sentences, parsed.Words, parsed.Lang, dict, glosses, checkedGlossKeys, false)
}

// expandSentencesToWords is the sentence-scoped core of expandParsedWords.
// It runs over an arbitrary sentence slice (whole book or one chapter) so each
// view preserves the same parser-selected (lemma, pos) pairs. parserWords is
// consulted for grammar labels, feats, and example sentences when the parser
// already produced an entry for that key.
func (a *API) expandSentencesToWords(sentences []parsecore.SentenceResult, parserWords []parsecore.WordEntry, lang string, dict map[string][]store.FormResolution, glosses map[store.LemmaKey]string, checkedGlossKeys map[store.LemmaKey]struct{}, byForm bool) []parsecore.WordEntry {
	type aggKey struct {
		surface string
		lemma   string
		pos     string
	}
	type aggEntry struct {
		forms       []string
		formSet     map[string]struct{}
		count       int
		exampleText string
	}
	agg := map[aggKey]*aggEntry{}

	for _, sent := range sentences {
		for _, token := range sent.Tokens {
			for _, exp := range expandTokenLemmas(token, dict) {
				key := aggKey{lemma: exp.Lemma, pos: exp.POS}
				// Anonymous analysis keeps its lemma rollup. Learner actions need
				// separate counts and examples for each normalized inflection.
				if byForm {
					key.surface = store.NormalizeCardSurface(token.Form)
				}
				e, ok := agg[key]
				if !ok {
					e = &aggEntry{formSet: map[string]struct{}{}, exampleText: sent.Text}
					agg[key] = e
				}
				e.count++
				if token.Form != "" {
					if _, dup := e.formSet[token.Form]; !dup {
						e.formSet[token.Form] = struct{}{}
						e.forms = append(e.forms, token.Form)
					}
				}
			}
		}
	}

	// Defensive: if we couldn't extract any tokens (e.g. a test fixture or a
	// degenerate parse with empty Sentences), fall back to whatever the parser
	// already produced rather than discarding it.
	if len(agg) == 0 {
		return parserWords
	}

	parserIndex := map[aggKey]*parsecore.WordEntry{}
	for i := range parserWords {
		k := aggKey{lemma: parserWords[i].Lemma, pos: parserWords[i].POS}
		parserIndex[k] = &parserWords[i]
	}

	missingGlossKeys := make([]store.LemmaKey, 0)
	for key := range agg {
		pe, ok := parserIndex[aggKey{lemma: key.lemma, pos: key.pos}]
		if !ok || pe.Gloss == "" {
			lookupKey := store.LemmaKey{Lemma: key.lemma, POS: key.pos}
			if !hasCheckedLemmaKey(checkedGlossKeys, lookupKey) {
				missingGlossKeys = append(missingGlossKeys, lookupKey)
			}
		}
	}
	if len(missingGlossKeys) > 0 {
		glosses = mergeGlosses(glosses, a.store.BatchLookupGlosses(missingGlossKeys, lang))
	}

	out := make([]parsecore.WordEntry, 0, len(agg))
	for key, e := range agg {
		// Forms: alphabetical, matching parsecore.enrichWords (sort.Strings)
		// and GetDeckDetails' GROUP_CONCAT-then-strings.Sort path. Without
		// this the API would hand example-highlighting and other consumers
		// a different ordering depending on which entry point produced it.
		sort.Strings(e.forms)
		entry := parsecore.WordEntry{
			Lemma:           key.lemma,
			POS:             key.pos,
			Forms:           e.forms,
			Count:           e.count,
			ExampleSentence: e.exampleText,
		}
		if pe, ok := parserIndex[aggKey{lemma: key.lemma, pos: key.pos}]; ok {
			entry.Gloss = pe.Gloss
			if hasSingleNormalizedForm(e.forms) && (!byForm || hasSingleNormalizedForm(pe.Forms)) {
				entry.GrammarLabel = pe.GrammarLabel
				entry.Feats = pe.Feats
			}
			if !byForm && pe.ExampleSentence != "" {
				entry.ExampleSentence = pe.ExampleSentence
			}
		}
		if entry.Gloss == "" {
			if g, ok := glosses[store.LemmaKey{Lemma: key.lemma, POS: key.pos}]; ok {
				entry.Gloss = g
			}
		}
		out = append(out, entry)
	}

	// Match parsecore.enrichWords / GetDeckDetails ordering: count desc, then
	// lemma asc. Map iteration above is non-deterministic, so without this
	// step the API contract for parsed.Words would silently drift.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Lemma != out[j].Lemma {
			return out[i].Lemma < out[j].Lemma
		}
		if out[i].POS == out[j].POS && len(out[i].Forms) > 0 && len(out[j].Forms) > 0 {
			return out[i].Forms[0] < out[j].Forms[0]
		}
		return out[i].POS < out[j].POS
	})
	return out
}

func hasSingleNormalizedForm(forms []string) bool {
	seen := map[string]struct{}{}
	for _, form := range forms {
		normalized := strings.ToLower(strings.TrimSpace(form))
		if normalized == "" {
			continue
		}
		seen[normalized] = struct{}{}
		if len(seen) > 1 {
			return false
		}
	}
	return len(seen) == 1
}

// Bind retries to the signed-in learner and the decoded payload. A stale
// tab must not turn a retry into a fresh write on a different account.
func writeKey(w http.ResponseWriter, r *http.Request, auth *AuthContext, body any) (store.WriteKey, bool) {
	if owner := r.Header.Get("X-Learner-ID"); owner != "" && owner != strconv.FormatInt(auth.UserID, 10) {
		http.Error(w, "Sign-in changed. Reload before saving.", http.StatusConflict)
		return store.WriteKey{}, false
	}
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return store.WriteKey{}, true
	}
	if len(key) > 64 {
		http.Error(w, "Invalid request key", http.StatusBadRequest)
		return store.WriteKey{}, false
	}
	data, err := json.Marshal(body)
	if err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return store.WriteKey{}, false
	}
	return store.WriteKey{Key: key, Digest: sha256.Sum256(data)}, true
}

func writeSaveError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrWriteConflict) {
		http.Error(w, "This action was already saved. Reload to see the current state.", http.StatusConflict)
		return
	}
	http.Error(w, "Database error", http.StatusInternalServerError)
}

func (a *API) handleCreateDeck(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	w, done := a.slowLines.allow(w, r, auth)
	defer done()
	var req CreateDeckRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}

	if req.Lang != "FI" && req.Lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}

	if len(req.Text) == 0 {
		http.Error(w, "Text is required", http.StatusBadRequest)
		return
	}

	if req.IsPublic && !auth.IsAdmin {
		http.Error(w, "Admin access required to publish official decks", http.StatusForbidden)
		return
	}

	key, ok := writeKey(w, r, auth, req)
	if !ok {
		return
	}
	if id, err := a.store.PreviousDeckSave(auth.UserID, key); err != nil {
		writeSaveError(w, err)
		return
	} else if id != 0 {
		writeJSON(w, http.StatusOK, CreateDeckResponse{DeckID: id})
		return
	}

	// The save modal prefills a suggested title client-side, but a blank
	// title must still produce a good deck name - e.g. a scripted API caller,
	// or a user who clears the field. Derive the same way History derives its
	// display titles so raw pastes look as good as a deliberately-named deck.
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = store.DeriveTitle(req.Text, req.Lang)
	}

	// Deck creation always runs signed-in (requireAuth on this route), so it
	// draws from the full parser pool rather than the smaller anonymous share.
	release, ok := a.parserLimiter.forBody(r.ContentLength).acquire(r.Context(), false)
	if !ok {
		writeServiceUnavailable(w, "Parser is at capacity. Please retry shortly.")
		return
	}
	defer release()

	parsed, err := a.analyze(a.store, req.Lang, req.Text, "custom")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Deck ingest keeps one parser-selected lemma per source token. Dictionary
	// alternatives are offered only through SelectedSenses, after the learner
	// explicitly chooses a meaning; they must never silently create extra cards.
	uniqueForms := collectSurfaceForms(parsed.Sentences)
	dictCandidates := a.store.BatchLookupAllForms(uniqueForms, req.Lang, "custom")
	dictCandidates, _, _ = a.filterLowValueDictAlternatives(dictCandidates, req.Lang)

	sentences := make([]store.DeckSentenceInput, 0, len(parsed.Sentences))
	for _, sent := range parsed.Sentences {
		sentence := store.DeckSentenceInput{Text: sent.Text}
		for tokenIx, token := range sent.Tokens {
			for _, exp := range expandTokenLemmas(token, dictCandidates) {
				sentence.Tokens = append(sentence.Tokens, store.DeckTokenInput{
					TokenIx: tokenIx,
					Form:    token.Form,
					Lemma:   exp.Lemma,
					POS:     exp.POS,
				})
			}
		}
		if len(sentence.Tokens) == 0 && sentence.Text == "" {
			continue
		}
		sentences = append(sentences, sentence)
	}

	// Explicit "Study this meaning" selections from the Multiple-possible-meanings
	// flow: inject the chosen senses that dict-only expansion dropped. This is the
	// one deliberate bypass of PR #269's low-value filter (see SelectedSense), and
	// it is narrow - only senses the learner explicitly picked AND that the
	// server-side ambiguity candidate set actually supports get a card.
	a.injectSelectedSenses(sentences, req.Lang, req.SelectedSenses)

	deckID, err := a.store.SaveParsedDeck(auth.UserID, title, req.IsPublic, sentences, store.ParseSession{
		Lang: req.Lang, Parser: parsed.Parser, SourceText: req.Text, TotalTokens: parsed.TotalTokens, UniqueWords: len(parsed.Words),
	}, key)
	if err != nil {
		writeSaveError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, CreateDeckResponse{DeckID: deckID})
}

// injectSelectedSenses mutates sentences in place, adding a DeckTokenInput for
// each learner-selected sense on every token whose surface matches - but only
// for senses the server-side ambiguity candidate set actually supports, and only
// where that (lemma, pos) is not already emitted for the token. This is the
// deliberate, explicit path for adding an alternate homograph sense to a deck.
func (a *API) injectSelectedSenses(sentences []store.DeckSentenceInput, lang string, selected []SelectedSense) {
	if len(selected) == 0 {
		return
	}
	// Group requested senses by normalized surface and validate against the
	// real candidate set so a crafted payload can't inject an unsupported
	// (lemma, pos).
	surfaces := make([]string, 0, len(selected))
	for _, s := range selected {
		if s.Surface != "" {
			surfaces = append(surfaces, s.Surface)
		}
	}
	candidates, err := a.store.SurfaceCandidates(surfaces, lang)
	if err != nil {
		log.Printf("api: injectSelectedSenses SurfaceCandidates(%s): %v", lang, err)
		return
	}
	// validated[surface][lemma\x00pos] = true for supported selections.
	validated := map[string]map[string]struct{}{}
	for _, s := range selected {
		cands, ok := candidates[s.Surface]
		if !ok {
			continue
		}
		for _, c := range cands {
			if c.Lemma == s.Lemma && c.POS == s.POS {
				if validated[s.Surface] == nil {
					validated[s.Surface] = map[string]struct{}{}
				}
				validated[s.Surface][s.Lemma+"\x00"+s.POS] = struct{}{}
			}
		}
	}
	if len(validated) == 0 {
		return
	}

	for si := range sentences {
		sent := &sentences[si]
		// Index existing (tokenIx, lemma, pos) so we never double-emit a card.
		existing := map[string]struct{}{}
		for _, tok := range sent.Tokens {
			existing[deckTokenKey(tok.TokenIx, tok.Lemma, tok.POS)] = struct{}{}
		}
		// The occurrence tokens carry a Form and a TokenIx; find each token's
		// surface by TokenIx from the tokens already emitted for it.
		formByTokenIx := map[int]string{}
		for _, tok := range sent.Tokens {
			if tok.Form != "" {
				formByTokenIx[tok.TokenIx] = tok.Form
			}
		}
		for tokenIx, form := range formByTokenIx {
			senses, ok := validated[form]
			if !ok {
				continue
			}
			for key := range senses {
				parts := strings.SplitN(key, "\x00", 2)
				lemma, pos := parts[0], parts[1]
				if _, dup := existing[deckTokenKey(tokenIx, lemma, pos)]; dup {
					continue
				}
				sent.Tokens = append(sent.Tokens, store.DeckTokenInput{
					TokenIx: tokenIx,
					Form:    form,
					Lemma:   lemma,
					POS:     pos,
				})
				existing[deckTokenKey(tokenIx, lemma, pos)] = struct{}{}
			}
		}
	}
}

func deckTokenKey(tokenIx int, lemma, pos string) string {
	return fmt.Sprintf("%d\x00%s\x00%s", tokenIx, lemma, pos)
}

func (a *API) HandleDeckByID(w http.ResponseWriter, r *http.Request) {
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, "/api/decks/")
	idStr := rest
	suffix := ""
	if slash := strings.Index(rest, "/"); slash >= 0 {
		idStr = rest[:slash]
		suffix = rest[slash:]
	}
	deckID, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || deckID <= 0 {
		http.Error(w, "Deck ID must be a positive integer", http.StatusBadRequest)
		return
	}

	if suffix == "/subscribe" {
		a.handleDeckSubscribe(w, r, auth, deckID)
		return
	}
	if suffix == "/comprehension" {
		a.handleDeckComprehension(w, r, auth, deckID)
		return
	}
	if suffix != "" {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}

	switch r.Method {
	case http.MethodGet:
		w, done := a.slowLines.allow(w, r, auth)
		defer done()
		a.handleGetDeck(w, r, auth, deckID)
	case http.MethodPatch:
		var req UpdateDeckRequest
		if !decodeJSONRequest(w, r, &req) {
			return
		}
		title := strings.TrimSpace(req.Title)
		if title == "" && req.IsPublic == nil {
			http.Error(w, "Title or is_public is required", http.StatusBadRequest)
			return
		}
		// Authorisation differs between fields: is_public is admin-only on
		// any deck (admins manage the catalog), title is owner-only. When
		// both are present we have to check BOTH up front; otherwise an
		// admin patching a deck they don't own could flip is_public, fail
		// the title update, and walk away thinking the request 404'd while
		// the visibility actually changed.
		if req.IsPublic != nil && !auth.IsAdmin {
			http.Error(w, "Admin access required to change deck visibility", http.StatusForbidden)
			return
		}
		if title != "" {
			owns, err := a.store.UserOwnsDeck(auth.UserID, deckID)
			if err != nil {
				http.Error(w, "Database error", http.StatusInternalServerError)
				return
			}
			if !owns {
				// Distinguish "deck doesn't exist" from "you're not the
				// owner" only when the visibility flag isn't also being
				// changed - otherwise we'd leak existence to a non-owner
				// admin.
				if req.IsPublic == nil {
					http.Error(w, "Deck not found", http.StatusNotFound)
				} else {
					http.Error(w, "Only the deck owner can rename it", http.StatusForbidden)
				}
				return
			}
		}
		if req.IsPublic != nil && title != "" {
			if err := a.store.UpdateDeckTitleAndPublic(auth.UserID, deckID, title, *req.IsPublic); err != nil {
				if err == sql.ErrNoRows {
					http.Error(w, "Deck not found", http.StatusNotFound)
					return
				}
				http.Error(w, "Database error", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		if req.IsPublic != nil {
			if err := a.store.SetDeckIsPublic(deckID, *req.IsPublic); err != nil {
				if err == sql.ErrNoRows {
					http.Error(w, "Deck not found", http.StatusNotFound)
					return
				}
				http.Error(w, "Database error", http.StatusInternalServerError)
				return
			}
		}
		if title != "" {
			if err := a.store.UpdateDeckTitle(auth.UserID, deckID, title); err != nil {
				if err == sql.ErrNoRows {
					http.Error(w, "Deck not found", http.StatusNotFound)
					return
				}
				http.Error(w, "Database error", http.StatusInternalServerError)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case http.MethodDelete:
		if err := a.store.DeleteDeck(auth.UserID, deckID); err != nil {
			if err == sql.ErrNoRows {
				http.Error(w, "Deck not found", http.StatusNotFound)
				return
			}
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

type DeckDetailResponse struct {
	ID          int64       `json:"id"`
	Title       string      `json:"title"`
	Lang        string      `json:"lang"`
	Parser      string      `json:"parser"`
	ParseID     *int64      `json:"parse_id,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
	TotalTokens int         `json:"total_tokens"`
	Words       []WordEntry `json:"words"`
	IsPublic    bool        `json:"is_public"`
	IsOwner     bool        `json:"is_owner"`
	Subscribed  bool        `json:"subscribed"`
}

func (a *API) handleGetDeck(w http.ResponseWriter, r *http.Request, auth *AuthContext, deckID int64) {
	details, err := a.store.GetDeckDetails(auth.UserID, deckID)
	if err != nil {
		if err == sql.ErrNoRows {
			http.Error(w, "Deck not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	isOwner := details.UserID == auth.UserID
	var subscribed bool
	if !isOwner && details.IsPublic {
		subscribed, err = a.store.UserSubscribedToDeck(auth.UserID, deckID)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
	}

	words := make([]WordEntry, 0, len(details.Lemmas))
	for _, item := range details.Lemmas {
		entry := WordEntry{
			Lemma:           item.Lemma,
			POS:             item.POS,
			Forms:           item.Forms,
			Count:           item.Count,
			Gloss:           item.Gloss,
			ExampleSentence: item.ExampleSentence,
		}
		if len(entry.Forms) == 0 {
			entry.Forms = []string{item.Lemma}
		}
		words = append(words, entry)
	}

	if err := applySurfaceStates(a.store, auth.UserID, details.Lang, words, nil); err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	writeJSONIfChanged(w, r, DeckDetailResponse{
		ID:          details.ID,
		Title:       details.Title,
		Lang:        details.Lang,
		Parser:      "custom",
		ParseID:     details.ParseSessionID,
		CreatedAt:   details.CreatedAt,
		TotalTokens: details.TotalTokens,
		Words:       words,
		IsPublic:    details.IsPublic,
		IsOwner:     isOwner,
		Subscribed:  subscribed,
	})
}

// handleDeckSubscribe handles POST/DELETE /api/decks/:id/subscribe. POST adds
// an official deck to the user's studying list and seeds cards for each
// (lemma, pos) the user has not already marked known/ignored. DELETE removes
// the subscription but leaves seeded cards in place - matching how deleting
// an owned deck preserves global learning state.
// handleDeckComprehension serves GET /api/decks/{id}/comprehension: the
// user's token-weighted coverage of the deck plus the top-10 uncovered
// lemmas ranked by marginal comprehension gain ("learn these next").
func (a *API) handleDeckComprehension(w http.ResponseWriter, r *http.Request, auth *AuthContext, deckID int64) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	stats, err := a.store.DeckComprehension(auth.UserID, deckID, 10)
	if err != nil {
		if err == sql.ErrNoRows {
			http.Error(w, "Deck not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	resp := DeckComprehensionResponse{
		TotalTokens: stats.TotalTokens,
		KnownTokens: stats.CoveredTokens,
		TopUnlocks:  make([]DeckUnlockEntry, 0, len(stats.TopUnlocks)),
	}
	if pct := coveragePct(stats.CoveredTokens, stats.TotalTokens); pct != nil {
		resp.CoveragePct = *pct
	}
	for _, unlock := range stats.TopUnlocks {
		entry := DeckUnlockEntry{
			Lemma:      unlock.Lemma,
			POS:        unlock.POS,
			TokenCount: unlock.TokenCount,
		}
		if pct := coveragePct(unlock.TokenCount, stats.TotalTokens); pct != nil {
			entry.GainPct = *pct
		}
		resp.TopUnlocks = append(resp.TopUnlocks, entry)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) handleDeckSubscribe(w http.ResponseWriter, r *http.Request, auth *AuthContext, deckID int64) {
	switch r.Method {
	case http.MethodPost:
		if err := a.store.SubscribeUserToPublicDeck(auth.UserID, deckID); err != nil {
			if err == sql.ErrNoRows {
				http.Error(w, "Official deck not found", http.StatusNotFound)
				return
			}
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case http.MethodDelete:
		if err := a.store.UnsubscribeUserFromPublicDeck(auth.UserID, deckID); err != nil {
			if err == sql.ErrNoRows {
				http.Error(w, "Subscription not found", http.StatusNotFound)
				return
			}
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *API) HandleKnownWords(w http.ResponseWriter, r *http.Request) {
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	// Large imports, Anki replacements and the list they load back can all
	// exceed a fixed transfer deadline. Deletion keeps the ordinary limits.
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodGet {
		var done func()
		w, done = a.slowLines.allow(w, r, auth)
		defer done()
	}
	switch r.Method {
	case http.MethodGet:
		a.handleKnownWordsList(w, r, auth)
	case http.MethodPost:
		a.handleKnownWordsImport(w, r, auth)
	case http.MethodPut:
		a.handleKnownWordsReplace(w, r, auth)
	case http.MethodDelete:
		a.handleKnownWordsDelete(w, r, auth)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *API) handleKnownWordsReplace(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	var req KnownWordsRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if req.Lang != "FI" && req.Lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}
	// Unlike POST, an empty words list is meaningful here - it means "clear
	// this language's vocabulary". We still require the field to be present
	// (decoded JSON), but len==0 is allowed.
	if req.Words == nil {
		http.Error(w, "Words list is required (use [] to clear)", http.StatusBadRequest)
		return
	}

	scope := req.Scope
	if scope == "" {
		scope = store.SourceAnki
	}
	if scope != "all" && scope != store.SourceAnki {
		http.Error(w, "scope must be 'anki' or 'all'", http.StatusBadRequest)
		return
	}

	added, removed, unresolved, err := a.store.ReplaceKnownWords(auth.UserID, req.Lang, req.Words, scope)
	if err != nil {
		if errors.Is(err, store.ErrKnownWordsReplaceNoResolvedWords) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, KnownWordsReplaceResponse{
		Added:      added,
		Removed:    removed,
		Unresolved: unresolved,
	})
}

func (a *API) handleKnownWordsImport(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	var req KnownWordsRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if req.Lang != "FI" && req.Lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}
	if len(req.Words) == 0 {
		http.Error(w, "Words are required", http.StatusBadRequest)
		return
	}

	source := req.Source
	if source == "" {
		source = store.SourceManual
	}
	if source != store.SourceManual && source != store.SourceAnki {
		http.Error(w, "source must be 'manual' or 'anki'", http.StatusBadRequest)
		return
	}

	imported, unresolved, err := a.store.ImportKnownWords(auth.UserID, req.Lang, req.Words, source)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	needsConfirm := 0
	for _, word := range imported {
		if word.Pending {
			needsConfirm++
		}
	}
	writeJSON(w, http.StatusOK, KnownWordsResponse{
		Imported:               imported,
		Unresolved:             unresolved,
		NeedsSenseConfirmation: needsConfirm,
	})
}

func (a *API) handleKnownWordsList(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	lang := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("lang")))
	if lang != "FI" && lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}

	knownWords, err := a.store.ListKnownWords(auth.UserID, lang)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, KnownWordsListResponse{KnownWords: knownWords})
}

func (a *API) handleKnownWordsDelete(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	q := r.URL.Query()
	lang := strings.ToUpper(strings.TrimSpace(q.Get("lang")))
	lemma := strings.TrimSpace(q.Get("lemma"))
	pos := strings.TrimSpace(q.Get("pos"))
	if lang != "FI" && lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}

	// Bulk path: `all=1` clears every known-word row for this (user, lang).
	// Requiring the explicit flag prevents the per-row delete from
	// accidentally wiping the language when the client forgets to set
	// lemma/pos.
	if q.Get("all") == "1" {
		if lemma != "" || pos != "" || q.Has("surface") {
			http.Error(w, "all=1 cannot be combined with lemma/pos/surface", http.StatusBadRequest)
			return
		}
		deleted, err := a.store.DeleteAllKnownWords(auth.UserID, lang)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "deleted": deleted})
		return
	}

	if lemma == "" || pos == "" {
		http.Error(w, "Lemma and POS are required", http.StatusBadRequest)
		return
	}

	var err error
	if q.Has("surface") {
		surface := strings.TrimSpace(q.Get("surface"))
		if surface == "" {
			http.Error(w, "Surface is required", http.StatusBadRequest)
			return
		}
		err = a.store.DeleteKnownSurface(auth.UserID, lang, surface, lemma, pos)
	} else {
		err = a.store.DeleteKnownWord(auth.UserID, lang, lemma, pos)
	}
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) HandleLemmaState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.requireAuth(a.handleLemmaState).ServeHTTP(w, r)
}

func (a *API) HandleLemmaStates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.requireAuth(a.handleLemmaStates).ServeHTTP(w, r)
}

func (a *API) handleLemmaState(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	var req LemmaStateRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}

	lang := strings.ToUpper(strings.TrimSpace(req.Lang))
	lemma := strings.TrimSpace(req.Lemma)
	pos := strings.ToUpper(strings.TrimSpace(req.POS))
	status := strings.ToLower(strings.TrimSpace(req.Status))

	if lang != "FI" && lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}
	if lemma == "" || pos == "" {
		http.Error(w, "Lemma and POS are required", http.StatusBadRequest)
		return
	}

	surface := strings.TrimSpace(req.Surface)
	var err error
	switch status {
	case "known":
		if surface != "" {
			err = a.store.MarkSurfaceKnown(auth.UserID, lang, surface, lemma, pos)
		} else {
			err = a.store.MarkLemmaKnown(auth.UserID, lang, lemma, pos)
		}
	case "ignored":
		err = a.store.MarkLemmaIgnored(auth.UserID, lang, lemma, pos)
	case "", "neutral":
		if surface != "" {
			err = a.store.ClearSurfaceState(auth.UserID, lang, surface, lemma, pos)
		} else {
			err = a.store.ClearLemmaState(auth.UserID, lang, lemma, pos)
		}
		status = ""
	default:
		http.Error(w, "Status must be known, ignored, or empty", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, LemmaStateResponse{Surface: surface,
		Lang:   lang,
		Lemma:  lemma,
		POS:    pos,
		Status: status,
	})
}

func (a *API) handleLemmaStates(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	var req LemmaStateLookupRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}

	lang := strings.ToUpper(strings.TrimSpace(req.Lang))
	if lang != "FI" && lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}

	keys := make([]store.SurfaceKey, 0, len(req.Lemmas))
	seen := make(map[store.SurfaceKey]struct{}, len(req.Lemmas))
	for _, item := range req.Lemmas {
		lemma := strings.TrimSpace(item.Lemma)
		pos := strings.ToUpper(strings.TrimSpace(item.POS))
		if lemma == "" || pos == "" {
			continue
		}
		key := store.SurfaceKey{Surface: strings.TrimSpace(item.Surface), Lemma: lemma, POS: pos}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}

	states, err := a.store.BatchSurfaceStates(auth.UserID, lang, keys)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	resp := LemmaStateLookupResponse{States: make([]LemmaStateLookupItem, 0, len(states))}
	for _, key := range keys {
		status := states[key]
		if status == "" {
			continue
		}
		resp.States = append(resp.States, LemmaStateLookupItem{Surface: key.Surface,
			Lemma:  key.Lemma,
			POS:    key.POS,
			Status: status,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) HandleReviewNext(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}

	var deckID *int64
	deckIDStr := strings.TrimSpace(r.URL.Query().Get("deck_id"))
	if deckIDStr != "" {
		parsed, err := strconv.ParseInt(deckIDStr, 10, 64)
		if err != nil || parsed <= 0 {
			http.Error(w, "Deck ID must be a positive integer", http.StatusBadRequest)
			return
		}
		canStudy, err := a.store.UserCanStudyDeck(auth.UserID, parsed)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		if !canStudy {
			http.Error(w, "Deck not found", http.StatusNotFound)
			return
		}
		deckID = &parsed
	}

	lang := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("lang")))
	if lang != "" && !store.IsSupportedLanguage(lang) {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}

	card, err := a.store.GetNextReviewCard(auth.UserID, deckID, lang)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if card == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	reply := cardResponse(card)
	after, err := a.store.GetReviewCardAfter(auth.UserID, deckID, lang, card.CardID)
	if err != nil {
		// Without it the page only waits longer, so the learner still gets a card.
		log.Printf("api: GetReviewCardAfter(%d): %v", card.CardID, err)
	} else if after != nil {
		afterReply := cardResponse(after)
		reply.After = &afterReply
	}
	writeJSON(w, http.StatusOK, reply)
}

func cardResponse(card *store.ReviewCard) CardResponse {
	deckCounts := make([][]string, 0, len(card.DeckCounts))
	for _, pair := range card.DeckCounts {
		deckCounts = append(deckCounts, []string{pair[0], pair[1]})
	}

	examples := []CardExample{}
	if card.SentenceText != "" {
		examples = append(examples, CardExample{
			Text:       card.SentenceText,
			SourceDeck: card.SourceDeck,
		})
	}

	// Surface form is the card's primary identity. Front shows the sentence
	// context when available (with the surface as the highlight), otherwise the
	// surface itself; the lemma is a last-resort fallback.
	frontText := card.Surface
	if frontText == "" {
		frontText = card.Lemma
	}
	// Mode/front type only claim "sentence" when the card actually has a
	// source sentence. Starter decks (e.g. Top-1000) attach no occurrence
	// sentence, so those cards must render as plain word cards instead of a
	// "Sentence card" chip over an empty example area.
	mode := "word"
	frontType := "word"
	if card.SentenceText != "" {
		mode = "sentence"
		frontType = "sentence"
		frontText = card.SentenceText
	}

	return CardResponse{
		CardID:     strconv.FormatInt(card.CardID, 10),
		Mode:       mode,
		DeckCounts: deckCounts,
		Front: CardFront{
			Type:      frontType,
			Text:      frontText,
			Highlight: card.Surface,
		},
		Back: CardBack{
			Surface:       card.Surface,
			Lemma:         card.Lemma,
			POS:           card.POS,
			Lang:          card.Lang,
			Meaning:       card.Gloss,
			Grammar:       "",
			HomographNote: card.HomographNote,
			Examples:      examples,
		},
	}
}

func (a *API) HandleReviewAnswer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	var req ReviewAnswerRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if req.CardID <= 0 {
		http.Error(w, "Card ID must be a positive integer", http.StatusBadRequest)
		return
	}
	switch req.Rating {
	case "again", "hard", "good", "easy":
	default:
		http.Error(w, "Rating must be again, hard, good, or easy", http.StatusBadRequest)
		return
	}
	key, ok := writeKey(w, r, auth, req)
	if !ok {
		return
	}
	if err := a.store.RecordReviewAnswerOnce(auth.UserID, req.CardID, req.Rating, key); err != nil {
		if err == sql.ErrNoRows {
			http.Error(w, "Card not found", http.StatusNotFound)
			return
		}
		writeSaveError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) HandleCardIgnore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	var req ReviewCardMutationRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if req.CardID <= 0 {
		http.Error(w, "Card ID must be a positive integer", http.StatusBadRequest)
		return
	}
	if err := a.store.MarkCardIgnored(auth.UserID, req.CardID); err != nil {
		if err == sql.ErrNoRows {
			http.Error(w, "Card not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) HandleCardKnown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if auth == nil {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}
	if !allowStateChangingRequest(w, r) {
		return
	}

	var req ReviewCardMutationRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if req.CardID <= 0 {
		http.Error(w, "Card ID must be a positive integer", http.StatusBadRequest)
		return
	}
	if err := a.store.MarkCardKnown(auth.UserID, req.CardID); err != nil {
		if err == sql.ErrNoRows {
			http.Error(w, "Card not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type ParseRequest struct {
	Lang     string                   `json:"lang"`
	Text     string                   `json:"text,omitempty"`
	Parser   string                   `json:"parser"` // parser name; defaults to "basic"
	Chapters []parsecore.ChapterInput `json:"chapters,omitempty"`
}

type WordEntry = parsecore.WordEntry

// ChapterResponse mirrors parsecore.ChapterResult but is keyed off the API's
// WordEntry alias so the wire shape stays stable if WordEntry diverges later.
// LearningState is populated from the authenticated user's per-lemma state so
// the client doesn't have to do a second round of state lookups per chapter.
type ChapterResponse = parsecore.ChapterResult

type ParseResponse struct {
	Lang            string               `json:"lang"`
	ParseID         *int64               `json:"parse_id,omitempty"`
	TotalTokens     int                  `json:"total_tokens"`
	ParseDurationMs float64              `json:"parse_duration_ms"`
	Stats           parsecore.ParseStats `json:"stats"`
	Words           []WordEntry          `json:"words"`
	// Chapters is only populated when the request was a chapters payload
	// (EPUB import flow). Each entry's Words list is independently usable -
	// the client can swap the displayed words to a chapter's Words without
	// another /api/parse round-trip.
	Chapters []ChapterResponse `json:"chapters,omitempty"`
	// AmbiguousSurfaces carries the "Multiple possible meanings" metadata for
	// surfaces that resolve to two or more supported senses. Signed-in only:
	// the actions it unlocks (know/study/flag) all require a learner, and the
	// anonymous demo stays lean and stateless (FEATURES.md "Anonymous Parser
	// Demo"). Nil/omitted for anonymous parses.
	AmbiguousSurfaces []AmbiguousSurface `json:"ambiguous_surfaces,omitempty"`
}

// AmbiguousSurface is one surface with multiple supported meanings, delivered
// inline with the parse (measured overhead ~200 bytes per ambiguous row,
// bounded by the ambiguity rate ~18-20% of unique surfaces - cheaper than a
// per-row lazy endpoint that would re-resolve the same candidates and add a
// round-trip per expansion). The chip attaches to any results row whose forms
// include Surface; expanding it shows Example plus the candidate list. Per
// PARSER_EVAL_METHODOLOGY.md §4 no ambiguity class yet qualifies for the single
// confident Meaning Check, so this is the only ambiguity branch shipped: the UI
// never presents one candidate as "the" intended sense.
type AmbiguousSurface struct {
	Known      []LemmaStateLookupItem     `json:"known,omitempty"`
	Surface    string                     `json:"surface"`
	Example    string                     `json:"example,omitempty"`
	Candidates []store.AmbiguityCandidate `json:"candidates"`
}

func (a *API) HandleParse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth, err := a.getCurrentUser(r)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if !a.rateLimits.allowParse(w, r, auth) {
		return
	}
	w, done := a.slowLines.allow(w, r, auth)
	defer done()

	var req ParseRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}

	if req.Lang != "FI" && req.Lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}

	// req.Parser is deliberately NOT validated here: parsecore.Analyze /
	// AnalyzeChapters check it against the parser registry, which is the single
	// source of truth for which parsers exist, and the error is mapped to 400
	// below. Duplicating the list in this handler would create exactly the kind
	// of second definition that drifts.

	hasText := len(req.Text) > 0
	hasChapters := len(req.Chapters) > 0
	if hasText == hasChapters {
		// Reject both empty and both populated - the latter is an ambiguous
		// payload that earlier code would have silently dropped one half of.
		if !hasText && !hasChapters {
			http.Error(w, "Text or chapters is required", http.StatusBadRequest)
		} else {
			http.Error(w, "Provide either text or chapters, not both", http.StatusBadRequest)
		}
		return
	}

	// Enforce the stricter anonymous text-size cap before any expensive parser
	// work. Signed-in requests skip this and remain bounded only by
	// parsecore.MaxTextChars (1,500,000). Runes are counted to match the
	// character semantics parsecore.Analyze validates against.
	if auth == nil {
		chars := utf8.RuneCountInString(req.Text)
		for _, ch := range req.Chapters {
			chars += utf8.RuneCountInString(ch.Text)
		}
		if chars > a.anonMaxChars {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":          fmt.Sprintf("Anonymous parsing is limited to %d characters. Sign up to parse longer texts.", a.anonMaxChars),
				"anon_max_chars": a.anonMaxChars,
				"chars":          chars,
			})
			return
		}
	}

	release, ok := a.parserLimiter.forBody(r.ContentLength).acquire(r.Context(), auth == nil)
	if !ok {
		writeServiceUnavailable(w, "Parser is at capacity. Please retry shortly.")
		return
	}
	defer release()

	// Stop as soon as the client leaves, so the slot goes to someone who is
	// still waiting. Safe here because this handler only reads.
	a = a.forRequest(r)

	var parsed *parsecore.ParseResult
	var parseErr error
	if hasChapters {
		parsed, parseErr = a.analyzeChapters(a.store, req.Lang, req.Chapters, req.Parser)
	} else {
		parsed, parseErr = a.analyze(a.store, req.Lang, req.Text, req.Parser)
	}
	if stopIfAbandoned(w, r) {
		return
	}
	if parseErr != nil {
		status := http.StatusInternalServerError
		switch parseErr.Error() {
		case "language must be FI or ET", "text is required", "chapters is required":
			status = http.StatusBadRequest
		default:
			if len(parseErr.Error()) >= 13 && parseErr.Error()[:13] == "text exceeds " {
				status = http.StatusBadRequest
			}
			if len(parseErr.Error()) >= 19 && parseErr.Error()[:19] == "unsupported parser " {
				status = http.StatusBadRequest
			}
		}
		http.Error(w, parseErr.Error(), status)
		return
	}

	// Keep the parse overview aligned with deck creation: one parser-selected
	// lemma per source token. Explicitly selected ambiguity senses are the only
	// deliberate exception when saving a deck. See expandSentencesToWords.
	uniqueForms := collectSurfaceForms(parsed.Sentences)
	dictCandidates := a.store.BatchLookupAllForms(uniqueForms, req.Lang, parsed.Parser)
	dictCandidates, dictGlosses, checkedGlossKeys := a.filterLowValueDictAlternatives(dictCandidates, req.Lang)
	if stopIfAbandoned(w, r) {
		return
	}
	parserWords := parsed.Words
	parserChapterWords := make([][]parsecore.WordEntry, len(parsed.Chapters))
	if hasChapters {
		for i := range parsed.Chapters {
			parserChapterWords[i] = parsed.Chapters[i].Words
		}
	}
	parsed.Words = a.expandSentencesToWords(parsed.Sentences, parserWords, parsed.Lang, dictCandidates, dictGlosses, checkedGlossKeys, auth != nil)

	// Per-chapter Words use the same parser-selected-token rule so switching to
	// a chapter view cannot surface a different (lemma, pos) set for the same
	// tokens. dictCandidates and the already-merged gloss map are reused.
	if hasChapters {
		for i := range parsed.Chapters {
			if stopIfAbandoned(w, r) {
				return
			}
			chSentences := chapterSentenceSubset(parsed.Sentences, i)
			parsed.Chapters[i].Words = a.expandSentencesToWords(chSentences, parserChapterWords[i], parsed.Lang, dictCandidates, dictGlosses, checkedGlossKeys, auth != nil)
			unique := map[store.LemmaKey]bool{}
			for _, word := range parsed.Chapters[i].Words {
				unique[store.LemmaKey{Lemma: word.Lemma, POS: word.POS}] = true
			}
			parsed.Chapters[i].LemmaCount = len(unique)
		}
	}

	// /api/parse no longer creates a parse_sessions row. Persistence is
	// deferred until the user does something durable with the parse - saves
	// it as a deck (handleCreateDeck creates the row) or submits feedback
	// (handleParseFeedback creates one lazily from inline source_text).
	// This matches the "return data, persist on save" model so a user who
	// inspects and walks away leaves nothing in parse_sessions.
	// Ambiguity metadata for the "Multiple possible meanings" flow is signed-in
	// only: its actions require a learner and the anonymous demo stays lean and
	// stateless. Computed after expansion so uniqueForms is already collected.
	var ambiguousSurfaces []AmbiguousSurface
	if auth != nil {
		ambiguousSurfaces = a.ambiguousSurfacesFor(uniqueForms, parsed.Lang, parsed.Sentences)
		if err := applySurfaceStates(a.store, auth.UserID, parsed.Lang, parsed.Words, ambiguousSurfaces); err != nil {
			log.Printf("api: word states: %v", err)
		}
		for i := range parsed.Chapters {
			if stopIfAbandoned(w, r) {
				return
			}
			if err := applySurfaceStates(a.store, auth.UserID, parsed.Lang, parsed.Chapters[i].Words, nil); err != nil {
				log.Printf("api: chapter states: %v", err)
			}
		}
	}

	// Must come last before the reply: a lookup cut short above leaves a
	// partial result, which must never be sent.
	if stopIfAbandoned(w, r) {
		return
	}
	defer a.parserLimiter.sending(release)()
	writeJSON(w, http.StatusOK, ParseResponse{
		Lang: parsed.Lang,
		// ParseID is intentionally nil - /api/parse no longer persists.
		TotalTokens:       parsed.TotalTokens,
		ParseDurationMs:   float64(parsed.ParseDurationNs) / 1e6,
		Stats:             parsed.Stats,
		Words:             parsed.Words,
		Chapters:          parsed.Chapters,
		AmbiguousSurfaces: ambiguousSurfaces,
	})
}

// ambiguousSurfacesFor resolves the ambiguity candidate set for the parse's
// unique surfaces and pairs each ambiguous surface with the first sentence it
// appears in (context for the meaning check). Sorted by surface for a stable
// wire order. Errors are logged and swallowed - ambiguity metadata is additive;
// a lookup failure must not drop the parse result the learner just spent compute
// on (as for other optional parse decorations).
func (a *API) ambiguousSurfacesFor(uniqueForms []string, lang string, sentences []parsecore.SentenceResult) []AmbiguousSurface {
	if len(uniqueForms) == 0 {
		return nil
	}
	candidates, err := a.store.SurfaceCandidates(uniqueForms, lang)
	if err != nil {
		log.Printf("api: SurfaceCandidates(%s): %v", lang, err)
		return nil
	}
	if len(candidates) == 0 {
		return nil
	}
	examples := firstExampleBySurface(sentences, candidates)
	out := make([]AmbiguousSurface, 0, len(candidates))
	for surface, cands := range candidates {
		out = append(out, AmbiguousSurface{
			Surface:    surface,
			Example:    examples[surface],
			Candidates: cands,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Surface < out[j].Surface })
	return out
}

// firstExampleBySurface finds, for each surface present in want, the text of the
// first sentence (document order) that contains a token with that surface form.
func firstExampleBySurface(sentences []parsecore.SentenceResult, want map[string][]store.AmbiguityCandidate) map[string]string {
	examples := make(map[string]string, len(want))
	for _, sent := range sentences {
		for _, tok := range sent.Tokens {
			if tok.Form == "" {
				continue
			}
			if _, ok := want[tok.Form]; !ok {
				continue
			}
			if _, seen := examples[tok.Form]; seen {
				continue
			}
			examples[tok.Form] = sent.Text
		}
		if len(examples) == len(want) {
			break
		}
	}
	return examples
}

// chapterSentenceSubset returns the sentences whose ChapterIdx matches idx.
// Sentences without a ChapterIdx (plain-text parses) are never included; the
// chapters branch always sets ChapterIdx in toParsedSentences.
func chapterSentenceSubset(sentences []parsecore.SentenceResult, idx int) []parsecore.SentenceResult {
	out := make([]parsecore.SentenceResult, 0, len(sentences))
	for _, sent := range sentences {
		if sent.ChapterIdx == nil {
			continue
		}
		if *sent.ChapterIdx != idx {
			continue
		}
		out = append(out, sent)
	}
	return out
}

// All forms in one learner row differ only in case. Also restore known
// alternatives, even when the parser selected a different meaning.
func applySurfaceStates(db *store.DB, userID int64, lang string, words []parsecore.WordEntry, ambiguities []AmbiguousSurface) error {
	keys := make([]store.SurfaceKey, 0, len(words))
	for _, word := range words {
		surface := word.Lemma
		if len(word.Forms) > 0 {
			surface = word.Forms[0]
		}
		keys = append(keys, store.SurfaceKey{Surface: surface, Lemma: word.Lemma, POS: word.POS})
	}
	for _, amb := range ambiguities {
		for _, c := range amb.Candidates {
			keys = append(keys, store.SurfaceKey{Surface: amb.Surface, Lemma: c.Lemma, POS: c.POS})
		}
	}
	states, err := db.BatchSurfaceStates(userID, lang, keys)
	if err != nil {
		return err
	}
	for i := range words {
		words[i].LearningState = states[keys[i]]
	}
	for i, amb := range ambiguities {
		for _, c := range amb.Candidates {
			key := store.SurfaceKey{Surface: amb.Surface, Lemma: c.Lemma, POS: c.POS}
			if states[key] == "known" {
				ambiguities[i].Known = append(ambiguities[i].Known, LemmaStateLookupItem{Surface: key.Surface, Lemma: key.Lemma, POS: key.POS, Status: "known"})
			}
		}
	}
	return nil
}

func (a *API) HandleParseSessions(w http.ResponseWriter, r *http.Request) {
	a.requireAuth(a.handleParseSessions).ServeHTTP(w, r)
}

// The tab's expected owner is a precondition, never authorization. If a
// different learner signed in while the confirmation was open, even a bulk
// delete must still refer to the displayed account. Older clients omit it.
func historyOwnerMatches(w http.ResponseWriter, r *http.Request, auth *AuthContext) bool {
	if owner := r.Header.Get("X-History-Owner"); owner != "" && owner != strconv.FormatInt(auth.UserID, 10) {
		http.Error(w, "Sign-in changed. Reload the page to see your history.", http.StatusConflict)
		return false
	}
	return true
}

func (a *API) handleParseSessions(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	if !historyOwnerMatches(w, r, auth) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		sessions, err := a.store.ListUserParseSessions(auth.UserID)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, ParseSessionsResponse{Sessions: sessions})
	case http.MethodDelete:
		deleted, err := a.store.DeleteUserParseSessions(auth.UserID)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, DeleteParseSessionsResponse{Deleted: deleted})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *API) HandleParseSessionByID(w http.ResponseWriter, r *http.Request) {
	a.requireAuth(a.handleParseSessionByID).ServeHTTP(w, r)
}

func (a *API) handleParseSessionByID(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	if !historyOwnerMatches(w, r, auth) {
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	idPart := strings.TrimPrefix(r.URL.Path, "/api/parse/sessions/")
	if idPart == "" || strings.Contains(idPart, "/") {
		http.Error(w, "Parse session not found", http.StatusNotFound)
		return
	}
	parseSessionID, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil || parseSessionID <= 0 {
		http.Error(w, "Parse session not found", http.StatusNotFound)
		return
	}
	if err := a.store.DeleteUserParseSession(auth.UserID, parseSessionID); err != nil {
		if err == sql.ErrNoRows {
			http.Error(w, "Parse session not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) HandleParseFeedback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.requireAuth(a.handleParseFeedback).ServeHTTP(w, r)
}

func (a *API) handleParseFeedback(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	if !a.rateLimits.allowFeedback(w, r, auth) {
		return
	}
	w, done := a.slowLines.allow(w, r, auth)
	defer done()
	var req ParseFeedbackRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	lang := strings.TrimSpace(req.Lang)
	parser := strings.TrimSpace(req.Parser)
	surface := strings.TrimSpace(req.Surface)
	originalLemma := strings.TrimSpace(req.OriginalLemma)
	originalPOS := strings.TrimSpace(req.OriginalPOS)
	originalGrammarLabel := strings.TrimSpace(req.OriginalGrammarLabel)
	proposedLemma := strings.TrimSpace(req.ProposedLemma)
	proposedPOS := strings.TrimSpace(req.ProposedPOS)
	proposedGrammarLabel := strings.TrimSpace(req.ProposedGrammarLabel)
	note := strings.TrimSpace(req.Note)

	if lang != "FI" && lang != "ET" {
		http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
		return
	}
	if parser == "" || surface == "" {
		http.Error(w, "Parser and surface are required", http.StatusBadRequest)
		return
	}
	// Validate against the parser registry before the value reaches the
	// correction_issues scope fingerprint. This endpoint never calls
	// parsecore.Analyze, so it was the one path where an arbitrary parser
	// string reached the database - opening a second issue row for an analysis
	// already tracked under the real parser name.
	if !parsecore.IsRegisteredParser(parser) {
		http.Error(w, fmt.Sprintf("unsupported parser %q", parser), http.StatusBadRequest)
		return
	}
	// Flag-only reports capture "this looks wrong, I don't know the fix" and
	// deliberately carry no proposed correction. A concrete correction still
	// requires both proposed lemma and POS.
	if req.FlagOnly {
		proposedLemma = ""
		proposedPOS = ""
		proposedGrammarLabel = ""
	} else if proposedLemma == "" || proposedPOS == "" {
		http.Error(w, "Proposed lemma and proposed POS are required unless flag_only is set", http.StatusBadRequest)
		return
	}
	if req.Occurrence < 0 {
		http.Error(w, "Occurrence must be non-negative", http.StatusBadRequest)
		return
	}

	// Resolve a parse_session to attribute this feedback against. Two
	// entry points:
	//   1. ParseID > 0: feedback from a deck-detail view, where the deck
	//      owns a real persisted session. Validate ownership + lang/parser.
	//   2. ParseID == 0: feedback from the Inspect view, where /api/parse
	//      no longer persists. Create a session lazily from the inline
	//      SourceText so admin triage still has context to review.
	var sessionID int64
	if req.ParseID > 0 {
		session, err := a.store.GetParseSession(req.ParseID)
		if err != nil {
			if err == sql.ErrNoRows {
				http.Error(w, "Parse session not found", http.StatusBadRequest)
				return
			}
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		if session.UserID == nil || *session.UserID != auth.UserID {
			http.Error(w, "Parse session does not belong to the current user", http.StatusForbidden)
			return
		}
		if session.Lang != lang || session.Parser != parser {
			http.Error(w, "Parse feedback language/parser do not match the parse session", http.StatusBadRequest)
			return
		}
		sessionID = session.ID
	} else {
		sourceText := strings.TrimSpace(req.SourceText)
		if sourceText == "" {
			http.Error(w, "source_text is required when parse_id is not provided", http.StatusBadRequest)
			return
		}
		id, err := a.store.CreateParseSession(&auth.UserID, lang, parser, req.SourceText, req.TotalTokens, req.UniqueLemmaCount)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		sessionID = id
	}

	feedbackID, err := a.store.CreateParseFeedback(store.ParseFeedback{
		ParseSessionID:       sessionID,
		UserID:               auth.UserID,
		Lang:                 lang,
		Parser:               parser,
		Surface:              surface,
		Occurrence:           req.Occurrence,
		OriginalLemma:        originalLemma,
		OriginalPOS:          originalPOS,
		OriginalGrammarLabel: originalGrammarLabel,
		ProposedLemma:        proposedLemma,
		ProposedPOS:          proposedPOS,
		ProposedGrammarLabel: proposedGrammarLabel,
		FlagOnly:             req.FlagOnly,
		Note:                 note,
	})
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, ParseFeedbackResponse{
		FeedbackID: feedbackID,
		Status:     "submitted",
	})
}

func (a *API) HandleAdminParseFeedback(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodPatch:
		a.requireAdmin(a.handleAdminParseFeedback).ServeHTTP(w, r)
		return
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
}

func (a *API) handleAdminParseFeedback(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	switch r.Method {
	case http.MethodGet:
		status := strings.TrimSpace(r.URL.Query().Get("status"))
		if !isValidParseFeedbackStatus(status, true) {
			http.Error(w, "Status must be submitted, accepted, rejected, or needs_follow_up", http.StatusBadRequest)
			return
		}
		flagOnly := strings.TrimSpace(r.URL.Query().Get("flag_only"))
		if flagOnly != "" && flagOnly != "true" && flagOnly != "false" {
			http.Error(w, "flag_only must be true or false", http.StatusBadRequest)
			return
		}
		feedback, err := a.store.ListParseFeedback(store.ParseFeedbackFilter{Status: status, FlagOnly: flagOnly})
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, ParseFeedbackListResponse{Feedback: feedback})
	case http.MethodPatch:
		feedbackIDStr := strings.TrimSpace(r.URL.Query().Get("id"))
		feedbackID, err := strconv.ParseInt(feedbackIDStr, 10, 64)
		if err != nil || feedbackID <= 0 {
			http.Error(w, "Feedback ID must be a positive integer", http.StatusBadRequest)
			return
		}
		var req ParseFeedbackReviewRequest
		if !decodeJSONRequest(w, r, &req) {
			return
		}
		if !isValidParseFeedbackStatus(req.Status, false) {
			http.Error(w, "Status must be accepted, rejected, or needs_follow_up", http.StatusBadRequest)
			return
		}
		// Optional admin-supplied correction (path b): converts a flag-only
		// report into a concrete parser-identity correction. Both lemma and
		// POS are required when either is present.
		var correction *store.ProposedCorrection
		propLemma := strings.TrimSpace(req.ProposedLemma)
		propPOS := strings.TrimSpace(req.ProposedPOS)
		if propLemma != "" || propPOS != "" {
			if propLemma == "" || propPOS == "" {
				http.Error(w, "Both proposed lemma and proposed POS are required to attach a correction", http.StatusBadRequest)
				return
			}
			correction = &store.ProposedCorrection{
				Lemma:        propLemma,
				POS:          propPOS,
				GrammarLabel: strings.TrimSpace(req.ProposedGrammarLabel),
			}
		}
		// Taking back an acceptance is a different operation from reviewing a
		// submitted report, because the acceptance wrote a custom_overrides
		// lexical row that a status change alone would leave in the
		// dictionary. `retract: true` routes to the store helper that restores
		// what the override displaced and then moves the status.
		//
		// Without this branch, the existing Reject / Follow up buttons simply
		// broke for accepted rows once ReviewParseFeedback started refusing
		// that transition: the admin got an opaque 500 and had no way at all
		// to undo an accidental acceptance through the UI.
		if req.Retract {
			if req.Status == store.FeedbackStatusAccepted {
				http.Error(w, "Retraction must land on rejected or needs_follow_up", http.StatusBadRequest)
				return
			}
			goldAffected, err := a.store.RetractParseFeedbackOverride(
				feedbackID, auth.UserID, req.Status, strings.TrimSpace(req.ReviewNote))
			if err != nil {
				a.writeParseFeedbackError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"status": req.Status,
				// Surfaced rather than silently handled: a gold candidate may
				// already have been exported into the frozen gold sets, where
				// removing it would move eval baselines. That is a maintainer
				// decision, not something a retraction should do on its own.
				"gold_candidate_needs_review": goldAffected,
			})
			return
		}

		if err := a.store.ReviewParseFeedback(feedbackID, auth.UserID, req.Status, strings.TrimSpace(req.ReviewNote), correction); err != nil {
			a.writeParseFeedbackError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": req.Status})
	}
}

// writeParseFeedbackError maps store errors from the admin review/retract paths
// onto HTTP statuses. Kept in one place so both paths answer the same way.
func (a *API) writeParseFeedbackError(w http.ResponseWriter, err error) {
	switch {
	case err == sql.ErrNoRows:
		http.Error(w, "Parse feedback not found", http.StatusNotFound)
	case errors.Is(err, store.ErrCorrectionOnNonFlagOnly):
		http.Error(w, err.Error(), http.StatusBadRequest)
	// Phase-4 eval gate: the override would contradict the frozen gold sets.
	// Nothing was applied; surface the reason so the admin can fix the gold
	// set first if the gold itself is wrong.
	case errors.Is(err, store.ErrOverrideConflictsWithGold):
		http.Error(w, err.Error(), http.StatusConflict)
	// 409, not 500: the request is well-formed but the row is not in a state
	// this action applies to. The message names what to do instead (retract).
	case errors.Is(err, store.ErrIllegalTransition), errors.Is(err, store.ErrInvalidState):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, store.ErrFeedbackNotAccepted):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, "Database error", http.StatusInternalServerError)
	}
}

// CorrectionIssueListResponse is the admin correction-issue ledger payload. It
// is served alongside the parse-feedback queue in the same combined admin UI
// (no separate Issues page for alpha).
type CorrectionIssueListResponse struct {
	Issues []store.CorrectionIssue `json:"issues"`
}

// CorrectionIssueActionRequest is the PATCH body for an admin issue action.
// Action is one of: "triage", "quarantine", "restore".
type CorrectionIssueActionRequest struct {
	Action string `json:"action"`
	// AlphaClass is required for "triage"; carried through so a single call can
	// triage-then-quarantine when the UI submits both.
	AlphaClass string `json:"alpha_class"`
	AdminNote  string `json:"admin_note"`
	// Reason is required for "quarantine".
	Reason string `json:"reason"`
	// FixNote is optional for "restore".
	FixNote string `json:"fix_note"`
}

func (a *API) HandleAdminCorrectionIssues(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodPatch:
		a.requireAdmin(a.handleAdminCorrectionIssues).ServeHTTP(w, r)
		return
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
}

func (a *API) handleAdminCorrectionIssues(w http.ResponseWriter, r *http.Request, auth *AuthContext) {
	switch r.Method {
	case http.MethodGet:
		status := strings.TrimSpace(r.URL.Query().Get("status"))
		if !isValidCorrectionIssueStatus(status, true) {
			http.Error(w, "Status must be open, quarantined, fixed, or reopened", http.StatusBadRequest)
			return
		}
		lang := strings.TrimSpace(r.URL.Query().Get("lang"))
		if lang != "" && lang != "FI" && lang != "ET" {
			http.Error(w, "Language must be FI or ET", http.StatusBadRequest)
			return
		}
		issues, err := a.store.ListCorrectionIssues(store.CorrectionIssueFilter{Status: status, Lang: lang})
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, CorrectionIssueListResponse{Issues: issues})
	case http.MethodPatch:
		issueIDStr := strings.TrimSpace(r.URL.Query().Get("id"))
		issueID, err := strconv.ParseInt(issueIDStr, 10, 64)
		if err != nil || issueID <= 0 {
			http.Error(w, "Issue ID must be a positive integer", http.StatusBadRequest)
			return
		}
		var req CorrectionIssueActionRequest
		if !decodeJSONRequest(w, r, &req) {
			return
		}
		switch strings.TrimSpace(req.Action) {
		case "triage":
			if !store.IsValidAlphaClass(strings.TrimSpace(req.AlphaClass)) {
				http.Error(w, "alpha_class must be parser_issue, bad_card_content, source_extraction_issue, or not_sure", http.StatusBadRequest)
				return
			}
			if err := a.store.TriageCorrectionIssue(issueID, req.AlphaClass, req.AdminNote); err != nil {
				a.writeCorrectionIssueError(w, err)
				return
			}
		case "quarantine":
			// The UI requires a class before enabling this action; enforce it
			// server-side too. Triage-in-the-same-call is supported so an admin
			// can classify and quarantine atomically - which now really is one
			// transaction in the store, rather than two sequential calls that
			// could half-apply.
			if strings.TrimSpace(req.AlphaClass) != "" && !store.IsValidAlphaClass(strings.TrimSpace(req.AlphaClass)) {
				http.Error(w, "alpha_class must be parser_issue, bad_card_content, source_extraction_issue, or not_sure", http.StatusBadRequest)
				return
			}
			if strings.TrimSpace(req.Reason) == "" {
				http.Error(w, "A reason is required to quarantine", http.StatusBadRequest)
				return
			}
			if err := a.store.TriageAndQuarantineCorrectionIssue(
				issueID, auth.UserID, req.AlphaClass, req.AdminNote, req.Reason,
			); err != nil {
				a.writeCorrectionIssueError(w, err)
				return
			}
		case "restore":
			if err := a.store.RestoreCorrectionIssue(issueID, auth.UserID, req.FixNote); err != nil {
				a.writeCorrectionIssueError(w, err)
				return
			}
		default:
			http.Error(w, "Action must be triage, quarantine, or restore", http.StatusBadRequest)
			return
		}
		issue, err := a.store.GetCorrectionIssue(issueID)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, issue)
	}
}

func (a *API) writeCorrectionIssueError(w http.ResponseWriter, err error) {
	switch {
	case err == sql.ErrNoRows:
		http.Error(w, "Correction issue not found", http.StatusNotFound)
	case errors.Is(err, store.ErrIssueNeedsClass):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, store.ErrQuarantineReasonRequired):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, store.ErrIllegalTransition), errors.Is(err, store.ErrInvalidState):
		// 409: the request is well-formed, but the issue is not in a state
		// this action applies to (e.g. "restore" on an already-fixed issue).
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, store.ErrIssueChangedConcurrently):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, "Database error", http.StatusInternalServerError)
	}
}

func isValidCorrectionIssueStatus(status string, allowEmpty bool) bool {
	switch status {
	case "":
		return allowEmpty
	case store.IssueStatusOpen, store.IssueStatusQuarantined, store.IssueStatusFixed, store.IssueStatusReopened:
		return true
	default:
		return false
	}
}

type AdminUser struct {
	ID      int64  `json:"id"`
	Email   string `json:"email"`
	IsAdmin bool   `json:"is_admin"`
}

type AdminUserListResponse struct {
	Users []AdminUser `json:"users"`
}

type AdminUserUpdateRequest struct {
	IsAdmin bool `json:"is_admin"`
}

func (a *API) HandleAdminUsers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodPatch:
		a.requireAdmin(a.handleAdminUsers).ServeHTTP(w, r)
		return
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
}

func (a *API) handleAdminUsers(w http.ResponseWriter, r *http.Request, authCtx *AuthContext) {
	switch r.Method {
	case http.MethodGet:
		users, err := a.store.ListUsers()
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		out := make([]AdminUser, len(users))
		for i, u := range users {
			out[i] = AdminUser{ID: u.ID, Email: u.Email, IsAdmin: u.IsAdmin}
		}
		writeJSON(w, http.StatusOK, AdminUserListResponse{Users: out})
	case http.MethodPatch:
		idStr := strings.TrimSpace(r.URL.Query().Get("id"))
		userID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || userID <= 0 {
			http.Error(w, "User ID must be a positive integer", http.StatusBadRequest)
			return
		}
		var req AdminUserUpdateRequest
		if !decodeJSONRequest(w, r, &req) {
			return
		}
		// Self-demotion guard: an admin cannot remove their own is_admin flag,
		// otherwise nothing prevents the last admin from locking everyone out.
		if userID == authCtx.UserID && !req.IsAdmin {
			http.Error(w, "You cannot remove your own admin access", http.StatusForbidden)
			return
		}
		if _, err := a.store.GetUserByID(userID); err != nil {
			if err == sql.ErrNoRows {
				http.Error(w, "User not found", http.StatusNotFound)
				return
			}
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		if err := a.store.SetUserAdmin(userID, req.IsAdmin); err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"is_admin": req.IsAdmin})
	}
}

func isValidParseFeedbackStatus(status string, allowEmpty bool) bool {
	switch status {
	case "":
		return allowEmpty
	case "submitted", "accepted", "rejected", "needs_follow_up":
		return true
	default:
		return false
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// writeJSONIfChanged answers 304 without a body when the page says it already
// holds exactly this reply. The reply is worked out first either way, so the
// page's copy is only used after checking who asks and what has changed.
//
// no-store, not "private, no-cache": the browser's own cache would leave the
// learner's text on the disk after sign-out. The page keeps its copy in memory.
func writeJSONIfChanged(w http.ResponseWriter, r *http.Request, payload any) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(payload); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}
	sum := sha256.Sum256(body.Bytes())
	hash := hex.EncodeToString(sum[:])
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", `W/"`+hash+`"`)
	// Look for the hash alone: a compressing proxy may rewrite the rest of the tag.
	if strings.Contains(r.Header.Get("If-None-Match"), hash) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body.Bytes())
}

func decodeJSONRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

// HandleHealth is the deployment liveness/readiness probe: 200 with a JSON
// body when the process is up and the database answers a trivial query, 503
// otherwise. Unauthenticated by design - it must never expose data beyond
// up/down, because uptime monitors hit it anonymously.
func (a *API) HandleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := a.store.Healthcheck(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "degraded"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) SetupRoutes(mux *http.ServeMux) {
	// Ops
	mux.HandleFunc("/api/health", a.HandleHealth)

	// Auth routes
	mux.HandleFunc("/api/auth/register", a.HandleRegister)
	mux.HandleFunc("/api/auth/login", a.HandleLogin)
	mux.HandleFunc("/api/auth/logout", a.HandleLogout)

	// Dashboard
	mux.HandleFunc("/api/me", a.HandleMe)
	mux.HandleFunc("/api/me/languages", a.HandleUserLanguages)

	// Parse (word list view)
	mux.HandleFunc("/api/parse", a.HandleParse)
	mux.HandleFunc("/api/parse/sessions", a.HandleParseSessions)
	mux.HandleFunc("/api/parse/sessions/", a.HandleParseSessionByID)
	mux.HandleFunc("/api/parse/feedback", a.HandleParseFeedback)
	mux.HandleFunc("/api/admin/parse-feedback", a.HandleAdminParseFeedback)
	mux.HandleFunc("/api/admin/correction-issues", a.HandleAdminCorrectionIssues)
	mux.HandleFunc("/api/admin/users", a.HandleAdminUsers)

	// Decks. net/http's ServeMux uses longest-prefix matching, not
	// registration order, so "/api/decks/public" (exact match) wins over
	// "/api/decks/" (subtree) regardless of which line goes first. Group
	// is just for readability.
	mux.HandleFunc("/api/decks", a.HandleDecks)
	mux.HandleFunc("/api/decks/public", a.HandlePublicDecks)
	mux.HandleFunc("/api/decks/", a.HandleDeckByID)

	// Curated Embedded Text catalog (signed-in cold start)
	mux.HandleFunc("/api/catalog", a.HandleCatalog)
	mux.HandleFunc("/api/catalog/", a.HandleCatalogText)

	// Anonymous landing demo texts - a fixed allowlist of embedded texts
	// exposed without auth to back the landing "or try →" demo chips.
	mux.HandleFunc("/api/demo/text/", a.HandleDemoText)

	// Import (file upload → plain text)
	mux.HandleFunc("/api/import/extract", a.HandleImportExtract)
	mux.HandleFunc("/api/known-words", a.HandleKnownWords)
	mux.HandleFunc("/api/lemma-state", a.HandleLemmaState)
	mux.HandleFunc("/api/lemma-states", a.HandleLemmaStates)

	// Review
	mux.HandleFunc("/api/review/next", a.HandleReviewNext)
	mux.HandleFunc("/api/review/answer", a.HandleReviewAnswer)
	mux.HandleFunc("/api/card/ignore", a.HandleCardIgnore)
	mux.HandleFunc("/api/card/known", a.HandleCardKnown)
}
