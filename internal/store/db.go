package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"

	lemmatizer "finnestdb/pkg/lemmatizer-fi-et"
)

// SQLite's built-in lower() only handles ASCII. Install the same normalizer
// used at card creation on every connection, under its own name so unrelated
// expressions and indexes (e.g. lower(email)) keep their original semantics.
var storeDriver = &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
	return c.RegisterFunc("normalize_surface", func(value any) any {
		// In outer joins, preserve SQL NULL for decks with no occurrence.
		surface, ok := value.(string)
		if !ok {
			return nil
		}
		return NormalizeCardSurface(surface)
	}, true)
}}

func init() {
	sql.Register("finnest-sqlite3", lockLogDriver{})
}

type DB struct {
	db *sql.DB

	// FST lemmatizer is loaded lazily on first FI BatchLookupForms call.
	// Tests that don't touch FI form lookups don't pay the disk-read +
	// JSON-parse cost.
	lemOnce sync.Once
	lem     *lemmatizer.Lemmatizer

	// Set only on the per-request view ForRequest returns.
	root *DB
	ctx  context.Context
}

const DefaultParseSourceRetentionDays = 30
const (
	SourceCustomOverrides         = "custom_overrides"
	CustomOverridesSourcePriority = 1000

	// GoldPromotionThreshold is how many distinct users must independently
	// submit (and have accepted) the same correction before it becomes a
	// gold-case candidate. One user's typo must not become a permanent
	// eval case; three independent accepted reports is strong signal.
	GoldPromotionThreshold = 3

	// goldConflictMinCases is how many gold token occurrences must back a
	// surface before a disagreeing override is refused. A single gold
	// occurrence can itself be context-specific; two or more independent
	// occurrences that all disagree with the proposal mean the override
	// would regress the frozen eval.
	goldConflictMinCases = 2
)

// ErrOverrideConflictsWithGold is returned when accepting a parse-feedback
// correction would contradict the frozen gold evaluation sets (correction-loop
// Phase 4). The acceptance is rolled back entirely; the admin sees the
// conflict and can fix the gold set first if the gold itself is wrong.
var ErrOverrideConflictsWithGold = errors.New("accepted correction contradicts the frozen gold sets; refusing to apply the override")

// fstLemmatizer returns the (lazy-loaded) FST lemmatizer, or nil if
// loading failed (e.g. no tables under localdata/lemmatizer-fi-et/tables/
// on a fresh clone without scripts/setup-local.sh). Callers must
// tolerate a nil result and fall back to the SQLite-only resolution
// chain. Both FI and ET share one loaded instance - the per-language
// analysis maps are read-only after lemmatizer.New() returns.
func (d *DB) fstLemmatizer() *lemmatizer.Lemmatizer {
	if d.root != nil {
		return d.root.fstLemmatizer()
	}
	d.lemOnce.Do(func() {
		l, err := lemmatizer.New()
		if err != nil {
			log.Printf("store: lemmatizer init failed (FST analyzers disabled): %v", err)
			return
		}
		d.lem = l
	})
	return d.lem
}

type User struct {
	ID            int64
	Email         string
	EmailVerified bool
	IsAdmin       bool
	PasswordHash  string
	Settings      map[string]interface{}
}

// Session represents a server-side session record. The cookie holds the raw
// token; the database stores HashToken(token) only.
type Session struct {
	UserID    int64
	TokenHash string
	CreatedAt time.Time
	ExpiresAt time.Time
}

type Deck struct {
	ID        int64
	UserID    int64
	Title     string
	Lang      string
	IsPublic  bool
	CreatedAt time.Time
}

type DeckStats struct {
	Deck
	Known  int
	Unique int
	// Due counts only introduced cards (review history or introduced_at set)
	// that are due now. Never-introduced cards are NEW, not due - see
	// CountDueCards.
	Due        int
	Subscribed bool
	// Token-weighted coverage: distinct content-token positions in the deck,
	// and how many of those are covered by the user's known/ignored lemmas.
	TotalTokens   int
	CoveredTokens int
}

// DeckComprehensionStats is the token-mass coverage summary for one deck as
// seen by one user.
type DeckComprehensionStats struct {
	Lang          string
	TotalTokens   int
	CoveredTokens int
	TopUnlocks    []LemmaTokenCount
}

// LemmaTokenCount ranks a candidate lemma by how many token positions it
// accounts for.
type LemmaTokenCount struct {
	Lemma      string
	POS        string
	TokenCount int
}

type Sentence struct {
	ID     int64
	DeckID int64
	Text   string
	Lang   string
}

type Card struct {
	ID      int64
	UserID  int64
	Lang    string
	Surface string
	Lemma   string
	POS     string
	MWEID   *int64
}

type ReviewCard struct {
	CardID       int64
	Lang         string
	Surface      string
	Lemma        string
	POS          string
	Gloss        string
	SentenceText string
	SourceDeck   string
	// HomographNote is set when another of the user's cards shares this card's
	// surface form under a different (lemma, pos) sense - the review UI shows a
	// "same spelling, different word" contrast note. Empty otherwise.
	HomographNote string
	DeckCounts    [][2]string
}

// NormalizeCardSurface returns the normalized surface form used as a review
// card's identity axis: trimmed and lower-cased. An empty surface (e.g. an MWE
// card, or a lemma with no recorded occurrence surface) is left empty so
// callers can apply their own fallback (typically the lemma).
func NormalizeCardSurface(surface string) string {
	return strings.ToLower(strings.TrimSpace(surface))
}

type ReviewSchedule struct {
	Streak int `json:"streak"`
	Step   int `json:"step"`
}

type DeckSentenceInput struct {
	Text   string
	Tokens []DeckTokenInput
}

type DeckTokenInput struct {
	TokenIx int
	// Form is the surface form of the token as it appeared in the source
	// text (e.g. "Eestit" for lemma "Eesti"). Stored on the occurrence row's
	// `surface` column so the deck detail view can highlight real inflections.
	Form  string
	Lemma string
	POS   string
}

type KnownLemma struct {
	Lemma string `json:"lemma"`
	POS   string `json:"pos"`
	Lang  string `json:"lang"`
}

type LemmaState struct {
	Lemma  string
	POS    string
	Status string
}

type ParseSession struct {
	ID          int64     `json:"id"`
	UserID      *int64    `json:"user_id,omitempty"`
	Lang        string    `json:"lang"`
	Parser      string    `json:"parser"`
	SourceText  string    `json:"source_text"`
	TotalTokens int       `json:"total_tokens"`
	UniqueWords int       `json:"unique_words"`
	CreatedAt   time.Time `json:"created_at"`
}

type ParseSessionHistoryItem struct {
	ID          int64  `json:"id"`
	Lang        string `json:"lang"`
	Parser      string `json:"parser"`
	// Title is a derived-only display title (see DeriveTitle), computed at
	// read time from the parse session's source text. Parse sessions have no
	// title column of their own - deriving at render time avoids a schema
	// change for a value that's fully determined by SourcePreview's raw text.
	Title         string    `json:"title"`
	SourcePreview string    `json:"source_preview"`
	TotalTokens   int       `json:"total_tokens"`
	UniqueWords   int       `json:"unique_words"`
	DeckCount     int       `json:"deck_count"`
	FeedbackCount int       `json:"feedback_count"`
	CreatedAt     time.Time `json:"created_at"`
}

type ParseFeedback struct {
	ID                   int64  `json:"id"`
	ParseSessionID       int64  `json:"parse_session_id"`
	UserID               int64  `json:"user_id"`
	Lang                 string `json:"lang"`
	Parser               string `json:"parser"`
	Surface              string `json:"surface"`
	Occurrence           int    `json:"occurrence"`
	OriginalLemma        string `json:"original_lemma"`
	OriginalPOS          string `json:"original_pos"`
	OriginalGrammarLabel string `json:"original_grammar_label,omitempty"`
	ProposedLemma        string `json:"proposed_lemma"`
	ProposedPOS          string `json:"proposed_pos"`
	ProposedGrammarLabel string `json:"proposed_grammar_label,omitempty"`
	// FlagOnly marks "this analysis looks wrong, I don't know the fix"
	// reports. Flag-only rows carry empty proposed lemma/POS and must not
	// write a custom_overrides lexical row on acceptance until an admin
	// supplies a concrete correction (see ReviewParseFeedback).
	FlagOnly         bool       `json:"flag_only"`
	Note             string     `json:"note,omitempty"`
	Status           string     `json:"status"`
	ReviewNote       string     `json:"review_note,omitempty"`
	ReviewedByUserID *int64     `json:"reviewed_by_user_id,omitempty"`
	ReviewedAt       *time.Time `json:"reviewed_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

func NewDB(dbPath string) (*DB, error) {
	// _busy_timeout makes concurrent openers (server + CLI tools + cron jobs
	// sharing one database file) wait up to 5s for a write lock instead of
	// failing instantly with "database is locked".
	//
	// Opening happens in two phases, because the schema migrations and the
	// running app need OPPOSITE foreign-key settings.
	//
	// Phase 1 - migrations, enforcement OFF. Several of the Ensure*/ensure*
	// functions below rebuild a table the SQLite way: CREATE <t>_new, copy,
	// DROP <t>, RENAME <t>_new TO <t>. DROP TABLE on a parent performs an
	// implicit delete, so dropping `cards` while review_log.card_id still
	// references it is a foreign-key violation - even though an identical
	// table goes back under the same name two statements later. SQLite's
	// documented procedure for this requires foreign_keys to be off for the
	// duration, and it cannot be toggled inside a transaction.
	//
	// PRAGMA defer_foreign_keys is NOT a substitute: the DROP increments the
	// deferred-violation counter and the RENAME does not decrement it, so the
	// transaction fails at COMMIT instead of at the DROP. Verified directly
	// against sqlite3 before settling on this shape.
	//
	// Getting this wrong is not a subtle degradation - it stops the app
	// opening any database old enough to still need these migrations, with
	// "FOREIGN KEY constraint failed" from NewDB.
	// _foreign_keys=on in the DSN is what makes the FOREIGN KEY declarations
	// throughout the schema mean something: until now every one of them was
	// decorative, orphan rows were insertable, and the two hand-written
	// cascades (DeleteDeck, DeleteUserCascade) were the only thing between a
	// delete and a dangling reference. go-sqlite3 applies DSN pragmas per
	// connection, which is what the database/sql pool needs.
	//
	// It stops NEW orphans; it does not retroactively reject existing ones,
	// since SQLite only checks statements it runs from here on.
	//
	// _txlock=immediate makes every Begin take the write lock up front, where
	// _busy_timeout applies. A default transaction starts as a reader, and if
	// another connection commits before its first write, that write fails at
	// once with "database is locked" (SQLITE_BUSY_SNAPSHOT) - no waiting. The
	// price: a function holding a transaction must not write through d.db, or
	// it waits for itself until the timeout.
	db, err := sql.Open("finnest-sqlite3", dbPath+"?_busy_timeout=5000&_foreign_keys=on&_txlock=immediate")
	if err != nil {
		return nil, err
	}

	store := &DB{db: db}
	if err := store.initSchema(); err != nil {
		db.Close()
		return nil, err
	}

	if err := store.resumeAccountDeletions(); err != nil {
		db.Close()
		return nil, err
	}

	// Report (never repair, and never fail) the references the pre-enforcement
	// era left behind. Failing here would refuse to open a database the app
	// opened fine yesterday; repairing here would mean silent destructive
	// deletes on a multi-gigabyte file that every server, CLI tool and cron
	// job opens. cmd/dbrepair is the deliberate, reviewable path.
	logDanglingReferences(db)

	return store, nil
}

// beginRebuildTx starts a transaction for a CREATE-copy-DROP-RENAME table
// rebuild on a connection where foreign keys are NOT enforced.
//
// SQLite's documented procedure for this kind of rebuild requires enforcement
// off for its duration: DROP TABLE on a parent performs an implicit delete, so
// dropping `cards` while review_log.card_id references it fails with "FOREIGN
// KEY constraint failed" even though an identical table is renamed back into
// place two statements later. Getting this wrong stops the app opening any
// database old enough to still need these migrations.
//
// Two things that do NOT work, both tried:
//
//   - PRAGMA defer_foreign_keys: the DROP increments the deferred-violation
//     counter and the RENAME does not decrement it, so the transaction fails
//     at COMMIT instead of at the DROP.
//   - Setting the pragma on the pool: a pool-level Exec lands on whichever
//     connection is free, not necessarily the one the rebuild then uses.
//
// So the pragma goes on a dedicated connection, which the caller must release
// with endRebuildTx. The connection is taken from the same pool, so this adds
// no handle and works for in-memory databases (where these rebuilds never run
// anyway, the schema always being current).
func beginRebuildTx(db *sql.DB) (*sql.Conn, *sql.Tx, error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		conn.Close()
		return nil, nil, err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, tx, nil
}

// endRebuildTx restores enforcement on the rebuild connection and returns it to
// the pool. Safe to defer immediately after beginRebuildTx.
func endRebuildTx(conn *sql.Conn) {
	if conn == nil {
		return
	}
	// Restore the pragma before the connection goes back in the pool, so a
	// later caller that happens to get this connection still has enforcement.
	_, _ = conn.ExecContext(context.Background(), `PRAGMA foreign_keys = ON`)
	_ = conn.Close()
}

// logDanglingReferences warns once at startup if the database still carries
// orphan rows from before foreign keys were enforced, naming the repair tool.
// Best-effort: a failure to run the check is not a reason to refuse to open.
func logDanglingReferences(db *sql.DB) {
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return
	}
	defer rows.Close()
	counts := map[string]int{}
	total := 0
	for rows.Next() {
		var table, parent sql.NullString
		var rowid, fkid sql.NullInt64
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return
		}
		counts[table.String+" -> "+parent.String]++
		total++
	}
	if total == 0 {
		return
	}
	parts := make([]string, 0, len(counts))
	for k, v := range counts {
		parts = append(parts, fmt.Sprintf("%s (%d)", k, v))
	}
	sort.Strings(parts)
	log.Printf("store: %d pre-existing orphan row(s) predate foreign-key enforcement: %s; "+
		"they are inert but will not self-heal - run `go run ./cmd/dbrepair -fix` to clear them",
		total, strings.Join(parts, ", "))
}

func (d *DB) initSchema() error {
	schema := `
	CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		email TEXT UNIQUE,
		-- NOT A GATE. There is no email-verification flow: createUser inserts
		-- a literal 1 here and nothing in the codebase ever reads this column
		-- to decide anything. It is kept only so existing database files keep
		-- their schema. Do not write a check against it believing addresses
		-- have been confirmed - implement verification first, and set this
		-- column from that flow.
		email_verified INTEGER DEFAULT 0,
		is_admin INTEGER DEFAULT 0,
		settings_json TEXT DEFAULT '{"new_per_day":20,"retention":0.9,"theme":"system","learning_languages":["FI","ET"],"active_language":"FI"}'
	);

	CREATE TABLE IF NOT EXISTS pending_account_deletions (
		user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS write_receipts (
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		action TEXT NOT NULL,
		request_key TEXT NOT NULL,
		digest BLOB NOT NULL,
		result_id INTEGER NOT NULL,
		PRIMARY KEY(user_id, action, request_key)
	) WITHOUT ROWID;

	CREATE TABLE IF NOT EXISTS decks (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		title TEXT NOT NULL,
		lang TEXT NOT NULL,
		-- Optional: if present, deck-detail "Suggest fix" can attribute feedback to
		-- the parse session that produced the deck.
		parse_session_id INTEGER,
		-- 1 = deck is part of the official deck library, visible to all users
		-- under the "Official decks" tab. Admin-only flag at create time.
		is_public INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY(user_id) REFERENCES users(id)
	);

	-- A user has opted in to study an official deck. Owners of decks are NOT
	-- listed here for their own decks - ownership implies study access.
	CREATE TABLE IF NOT EXISTS user_deck_subscriptions (
		user_id INTEGER NOT NULL,
		deck_id INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (user_id, deck_id),
		FOREIGN KEY(user_id) REFERENCES users(id),
		FOREIGN KEY(deck_id) REFERENCES decks(id)
	);

	CREATE TABLE IF NOT EXISTS sentences (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		deck_id INTEGER NOT NULL,
		text TEXT NOT NULL,
		lang TEXT NOT NULL,
		FOREIGN KEY(deck_id) REFERENCES decks(id)
	);

	CREATE TABLE IF NOT EXISTS lemmas (
		lemma TEXT NOT NULL,
		pos TEXT NOT NULL,
		gloss TEXT,
		lang TEXT NOT NULL,
		source TEXT NOT NULL DEFAULT '',
		source_priority INTEGER NOT NULL DEFAULT 0,
		parse_feedback_id INTEGER,
		paradigm_class TEXT,
		PRIMARY KEY(lemma, pos, lang)
	);

	-- One row per (token, lemma, pos). A single ambiguous surface form (e.g. ET
	-- "joon" = noun "line" or 1Sg of "jooma" / drink) writes multiple rows at
	-- the same (deck_id, sentence_id, token_ix). See EnsureMultiLemmaSchema.
	CREATE TABLE IF NOT EXISTS occurrence (
		deck_id INTEGER NOT NULL,
		sentence_id INTEGER NOT NULL,
		token_ix INTEGER NOT NULL,
		surface TEXT NOT NULL DEFAULT '',
		lemma TEXT NOT NULL,
		pos TEXT NOT NULL,
		FOREIGN KEY(deck_id) REFERENCES decks(id),
		FOREIGN KEY(sentence_id) REFERENCES sentences(id),
		UNIQUE(deck_id, sentence_id, token_ix, lemma, pos)
	);

	-- A review card is keyed by the normalized surface form the learner
	-- encountered PLUS the resolved sense (lemma, pos). surface_norm =
	-- NormalizeCardSurface(surface); it is the alpha review identity's primary axis, with
	-- (lemma, pos) kept as the sense discriminator so homographs (same surface,
	-- different lemma/POS) get separate sense cards and are NOT collapsed. See
	-- docs/srs-deck-spec.md "Card content" / "Open decisions". MWE cards
	-- (mwe_id IS NOT NULL) carry surface_norm = '' and key on mwe_id.
	CREATE TABLE IF NOT EXISTS cards (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		lang TEXT NOT NULL DEFAULT '',
		surface_norm TEXT NOT NULL DEFAULT '',
		lemma TEXT NOT NULL,
		pos TEXT NOT NULL,
		mwe_id INTEGER,
		FOREIGN KEY(user_id) REFERENCES users(id),
		UNIQUE(user_id, lang, surface_norm, lemma, pos, mwe_id)
	);

	CREATE TABLE IF NOT EXISTS card_state (
		card_id INTEGER PRIMARY KEY,
		fsrs_json TEXT,
		next_due DATETIME,
		last_answer_at DATETIME,
		introduced_at DATETIME,
		-- Copies of the card's own user_id and lang; see ensureReviewQueueIndex.
		user_id INTEGER,
		lang TEXT,
		FOREIGN KEY(card_id) REFERENCES cards(id)
	);

	-- Correction-loop Phase 4 guard data: every (surface, lemma, pos) analysis
	-- that appears in the frozen gold evaluation sets, with how many gold
	-- token occurrences back it. Populated by cmd/importgoldsurfaces from
	-- testdata/parser-eval/*/gold; empty table = guard is a no-op.
	CREATE TABLE IF NOT EXISTS gold_surfaces (
		lang TEXT NOT NULL,
		surface TEXT NOT NULL,
		lemma TEXT NOT NULL,
		pos TEXT NOT NULL,
		case_count INTEGER NOT NULL DEFAULT 1,
		PRIMARY KEY(lang, surface, lemma, pos)
	);

	-- Correction-loop Phase 3 queue: corrections independently submitted and
	-- accepted for enough distinct users get promoted here as gold-case
	-- candidates. cmd/exportgoldcandidates renders pending rows for manual
	-- review before they enter the committed gold sets.
	CREATE TABLE IF NOT EXISTS gold_candidates (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		lang TEXT NOT NULL,
		surface TEXT NOT NULL,
		lemma TEXT NOT NULL,
		pos TEXT NOT NULL,
		feats TEXT NOT NULL DEFAULT '',
		supporter_count INTEGER NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending'
			CHECK (status IN ('pending', 'exported')),
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(lang, surface, lemma, pos)
	);

	-- One row per answered review, appended by RecordReviewAnswer. card_state
	-- keeps only the latest answer; this log is what daily-activity stats on
	-- the progress dashboard aggregate over. Rows accumulate from the moment
	-- this table ships - there is no way to backfill history that was never
	-- recorded.
	CREATE TABLE IF NOT EXISTS review_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL,
		card_id INTEGER NOT NULL,
		lang TEXT NOT NULL DEFAULT '',
		rating TEXT NOT NULL
			CHECK (rating IN ('again', 'hard', 'good', 'easy')),
		reviewed_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY(user_id) REFERENCES users(id),
		FOREIGN KEY(card_id) REFERENCES cards(id)
	);

	CREATE TABLE IF NOT EXISTS user_known_lemmas (
		user_id INTEGER NOT NULL,
		lang TEXT NOT NULL DEFAULT '',
		lemma TEXT NOT NULL,
		pos TEXT NOT NULL,
		-- Where the entry came from: 'manual' (textbox / file / inspect /
		-- review marking) or 'anki' (Anki sync). Lets the Anki sync flow
		-- scope its diff to only anki-source rows so words a user marked
		-- through any other path stay protected.
		source TEXT NOT NULL DEFAULT 'manual'
			CHECK (source IN ('manual', 'anki')),
		PRIMARY KEY(user_id, lang, lemma, pos),
		FOREIGN KEY(user_id) REFERENCES users(id)
	);

	CREATE TABLE IF NOT EXISTS user_ignored_lemmas (
		user_id INTEGER NOT NULL,
		lang TEXT NOT NULL DEFAULT '',
		lemma TEXT NOT NULL,
		pos TEXT NOT NULL,
		PRIMARY KEY(user_id, lang, lemma, pos),
		FOREIGN KEY(user_id) REFERENCES users(id)
	);

	-- Dictionary: maps inflected surface forms to their canonical lemma + POS.
	-- PRIMARY KEY (form, lang, lemma, pos) = a surface form may map to multiple
	-- (lemma, pos) pairs to model homonyms (e.g. ET "joon" = noun "line" or
	-- 1Sg of verb "jooma" / drink). See EnsureMultiLemmaSchema for the
	-- legacy (form, lang) PK migration.
	-- Finnish possessive forms (e.g. "kirjassani") are NOT imported here; they are handled
	-- at enrichment time via suffix stripping (see internal/store/dict.go).
	CREATE TABLE IF NOT EXISTS forms (
		form  TEXT NOT NULL,
		lemma TEXT NOT NULL,
		pos   TEXT NOT NULL,
		lang  TEXT NOT NULL,
		source TEXT NOT NULL DEFAULT '',
		source_priority INTEGER NOT NULL DEFAULT 0,
		parse_feedback_id INTEGER,
		feats TEXT,
		PRIMARY KEY (form, lang, lemma, pos)
	);

	-- translations and definitions schemas are owned by EnsureLexicalEntryTables
	-- below; both the server and the importer call it so the table set stays in
	-- one place.

	-- dict_metadata schema is owned by EnsureDictMetadataSchema below; both the
	-- server and the importer call it so the column set stays in one place.

	-- Source-agnostic correction tables are owned by
	-- EnsureCorrectionOverlaySchema below; they are kept out of parse_feedback
	-- so accepted fixes can apply to pasted text, EPUBs, imported decks, and
	-- future source types without depending on one submission path.

	CREATE TABLE IF NOT EXISTS parse_sessions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER,
		lang TEXT NOT NULL,
		parser TEXT NOT NULL,
		source_text TEXT NOT NULL,
		total_tokens INTEGER NOT NULL DEFAULT 0,
		unique_words INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY(user_id) REFERENCES users(id)
	);

	CREATE TABLE IF NOT EXISTS parse_feedback (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		parse_session_id INTEGER NOT NULL,
		user_id INTEGER NOT NULL,
		lang TEXT NOT NULL,
		parser TEXT NOT NULL,
		surface TEXT NOT NULL,
		occurrence INTEGER NOT NULL DEFAULT 0,
		original_lemma TEXT,
		original_pos TEXT,
		original_grammar_label TEXT,
		proposed_lemma TEXT NOT NULL,
		proposed_pos TEXT NOT NULL,
		proposed_grammar_label TEXT,
		flag_only INTEGER NOT NULL DEFAULT 0,
		note TEXT,
		status TEXT NOT NULL DEFAULT 'submitted'
			CHECK (status IN ('submitted', 'accepted', 'rejected', 'needs_follow_up')),
		review_note TEXT,
		reviewed_by_user_id INTEGER,
		reviewed_at DATETIME,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		-- Phase 1c: the global correction issue this report was grouped into.
		correction_issue_id INTEGER,
		FOREIGN KEY(correction_issue_id) REFERENCES correction_issues(id),
		FOREIGN KEY(parse_session_id) REFERENCES parse_sessions(id),
		FOREIGN KEY(user_id) REFERENCES users(id),
		FOREIGN KEY(reviewed_by_user_id) REFERENCES users(id)
	);

	-- Phase 1c: global correction-issue ledger. Each learner feedback report is
	-- grouped into one issue by a conservative scope fingerprint so admins can
	-- see duplicates and act once for every matching learner. Per DECISIONS.md
	-- Decision 25 the alpha schema stays minimal: one issue row (this table)
	-- plus parse_feedback.correction_issue_id. No separate quarantine_target or
	-- event tables - duplicate/lifecycle evidence lives on the issue row and its
	-- linked parse_feedback rows.
	--
	-- Scope fingerprint = (lang, parser, norm_surface, lemma, pos). lemma/pos are
	-- stored as '' when the report carried no proposed identity (flag-only or a
	-- report with only a surface); the empty string keeps the UNIQUE index total.
	CREATE TABLE IF NOT EXISTS correction_issues (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		lang TEXT NOT NULL,
		parser TEXT NOT NULL DEFAULT '',
		norm_surface TEXT NOT NULL,
		lemma TEXT NOT NULL DEFAULT '',
		pos TEXT NOT NULL DEFAULT '',
		-- open | quarantined | fixed | reopened. Legal transitions are defined
		-- by CanTransitionIssueStatus in states.go; this CHECK only constrains
		-- the value set.
		status TEXT NOT NULL DEFAULT 'open'
			CHECK (status IN ('open', 'quarantined', 'fixed', 'reopened')),
		-- alpha triage class, NULL until an admin triages:
		-- parser_issue | bad_card_content | source_extraction_issue | not_sure
		alpha_class TEXT
			CHECK (alpha_class IS NULL OR alpha_class IN
				('parser_issue', 'bad_card_content', 'source_extraction_issue', 'not_sure')),
		report_count INTEGER NOT NULL DEFAULT 0,
		distinct_reporter_count INTEGER NOT NULL DEFAULT 0,
		first_reported_at DATETIME,
		last_reported_at DATETIME,
		quarantined_at DATETIME,
		quarantined_by INTEGER,
		quarantine_reason TEXT,
		fixed_at DATETIME,
		fixed_by INTEGER,
		fix_note TEXT,
		reopened_count INTEGER NOT NULL DEFAULT 0,
		admin_note TEXT,
		FOREIGN KEY(quarantined_by) REFERENCES users(id),
		FOREIGN KEY(fixed_by) REFERENCES users(id)
	);
	-- What an accepted correction DISPLACED, so retracting it can put the
	-- dictionary back instead of deleting a row it never created.
	--
	-- writeAcceptedParseFeedbackOverride upserts into lemmas and forms, whose
	-- primary keys do NOT include source. So when a correction targets an
	-- entry that an importer already produced - the common case - acceptance
	-- rewrites that row's source/source_priority/parse_feedback_id IN PLACE
	-- rather than adding a row beside it. A retraction that deleted "the
	-- custom_overrides row" therefore deleted the imported dictionary entry,
	-- taking its gloss with it and affecting every other surface form that
	-- resolved through that lemma.
	--
	-- existed=0 means the override created the row and retraction deletes it;
	-- existed=1 means it overwrote an importer's row, and retraction restores
	-- the recorded values.
	CREATE TABLE IF NOT EXISTS parse_feedback_override_backup (
		parse_feedback_id INTEGER NOT NULL,
		kind TEXT NOT NULL CHECK (kind IN ('lemma', 'form')),
		lang TEXT NOT NULL,
		form TEXT NOT NULL DEFAULT '',
		lemma TEXT NOT NULL,
		pos TEXT NOT NULL,
		existed INTEGER NOT NULL,
		prior_source TEXT,
		prior_source_priority INTEGER,
		prior_parse_feedback_id INTEGER,
		prior_gloss TEXT,
		prior_feats TEXT,
		PRIMARY KEY (parse_feedback_id, kind, lang, form, lemma, pos),
		FOREIGN KEY(parse_feedback_id) REFERENCES parse_feedback(id)
	);

	CREATE UNIQUE INDEX IF NOT EXISTS idx_correction_issues_scope
		ON correction_issues(lang, parser, norm_surface, lemma, pos);
	CREATE INDEX IF NOT EXISTS idx_correction_issues_status
		ON correction_issues(status);

	-- Every cards row must have a card_state row. This is load-bearing in two
	-- incompatible ways: GetNextReviewCard, CountDueCards, CountNewCards,
	-- CardsInReview and remainingNewCardsToday all INNER JOIN card_state, so a
	-- stateless card silently vanishes from the review queue; while
	-- recordReviewAnswerAt SELECTs from card_state and returns sql.ErrNoRows,
	-- so the same missing row surfaces to the learner as a failed answer.
	--
	-- Until now the invariant rested on every insert site remembering to seed
	-- the state row (ensureCard does; the bulk path in
	-- SubscribeUserToPublicDeck does it via a second statement that re-matches
	-- occurrence surfaces rather than using the ids it just inserted). A
	-- trigger makes it structurally true for every writer, including raw SQL
	-- from the cmd/ tools, and makes that second bulk statement redundant
	-- rather than load-bearing. ensureReviewQueueIndex then replaces it with one
	-- that fills user_id and lang too, which an old card_state does not have yet.
	CREATE TRIGGER IF NOT EXISTS cards_seed_card_state
	AFTER INSERT ON cards
	BEGIN
		INSERT OR IGNORE INTO card_state (card_id, fsrs_json, next_due, last_answer_at)
		VALUES (new.id, NULL, NULL, NULL);
	END;
	`

	_, err := d.db.Exec(schema)
	if err != nil {
		return err
	}

	if _, err := d.db.Exec(`ALTER TABLE users ADD COLUMN is_admin INTEGER DEFAULT 0`); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return err
	}
	if _, err := d.db.Exec(`ALTER TABLE users ADD COLUMN password_hash TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return err
	}
	if _, err := d.db.Exec(`ALTER TABLE card_state ADD COLUMN introduced_at DATETIME`); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return err
	}

	if _, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS user_sessions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at DATETIME NOT NULL,
			revoked_at DATETIME,
			FOREIGN KEY(user_id) REFERENCES users(id)
		)`); err != nil {
		return err
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_user_sessions_user ON user_sessions(user_id)`); err != nil {
		return err
	}

	if err := d.ensureLangScopedKnownTable("user_known_lemmas"); err != nil {
		return err
	}
	if err := d.ensureUserKnownLemmasSource(); err != nil {
		return err
	}
	if err := d.ensureLangScopedKnownTable("user_ignored_lemmas"); err != nil {
		return err
	}
	if err := d.ensureLangScopedCardsTable(); err != nil {
		return err
	}
	if err := d.ensureSurfaceScopedCardsTable(); err != nil {
		return err
	}
	// Legacy partial unique index enforced (user, lang, lemma, pos) for
	// mwe_id IS NULL. Surface-form cards intentionally allow multiple
	// (lemma, pos) rows that differ only by surface_norm, so this index would
	// wrongly reject the second surface card. Drop it and replace with the
	// surface-aware partial unique index. ensureSurfaceScopedCardsTable already
	// rebuilt the table's own UNIQUE(user, lang, surface_norm, lemma, pos,
	// mwe_id), which covers the NULL-mwe case too; this named partial index is
	// kept for parity/lookups and to make the intent explicit.
	if _, err := d.db.Exec(`DROP INDEX IF EXISTS idx_cards_user_lang_lemma_pos_null_mwe`); err != nil {
		return err
	}
	if err := d.ensureUnicodeCardSurfaces(); err != nil {
		return err
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_users_lower_email ON users(lower(email))`); err != nil {
		return err
	}
	// Finds one learner's decks without reading everyone's. Only user_id: a
	// second column would reorder decks that were created at the same moment.
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_decks_user ON decks(user_id)`); err != nil {
		return err
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_card_state_introduced_at ON card_state(introduced_at) WHERE introduced_at IS NOT NULL`); err != nil {
		return err
	}
	// Covers GetDeckDetails' per-lemma example-sentence subquery. Without
	// this, novel-sized decks (e.g. an EPUB import with ~12k unique lemmas)
	// re-scan the occurrence table once per group and the deck-detail page
	// takes ~50s to load. Sentence_id + token_ix are included so the LIMIT 1
	// after ORDER BY uses the index for both the lookup and the ordering.
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_occurrence_deck_lemma_pos ON occurrence(deck_id, lemma, pos, sentence_id, token_ix)`); err != nil {
		return err
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_review_log_user_time ON review_log(user_id, reviewed_at)`); err != nil {
		return err
	}
	// Foreign keys are enforced, and SQLite does not index the child side. For
	// every parent row deleted it looks for children, so without these a deck
	// or account delete scans all of occurrence once per sentence and all of
	// review_log once per card, holding the write lock for minutes.
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_occurrence_sentence ON occurrence(sentence_id)`); err != nil {
		return err
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_sentences_deck ON sentences(deck_id)`); err != nil {
		return err
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_review_log_card ON review_log(card_id)`); err != nil {
		return err
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_user_deck_subscriptions_deck ON user_deck_subscriptions(deck_id)`); err != nil {
		return err
	}
	// Backfill the invariant the cards_seed_card_state trigger now maintains,
	// for cards inserted before the trigger existed. A no-op on a healthy
	// database (the current one has zero stateless cards); cheap either way
	// because the anti-join is index-driven on card_state's primary key.
	if _, err := d.db.Exec(`
		INSERT OR IGNORE INTO card_state (card_id, fsrs_json, next_due, last_answer_at)
		SELECT c.id, NULL, NULL, NULL
		  FROM cards c
		  LEFT JOIN card_state cs ON cs.card_id = c.id
		 WHERE cs.card_id IS NULL`); err != nil {
		return err
	}
	if err := d.ensureReviewQueueIndex(); err != nil {
		return err
	}
	if err := EnsureDictMetadataSchema(d.db); err != nil {
		return err
	}
	if err := EnsureDictionarySourceColumns(d.db); err != nil {
		return err
	}
	if err := EnsureCorrectionBackpointerColumns(d.db); err != nil {
		return err
	}
	if err := EnsureParseFeedbackFlagOnlyColumn(d.db); err != nil {
		return err
	}
	if err := EnsureCorrectionIssueSchema(d.db); err != nil {
		return err
	}
	if err := EnsureLexicalEnrichmentColumns(d.db); err != nil {
		return err
	}
	if err := EnsureLexicalEntryTables(d.db); err != nil {
		return err
	}
	if err := EnsureCorrectionOverlaySchema(d.db); err != nil {
		return err
	}

	if err := EnsureMultiLemmaSchema(d.db); err != nil {
		return err
	}
	if err := EnsureOccurrenceSurfaceColumn(d.db); err != nil {
		return err
	}
	if err := EnsureDeckParseSessionColumn(d.db); err != nil {
		return err
	}
	if err := EnsureDeckIsPublicColumn(d.db); err != nil {
		return err
	}
	// After EnsureMultiLemmaSchema: its rebuild of occurrence drops triggers.
	if err := EnsureDeckTotals(d.db); err != nil {
		return err
	}

	// ListUserParseSessions counts decks and corrections once per saved text;
	// without an index each count reads every user's rows. Created here, after
	// the column backfills, because an old decks table has no parse_session_id.
	// Keep parse_session_id first: with user_id first, FindOfficialDeckByTitle
	// and GetUserDecks would use the index too and return ties in its order.
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_decks_parse_session_user ON decks(parse_session_id, user_id)`); err != nil {
		return err
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_parse_feedback_session_user ON parse_feedback(parse_session_id, user_id)`); err != nil {
		return err
	}
	// The list itself: one user's saved texts, newest first. Without it every
	// user's saved texts are read and one user's are sorted.
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_parse_sessions_user_created ON parse_sessions(user_id, created_at DESC, id DESC)`); err != nil {
		return err
	}

	return nil
}

// The review queue order: new cards first, then by due time, then by card id.
// SQLite uses idx_card_state_queue only where a query spells these expressions
// exactly as the index does, so both take them from here. To change one, give
// the index a new name: CREATE INDEX IF NOT EXISTS keeps an old definition.
const (
	reviewQueueGroupExpr = `CASE WHEN last_answer_at IS NULL THEN 0 ELSE 1 END`
	reviewQueueDueExpr   = `COALESCE(next_due, '1970-01-01 00:00:00')`
)

// ensureReviewQueueIndex lets GetNextReviewCard read a learner's cards in queue
// order and stop at the first one that fits, instead of sorting all of them.
// One index must hold the owner and the due time for that, and they live in
// different tables, so card_state carries a copy of the card's user_id and
// lang. The copy cannot go stale: a card never changes either.
//
// A row without the copy would never come up for review. The trigger that gives
// every new card its state row fills it, also when an older server uses the same
// file; the UPDATE fills rows from before that. Each step can be repeated, so a
// start that was cut short is finished by the next one. This must run after the
// rebuilds of cards and card_state, which drop the columns, the trigger and the
// indexes.
func (d *DB) ensureReviewQueueIndex() error {
	for _, column := range []string{"user_id INTEGER", "lang TEXT"} {
		if _, err := d.db.Exec(`ALTER TABLE card_state ADD COLUMN ` + column); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}
	if err := d.ensureSeedTriggerCopiesOwner(); err != nil {
		return err
	}
	for _, stmt := range []string{
		`UPDATE card_state
		    SET (user_id, lang) = (SELECT c.user_id, c.lang FROM cards c WHERE c.id = card_state.card_id)
		  WHERE user_id IS NULL`,
		`CREATE INDEX IF NOT EXISTS idx_card_state_queue
		     ON card_state(user_id, ` + reviewQueueGroupExpr + `, ` + reviewQueueDueExpr + `, card_id, lang)`,
		`CREATE INDEX IF NOT EXISTS idx_card_state_user_introduced
		     ON card_state(user_id, introduced_at) WHERE introduced_at IS NOT NULL`,
	} {
		if _, err := d.db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// ensureSeedTriggerCopiesOwner replaces the cards_seed_card_state trigger from
// before card_state had an owner. One transaction, so no card can be added while
// there is no trigger.
func (d *DB) ensureSeedTriggerCopiesOwner() error {
	var current int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'trigger' AND name = 'cards_seed_card_state' AND sql LIKE '%new.user_id%'`).Scan(&current); err != nil {
		return err
	}
	if current > 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DROP TRIGGER IF EXISTS cards_seed_card_state`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		CREATE TRIGGER cards_seed_card_state
		AFTER INSERT ON cards
		BEGIN
			INSERT OR IGNORE INTO card_state (card_id, user_id, lang, fsrs_json, next_due, last_answer_at)
			VALUES (new.id, new.user_id, new.lang, NULL, NULL, NULL);
		END`); err != nil {
		return err
	}
	return tx.Commit()
}

// EnsureCorrectionBackpointerColumns backfills the feedback provenance columns
// used by accepted learner corrections. Fresh DBs already include these
// columns in CREATE TABLE; older DB files need idempotent ALTER TABLEs.
func EnsureCorrectionBackpointerColumns(db *sql.DB) error {
	for table, column := range map[string]string{
		"lemmas": "parse_feedback_id INTEGER",
		"forms":  "parse_feedback_id INTEGER",
	} {
		if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}
	return nil
}

// EnsureParseFeedbackFlagOnlyColumn backfills the flag_only column used by
// flag-only parser feedback ("this analysis looks wrong; I don't know the
// fix"). Fresh DBs already include the column in CREATE TABLE; older DB files
// need the idempotent ALTER. proposed_lemma/proposed_pos stay NOT NULL - a
// SQLite table rebuild just to relax two constraints is disproportionate, so
// flag-only rows store empty strings and non-emptiness is enforced in
// validation only when flag_only = 0.
func EnsureParseFeedbackFlagOnlyColumn(db *sql.DB) error {
	if _, err := db.Exec(`ALTER TABLE parse_feedback ADD COLUMN flag_only INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
	}
	return nil
}

// EnsureCorrectionIssueSchema creates the Phase 1c correction-issue ledger and
// backfills the parse_feedback.correction_issue_id link on older DB files.
// Fresh DBs already include both in initSchema; older DB files need the
// idempotent CREATE + ALTER (Decision 12). This is called after
// EnsureParseFeedbackFlagOnlyColumn so the parse_feedback table already exists.
func EnsureCorrectionIssueSchema(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS correction_issues (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			lang TEXT NOT NULL,
			parser TEXT NOT NULL DEFAULT '',
			norm_surface TEXT NOT NULL,
			lemma TEXT NOT NULL DEFAULT '',
			pos TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'open',
			alpha_class TEXT,
			report_count INTEGER NOT NULL DEFAULT 0,
			distinct_reporter_count INTEGER NOT NULL DEFAULT 0,
			first_reported_at DATETIME,
			last_reported_at DATETIME,
			quarantined_at DATETIME,
			quarantined_by INTEGER,
			quarantine_reason TEXT,
			fixed_at DATETIME,
			fixed_by INTEGER,
			fix_note TEXT,
			reopened_count INTEGER NOT NULL DEFAULT 0,
			admin_note TEXT
		)`); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_correction_issues_scope
		ON correction_issues(lang, parser, norm_surface, lemma, pos)`); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_correction_issues_status
		ON correction_issues(status)`); err != nil {
		return err
	}
	if _, err := db.Exec(`ALTER TABLE parse_feedback ADD COLUMN correction_issue_id INTEGER`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
	}
	// recountIssue looks reports up by issue, once per issue the deleted account
	// had reported. This has to follow the ALTER: older DB files get the column
	// only there.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_parse_feedback_issue
		ON parse_feedback(correction_issue_id)`); err != nil {
		return err
	}
	return nil
}

// EnsureDeckIsPublicColumn backfills the is_public column on older DB files.
// Fresh DBs already include the column in CREATE TABLE.
func EnsureDeckIsPublicColumn(db *sql.DB) error {
	if _, err := db.Exec(`ALTER TABLE decks ADD COLUMN is_public INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
	}
	return nil
}

func EnsureOccurrenceSurfaceColumn(db *sql.DB) error {
	// Backfill for older DB files (fresh DBs already include the column in CREATE TABLE).
	if _, err := db.Exec(`ALTER TABLE occurrence ADD COLUMN surface TEXT NOT NULL DEFAULT ''`); err != nil {
		// SQLite does not support IF NOT EXISTS for ADD COLUMN; treat "duplicate column"
		// as idempotent success.
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
	}
	return nil
}

func EnsureDeckParseSessionColumn(db *sql.DB) error {
	// Backfill for older DB files (fresh DBs already include the column in CREATE TABLE).
	if _, err := db.Exec(`ALTER TABLE decks ADD COLUMN parse_session_id INTEGER`); err != nil {
		// SQLite does not support IF NOT EXISTS for ADD COLUMN; treat "duplicate column"
		// as idempotent success.
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
	}
	return nil
}

// deckTotalsTriggers clear a deck's stored totals whenever one of its
// occurrence rows changes, whoever changes it: this server, an older one, a
// tool, or raw SQL. The save path stores the totals again as its last step, so
// a deck only carries totals while its words are exactly the ones counted.
var deckTotalsTriggers = []struct{ name, event, decks string }{
	{"occurrence_insert_clears_deck_totals", "INSERT", "new.deck_id"},
	{"occurrence_delete_clears_deck_totals", "DELETE", "old.deck_id"},
	{"occurrence_update_clears_deck_totals", "UPDATE", "old.deck_id, new.deck_id"},
}

// EnsureDeckTotals adds the stored per-deck totals: word_count (distinct
// lemma+pos), token_count (distinct positions) and occurrence_count (rows;
// larger than token_count when a position has several senses). They hold only
// what is fixed once a deck is saved. Anything that depends on the learner or
// on quarantined issues is still counted live. NULL means "not counted", and
// readers then count the deck's rows instead.
func EnsureDeckTotals(db *sql.DB) error {
	for _, column := range []string{"word_count", "token_count", "occurrence_count"} {
		if _, err := db.Exec(`ALTER TABLE decks ADD COLUMN ` + column + ` INTEGER`); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				return err
			}
		}
	}
	if err := ensureDeckTotalsTriggers(db); err != nil {
		return err
	}
	// Decks from before the columns existed, or saved since by an older server.
	// Uncounted decks are only slower to list, so failing here (another process
	// holding the write lock, say) is not a reason to refuse to start.
	var uncounted bool
	err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM decks WHERE occurrence_count IS NULL)`).Scan(&uncounted)
	if err == nil && uncounted {
		err = storeDeckTotals(db, `occurrence_count IS NULL`)
	}
	if err != nil {
		log.Printf("store: could not count the words of existing decks, listing them will be slower until the next start: %v", err)
	}
	return nil
}

func ensureDeckTotalsTriggers(db *sql.DB) error {
	var present int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (?, ?, ?)`,
		deckTotalsTriggers[0].name, deckTotalsTriggers[1].name, deckTotalsTriggers[2].name,
	).Scan(&present); err != nil {
		return err
	}
	if present == len(deckTotalsTriggers) {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Rows may have changed unseen while a trigger was missing (dropping a table
	// drops its triggers), so no stored total can be trusted.
	if _, err := tx.Exec(`UPDATE decks SET word_count = NULL, token_count = NULL, occurrence_count = NULL`); err != nil {
		return err
	}
	for _, trigger := range deckTotalsTriggers {
		if _, err := tx.Exec(`CREATE TRIGGER IF NOT EXISTS ` + trigger.name + `
			AFTER ` + trigger.event + ` ON occurrence
			BEGIN
				UPDATE decks SET word_count = NULL, token_count = NULL, occurrence_count = NULL
				 WHERE id IN (` + trigger.decks + `) AND occurrence_count IS NOT NULL;
			END`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// storeDeckTotals counts and stores the totals of the decks matching where.
func storeDeckTotals(q sqlReadWriter, where string, args ...any) error {
	_, err := q.Exec(
		`UPDATE decks SET
		   word_count = (SELECT COUNT(*) FROM (SELECT DISTINCT o.lemma, o.pos FROM occurrence o WHERE o.deck_id = decks.id)),
		   token_count = (SELECT COUNT(*) FROM (SELECT DISTINCT o.sentence_id, o.token_ix FROM occurrence o WHERE o.deck_id = decks.id)),
		   occurrence_count = (SELECT COUNT(*) FROM occurrence o WHERE o.deck_id = decks.id)
		 WHERE `+where, args...)
	return err
}

// EnsureDictMetadataSchema is the single source of truth for the dict_metadata
// table. It creates the table on a fresh DB and backfills missing columns on
// older DB files. Both the server (internal/store) and the standalone importer
// (cmd/importdict) call it so the schema cannot drift between the two paths.
func EnsureDictMetadataSchema(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS dict_metadata (
			lang        TEXT NOT NULL,
			source      TEXT NOT NULL,
			source_name TEXT,
			source_url  TEXT,
			source_version TEXT,
			license     TEXT,
			attribution TEXT,
			changes_note TEXT,
			imported_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			row_count   INTEGER,
			PRIMARY KEY (lang, source)
		);
	`); err != nil {
		return err
	}
	columns := []string{
		"source_name TEXT",
		"source_url TEXT",
		"source_version TEXT",
		"license TEXT",
		"attribution TEXT",
		"changes_note TEXT",
	}
	for _, column := range columns {
		if _, err := db.Exec(`ALTER TABLE dict_metadata ADD COLUMN ` + column); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}
	return nil
}

// EnsureDictionarySourceColumns backfills row-level source-tracking columns on
// existing DBs. Fresh DBs already get these columns via the lemmas/forms
// CREATE TABLE statements above; this exists for upgrade compatibility. Both
// the server (internal/store) and the standalone importer (cmd/importdict)
// call it so the column set stays in one place.
//
// After ensuring the columns exist, BackfillLegacyKaikkiProvenance fills any
// rows whose source was left empty by an older importer that didn't thread
// source/priority through. The combination is idempotent: once a row carries
// real provenance, neither the ALTER TABLE nor the UPDATE touches it.
func EnsureDictionarySourceColumns(db *sql.DB) error {
	for table, columns := range map[string][]string{
		"lemmas": {
			"source TEXT NOT NULL DEFAULT ''",
			"source_priority INTEGER NOT NULL DEFAULT 0",
		},
		"forms": {
			"source TEXT NOT NULL DEFAULT ''",
			"source_priority INTEGER NOT NULL DEFAULT 0",
		},
	} {
		for _, column := range columns {
			if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		}
	}
	return BackfillLegacyKaikkiProvenance(db)
}

// BackfillLegacyKaikkiProvenance labels FI/ET rows that were imported before
// cmd/importdict threaded -source-key / -source-priority through. Those rows
// carry the SQLite column defaults (source=” and source_priority=0), which
// makes verify-dict and `make doctor` flag the entire dictionary as untracked
// even though it's the kaikki dump every fresh install gets.
//
// We can attribute these rows to kaikki with high confidence: the only writers
// that ever produced empty-source rows were the FI/ET kaikki paths in
// cmd/importdict before the provenance flags landed; every later writer
// (Ekilex, Kotus, custom glosses) has always set both fields explicitly.
//
// Idempotent - the WHERE clause matches no rows after the first run, so
// re-applying is a no-op.
func BackfillLegacyKaikkiProvenance(db *sql.DB) error {
	const legacyKaikkiPriority = 10
	const unlabelled = `WHERE lang IN ('FI','ET') AND (source IS NULL OR source = '') AND source_priority = 0`
	for _, table := range []string{"lemmas", "forms"} {
		// Look before writing: an UPDATE holds the write lock for its whole
		// scan even when it matches nothing, and forms has millions of rows,
		// so every save in a running server would wait for it.
		var one int
		err := db.QueryRow(`SELECT 1 FROM ` + table + ` ` + unlabelled + ` LIMIT 1`).Scan(&one)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return fmt.Errorf("check %s provenance: %w", table, err)
		}
		if _, err := db.Exec(
			`UPDATE `+table+` SET source = 'kaikki', source_priority = ? `+unlabelled,
			legacyKaikkiPriority,
		); err != nil {
			return fmt.Errorf("backfill %s provenance: %w", table, err)
		}
	}
	return nil
}

// EnsureLexicalEnrichmentColumns backfills paradigm_class on lemmas (the join
// key from a paradigm-class adapter like Kotus to a paradigm generator like
// Voikko) and feats on forms (UD-style morph features as JSON). Fresh DBs
// already get these columns via the CREATE TABLE statements above; this
// exists for upgrade compatibility, mirroring EnsureDictionarySourceColumns.
func EnsureLexicalEnrichmentColumns(db *sql.DB) error {
	for table, columns := range map[string][]string{
		"lemmas": {"paradigm_class TEXT"},
		"forms":  {"feats TEXT"},
	} {
		for _, column := range columns {
			if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		}
	}
	return nil
}

// EnsureLexicalEntryTables creates the translations and definitions tables if
// they don't yet exist. Fresh DBs already get them via the CREATE TABLE
// statements above; this exists for upgrade compatibility on databases
// created before these tables were introduced.
func EnsureLexicalEntryTables(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS translations (
			lemma       TEXT NOT NULL,
			pos         TEXT NOT NULL,
			lang        TEXT NOT NULL,
			target_lang TEXT NOT NULL,
			text        TEXT NOT NULL,
			sense_idx   INTEGER NOT NULL DEFAULT 0,
			source      TEXT NOT NULL,
			PRIMARY KEY (lemma, pos, lang, target_lang, sense_idx, source)
		);
		CREATE TABLE IF NOT EXISTS definitions (
			lemma     TEXT NOT NULL,
			pos       TEXT NOT NULL,
			lang      TEXT NOT NULL,
			sense_idx INTEGER NOT NULL DEFAULT 0,
			text      TEXT NOT NULL,
			source    TEXT NOT NULL,
			PRIMARY KEY (lemma, pos, lang, sense_idx, source)
		);
	`)
	return err
}

// EnsureCorrectionOverlaySchema creates the durable tables used after a human
// correction has been accepted. parse_feedback remains the submission/review
// queue; these tables are the source-agnostic promotion layer for parser and
// card-learning fixes from pasted text, imported decks, EPUBs, subtitles, and
// other source types.
func EnsureCorrectionOverlaySchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS learning_targets (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			lang TEXT NOT NULL CHECK (lang IN ('FI', 'ET')),
			target_kind TEXT NOT NULL CHECK (target_kind IN ('lemma', 'surface', 'phrase', 'proper_name')),
			target_text TEXT NOT NULL,
			normalized_key TEXT NOT NULL,
			lemma TEXT NOT NULL DEFAULT '',
			pos TEXT NOT NULL DEFAULT '',
			feats TEXT NOT NULL DEFAULT '',
			gloss TEXT NOT NULL DEFAULT '',
			cue TEXT NOT NULL DEFAULT '',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(lang, target_kind, normalized_key, lemma, pos, feats)
		);

		CREATE TABLE IF NOT EXISTS correction_overlays (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			lang TEXT NOT NULL CHECK (lang IN ('FI', 'ET')),
			correction_type TEXT NOT NULL CHECK (correction_type IN (
				'parser_identity',
				'meaning_cue',
				'contextual_sense',
				'phrase_boundary',
				'example_quality',
				'card_presentation'
			)),
			scope TEXT NOT NULL CHECK (scope IN ('global', 'source', 'sentence', 'occurrence')),
			target_id INTEGER,
			surface TEXT NOT NULL DEFAULT '',
			original_lemma TEXT NOT NULL DEFAULT '',
			original_pos TEXT NOT NULL DEFAULT '',
			original_feats TEXT NOT NULL DEFAULT '',
			corrected_lemma TEXT NOT NULL DEFAULT '',
			corrected_pos TEXT NOT NULL DEFAULT '',
			corrected_feats TEXT NOT NULL DEFAULT '',
			replacement_text TEXT NOT NULL DEFAULT '',
			source_type TEXT NOT NULL DEFAULT '',
			source_ref TEXT NOT NULL DEFAULT '',
			source_locator TEXT NOT NULL DEFAULT '',
			sentence_hash TEXT NOT NULL DEFAULT '',
			provenance TEXT NOT NULL DEFAULT '',
			note TEXT NOT NULL DEFAULT '',
			active INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1)),
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY(target_id) REFERENCES learning_targets(id)
		);

		CREATE INDEX IF NOT EXISTS idx_correction_overlays_lookup
			ON correction_overlays(lang, active, correction_type, scope, surface, source_type, source_ref, sentence_hash);

		DROP INDEX IF EXISTS idx_correction_overlays_active_unique;
		CREATE UNIQUE INDEX idx_correction_overlays_active_unique
			ON correction_overlays(
				lang, correction_type, scope, COALESCE(target_id, 0), surface,
				original_lemma, original_pos, original_feats,
				corrected_lemma, corrected_pos, corrected_feats,
				replacement_text,
				source_type, source_ref, source_locator, sentence_hash
			)
			WHERE active = 1;
	`)
	return err
}

// EnsureMultiLemmaSchema rebuilds the forms and occurrence tables to allow
// multiple (lemma, pos) rows per surface form / per token. This models
// homonyms - e.g. ET "joon" is both the noun "line" (SgN of joon) and the
// 1Sg of the verb "jooma" / drink - so a single occurrence of "joon" in a
// sentence creates one row per candidate, and "joon + 1, jooma + 1" both
// hold for deck stats.
//
// Applies idempotently: detects whether the migration has already run by
// checking the table's CREATE statement in sqlite_master. The rebuild
// preserves whatever columns the existing table has (so it survives the
// later addition of source / source_priority columns by
// EnsureDictionarySourceColumns on a rebased main).
//
// Pre-migration:
//
//	forms      PRIMARY KEY (form, lang)
//	occurrence UNIQUE      (deck_id, sentence_id, token_ix)
//
// Post-migration:
//
//	forms      PRIMARY KEY (form, lang, lemma, pos)
//	occurrence UNIQUE      (deck_id, sentence_id, token_ix, lemma, pos)
//
// Both new keys are strict supersets, so existing rows always satisfy the
// new constraint.
func EnsureMultiLemmaSchema(db *sql.DB) error {
	if err := rebuildIfLegacyKey(db, "forms",
		"PRIMARY KEY (form, lang, lemma, pos)"); err != nil {
		return fmt.Errorf("forms multi-lemma migration: %w", err)
	}
	if err := rebuildIfLegacyKey(db, "occurrence",
		"UNIQUE(deck_id, sentence_id, token_ix, lemma, pos)"); err != nil {
		return fmt.Errorf("occurrence multi-lemma migration: %w", err)
	}
	return nil
}

// rebuildIfLegacyKey rebuilds the named table with the supplied key clause if
// the current sqlite_master CREATE statement doesn't already contain it.
// The rebuild copies whatever columns the legacy table had so this survives
// the later addition of source / source_priority by
// EnsureDictionarySourceColumns on a rebased main.
func rebuildIfLegacyKey(db *sql.DB, table, keyClause string) error {
	var createSQL string
	err := db.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type='table' AND name=?`,
		table,
	).Scan(&createSQL)
	if err == sql.ErrNoRows {
		// Table doesn't exist yet - initSchema's CREATE handles fresh DBs.
		return nil
	}
	if err != nil {
		return err
	}
	if strings.Contains(createSQL, keyClause) {
		return nil // already migrated
	}

	cols, err := tableColumns(db, table)
	if err != nil {
		return err
	}

	conn, tx, err := beginRebuildTx(db)
	if err != nil {
		return err
	}
	defer endRebuildTx(conn)
	defer tx.Rollback()

	colDefs := make([]string, 0, len(cols))
	colNames := make([]string, 0, len(cols))
	for _, c := range cols {
		def := c.Name + " " + c.Type
		if c.NotNull {
			def += " NOT NULL"
		}
		if c.DfltValue.Valid {
			def += " DEFAULT " + c.DfltValue.String
		}
		colDefs = append(colDefs, def)
		colNames = append(colNames, c.Name)
	}

	createNew := fmt.Sprintf(
		`CREATE TABLE %s_new (%s, %s)`,
		table, strings.Join(colDefs, ", "), keyClause,
	)
	if _, err := tx.Exec(createNew); err != nil {
		return fmt.Errorf("create %s_new: %w", table, err)
	}

	colList := strings.Join(colNames, ", ")
	copySQL := fmt.Sprintf(
		`INSERT INTO %s_new (%s) SELECT %s FROM %s`,
		table, colList, colList, table,
	)
	if _, err := tx.Exec(copySQL); err != nil {
		return fmt.Errorf("copy %s rows: %w", table, err)
	}

	if _, err := tx.Exec(`DROP TABLE ` + table); err != nil {
		return fmt.Errorf("drop %s: %w", table, err)
	}
	if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s_new RENAME TO %s`, table, table)); err != nil {
		return fmt.Errorf("rename %s_new: %w", table, err)
	}

	return tx.Commit()
}

type sqliteColumn struct {
	Name      string
	Type      string
	NotNull   bool
	DfltValue sql.NullString
}

func tableColumns(db *sql.DB, table string) ([]sqliteColumn, error) {
	rows, err := db.Query(`SELECT name, type, "notnull", dflt_value FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sqliteColumn
	for rows.Next() {
		var c sqliteColumn
		var nn int
		if err := rows.Scan(&c.Name, &c.Type, &nn, &c.DfltValue); err != nil {
			return nil, err
		}
		c.NotNull = nn != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetOrCreateUser is the legacy seeding helper used by tests and store
// internals when password-based auth is irrelevant. The HTTP auth path uses
// CreateUser + GetUserByEmail instead. is_admin is bootstrapped from
// FINNESTDB_ADMIN_EMAILS only on first creation; existing users are not
// re-evaluated, so admin status set via the API is preserved.
func (d *DB) GetOrCreateUser(email string) (*User, error) {
	email = normalizeEmail(email)
	user, err := d.GetUserByEmail(email)
	if err == nil {
		return user, nil
	}
	if err != sql.ErrNoRows {
		return nil, err
	}
	return d.createUser(email, "", isAdminEmail(email))
}

// CreateUser inserts a new user with the given email and password hash.
// Returns an error if the email is already taken. is_admin is bootstrapped
// from FINNESTDB_ADMIN_EMAILS at creation time only.
func (d *DB) CreateUser(email, passwordHash string) (*User, error) {
	email = normalizeEmail(email)
	return d.createUser(email, passwordHash, isAdminEmail(email))
}

func (d *DB) createUser(email, passwordHash string, isAdmin bool) (*User, error) {
	settingsJSON := `{"new_per_day":20,"retention":0.9,"theme":"system","learning_languages":["FI","ET"],"active_language":"FI"}`
	result, err := d.db.Exec(
		`INSERT INTO users (email, email_verified, is_admin, password_hash, settings_json)
		 VALUES (?, 1, ?, ?, ?)`,
		email, boolToInt(isAdmin), passwordHash, settingsJSON,
	)
	if err != nil {
		return nil, err
	}
	user := &User{
		Email:         email,
		EmailVerified: true,
		IsAdmin:       isAdmin,
		PasswordHash:  passwordHash,
	}
	user.ID, _ = result.LastInsertId()
	json.Unmarshal([]byte(settingsJSON), &user.Settings)
	return user, nil
}

func (d *DB) GetUserByID(userID int64) (*User, error) {
	var user User
	var settingsJSON string

	err := d.db.QueryRow(
		`SELECT id, email, email_verified, is_admin, password_hash, settings_json
		 FROM users WHERE id = ? AND id NOT IN (SELECT user_id FROM pending_account_deletions)`,
		userID,
	).Scan(&user.ID, &user.Email, &user.EmailVerified, &user.IsAdmin, &user.PasswordHash, &settingsJSON)
	if err != nil {
		return nil, err
	}

	json.Unmarshal([]byte(settingsJSON), &user.Settings)
	return &user, nil
}

// GetUserByEmail returns the user with the given email (case-insensitive),
// or sql.ErrNoRows if no such user exists.
func (d *DB) GetUserByEmail(email string) (*User, error) {
	email = normalizeEmail(email)
	var user User
	var settingsJSON string

	err := d.db.QueryRow(
		`SELECT id, email, email_verified, is_admin, password_hash, settings_json
		 FROM users WHERE lower(email) = ?`,
		email,
	).Scan(&user.ID, &user.Email, &user.EmailVerified, &user.IsAdmin, &user.PasswordHash, &settingsJSON)
	if err != nil {
		return nil, err
	}

	json.Unmarshal([]byte(settingsJSON), &user.Settings)
	return &user, nil
}

// SetUserPassword writes a new password_hash for the given user.
func (d *DB) SetUserPassword(userID int64, passwordHash string) error {
	_, err := d.db.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, passwordHash, userID)
	return err
}

// CreateSession persists a session row keyed on tokenHash with the given
// expiry. The raw token must NOT be passed in.
func (d *DB) CreateSession(userID int64, tokenHash string, expiresAt time.Time) error {
	// A login that checked its password before revocation must not resurrect access.
	result, err := d.db.Exec(
		`INSERT INTO user_sessions (user_id, token_hash, expires_at)
		 SELECT ?1, ?2, ?3 WHERE ?1 NOT IN (SELECT user_id FROM pending_account_deletions)`,
		userID, tokenHash, expiresAt.UTC(),
	)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}

// GetUserBySessionTokenHash looks up the active session by token hash and
// returns the owning user. Returns (nil, nil) when no active session exists
// (missing, expired, or revoked). When a session is matched, expires_at is
// extended to (now + slidingWindow) before returning - this implements the
// rolling-expiry behavior. The extension is written only once it is worth
// more than sessionRenewalSlack, so most requests stay pure reads and do not
// queue behind another connection's write lock.
func (d *DB) GetUserBySessionTokenHash(tokenHash string, slidingWindow time.Duration) (*User, error) {
	var userID int64
	var expiresAt time.Time
	now := time.Now().UTC()
	err := d.db.QueryRow(
		`SELECT user_id, expires_at FROM user_sessions
		 WHERE token_hash = ?
		   AND revoked_at IS NULL
		   AND expires_at > ?`,
		tokenHash, now,
	).Scan(&userID, &expiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	newExpiry := now.Add(slidingWindow)
	gain := newExpiry.Sub(expiresAt)
	// gain < 0 means the stored expiry outlives the window (the window was
	// shortened): write that too, so a session never lasts longer than it.
	if slidingWindow > 0 && (gain < 0 || gain > sessionRenewalSlack(slidingWindow)) {
		// Repeat the liveness predicate from the SELECT above. Without it the
		// renewal matched on token_hash alone, so a logout racing an in-flight
		// request extended the expiry of a row that had just been revoked.
		// Harmless in effect today (revoked_at still blocks authentication),
		// but it meant "expires_at is only ever extended on a live session"
		// was not actually true, and the guard costs one clause.
		if _, err := d.db.Exec(
			`UPDATE user_sessions SET expires_at = ?
			  WHERE token_hash = ? AND revoked_at IS NULL AND expires_at > ?`,
			newExpiry, tokenHash, now,
		); err != nil {
			return nil, err
		}
	}
	return d.GetUserByID(userID)
}

// sessionRenewalSlack is how far a session's stored expiry may lag behind
// (now + window) before it is rewritten, and so how much earlier than the full
// window an idle session can end: an hour, or 1/24 of a window under a day.
func sessionRenewalSlack(window time.Duration) time.Duration {
	return min(time.Hour, window/24)
}

// RevokeSessionByTokenHash marks the matching session row as revoked. Idempotent.
func (d *DB) RevokeSessionByTokenHash(tokenHash string) error {
	_, err := d.db.Exec(
		`UPDATE user_sessions SET revoked_at = CURRENT_TIMESTAMP
		 WHERE token_hash = ? AND revoked_at IS NULL`,
		tokenHash,
	)
	return err
}

// Healthcheck verifies the database answers a trivial query. Used by the
// /api/health deployment probe.
func (d *DB) Healthcheck() error {
	var one int
	return d.db.QueryRow(`SELECT 1`).Scan(&one)
}

// RevokeAllSessionsForUser marks every active session for the user as
// revoked. Used by the operator password-reset path so a reset also logs the
// account out everywhere. Returns the number of sessions revoked. Idempotent.
func (d *DB) RevokeAllSessionsForUser(userID int64) (int64, error) {
	res, err := d.db.Exec(
		`UPDATE user_sessions SET revoked_at = CURRENT_TIMESTAMP
		 WHERE user_id = ? AND revoked_at IS NULL`,
		userID,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListUsers returns every user, ordered by id. Used by the admin user
// management page.
func (d *DB) ListUsers() ([]User, error) {
	rows, err := d.db.Query(
		`SELECT id, email, email_verified, is_admin, password_hash, settings_json
		 FROM users WHERE id NOT IN (SELECT user_id FROM pending_account_deletions) ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		var settingsJSON string
		if err := rows.Scan(&u.ID, &u.Email, &u.EmailVerified, &u.IsAdmin, &u.PasswordHash, &settingsJSON); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(settingsJSON), &u.Settings)
		users = append(users, u)
	}
	return users, rows.Err()
}

// SetUserAdmin updates is_admin for the given user.
func (d *DB) SetUserAdmin(userID int64, isAdmin bool) error {
	_, err := d.db.Exec(`UPDATE users SET is_admin = ? WHERE id = ?`, boolToInt(isAdmin), userID)
	return err
}

// DeleteUserCascade removes the user and every user-owned row that can carry
// private learning data or pasted source text. Delete dependants first to
// respect foreign keys and retain global dictionary decisions.
func (d *DB) DeleteUserCascade(userID int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := deleteAccountLinks(tx, userID); err != nil {
		return err
	}
	large, err := largeAccount(tx, userID)
	if err != nil {
		return err
	}
	if !large {
		return deleteAccountRows(tx, userID)
	}
	if err := revokeForDeletion(tx, userID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := d.finishAccountDeletion(userID); err != nil {
		return fmt.Errorf("%w: %w", ErrDeletionPending, err)
	}
	return nil
}

func deleteAccountLinks(tx *sql.Tx, userID int64) error {
	if _, err := tx.Exec(`
		UPDATE parse_feedback
		   SET reviewed_by_user_id = NULL
		 WHERE reviewed_by_user_id = ?
		   AND user_id <> ?
		   AND parse_session_id NOT IN (SELECT id FROM parse_sessions WHERE user_id = ?)`,
		userID, userID, userID); err != nil {
		return err
	}
	// This user's admin actions on the global correction-issue ledger outlive
	// their account - the issues belong to every learner, not to the admin who
	// triaged them - so null the attribution rather than deleting the issue.
	// These two columns reference users(id) and were previously left dangling,
	// which is now a hard error with foreign_keys=ON.
	if _, err := tx.Exec(
		`UPDATE correction_issues SET quarantined_by = NULL WHERE quarantined_by = ?`,
		userID); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`UPDATE correction_issues SET fixed_by = NULL WHERE fixed_by = ?`,
		userID); err != nil {
		return err
	}

	if err := deleteParseFeedback(tx, `user_id = ?
		    OR parse_session_id IN (SELECT id FROM parse_sessions WHERE user_id = ?)`,
		userID, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		DELETE FROM user_deck_subscriptions
		 WHERE user_id = ?
		    OR deck_id IN (SELECT id FROM decks WHERE user_id = ?)`,
		userID, userID); err != nil {
		return err
	}
	for _, table := range []string{
		"user_known_lemmas",
		"user_ignored_lemmas",
		"user_sessions",
		"parse_sessions",
	} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE user_id = ?`, userID); err != nil {
			return err
		}
	}
	return nil
}

func deleteAccountRows(tx *sql.Tx, userID int64) error {
	if _, err := tx.Exec(`
		DELETE FROM occurrence
		 WHERE deck_id IN (SELECT id FROM decks WHERE user_id = ?)`,
		userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		DELETE FROM sentences
		 WHERE deck_id IN (SELECT id FROM decks WHERE user_id = ?)`,
		userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM decks WHERE user_id = ?`, userID); err != nil {
		return err
	}
	// review_log before card_state/cards: it references both users(id) and
	// cards(id), and was previously not deleted at all. Its rows survived
	// account deletion with a dangling user_id, which is both a retention
	// problem for an advertised "delete my account" feature and a correctness
	// one - a recycled user id would inherit the dead account's review history
	// in ReviewActivity. The live database currently has 4 such rows.
	if _, err := tx.Exec(`
		DELETE FROM review_log
		 WHERE user_id = ?
		    OR card_id IN (SELECT id FROM cards WHERE user_id = ?)`,
		userID, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		DELETE FROM card_state
		 WHERE card_id IN (SELECT id FROM cards WHERE user_id = ?)`,
		userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM cards WHERE user_id = ?`, userID); err != nil {
		return err
	}
	result, err := tx.Exec(`DELETE FROM users WHERE id = ?`, userID)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}

	return tx.Commit()
}

// deleteParseFeedback erases the selected reports and their private undo
// snapshots. A learner deleting their text does not retract a global admin
// decision. Detach the report from live entries and from any later undo
// snapshot that would otherwise point back at the deleted report.
func deleteParseFeedback(tx *sql.Tx, where string, args ...any) error {
	rows, err := tx.Query(`SELECT id, correction_issue_id, lang, surface, proposed_lemma, proposed_pos
		FROM parse_feedback WHERE `+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	issues := make(map[int64]bool)
	for rows.Next() {
		var issue sql.NullInt64
		var f ParseFeedback
		if err := rows.Scan(&f.ID, &issue, &f.Lang, &f.Surface, &f.ProposedLemma, &f.ProposedPOS); err != nil {
			return err
		}
		if issue.Valid {
			issues[issue.Int64] = true
		}
		if f.ProposedLemma == "" {
			continue
		}
		// Match the exact key and owner, including stale links left by a
		// failed undo on older builds. Never scan the full dictionary.
		form, lemma, pos, lang := overrideKey(f.Surface, f.ProposedLemma, f.ProposedPOS, f.Lang)
		if _, err := tx.Exec(`UPDATE forms SET parse_feedback_id = NULL
		    WHERE form = ? AND lang = ? AND lemma = ? AND pos = ? AND parse_feedback_id = ?`,
			form, lang, lemma, pos, f.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE lemmas SET parse_feedback_id = NULL
		    WHERE lemma = ? AND pos = ? AND lang = ? AND parse_feedback_id = ?`,
			lemma, pos, lang, f.ID); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	selected := `(SELECT id FROM parse_feedback WHERE ` + where + `)`
	if _, err := tx.Exec(`UPDATE parse_feedback_override_backup SET prior_parse_feedback_id = NULL
		WHERE prior_parse_feedback_id IN `+selected, args...); err != nil {
		return err
	}
	// The snapshot has an enforced foreign key to parse_feedback.
	if _, err := tx.Exec(`DELETE FROM parse_feedback_override_backup
		WHERE parse_feedback_id IN `+selected, args...); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM parse_feedback WHERE `+where, args...); err != nil {
		return err
	}
	for id := range issues {
		if err := recountIssue(tx, id); err != nil {
			return err
		}
	}
	return nil
}

type sqlReadWriter interface {
	sqlQueryRower
	Exec(query string, args ...any) (sql.Result, error)
}

type sqlQueryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

func (d *DB) CreateDeck(userID int64, title, lang string) (int64, error) {
	result, err := d.db.Exec(
		"INSERT INTO decks (user_id, title, lang, is_public) VALUES (?, ?, ?, 0)",
		userID, title, lang,
	)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (d *DB) CreateSentence(deckID int64, text, lang string) (int64, error) {
	result, err := d.db.Exec(
		"INSERT INTO sentences (deck_id, text, lang) VALUES (?, ?, ?)",
		deckID, text, lang,
	)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (d *DB) GetUserDecks(userID int64) ([]Deck, error) {
	rows, err := d.db.Query(
		"SELECT id, user_id, title, lang, is_public, created_at FROM decks WHERE user_id = ? ORDER BY created_at DESC",
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var decks []Deck
	for rows.Next() {
		var deck Deck
		if err := rows.Scan(&deck.ID, &deck.UserID, &deck.Title, &deck.Lang, &deck.IsPublic, &deck.CreatedAt); err != nil {
			return nil, err
		}
		decks = append(decks, deck)
	}
	return decks, rows.Err()
}

// deckListedWords is a CTE pairing decks with the learner's listed words. It
// needs two CTEs before it: listed (lang, lemma, pos, ...) and shown (a deck
// row plus long_deck). Both halves give the same totals, because a pair whose
// word is not in the deck counts for nothing. They only differ in work: a long
// deck looks up each listed word, a short one looks up each of its own words,
// so many short decks do not each pay for a long list.
const deckListedWords = `deck_listed_words AS (
	SELECT m.id AS deck_id, m.lang AS deck_lang, l.*
	  FROM shown m
	 CROSS JOIN listed l ON l.lang = m.lang
	 WHERE m.long_deck
	UNION ALL
	SELECT DISTINCT m.id, m.lang, l.*
	  FROM shown m
	 CROSS JOIN occurrence o ON o.deck_id = m.id
	 CROSS JOIN listed l ON l.lang = m.lang AND l.lemma = o.lemma AND l.pos = o.pos
	 WHERE NOT m.long_deck
)`

// longDeckExpr is true when deck d has more occurrence rows than there are
// listed words. An uncounted deck counts as short.
const longDeckExpr = `COALESCE(d.occurrence_count > (SELECT COUNT(*) FROM listed), 0)`

// The Official and My Decks lists use the same fast count of studyable
// words. Only My Decks also needs the learner's known, ignored and due words.
func shownDecksCTE(extra, where string) string {
	return `
	 -- Words that quarantined issues hide whole, each once.
	 hidden_words AS MATERIALIZED (
	     SELECT DISTINCT lang, lemma, pos FROM correction_issues
	      WHERE status = 'quarantined' AND lemma <> '' AND pos <> ''
	 ),
	 shown AS MATERIALIZED (
	     SELECT d.*, ` + extra + `,
	            -- Stored totals count every row, so hidden words are taken off
	            -- them below. That is exact while no surface is hidden in this
	            -- language (its rows can be part of a word) and each position has
	            -- one row, and pays off while the deck is longer than the list
	            -- of hidden words. Otherwise the deck's rows are counted.
	            d.occurrence_count IS NOT NULL
	            AND d.lang NOT IN (
	                SELECT lang FROM correction_issues
	                 WHERE status = 'quarantined' AND lemma = '' AND pos = '')
	            AND (d.lang NOT IN (SELECT lang FROM hidden_words)
	                 OR (d.occurrence_count = d.token_count
	                     AND d.occurrence_count > (SELECT COUNT(*) FROM hidden_words))
	            ) AS use_totals
	       FROM decks d
	      WHERE ` + where + `
	 ),
	 -- n: rows of a hidden word that the stored totals of the deck include.
	 hidden_hits AS MATERIALIZED (
	     SELECT m.id AS deck_id, (
	                SELECT COUNT(*) FROM occurrence o
	                 WHERE o.deck_id = m.id AND o.lemma = q.lemma AND o.pos = q.pos
	            ) AS n
	       FROM shown m
	      CROSS JOIN hidden_words q ON q.lang = m.lang
	      WHERE m.use_totals
	 ),
	 hidden AS MATERIALIZED (
	     SELECT deck_id, COUNT(*) AS words, SUM(n) AS tokens
	       FROM hidden_hits WHERE n > 0 GROUP BY deck_id
	 )`
}

var visibleWordCount = `CASE WHEN m.use_totals THEN m.word_count - COALESCE(h.words, 0) ELSE (
	            SELECT COUNT(*) FROM (
	                SELECT DISTINCT o.lemma, o.pos FROM occurrence o
	                 WHERE o.deck_id = m.id AND NOT ` + suppressedOccurrencePredicate("o", "m.lang") + `)
	        ) END`

func userDeckStatsQuery() string {
	subscribed := `EXISTS (
		SELECT 1 FROM user_deck_subscriptions s
		 WHERE s.user_id = ?1 AND s.deck_id = d.id
	)`
	onList := func(table, word, lang string) string {
		return `EXISTS (
			SELECT 1 FROM ` + table + ` u
			 WHERE u.user_id = ?1 AND u.lang = ` + lang + `
			   AND u.lemma = ` + word + `.lemma AND u.pos = ` + word + `.pos
		)`
	}
	// Phase 1c: quarantined occurrences drop out of every learner-facing count.
	shownIn := func(lang string) string {
		return `NOT ` + suppressedOccurrencePredicate("o", lang)
	}
	return `WITH due_cards AS MATERIALIZED (
	     SELECT c.lang, c.lemma, c.pos, c.surface_norm
	       FROM cards c
	      CROSS JOIN card_state cs ON cs.card_id = c.id
	      WHERE c.user_id = ?1
	        AND c.mwe_id IS NULL
	        AND (cs.introduced_at IS NOT NULL OR cs.last_answer_at IS NOT NULL)
	        AND (cs.next_due IS NULL OR cs.next_due <= CURRENT_TIMESTAMP)
	 ),
	 -- Each word once: known, else ignored, else due. Known and ignored
	 -- words are covered; a word that is either is never due.
	 listed AS MATERIALIZED (
	     SELECT lang, lemma, pos, 1 AS known, 1 AS covered
	       FROM user_known_lemmas WHERE user_id = ?1
	     UNION ALL
	     SELECT lang, lemma, pos, 0, 1
	       FROM user_ignored_lemmas i
	      WHERE user_id = ?1 AND NOT ` + onList("user_known_lemmas", "i", "i.lang") + `
	     UNION ALL
	     -- Sorted so that looking them up walks the occurrence index forward.
	     SELECT * FROM (
	         SELECT DISTINCT lang, lemma, pos, 0, 0
	           FROM due_cards due
	          WHERE NOT ` + onList("user_known_lemmas", "due", "due.lang") + `
	            AND NOT ` + onList("user_ignored_lemmas", "due", "due.lang") + `
	          ORDER BY lang, lemma, pos)
	 ),
	 ` + shownDecksCTE(subscribed+" AS subscribed, "+longDeckExpr+" AS long_deck", "d.user_id = ?1 OR "+subscribed) + `,
	 ` + deckListedWords + `,
	 -- n: rows of a covered word in the deck, or 1 for a word with a due card
	 -- for one of the surfaces it has in the deck.
	 hits AS MATERIALIZED (
	     SELECT w.deck_id, w.known, w.covered,
	            CASE WHEN w.covered THEN (
	                SELECT COUNT(*) FROM occurrence o
	                 WHERE o.deck_id = w.deck_id AND o.lemma = w.lemma AND o.pos = w.pos
	                   AND ` + shownIn("w.deck_lang") + `
	            ) ELSE EXISTS (
	                SELECT 1 FROM occurrence o
	                 WHERE o.deck_id = w.deck_id AND o.lemma = w.lemma AND o.pos = w.pos
	                   AND (w.lang, w.lemma, w.pos, ` + occurrenceSurfaceNormExpr("o") + `)
	                       IN (SELECT lang, lemma, pos, surface_norm FROM due_cards)
	                   AND ` + shownIn("w.deck_lang") + `
	            ) END AS n
	       FROM deck_listed_words w
	 ),
	 tally AS MATERIALIZED (
	     SELECT deck_id, SUM(known) AS known, SUM(NOT covered) AS due,
	            SUM(CASE WHEN covered THEN n ELSE 0 END) AS covered
	       FROM hits WHERE n > 0 GROUP BY deck_id
	 )
	 SELECT m.id, m.user_id, m.title, m.lang, m.is_public, m.created_at, m.subscribed,
	        ` + visibleWordCount + ` AS unique_count,
	        COALESCE(t.known, 0) AS known_count,
	        COALESCE(t.due, 0) AS due_count,
	        CASE WHEN m.use_totals THEN m.token_count - COALESCE(h.tokens, 0) ELSE (
	            SELECT COUNT(*) FROM (
	                SELECT DISTINCT o.sentence_id, o.token_ix FROM occurrence o
	                 WHERE o.deck_id = m.id AND ` + shownIn("m.lang") + `)
	        ) END AS total_token_count,
	        -- One row per position: covered rows are covered positions.
	        CASE WHEN m.occurrence_count = m.token_count THEN COALESCE(t.covered, 0) ELSE (
	            SELECT COUNT(*) FROM (
	                SELECT DISTINCT o.sentence_id, o.token_ix FROM occurrence o
	                 WHERE o.deck_id = m.id AND ` + shownIn("m.lang") + `
	                   AND (` + onList("user_known_lemmas", "o", "m.lang") + `
	                        OR ` + onList("user_ignored_lemmas", "o", "m.lang") + `))
	        ) END AS covered_token_count
	   FROM shown m
	   LEFT JOIN tally t ON t.deck_id = m.id
	   LEFT JOIN hidden h ON h.deck_id = m.id
	  ORDER BY m.created_at DESC, m.id DESC`
}

func (d *DB) GetUserDeckStats(userID int64) ([]DeckStats, error) {
	rows, err := d.db.Query(userDeckStatsQuery(), userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	stats := []DeckStats{}
	for rows.Next() {
		var item DeckStats
		// Subscribed is read straight from the SELECT, not derived from
		// UserID-vs-caller. The latter only happens to be correct under
		// today's WHERE clause (owned OR subscribed) - widening the listing
		// later (shared decks, team decks, etc.) would silently break the
		// invariant if we kept inferring it.
		if err := rows.Scan(
			&item.ID,
			&item.UserID,
			&item.Title,
			&item.Lang,
			&item.IsPublic,
			&item.CreatedAt,
			&item.Subscribed,
			&item.Unique,
			&item.Known,
			&item.Due,
			&item.TotalTokens,
			&item.CoveredTokens,
		); err != nil {
			return nil, err
		}
		stats = append(stats, item)
	}
	return stats, rows.Err()
}

// CountUserDecksByLang counts the decks GetUserDeckStats would list (owned plus
// subscribed, each once), without reading a single word of them. Keep the two in
// step if the listing rule changes.
func (d *DB) CountUserDecksByLang(userID int64) (map[string]int, error) {
	rows, err := d.db.Query(
		`SELECT lang, COUNT(*)
		   FROM decks
		  WHERE id IN (
		            SELECT id FROM decks WHERE user_id = ?
		            UNION
		            SELECT deck_id FROM user_deck_subscriptions WHERE user_id = ?
		        )
		  GROUP BY lang`,
		userID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var lang string
		var count int
		if err := rows.Scan(&lang, &count); err != nil {
			return nil, err
		}
		out[lang] = count
	}
	return out, rows.Err()
}

// DeckComprehension computes token-weighted coverage for a deck the user can
// access (owner, public, or subscribed): the share of content-token positions
// covered by the user's known lemmas, plus the top-N uncovered (lemma, pos)
// pairs ranked by how many token positions learning each would unlock.
//
// Token identity is (sentence_id, token_ix): multi-lemma homonym expansion
// stores one occurrence row per candidate, and a position counts as covered
// when ANY of its candidates is known. Ignored lemmas count as covered -
// "ignore" means "don't make me study this" (typically proper names), and
// coverage is a reading-comprehension proxy, not a study queue. Coverage is
// lemma-level; form-level display is a possible later toggle.
//
// Returns sql.ErrNoRows when the deck does not exist or the user cannot see
// it, matching GetDeckDetails.
func (d *DB) DeckComprehension(userID, deckID int64, topN int) (*DeckComprehensionStats, error) {
	var stats DeckComprehensionStats
	err := d.db.QueryRow(
		`SELECT lang FROM decks
		  WHERE id = ?
		    AND (user_id = ?
		         OR is_public = 1
		         OR EXISTS (SELECT 1 FROM user_deck_subscriptions s
		                     WHERE s.user_id = ? AND s.deck_id = decks.id))`,
		deckID, userID, userID,
	).Scan(&stats.Lang)
	if err != nil {
		return nil, err
	}

	// Phase 1c: quarantined occurrences are excluded from coverage and from the
	// unlock ranking. A token position that only had suppressed candidates drops
	// out of TotalTokens entirely - comprehension is a live view of study-able
	// content, and quarantine removes content from circulation globally.
	coveredFlags := `
		SELECT o.sentence_id, o.token_ix,
		       MAX(CASE WHEN uk.lemma IS NOT NULL OR ui.lemma IS NOT NULL
		           THEN 1 ELSE 0 END) AS covered
		  FROM occurrence o
		  LEFT JOIN user_known_lemmas uk
		         ON uk.user_id = ?1 AND uk.lang = ?2
		        AND uk.lemma = o.lemma AND uk.pos = o.pos
		  LEFT JOIN user_ignored_lemmas ui
		         ON ui.user_id = ?1 AND ui.lang = ?2
		        AND ui.lemma = o.lemma AND ui.pos = o.pos
		 WHERE o.deck_id = ?3
		   AND NOT ` + suppressedOccurrencePredicate("o", "?2") + `
		 GROUP BY o.sentence_id, o.token_ix`

	if err := d.db.QueryRow(
		`WITH flags AS (`+coveredFlags+`)
		 SELECT COUNT(*), COALESCE(SUM(covered), 0) FROM flags`,
		userID, stats.Lang, deckID,
	).Scan(&stats.TotalTokens, &stats.CoveredTokens); err != nil {
		return nil, err
	}

	if topN <= 0 || stats.TotalTokens == stats.CoveredTokens {
		return &stats, nil
	}

	rows, err := d.db.Query(
		`WITH flags AS (`+coveredFlags+`)
		 SELECT o.lemma, o.pos, COUNT(*) AS cnt
		   FROM occurrence o
		   JOIN flags f
		     ON f.sentence_id = o.sentence_id
		    AND f.token_ix = o.token_ix
		    AND f.covered = 0
		  WHERE o.deck_id = ?3
		    AND NOT `+suppressedOccurrencePredicate("o", "?2")+`
		  GROUP BY o.lemma, o.pos
		  ORDER BY cnt DESC, o.lemma ASC, o.pos ASC
		  LIMIT ?4`,
		userID, stats.Lang, deckID, topN,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item LemmaTokenCount
		if err := rows.Scan(&item.Lemma, &item.POS, &item.TokenCount); err != nil {
			return nil, err
		}
		stats.TopUnlocks = append(stats.TopUnlocks, item)
	}
	return &stats, rows.Err()
}

func createDeck(q sqlReadWriter, userID int64, title, lang string, isPublic bool) (int64, error) {
	result, err := q.Exec(
		`INSERT INTO decks (user_id, title, lang, is_public)
		 SELECT ?1, ?2, ?3, ?4 WHERE ?1 NOT IN (SELECT user_id FROM pending_account_deletions)`,
		userID, title, lang, boolToInt(isPublic),
	)
	if err != nil {
		return 0, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return 0, err
	} else if n == 0 {
		return 0, sql.ErrNoRows
	}
	return result.LastInsertId()
}

func createSentence(q sqlReadWriter, deckID int64, text, lang string) (int64, error) {
	result, err := q.Exec(
		"INSERT INTO sentences (deck_id, text, lang) VALUES (?, ?, ?)",
		deckID, text, lang,
	)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// createOccurrences inserts one row per six values: deck_id, sentence_id,
// token_ix, surface, lemma, pos.
func createOccurrences(q sqlReadWriter, values []any) error {
	if len(values) == 0 {
		return nil
	}
	_, err := q.Exec(
		`INSERT OR IGNORE INTO occurrence (deck_id, sentence_id, token_ix, surface, lemma, pos)
		 VALUES (?, ?, ?, ?, ?, ?)`+strings.Repeat(`, (?, ?, ?, ?, ?, ?)`, len(values)/6-1),
		values...,
	)
	return err
}

// ensureCard upserts the surface-form review card keyed by
// (user_id, lang, surface_norm, lemma, pos). surface is normalized here; an
// empty normalized surface falls back to the lower-cased lemma so a card always
// has a stable surface axis even when the caller has no occurrence surface.
func ensureCard(q sqlReadWriter, userID int64, lang, surface, lemma, pos string) (int64, error) {
	surfaceNorm := NormalizeCardSurface(surface)
	if surfaceNorm == "" {
		surfaceNorm = NormalizeCardSurface(lemma)
	}
	if _, err := q.Exec(
		`INSERT OR IGNORE INTO cards (user_id, lang, surface_norm, lemma, pos, mwe_id) VALUES (?, ?, ?, ?, ?, NULL)`,
		userID, lang, surfaceNorm, lemma, pos,
	); err != nil {
		return 0, err
	}

	var cardID int64
	if err := q.QueryRow(
		`SELECT id FROM cards WHERE user_id = ? AND lang = ? AND surface_norm = ? AND lemma = ? AND pos = ? AND mwe_id IS NULL ORDER BY id LIMIT 1`,
		userID, lang, surfaceNorm, lemma, pos,
	).Scan(&cardID); err != nil {
		return 0, err
	}
	if _, err := q.Exec(
		`INSERT OR IGNORE INTO card_state (card_id, user_id, lang, fsrs_json, next_due, last_answer_at) VALUES (?, ?, ?, NULL, NULL, NULL)`,
		cardID, userID, lang,
	); err != nil {
		return 0, err
	}

	return cardID, nil
}

func isKnownOrIgnored(q sqlReadWriter, userID int64, lang, lemma, pos string) (bool, error) {
	var count int
	err := q.QueryRow(
		`SELECT COUNT(*) FROM (
			SELECT 1 FROM user_known_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?
			UNION ALL
			SELECT 1 FROM user_ignored_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?
		)`,
		userID, lang, lemma, pos,
		userID, lang, lemma, pos,
	).Scan(&count)
	return count > 0, err
}

func (d *DB) CreateDeckWithSentences(userID int64, title, lang string, sentences []DeckSentenceInput) (int64, error) {
	return d.CreateDeckWithSentencesOptions(userID, title, lang, false, sentences)
}

// CreateDeckWithSentencesOptions creates a deck and optionally marks it as
// public (visible to all users under "Official decks"). Callers are
// responsible for authorising the isPublic flag - see handleCreateDeck.
func (d *DB) CreateDeckWithSentencesOptions(userID int64, title, lang string, isPublic bool, sentences []DeckSentenceInput) (int64, error) {
	return d.saveDeck(userID, title, lang, isPublic, sentences, nil, WriteKey{})
}

// SaveParsedDeck commits the deck, its History entry and the retry receipt
// together. A failed save must not leave the learner's source behind.
func (d *DB) SaveParsedDeck(userID int64, title string, isPublic bool, sentences []DeckSentenceInput, session ParseSession, key WriteKey) (int64, error) {
	return d.saveDeck(userID, title, session.Lang, isPublic, sentences, &session, key)
}

func (d *DB) saveDeck(userID int64, title, lang string, isPublic bool, sentences []DeckSentenceInput, session *ParseSession, key WriteKey) (int64, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if id, err := key.lookup(tx, userID, "deck"); err != nil || id != 0 {
		return id, err
	}

	// One review card per distinct (surface_norm, lemma, pos): surface-form-in-
	// context is the alpha card identity, so the same lemma appearing under two
	// inflections in this deck seeds two cards. Tokens with no surface fall back
	// to the lemma so the card keeps a stable axis. known/ignored are still
	// checked at (lemma, pos) sense scope.
	type cardKey struct {
		surface string
		lemma   string
		pos     string
	}

	cardKeys := make(map[cardKey]struct{})
	for _, sentence := range sentences {
		for _, token := range sentence.Tokens {
			if token.Lemma == "" || token.POS == "" {
				continue
			}
			surfaceNorm := NormalizeCardSurface(token.Form)
			if surfaceNorm == "" {
				surfaceNorm = NormalizeCardSurface(token.Lemma)
			}
			cardKeys[cardKey{surface: surfaceNorm, lemma: token.Lemma, pos: token.POS}] = struct{}{}
		}
	}

	for key := range cardKeys {
		knownOrIgnored, err := isKnownOrIgnored(tx, userID, lang, key.lemma, key.pos)
		if err != nil {
			return 0, err
		}
		if knownOrIgnored {
			continue
		}
		if _, err := ensureCard(tx, userID, lang, key.surface, key.lemma, key.pos); err != nil {
			return 0, err
		}
	}

	deckID, err := createDeck(tx, userID, title, lang, isPublic)
	if err != nil {
		return 0, err
	}

	if session != nil {
		parseID, err := createParseSession(tx, &userID, lang, session.Parser, session.SourceText, session.TotalTokens, session.UniqueWords)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec("UPDATE decks SET parse_session_id = ? WHERE id = ?", parseID, deckID); err != nil {
			return 0, err
		}
	}
	if err := key.remember(tx, userID, "deck", deckID); err != nil {
		return 0, err
	}

	// Words go in 500 at a time: the triggers on occurrence make SQLite open a
	// statement journal for every INSERT, which costs more than the row does.
	words := make([]any, 0, 500*6)
	for _, sentence := range sentences {
		if sentence.Text == "" {
			continue
		}
		sentenceID, err := createSentence(tx, deckID, sentence.Text, lang)
		if err != nil {
			return 0, err
		}
		for _, token := range sentence.Tokens {
			if token.Lemma == "" || token.POS == "" {
				continue
			}
			words = append(words, deckID, sentenceID, token.TokenIx, token.Form, token.Lemma, token.POS)
			if len(words) == cap(words) {
				if err := createOccurrences(tx, words); err != nil {
					return 0, err
				}
				words = words[:0]
			}
		}
	}
	if err := createOccurrences(tx, words); err != nil {
		return 0, err
	}
	// Last write of the transaction: any later occurrence row clears the totals.
	if err := storeDeckTotals(tx, `id = ?`, deckID); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deckID, nil
}

func (d *DB) UserOwnsDeck(userID, deckID int64) (bool, error) {
	var exists int
	err := d.db.QueryRow(
		`SELECT 1 FROM decks WHERE id = ? AND user_id = ?`,
		deckID, userID,
	).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// UserCanStudyDeck returns true if the user owns the deck or has subscribed
// to it via the official-deck list. Used by review-by-deck filtering.
func (d *DB) UserCanStudyDeck(userID, deckID int64) (bool, error) {
	var exists int
	err := d.db.QueryRow(
		`SELECT 1 FROM decks d
		  WHERE d.id = ?
		    AND (d.user_id = ?
		         OR EXISTS (SELECT 1 FROM user_deck_subscriptions s
		                     WHERE s.user_id = ? AND s.deck_id = d.id))`,
		deckID, userID, userID,
	).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// PublicDeckSummary is one row of the official-deck listing.
type PublicDeckSummary struct {
	Deck
	Unique int
	// Subscribed is true if the requesting user has added this deck to
	// their studying list (does not apply when IsOwner is true).
	Subscribed bool
	// IsOwner is true if the deck was created by the requesting user.
	// Owners see their own deck in the catalog so they can verify what
	// other users will see; the UI suppresses the subscribe button.
	IsOwner bool
}

var publicDecksQuery = `WITH ` + shownDecksCTE(`EXISTS (
	            SELECT 1 FROM user_deck_subscriptions s
	             WHERE s.user_id = ?1 AND s.deck_id = d.id
	        ) AS subscribed`, "d.is_public = 1") + `
	 SELECT m.id, m.user_id, m.title, m.lang, m.is_public, m.created_at,
	        ` + visibleWordCount + ` AS unique_count, m.subscribed
	   FROM shown m
	   LEFT JOIN hidden h ON h.deck_id = m.id
	  ORDER BY m.created_at DESC, m.id DESC`

// ListPublicDecksForUser returns every is_public deck (including ones the
// requesting user owns), alongside whether they've added it to their
// studying list. The owner case is signaled via PublicDeckSummary.IsOwner so
// the UI can render it without a meaningless "Add to studying" button - an
// admin verifying their own publication still wants to see it in the
// catalog the way other users will.
func (d *DB) ListPublicDecksForUser(userID int64) ([]PublicDeckSummary, error) {
	rows, err := d.db.Query(publicDecksQuery, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := []PublicDeckSummary{}
	for rows.Next() {
		var item PublicDeckSummary
		if err := rows.Scan(
			&item.ID,
			&item.UserID,
			&item.Title,
			&item.Lang,
			&item.IsPublic,
			&item.CreatedAt,
			&item.Unique,
			&item.Subscribed,
		); err != nil {
			return nil, err
		}
		item.IsOwner = item.UserID == userID
		results = append(results, item)
	}
	return results, rows.Err()
}

// occurrenceSurfaceNormExpr returns a SQL expression yielding the normalized
// surface of the occurrence aliased as occAlias, falling back to the
// normalized lemma when no surface was recorded. This mirrors
// exactly how cards.surface_norm is seeded below, so it is THE join expression
// for matching an occurrence to its surface-form card. Joining card to
// occurrence on (lemma, pos) alone is wrong now that cards are
// surface-specific: two inflections of one lemma are different cards.
func occurrenceSurfaceNormExpr(occAlias string) string {
	return `COALESCE(NULLIF(normalize_surface(` + occAlias + `.surface), ''), normalize_surface(` + occAlias + `.lemma))`
}

// SubscribeUserToPublicDeck records that the user has added an official deck
// to their studying list and seeds cards for each unique (lemma, pos) in the
// deck, skipping lemmas the user has already marked known or ignored. Idempotent.
// Returns sql.ErrNoRows if the deck does not exist or is not public.
func (d *DB) SubscribeUserToPublicDeck(userID, deckID int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var lang string
	var ownerID int64
	var isPublic int
	if err := tx.QueryRow(
		`SELECT lang, user_id, is_public FROM decks WHERE id = ?`,
		deckID,
	).Scan(&lang, &ownerID, &isPublic); err != nil {
		return err
	}
	if isPublic != 1 {
		return sql.ErrNoRows
	}
	if ownerID == userID {
		// Owners implicitly study their own decks. No subscription row needed.
		return tx.Commit()
	}

	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO user_deck_subscriptions (user_id, deck_id) VALUES (?, ?)`,
		userID, deckID,
	); err != nil {
		return err
	}

	// Seed cards in two bulk INSERTs instead of a per-lemma Go loop. For a
	// novel-sized deck (~12k unique lemmas) the loop variant did ~24k
	// queries inside the write transaction and held the SQLite write lock
	// for tens of seconds, blocking every other writer. The two statements
	// below do the same work and the lock is held for milliseconds.
	//
	// 1. INSERT a surface-form card for each unique (surface_norm, lemma, pos)
	//    in the deck the user hasn't already marked known or ignored. A lemma
	//    that appears under several surface forms (different inflections) seeds
	//    one card per surface - surface-in-context is the alpha card identity.
	//    Occurrences with an empty normalized surface fall
	//    back to the lemma so the card still has a stable axis. The unique index
	//    on cards keeps this idempotent for users who re-subscribe. known/ignored
	//    are still checked at (lemma, pos) sense scope - knowing a lemma
	//    suppresses all of its surface cards.
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO cards (user_id, lang, surface_norm, lemma, pos, mwe_id)
		 SELECT DISTINCT ?, ?,
		        `+occurrenceSurfaceNormExpr("o")+`,
		        o.lemma, o.pos, NULL
		   FROM occurrence o
		  WHERE o.deck_id = ?
		    AND o.lemma != ''
		    AND o.pos   != ''
		    AND NOT EXISTS (
		        SELECT 1 FROM user_known_lemmas uk
		         WHERE uk.user_id = ? AND uk.lang = ?
		           AND uk.lemma   = o.lemma AND uk.pos = o.pos
		    )
		    AND NOT EXISTS (
		        SELECT 1 FROM user_ignored_lemmas ui
		         WHERE ui.user_id = ? AND ui.lang = ?
		           AND ui.lemma   = o.lemma AND ui.pos = o.pos
		    )`,
		userID, lang, deckID,
		userID, lang,
		userID, lang,
	); err != nil {
		return err
	}

	// 2. Seed card_state for any card that doesn't have one yet (a card
	//    inserted just now, or a pre-existing card from another deck whose
	//    state row was somehow missing). Matching on this deck's occurrence
	//    (surface, lemma, pos) rows scopes the work to seeds we just made.
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO card_state (card_id, user_id, lang, fsrs_json, next_due, last_answer_at)
		 SELECT c.id, c.user_id, c.lang, NULL, NULL, NULL
		   FROM cards c
		  WHERE c.user_id = ? AND c.lang = ? AND c.mwe_id IS NULL
		    AND EXISTS (
		        SELECT 1 FROM occurrence o
		         WHERE o.deck_id = ?
		           AND o.lemma   = c.lemma
		           AND o.pos     = c.pos
		           AND `+occurrenceSurfaceNormExpr("o")+` = c.surface_norm
		    )`,
		userID, lang, deckID,
	); err != nil {
		return err
	}

	return tx.Commit()
}

// UserSubscribedToDeck returns true if the user has added this deck to their
// studying list via user_deck_subscriptions. Returns false when they own the
// deck (ownership is not represented in the subscriptions table).
func (d *DB) UserSubscribedToDeck(userID, deckID int64) (bool, error) {
	var exists int
	err := d.db.QueryRow(
		`SELECT 1 FROM user_deck_subscriptions WHERE user_id = ? AND deck_id = ?`,
		userID, deckID,
	).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// UnsubscribeUserFromPublicDeck removes the studying-list entry. Cards
// previously seeded for this deck are left in place, matching how deleting
// one's own deck preserves global learning state.
func (d *DB) UnsubscribeUserFromPublicDeck(userID, deckID int64) error {
	res, err := d.db.Exec(
		`DELETE FROM user_deck_subscriptions WHERE user_id = ? AND deck_id = ?`,
		userID, deckID,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// SetDeckIsPublic toggles a deck's official-deck status. Caller is
// responsible for authorising the operation (admin-only at the handler
// layer) - this method intentionally does not filter by user_id so admins
// can re-publish decks they don't personally own. Returns sql.ErrNoRows if
// the deck doesn't exist.
func (d *DB) SetDeckIsPublic(deckID int64, isPublic bool) error {
	result, err := d.db.Exec(
		`UPDATE decks SET is_public = ? WHERE id = ?
		    AND user_id NOT IN (SELECT user_id FROM pending_account_deletions)`,
		boolToInt(isPublic), deckID,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// UpdateDeckTitleAndPublic applies a combined title/visibility PATCH
// atomically. Visibility is admin-authorized at the handler layer; title still
// requires ownership here so the transaction cannot publish a deck if the
// rename half fails.
func (d *DB) UpdateDeckTitleAndPublic(userID, deckID int64, title string, isPublic bool) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	result, err := tx.Exec(
		`UPDATE decks SET is_public = ? WHERE id = ?
		    AND user_id NOT IN (SELECT user_id FROM pending_account_deletions)`,
		boolToInt(isPublic), deckID,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}

	result, err = tx.Exec(
		`UPDATE decks SET title = ? WHERE id = ? AND user_id = ?`,
		title, deckID, userID,
	)
	if err != nil {
		return err
	}
	rowsAffected, err = result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}

	return tx.Commit()
}

func (d *DB) UpdateDeckTitle(userID, deckID int64, title string) error {
	result, err := d.db.Exec(
		`UPDATE decks SET title = ? WHERE id = ? AND user_id = ?`,
		title, deckID, userID,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// FindOfficialDeckByTitle returns the ID of an official (is_public = 1) deck
// owned by ownerID with an exact (title, lang) match, or sql.ErrNoRows if none
// exists. Used by cmd/seedcolddeck to find a prior run's starter deck before
// reseeding, so re-running the seeder does not silently duplicate it.
func (d *DB) FindOfficialDeckByTitle(ownerID int64, title, lang string) (int64, error) {
	var id int64
	err := d.db.QueryRow(
		`SELECT id FROM decks WHERE user_id = ? AND title = ? AND lang = ? AND is_public = 1`,
		ownerID, title, lang,
	).Scan(&id)
	return id, err
}

func (d *DB) DeleteDeck(userID, deckID int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM occurrence WHERE deck_id = ? AND deck_id IN (SELECT id FROM decks WHERE id = ? AND user_id = ?)`, deckID, deckID, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sentences WHERE deck_id = ? AND deck_id IN (SELECT id FROM decks WHERE id = ? AND user_id = ?)`, deckID, deckID, userID); err != nil {
		return err
	}
	// Foreign keys are enforced but declared without ON DELETE CASCADE, so the
	// children have to go before the deck or its delete fails.
	// Same guard pattern as above: only clear subscriptions when the deck is
	// actually owned by the caller (= will actually be deleted below).
	if _, err := tx.Exec(`DELETE FROM user_deck_subscriptions WHERE deck_id = ? AND deck_id IN (SELECT id FROM decks WHERE id = ? AND user_id = ?)`, deckID, deckID, userID); err != nil {
		return err
	}
	deckResult, err := tx.Exec(`DELETE FROM decks WHERE id = ? AND user_id = ?`, deckID, userID)
	if err != nil {
		return err
	}
	rowsAffected, err := deckResult.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}
	// Keep the spent key to reject delayed retries, but forget the fingerprint.
	if _, err := tx.Exec("UPDATE write_receipts SET digest = X'' WHERE user_id = ? AND action = 'deck' AND result_id = ?", userID, deckID); err != nil {
		return err
	}
	return tx.Commit()
}

type DeckLemma struct {
	Lemma           string
	POS             string
	Forms           []string
	Count           int
	Gloss           string
	ExampleSentence string
}

type DeckDetails struct {
	Deck
	ParseSessionID *int64
	TotalTokens    int
	Lemmas         []DeckLemma
}

// GetDeckDetails returns the deck's metadata and an aggregated list of
// (lemma, pos) entries with counts, glosses, and a representative example
// sentence. Returns sql.ErrNoRows when none of these apply:
//   - the user owns the deck;
//   - the deck is currently public; or
//   - the user has an active subscription (was studying the deck before it
//     was unpublished - they keep read-only access).
//
// The third clause is the "grandfather" rule: unpublishing a deck must not
// 404 learners who already added it to their studying list. GetUserDeckStats
// keeps showing the deck for them; this query has to agree.
func (d *DB) GetDeckDetails(userID, deckID int64) (*DeckDetails, error) {
	var details DeckDetails
	var parseSessionID sql.NullInt64
	err := d.db.QueryRow(
		`SELECT id, user_id, title, lang, is_public, parse_session_id, created_at
		   FROM decks
		  WHERE id = ?
		    AND (user_id = ?
		         OR is_public = 1
		         OR EXISTS (SELECT 1 FROM user_deck_subscriptions s
		                     WHERE s.user_id = ? AND s.deck_id = ?))`,
		deckID, userID, userID, deckID,
	).Scan(&details.ID, &details.UserID, &details.Title, &details.Lang, &details.IsPublic, &parseSessionID, &details.CreatedAt)
	if err != nil {
		return nil, err
	}
	if parseSessionID.Valid {
		details.ParseSessionID = &parseSessionID.Int64
	}

	rows, err := d.db.Query(
		`SELECT o.lemma,
		        o.pos,
		        COALESCE(GROUP_CONCAT(DISTINCT NULLIF(o.surface, '')), '') AS forms,
		        COUNT(*) AS cnt,
		        COALESCE(l.gloss, '') AS gloss,
		        COALESCE((
		            SELECT s.text
		              FROM occurrence o2
		              JOIN sentences s ON s.id = o2.sentence_id
		             WHERE o2.deck_id = o.deck_id
		               AND o2.lemma   = o.lemma
		               AND o2.pos     = o.pos
		               AND NOT `+suppressedOccurrencePredicate("o2", "?1")+`
		             ORDER BY o2.sentence_id, o2.token_ix
		             LIMIT 1
		        ), '') AS example
		   FROM occurrence o
		   LEFT JOIN lemmas l
		          ON l.lemma = o.lemma
		         AND l.pos   = o.pos
		         AND l.lang  = ?1
		  WHERE o.deck_id = ?2
		    AND NOT `+suppressedOccurrencePredicate("o", "?1")+`
		  GROUP BY o.lemma, o.pos, l.gloss
		  ORDER BY cnt DESC, o.lemma`,
		details.Lang, deckID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	details.Lemmas = []DeckLemma{}
	keys := make([]LemmaKey, 0)
	for rows.Next() {
		var item DeckLemma
		var formsCSV string
		if err := rows.Scan(&item.Lemma, &item.POS, &formsCSV, &item.Count, &item.Gloss, &item.ExampleSentence); err != nil {
			return nil, err
		}
		if formsCSV != "" {
			item.Forms = strings.Split(formsCSV, ",")
			sort.Strings(item.Forms)
		}
		details.TotalTokens += item.Count
		keys = append(keys, LemmaKey{Lemma: item.Lemma, POS: item.POS})
		details.Lemmas = append(details.Lemmas, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if glosses := d.BatchLookupGlosses(keys, details.Lang); len(glosses) > 0 {
		for i := range details.Lemmas {
			key := LemmaKey{Lemma: details.Lemmas[i].Lemma, POS: details.Lemmas[i].POS}
			if gloss := glosses[key]; gloss != "" {
				details.Lemmas[i].Gloss = gloss
			}
		}
	}

	return &details, nil
}

func (d *DB) SetDeckParseSession(userID, deckID, parseSessionID int64) error {
	res, err := d.db.Exec(
		`UPDATE decks SET parse_session_id = ? WHERE id = ? AND user_id = ?`,
		parseSessionID, deckID, userID,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// CreateOccurrence records that a lemma+pos token appeared at position tokenIx
// within the given sentence (which belongs to the given deck).
func (d *DB) CreateOccurrence(deckID, sentenceID int64, tokenIx int, lemma, pos string) error {
	return createOccurrences(d.db, []any{deckID, sentenceID, tokenIx, "", lemma, pos})
}

// FormsCount returns the number of rows in the forms table for the given lang.
// Used at startup to detect whether the dictionary has been imported.
func (d *DB) FormsCount(lang string) (int, error) {
	var count int
	err := d.db.QueryRow(
		`SELECT COUNT(*) FROM forms WHERE lang = ?`, lang,
	).Scan(&count)
	return count, err
}

func (d *DB) UpsertLemma(lemma, pos, gloss, lang string) error {
	_, err := d.db.Exec(
		`INSERT OR REPLACE INTO lemmas (lemma, pos, gloss, lang) VALUES (?, ?, ?, ?)`,
		lemma, pos, gloss, lang,
	)
	return err
}

func (d *DB) UpsertForm(form, lemma, pos, lang string) error {
	_, err := d.db.Exec(
		`INSERT OR REPLACE INTO forms (form, lemma, pos, lang) VALUES (?, ?, ?, ?)`,
		strings.ToLower(strings.TrimSpace(form)), lemma, pos, lang,
	)
	return err
}

// SourceManual / SourceAnki tag where a known-lemma row came from. The
// strings live on the wire (POST/PUT body and response) so they're stable
// here too. Other strings are accepted by the store but rejected by the
// handlers - keep the supported set small.
const (
	SourceManual = "manual"
	SourceAnki   = "anki"
)

// ErrKnownWordsReplaceNoResolvedWords is returned by ReplaceKnownWords when the
// caller submitted a non-empty word list but none of the surfaces resolved to a
// dictionary lemma. Without this guard the replace diff would treat every
// current row as removed and silently wipe the user's known-word list. An
// explicit empty list (clear-vocabulary) is still allowed.
var ErrKnownWordsReplaceNoResolvedWords = errors.New("no submitted words could be resolved; refusing to replace known words")

// ImportKnownWords is additive: new rows are inserted with the given source. A
// manual import that collides with an existing Anki row upgrades that row to
// source='manual', so a later Anki-scoped sync cannot delete a word the user
// explicitly confirmed. An Anki import never claims an existing manual row.
// source defaults to "manual" if empty.
func (d *DB) ImportKnownWords(userID int64, lang string, words []string, source string) ([]KnownLemma, []string, error) {
	if source == "" {
		source = SourceManual
	}
	if !IsValidKnownWordSource(source) {
		return nil, nil, fmt.Errorf("%w: known-word source %q", ErrInvalidState, source)
	}
	normalized := make([]string, 0, len(words))
	seen := make(map[string]struct{}, len(words))
	for _, word := range words {
		trimmed := strings.TrimSpace(strings.ToLower(word))
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		normalized = append(normalized, trimmed)
	}

	// Resolve before opening the transaction: BatchLookupForms is a read
	// against the dictionary side of the store and holding the SQLite write
	// lock across it would block every other writer. Mirrors ReplaceKnownWords.
	resolutions := d.BatchLookupForms(normalized, lang, ParserCustom)
	imported := make([]KnownLemma, 0, len(resolutions))
	unresolved := make([]string, 0)
	importedSeen := make(map[string]struct{}, len(resolutions))

	// One transaction for the whole import. Previously each word was its own
	// d.db.Exec, so an error partway through left the list half-imported -
	// exactly the half-applied state ReplaceKnownWords documents a transaction
	// to avoid. It also matters now that each word is two statements (insert
	// known, clear ignored) that must not be observable apart.
	tx, err := d.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	for _, word := range normalized {
		resolution, ok := resolutions[word]
		if !ok || resolution.Lemma == "" || resolution.POS == "" {
			unresolved = append(unresolved, word)
			continue
		}
		// Marking a lemma known must clear any "ignored" row for it: the two
		// tables encode one tri-state (unknown / known / ignored) and a lemma
		// in both is a contradiction. The four Mark*Known/Mark*Ignored methods
		// have always deleted from the opposite table; this importer and
		// ReplaceKnownWords did not, so ignoring a word and then importing a
		// list (textbox, file, or Anki sync) containing any of its forms left
		// rows in both. BatchLemmaStates evaluates `case known:` first, so the
		// UI showed it as known while GetNextReviewCard's ignored-NOT EXISTS
		// still excluded it from review - with no affordance to notice or fix.
		if err := upsertKnownClearingIgnored(tx, userID, lang, resolution.Lemma, resolution.POS, source); err != nil {
			return nil, nil, err
		}
		key := resolution.Lemma + "\x00" + resolution.POS
		if _, ok := importedSeen[key]; ok {
			continue
		}
		importedSeen[key] = struct{}{}
		imported = append(imported, KnownLemma{
			Lemma: resolution.Lemma,
			POS:   resolution.POS,
			Lang:  lang,
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return imported, unresolved, nil
}

// upsertKnownClearingIgnored marks (lemma, pos) known for the user and removes
// any ignored row for the same key, keeping the known/ignored tri-state
// mutually exclusive.
//
// The source precedence rule is preserved exactly: a manual import upgrades an
// existing anki row, while an anki import never claims an existing manual row
// (that is what `WHERE excluded.source = 'manual'` on the upsert does).
func upsertKnownClearingIgnored(q sqlReadWriter, userID int64, lang, lemma, pos, source string) error {
	if _, err := q.Exec(
		`INSERT INTO user_known_lemmas (user_id, lang, lemma, pos, source) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(user_id, lang, lemma, pos) DO UPDATE SET source = excluded.source
		 WHERE excluded.source = 'manual'`,
		userID, lang, lemma, pos, source,
	); err != nil {
		return err
	}
	_, err := q.Exec(
		`DELETE FROM user_ignored_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
		userID, lang, lemma, pos,
	)
	return err
}

// ReplaceKnownWords makes the user's known-words for one language exactly
// match the set produced by resolving `words`. Used by the Anki "sync"
// flow when the user opts into replace mode: vocabulary that no longer
// appears in their Anki deck is removed, and new entries are added.
//
// `scope` controls which rows the diff is allowed to remove:
//   - "all": every row in the user/lang scope is in play. A row not in the
//     new target set is deleted regardless of its source.
//   - "anki" (default): only rows with source='anki' can be deleted. Rows
//     the user marked manually (textbox, file, inspect/review) survive
//     the sync.
//
// New rows are always inserted with source='anki' since they came from a
// sync. INSERT OR IGNORE means an existing row keeps its current source -
// a word that's both in Anki and was previously marked manually stays
// manual and is therefore preserved by the next "anki" scope sync.
//
// The diff happens inside a single transaction so the user never observes a
// half-applied state, and we never DELETE rows we're about to re-INSERT.
//
// Returns:
//   - added:      lemma+POS pairs newly inserted this call (rows that
//     actually changed; pre-existing rows aren't counted)
//   - removed:    lemma+POS pairs deleted this call
//   - unresolved: surface forms the parser couldn't resolve (untouched)
func (d *DB) ReplaceKnownWords(userID int64, lang string, words []string, scope string) ([]KnownLemma, []KnownLemma, []string, error) {
	if scope == "" {
		scope = SourceAnki
	}
	if scope != "all" && scope != SourceAnki {
		return nil, nil, nil, fmt.Errorf("invalid scope %q", scope)
	}
	// Normalise + dedupe input. Mirrors ImportKnownWords so callers can rely
	// on the same parsing rules.
	normalized := make([]string, 0, len(words))
	seen := make(map[string]struct{}, len(words))
	for _, word := range words {
		trimmed := strings.TrimSpace(strings.ToLower(word))
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		normalized = append(normalized, trimmed)
	}

	// Resolve outside the transaction - BatchLookupForms is read-only against
	// the dictionary side of the store and we want to hold the write lock for
	// as little time as possible.
	resolutions := d.BatchLookupForms(normalized, lang, "custom")

	type key struct{ lemma, pos string }
	target := make(map[key]struct{}, len(resolutions))
	unresolved := make([]string, 0)
	for _, word := range normalized {
		res, ok := resolutions[word]
		if !ok || res.Lemma == "" || res.POS == "" {
			unresolved = append(unresolved, word)
			continue
		}
		target[key{res.Lemma, res.POS}] = struct{}{}
	}
	// Guard against a destructive wipe: if the caller submitted words but none
	// resolved, the diff below would delete every current row. Refuse before
	// opening the write transaction. An explicit empty list still clears.
	if len(words) > 0 && len(target) == 0 {
		return nil, nil, unresolved, ErrKnownWordsReplaceNoResolvedWords
	}

	tx, err := d.db.Begin()
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	// Current state for the user+lang, narrowed by scope. With scope='anki'
	// we only see rows that came from a prior Anki import, so the diff can
	// only ever delete those. Rows the user added through other paths
	// (textbox, file, inspect/review) are invisible to the diff and survive.
	currentQuery := `SELECT lemma, pos FROM user_known_lemmas WHERE user_id = ? AND lang = ?`
	args := []any{userID, lang}
	if scope == SourceAnki {
		currentQuery += ` AND source = ?`
		args = append(args, SourceAnki)
	}
	rows, err := tx.Query(currentQuery, args...)
	if err != nil {
		return nil, nil, nil, err
	}
	current := make(map[key]struct{})
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.lemma, &k.pos); err != nil {
			_ = rows.Close()
			return nil, nil, nil, err
		}
		current[k] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, nil, err
	}
	_ = rows.Close()

	// Diff.
	removed := make([]KnownLemma, 0)
	for k := range current {
		if _, keep := target[k]; keep {
			continue
		}
		deleteQuery := `DELETE FROM user_known_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`
		deleteArgs := []any{userID, lang, k.lemma, k.pos}
		if scope == SourceAnki {
			deleteQuery += ` AND source = ?`
			deleteArgs = append(deleteArgs, SourceAnki)
		}
		if _, err := tx.Exec(deleteQuery, deleteArgs...); err != nil {
			return nil, nil, nil, err
		}
		removed = append(removed, KnownLemma{Lemma: k.lemma, POS: k.pos, Lang: lang})
	}
	added := make([]KnownLemma, 0)
	for k := range target {
		if _, exists := current[k]; exists {
			continue
		}
		// INSERT OR IGNORE: if a row already exists with source='manual' (so
		// it wasn't in `current` because we filtered to anki-source), we
		// leave it alone - the user marked this word through another path
		// and we don't want to "claim" it for Anki. RowsAffected lets us
		// distinguish real inserts from ignored conflicts so `added`
		// reflects what actually changed.
		res, err := tx.Exec(
			`INSERT OR IGNORE INTO user_known_lemmas (user_id, lang, lemma, pos, source) VALUES (?, ?, ?, ?, ?)`,
			userID, lang, k.lemma, k.pos, SourceAnki,
		)
		if err != nil {
			return nil, nil, nil, err
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			added = append(added, KnownLemma{Lemma: k.lemma, POS: k.pos, Lang: lang})
		}
		// Keep the known/ignored tri-state mutually exclusive. See
		// upsertKnownClearingIgnored: a word the user had ignored and that now
		// arrives from an Anki sync must leave the ignored list, or it ends up
		// in both tables and shows as "known" while staying out of review.
		//
		// Unconditional, not gated on n > 0: a row that already existed as
		// known (so INSERT OR IGNORE was a no-op) may still have a stale
		// ignored row beside it from before this fix.
		if _, err := tx.Exec(
			`DELETE FROM user_ignored_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
			userID, lang, k.lemma, k.pos,
		); err != nil {
			return nil, nil, nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, nil, err
	}
	return added, removed, unresolved, nil
}

func (d *DB) ListKnownWords(userID int64, lang string) ([]KnownLemma, error) {
	rows, err := d.db.Query(
		`SELECT lemma, pos, lang
		 FROM user_known_lemmas
		 WHERE user_id = ? AND lang = ?
		 ORDER BY lemma ASC, pos ASC`,
		userID, lang,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var lemmas []KnownLemma
	for rows.Next() {
		var lemma KnownLemma
		if err := rows.Scan(&lemma.Lemma, &lemma.POS, &lemma.Lang); err != nil {
			return nil, err
		}
		lemmas = append(lemmas, lemma)
	}
	return lemmas, rows.Err()
}

func (d *DB) DeleteKnownWord(userID int64, lang, lemma, pos string) error {
	_, err := d.db.Exec(
		`DELETE FROM user_known_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
		userID, lang, lemma, pos,
	)
	return err
}

// DeleteAllKnownWords clears every known-word row for one (user, lang). Used
// by the vocab page's "Delete all vocabulary" action; the per-language scope
// keeps a user studying both FI and ET from accidentally wiping the other
// language. Returns the number of rows removed.
func (d *DB) DeleteAllKnownWords(userID int64, lang string) (int64, error) {
	res, err := d.db.Exec(
		`DELETE FROM user_known_lemmas WHERE user_id = ? AND lang = ?`,
		userID, lang,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (d *DB) BatchLemmaStates(userID int64, lang string, lemmas []LemmaKey) (map[LemmaKey]string, error) {
	result := make(map[LemmaKey]string, len(lemmas))
	if len(lemmas) == 0 {
		return result, nil
	}

	seen := make(map[LemmaKey]struct{}, len(lemmas))
	unique := make([]LemmaKey, 0, len(lemmas))
	for _, lemma := range lemmas {
		if lemma.Lemma == "" || lemma.POS == "" {
			continue
		}
		if _, ok := seen[lemma]; ok {
			continue
		}
		seen[lemma] = struct{}{}
		unique = append(unique, lemma)
	}
	if len(unique) == 0 {
		return result, nil
	}

	stmt, err := d.db.Prepare(`
		SELECT
			EXISTS(SELECT 1 FROM user_known_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?),
			EXISTS(SELECT 1 FROM user_ignored_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?)
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	for _, lemma := range unique {
		var known, ignored bool
		if err := stmt.QueryRow(
			userID, lang, lemma.Lemma, lemma.POS,
			userID, lang, lemma.Lemma, lemma.POS,
		).Scan(&known, &ignored); err != nil {
			return nil, err
		}
		switch {
		case known:
			result[lemma] = "known"
		case ignored:
			result[lemma] = "ignored"
		}
	}

	return result, nil
}

func (d *DB) MarkLemmaKnown(userID int64, lang, lemma, pos string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT INTO user_known_lemmas (user_id, lang, lemma, pos, source) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(user_id, lang, lemma, pos) DO UPDATE SET source = excluded.source`,
		userID, lang, lemma, pos, SourceManual,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`DELETE FROM user_ignored_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
		userID, lang, lemma, pos,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) MarkLemmaIgnored(userID int64, lang, lemma, pos string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO user_ignored_lemmas (user_id, lang, lemma, pos) VALUES (?, ?, ?, ?)`,
		userID, lang, lemma, pos,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`DELETE FROM user_known_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
		userID, lang, lemma, pos,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// clearLemmaStateSurfacesSQL lists the surfaces a (lemma, pos) appears under in
// the decks a user can study. CROSS JOIN is deliberate: SQLite keeps its written
// order, so the search starts from decks and probes idx_occurrence_deck_lemma_pos
// once per deck. With a plain JOIN it scans every user's occurrences instead,
// inside ClearLemmaState's write transaction.
const clearLemmaStateSurfacesSQL = `SELECT DISTINCT normalize_surface(o.surface)
		   FROM decks d
		  CROSS JOIN occurrence o ON o.deck_id = d.id
		  WHERE (d.user_id = ?
		         OR EXISTS (SELECT 1 FROM user_deck_subscriptions s
		                     WHERE s.user_id = ? AND s.deck_id = d.id))
		    AND d.lang = ?
		    AND o.lemma = ?
		    AND o.pos = ?
		    AND o.surface <> ''
		  ORDER BY normalize_surface(o.surface) ASC`

// ClearLemmaState removes the given (lemma, pos) from both the known and
// ignored lists for a user, returning the lemma to the neutral / unknown
// state. If a deck containing this lemma was created while the lemma was
// known/ignored, CreateDeckWithSentences would have skipped seeding card
// rows - so we re-seed one surface-form card per distinct surface the lemma
// appears under in the user's own or subscribed decks, so every surface form
// is reachable from the review queue once the user has marked it unknown
// again. When the lemma has no recorded occurrence surface, a single card
// keyed on the lemma is seeded as a fallback.
func (d *DB) ClearLemmaState(userID int64, lang, lemma, pos string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`DELETE FROM user_known_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
		userID, lang, lemma, pos,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`DELETE FROM user_ignored_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
		userID, lang, lemma, pos,
	); err != nil {
		return err
	}

	// Collect distinct surfaces this (lemma, pos) appears under in decks the
	// user can study. Deterministic order for reproducibility.
	rows, err := tx.Query(
		clearLemmaStateSurfacesSQL,
		userID, userID, lang, lemma, pos,
	)
	if err != nil {
		return err
	}
	var surfaces []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return err
		}
		surfaces = append(surfaces, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(surfaces) == 0 {
		surfaces = []string{""} // ensureCard falls back to the lemma
	}
	for _, s := range surfaces {
		if _, err := ensureCard(tx, userID, lang, s, lemma, pos); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) IsKnownOrIgnored(userID int64, lang, lemma, pos string) (bool, error) {
	return isKnownOrIgnored(d.db, userID, lang, lemma, pos)
}

// EnsureCard upserts a surface-form review card. surface is the surface form
// the learner encountered; when empty it falls back to the lemma so the card
// keeps a stable identity. (lemma, pos) is the sense discriminator.
func (d *DB) EnsureCard(userID int64, lang, surface, lemma, pos string) (int64, error) {
	return ensureCard(d.db, userID, lang, surface, lemma, pos)
}

func (d *DB) CountCards(userID int64, lang string) (int, error) {
	var count int
	err := d.db.QueryRow(
		`SELECT COUNT(*) FROM cards WHERE user_id = ? AND lang = ?`,
		userID, lang,
	).Scan(&count)
	return count, err
}

func (d *DB) CountKnownLemmas(userID int64) (int, error) {
	var count int
	err := d.db.QueryRow(
		`SELECT COUNT(*) FROM user_known_lemmas WHERE user_id = ?`,
		userID,
	).Scan(&count)
	return count, err
}

// CountKnownLemmasByLang returns per-language counts of the user's known
// lemmas. Languages with zero known words are not included; callers should
// treat a missing key as zero. Used by the Languages page to surface a
// "vocab stat" next to each language alongside the deck count.
func (d *DB) CountKnownLemmasByLang(userID int64) (map[string]int, error) {
	rows, err := d.db.Query(
		`SELECT lang, COUNT(*) FROM user_known_lemmas WHERE user_id = ? GROUP BY lang`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var lang string
		var count int
		if err := rows.Scan(&lang, &count); err != nil {
			return nil, err
		}
		out[lang] = count
	}
	return out, rows.Err()
}

// CountDueCards counts cards that are due for review. "Due" requires the
// card to have been introduced already (has review history or an explicit
// introduced_at) - a card that has never been shown to the learner is a NEW
// card, not a due one, even though its next_due is NULL by default. Mixing
// the two made a brand-new account with two starter decks show "Due to
// review: 2,000" instead of the correct near-zero count; new cards are
// already surfaced separately via CountNewCards / new_capacity_today.
func (d *DB) CountDueCards(userID int64) (int, error) {
	due, _, err := d.CountReviewCards(userID)
	return due, err
}

// CountReviewCards returns CountDueCards and CardsInReview from one walk over
// the learner's cards; the dashboard shows both.
func (d *DB) CountReviewCards(userID int64) (due, inReview int, err error) {
	err = d.db.QueryRow(
		`SELECT COALESCE(SUM(cs.next_due IS NULL OR cs.next_due <= CURRENT_TIMESTAMP), 0), COUNT(*)
		   FROM cards c
		   JOIN card_state cs ON cs.card_id = c.id
		  WHERE c.user_id = ?
		    AND c.mwe_id IS NULL
		    AND (cs.introduced_at IS NOT NULL OR cs.last_answer_at IS NOT NULL)
		    AND NOT EXISTS (
		        SELECT 1 FROM user_known_lemmas uk
		         WHERE uk.user_id = c.user_id AND uk.lang = c.lang AND uk.lemma = c.lemma AND uk.pos = c.pos
		    )
		    AND NOT EXISTS (
		        SELECT 1 FROM user_ignored_lemmas ui
		         WHERE ui.user_id = c.user_id AND ui.lang = c.lang AND ui.lemma = c.lemma AND ui.pos = c.pos
		    )
		    AND NOT `+suppressedCardPredicate("c"),
		userID,
	).Scan(&due, &inReview)
	return due, inReview, err
}

func (d *DB) CountNewCards(userID int64) (int, error) {
	remaining, err := d.remainingNewCardsToday(userID)
	if err != nil {
		return 0, err
	}
	// The answer is capped at today's allowance, so stop counting there.
	var count int
	err = d.db.QueryRow(
		`SELECT COUNT(*) FROM (
		 SELECT 1
		   FROM cards c
		   JOIN card_state cs ON cs.card_id = c.id
		  WHERE c.user_id = ?
		    AND c.mwe_id IS NULL
		    AND cs.last_answer_at IS NULL
		    AND NOT EXISTS (
		        SELECT 1 FROM user_known_lemmas uk
		         WHERE uk.user_id = c.user_id AND uk.lang = c.lang AND uk.lemma = c.lemma AND uk.pos = c.pos
		    )
		    AND NOT EXISTS (
		        SELECT 1 FROM user_ignored_lemmas ui
		         WHERE ui.user_id = c.user_id AND ui.lang = c.lang AND ui.lemma = c.lemma AND ui.pos = c.pos
		    )
		    AND NOT `+suppressedCardPredicate("c")+`
		  LIMIT ?)`,
		userID, remaining,
	).Scan(&count)
	return count, err
}

func (d *DB) GetNextReviewCard(userID int64, deckID *int64, lang string) (*ReviewCard, error) {
	return d.nextReviewCard(userID, deckID, lang, 0)
}

// GetReviewCardAfter returns the card GetNextReviewCard will return once
// answeredID has been answered, or nil if nothing else is due yet. The rating
// does not matter: each one makes the card due later than now, and the queue
// gives what is already due before what falls due later.
func (d *DB) GetReviewCardAfter(userID int64, deckID *int64, lang string, answeredID int64) (*ReviewCard, error) {
	return d.nextReviewCard(userID, deckID, lang, answeredID)
}

// nextReviewCard picks the next card; with an answeredID, as if that card had
// just been answered.
func (d *DB) nextReviewCard(userID int64, deckID *int64, lang string, answeredID int64) (*ReviewCard, error) {
	answeredFilter := ""
	deckFilter := ""
	deckOccurrenceFilter := ""
	newCardFilter := ""
	langFilter := ""
	if deckID != nil {
		deckFilter = ` AND EXISTS (
			SELECT 1 FROM occurrence o
			WHERE o.deck_id = ? AND o.lemma = c.lemma AND o.pos = c.pos
			  AND ` + occurrenceSurfaceNormExpr("o") + ` = c.surface_norm
		)`
		deckOccurrenceFilter = ` AND o.deck_id = ?`
	}
	if lang != "" {
		langFilter = ` AND cs.lang = ?`
	}
	remainingNewCards, err := d.remainingNewCardsToday(userID)
	if err != nil {
		return nil, err
	}
	if answeredID != 0 {
		answeredFilter = ` AND cs.card_id <> ?`
		var usesNewCard bool // as RecordReviewAnswer decides it
		if err := d.db.QueryRow(
			`SELECT introduced_at IS NULL AND last_answer_at IS NULL FROM card_state WHERE card_id = ?`, answeredID,
		).Scan(&usesNewCard); err != nil {
			return nil, err
		}
		if usesNewCard && remainingNewCards > 0 {
			remainingNewCards--
		}
	}
	if remainingNewCards == 0 {
		// With "= 1" SQLite stops seeing the index as sorted by this expression,
		// and sorts every due card.
		newCardFilter = ` AND ` + reviewQueueGroupExpr + ` >= 1`
	}

	// "Studied" deck = owned by the user OR added to their studying list via
	// the official-deck catalog (user_deck_subscriptions). Examples and source
	// titles only come from studied decks; other users' private decks stay
	// invisible. Written as IN, not "owned OR subscribed", because SQLite can
	// use no index for that OR; a deck that is both still counts once.
	studiedDeckClause := `d.id IN (SELECT id FROM decks WHERE user_id = c.user_id
		UNION ALL SELECT deck_id FROM user_deck_subscriptions WHERE user_id = c.user_id)`

	// Choose the card first, then look up its example and title. Selected
	// alongside the candidates, those subqueries ran again for every card that
	// beat the best one so far. CROSS JOIN makes SQLite start from the decks, so
	// idx_occurrence_deck_lemma_pos applies; it otherwise scans every user's
	// occurrences.
	//
	// The pick walks idx_card_state_queue, which is already in the ORDER BY
	// order, and stops at the first card that passes. CROSS JOIN keeps SQLite
	// from starting at cards and sorting them all. The deck filter comes before
	// the word filters because in a small deck it rejects nearly every card.
	query := `WITH pick AS MATERIALIZED (
	          SELECT c.id
	            FROM card_state cs
	      CROSS JOIN cards c ON c.id = cs.card_id AND c.user_id = cs.user_id
	           WHERE cs.user_id = ?
	             AND ` + reviewQueueDueExpr + ` <= CURRENT_TIMESTAMP` + answeredFilter + newCardFilter + langFilter + deckFilter + `
	             AND c.mwe_id IS NULL
	             AND NOT EXISTS (
	                 SELECT 1 FROM user_known_lemmas uk
	                  WHERE uk.user_id = c.user_id AND uk.lang = c.lang AND uk.lemma = c.lemma AND uk.pos = c.pos
	             )
	             AND NOT EXISTS (
	                 SELECT 1 FROM user_ignored_lemmas ui
	                  WHERE ui.user_id = c.user_id AND ui.lang = c.lang AND ui.lemma = c.lemma AND ui.pos = c.pos
	             )
	             AND NOT ` + suppressedCardPredicate("c") + `
	        ORDER BY ` + reviewQueueGroupExpr + `, ` + reviewQueueDueExpr + `, cs.card_id
	           LIMIT 1)
	          SELECT c.id, c.lang, c.surface_norm, c.lemma, c.pos, COALESCE(l.gloss, ''),
	                 COALESCE((
	                     SELECT s.text
	                       FROM decks d
	                 CROSS JOIN occurrence o ON o.deck_id = d.id
	                       JOIN sentences s ON s.id = o.sentence_id
	                      WHERE ` + studiedDeckClause + `
	                        AND d.lang = c.lang
	                        AND o.lemma = c.lemma AND o.pos = c.pos
	                        AND ` + occurrenceSurfaceNormExpr("o") + ` = c.surface_norm` + deckOccurrenceFilter + `
	                      ORDER BY s.id ASC
	                      LIMIT 1
	                 ), ''),
	                 COALESCE((
	                     SELECT d.title
	                       FROM decks d
	                 CROSS JOIN occurrence o ON o.deck_id = d.id
	                      WHERE ` + studiedDeckClause + `
	                        AND d.lang = c.lang
	                        AND o.lemma = c.lemma
	                        AND o.pos = c.pos
	                        AND ` + occurrenceSurfaceNormExpr("o") + ` = c.surface_norm` + deckOccurrenceFilter + `
	                      ORDER BY d.created_at DESC, d.id DESC
	                      LIMIT 1
	                 ), '')
	            FROM pick
	            JOIN cards c ON c.id = pick.id
	       LEFT JOIN lemmas l
	              ON l.lang = c.lang AND l.lemma = c.lemma AND l.pos = c.pos`

	queryArgs := []any{userID}
	if answeredID != 0 {
		queryArgs = append(queryArgs, answeredID)
	}
	if lang != "" {
		queryArgs = append(queryArgs, lang)
	}
	if deckID != nil {
		queryArgs = append(queryArgs, *deckID, *deckID, *deckID)
	}

	var card ReviewCard
	err = d.db.QueryRow(query, queryArgs...).Scan(
		&card.CardID,
		&card.Lang,
		&card.Surface,
		&card.Lemma,
		&card.POS,
		&card.Gloss,
		&card.SentenceText,
		&card.SourceDeck,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if glosses := d.BatchLookupGlosses([]LemmaKey{{Lemma: card.Lemma, POS: card.POS}}, card.Lang); len(glosses) > 0 {
		if gloss := glosses[LemmaKey{Lemma: card.Lemma, POS: card.POS}]; gloss != "" {
			card.Gloss = gloss
		}
	}

	// Homograph note: another of this user's cards shares this surface form
	// under a different (lemma, pos) sense. The review UI surfaces "same
	// spelling, different word" so the learner disambiguates the sense they're
	// studying. We name the other sense's lemma/POS for the contrast.
	if card.Surface != "" {
		homoRows, err := d.db.Query(
			`SELECT c.lemma, c.pos
			   FROM cards c
			  WHERE c.user_id = ?
			    AND c.lang = ?
			    AND c.surface_norm = ?
			    AND c.mwe_id IS NULL
			    AND NOT (c.lemma = ? AND c.pos = ?)
			  ORDER BY c.lemma ASC, c.pos ASC`,
			userID, card.Lang, card.Surface, card.Lemma, card.POS,
		)
		if err != nil {
			return nil, err
		}
		var others []string
		for homoRows.Next() {
			var lemma, pos string
			if err := homoRows.Scan(&lemma, &pos); err != nil {
				homoRows.Close()
				return nil, err
			}
			others = append(others, fmt.Sprintf("%s (%s)", lemma, pos))
		}
		homoRows.Close()
		if err := homoRows.Err(); err != nil {
			return nil, err
		}
		if len(others) > 0 {
			card.HomographNote = "Same spelling as: " + strings.Join(others, ", ")
		}
	}

	// CROSS JOIN makes SQLite start from the studied decks, not from every
	// user's occurrences.
	countRows, err := d.db.Query(
		`SELECT d.title, COUNT(*)
		   FROM decks d
		  CROSS JOIN occurrence o ON o.deck_id = d.id
		  WHERE d.id IN (SELECT id FROM decks WHERE user_id = ?
		                 UNION ALL SELECT deck_id FROM user_deck_subscriptions WHERE user_id = ?)
		    AND d.lang = ?
		    AND o.lemma = ?
		    AND o.pos = ?
		    AND `+occurrenceSurfaceNormExpr("o")+` = ?
		  GROUP BY d.id, d.title
		  ORDER BY d.created_at DESC, d.id DESC`,
		userID, userID, card.Lang, card.Lemma, card.POS, card.Surface,
	)
	if err != nil {
		return nil, err
	}
	defer countRows.Close()

	for countRows.Next() {
		var title string
		var count int
		if err := countRows.Scan(&title, &count); err != nil {
			return nil, err
		}
		card.DeckCounts = append(card.DeckCounts, [2]string{title, fmt.Sprintf("%d", count)})
	}
	if err := countRows.Err(); err != nil {
		return nil, err
	}

	return &card, nil
}

func (d *DB) RecordReviewAnswer(userID, cardID int64, rating string) error {
	return d.recordReviewAnswerAt(userID, cardID, rating, time.Now().UTC(), FSRSEnabled())
}

// recordReviewAnswerAt is RecordReviewAnswer with an injectable clock and flag,
// so scheduling can be tested deterministically. When fsrsEnabled is false it
// routes through the step scheduler (byte-identical to the shipped behavior at
// a given now, including on cards previously touched by FSRS - the rollback
// path). When true it routes through FSRS with lazy state derivation.
func (d *DB) recordReviewAnswerAt(userID, cardID int64, rating string, now time.Time, fsrsEnabled bool) error {
	return d.recordAnswer(userID, cardID, rating, now, fsrsEnabled, WriteKey{})
}

func (d *DB) RecordReviewAnswerOnce(userID, cardID int64, rating string, key WriteKey) error {
	return d.recordAnswer(userID, cardID, rating, time.Now().UTC(), FSRSEnabled(), key)
}

func (d *DB) recordAnswer(userID, cardID int64, rating string, now time.Time, fsrsEnabled bool, key WriteKey) error {
	// Validate here, not only at the HTTP edge. ratingToFSRS maps any
	// unrecognized string to Good and nextAlphaStepScheduleForRatingAt treats
	// it as the default branch, so an unknown rating silently advanced the
	// card's schedule instead of erroring - and review_log then recorded the
	// bad value verbatim, where the progress dashboard counts it. The store is
	// imported directly by ~30 cmd/ tools that never pass through the handler
	// doing this check.
	if !IsValidRating(rating) {
		return fmt.Errorf("%w: review rating %q", ErrInvalidState, rating)
	}

	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if id, err := key.lookup(tx, userID, "review"); err != nil || id != 0 {
		return err
	}

	card, schedule, err := getOwnedCardSchedule(tx, userID, cardID)
	if err != nil {
		return err
	}
	if card == nil {
		return sql.ErrNoRows
	}

	// The full stored state (raw payload + timestamps) is needed so the FSRS
	// path can lazily derive a starter card, and the step rollback path can
	// approximate a step from an FSRS interval.
	var rawFSRS sql.NullString
	var nextDueStored, lastAnswerStored sql.NullString
	if err := tx.QueryRow(
		`SELECT fsrs_json, next_due, last_answer_at FROM card_state WHERE card_id = ?`,
		cardID,
	).Scan(&rawFSRS, &nextDueStored, &lastAnswerStored); err != nil {
		return err
	}
	nextDuePtr := parseSQLiteTimePtr(nextDueStored)
	lastAnswerPtr := parseSQLiteTimePtr(lastAnswerStored)

	var nextDue time.Time
	var payload string
	if fsrsEnabled {
		var derr error
		nextDue, payload, derr = FSRSScheduleForRating(
			rawFSRS.String, schedule, nextDuePtr, lastAnswerPtr, rating, now,
		)
		if derr != nil {
			return derr
		}
	} else {
		var updated ReviewSchedule
		nextDue, updated = stepScheduleFromStoredState(rawFSRS.String, schedule, nextDuePtr, rating, now)
		p, merr := json.Marshal(updated)
		if merr != nil {
			return merr
		}
		payload = string(p)
	}

	if _, err := tx.Exec(
		`UPDATE card_state
		    SET fsrs_json = ?,
		        next_due = ?,
		        introduced_at = CASE
		            WHEN introduced_at IS NULL AND last_answer_at IS NULL THEN ?
		            ELSE introduced_at
		        END,
		        last_answer_at = ?
		  WHERE card_id = ?`,
		payload,
		sqliteTime(nextDue),
		sqliteTime(now),
		sqliteTime(now),
		cardID,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO review_log (user_id, card_id, lang, rating, reviewed_at) VALUES (?, ?, ?, ?, ?)`,
		userID, cardID, card.Lang, rating, sqliteTime(now),
	); err != nil {
		return err
	}
	if err := key.remember(tx, userID, "review", cardID); err != nil {
		return err
	}
	return tx.Commit()
}

// parseSQLiteTimePtr parses a stored SQLite datetime string into a *time.Time,
// returning nil for NULL/empty/unparseable values. Both the "2006-01-02
// 15:04:05" form written by sqliteTime and the RFC3339 form the driver may
// return are accepted.
func parseSQLiteTimePtr(v sql.NullString) *time.Time {
	if !v.Valid {
		return nil
	}
	s := strings.TrimSpace(v.String)
	if s == "" {
		return nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339, "2006-01-02T15:04:05Z"} {
		if t, err := time.Parse(layout, s); err == nil {
			u := t.UTC()
			return &u
		}
	}
	return nil
}

// ReviewActivityDay is one day of answered reviews (UTC dates, YYYY-MM-DD).
type ReviewActivityDay struct {
	Day   string
	Count int
}

// ReviewActivity returns per-day answered-review counts for the trailing
// `days` window (today included), oldest first, with zero-count days filled
// in so the dashboard chart has a fixed-width axis. Dates are UTC - the log
// writes CURRENT_TIMESTAMP and per-user timezones are not tracked in alpha.
func (d *DB) ReviewActivity(userID int64, days int) ([]ReviewActivityDay, error) {
	if days <= 0 {
		return nil, nil
	}
	end := time.Now().UTC()
	start := end.AddDate(0, 0, -(days - 1))
	rows, err := d.db.Query(
		`SELECT date(reviewed_at), COUNT(*)
		   FROM review_log
		  WHERE user_id = ? AND date(reviewed_at) >= date(?)
		  GROUP BY date(reviewed_at)`,
		userID, start.Format("2006-01-02"),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int, days)
	for rows.Next() {
		var day string
		var count int
		if err := rows.Scan(&day, &count); err != nil {
			return nil, err
		}
		counts[day] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ReviewActivityDay, 0, days)
	for i := 0; i < days; i++ {
		day := start.AddDate(0, 0, i).Format("2006-01-02")
		out = append(out, ReviewActivityDay{Day: day, Count: counts[day]})
	}
	return out, nil
}

// CardsInReview counts the user's cards that have entered the review
// rotation (introduced or answered at least once).
func (d *DB) CardsInReview(userID int64) (int, error) {
	// Filters deliberately match CountDueCards / CountNewCards: known,
	// ignored, quarantine-suppressed and MWE cards are all excluded.
	//
	// They did not before. This query counted every card with any scheduler
	// history, including ones the learner had since marked known or ignored,
	// cards suppressed by a quarantined correction issue, and MWE cards the
	// other two counters skip via `mwe_id IS NULL`. All three numbers are
	// rendered side by side on the progress dashboard, so "cards in review"
	// could exceed due + new with no single query being wrong - the kind of
	// discrepancy that reads as a bug in the scheduler rather than in the
	// counting.
	_, inReview, err := d.CountReviewCards(userID)
	return inReview, err
}

func (d *DB) MarkCardKnown(userID, cardID int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	card, _, err := getOwnedCardSchedule(tx, userID, cardID)
	if err != nil {
		return err
	}
	if card == nil {
		return sql.ErrNoRows
	}
	if _, err := tx.Exec(
		`INSERT INTO user_known_lemmas (user_id, lang, lemma, pos, source) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(user_id, lang, lemma, pos) DO UPDATE SET source = excluded.source`,
		userID, card.Lang, card.Lemma, card.POS, SourceManual,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`DELETE FROM user_ignored_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
		userID, card.Lang, card.Lemma, card.POS,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) MarkCardIgnored(userID, cardID int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	card, _, err := getOwnedCardSchedule(tx, userID, cardID)
	if err != nil {
		return err
	}
	if card == nil {
		return sql.ErrNoRows
	}
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO user_ignored_lemmas (user_id, lang, lemma, pos) VALUES (?, ?, ?, ?)`,
		userID, card.Lang, card.Lemma, card.POS,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`DELETE FROM user_known_lemmas WHERE user_id = ? AND lang = ? AND lemma = ? AND pos = ?`,
		userID, card.Lang, card.Lemma, card.POS,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) CreateParseSession(userID *int64, lang, parser, sourceText string, totalTokens, uniqueWords int) (int64, error) {
	return createParseSession(d.db, userID, lang, parser, sourceText, totalTokens, uniqueWords)
}

func createParseSession(q sqlReadWriter, userID *int64, lang, parser, sourceText string, totalTokens, uniqueWords int) (int64, error) {
	result, err := q.Exec(
		`INSERT INTO parse_sessions (user_id, lang, parser, source_text, total_tokens, unique_words)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		userID, lang, parser, sourceText, totalTokens, uniqueWords,
	)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (d *DB) GetParseSession(parseSessionID int64) (*ParseSession, error) {
	var session ParseSession
	var userID sql.NullInt64
	err := d.db.QueryRow(
		`SELECT id, user_id, lang, parser, source_text, total_tokens, unique_words, created_at
		 FROM parse_sessions WHERE id = ?`,
		parseSessionID,
	).Scan(
		&session.ID,
		&userID,
		&session.Lang,
		&session.Parser,
		&session.SourceText,
		&session.TotalTokens,
		&session.UniqueWords,
		&session.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if userID.Valid {
		session.UserID = &userID.Int64
	}
	return &session, nil
}

const listUserParseSessionsQuery = `
		 SELECT ps.id, ps.lang, ps.parser,
		        CASE
		          WHEN ps.source_text = '' THEN '(source text purged)'
		          -- Cut first: replace() on the outside rewrites the whole text, which
		          -- can be a book, to show its first line or two.
		          ELSE replace(replace(substr(ps.source_text, 1, 240), char(10), ' '), char(13), ' ')
		        END,
		        -- Raw (newline-preserving) head of the source text, just for title
		        -- derivation: DeriveTitle finds "the first line" itself, so unlike
		        -- SourcePreview above this must not pre-flatten newlines to spaces.
		        -- 300 chars is comfortably more than MaxDerivedTitleLen ever needs.
		        CASE
		          WHEN ps.source_text = '' THEN ''
		          ELSE substr(ps.source_text, 1, 300)
		        END,
		        ps.total_tokens, ps.unique_words, ps.created_at,
		        (SELECT COUNT(*) FROM decks d WHERE d.user_id = ? AND d.parse_session_id = ps.id),
		        (SELECT COUNT(*) FROM parse_feedback pf WHERE pf.user_id = ? AND pf.parse_session_id = ps.id)
		   FROM parse_sessions ps
		  WHERE ps.user_id = ?
		  ORDER BY ps.created_at DESC, ps.id DESC
		  LIMIT 200`

func (d *DB) ListUserParseSessions(userID int64) ([]ParseSessionHistoryItem, error) {
	rows, err := d.db.Query(listUserParseSessionsQuery, userID, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	sessions := []ParseSessionHistoryItem{}
	for rows.Next() {
		var item ParseSessionHistoryItem
		var titleSource string
		if err := rows.Scan(
			&item.ID,
			&item.Lang,
			&item.Parser,
			&item.SourcePreview,
			&titleSource,
			&item.TotalTokens,
			&item.UniqueWords,
			&item.CreatedAt,
			&item.DeckCount,
			&item.FeedbackCount,
		); err != nil {
			return nil, err
		}
		if titleSource == "" {
			item.Title = DefaultTitleForLang(item.Lang)
		} else {
			item.Title = DeriveTitle(titleSource, item.Lang)
		}
		sessions = append(sessions, item)
	}
	return sessions, rows.Err()
}

func (d *DB) CountPurgeableParseSessionSourceText(cutoff time.Time) (int64, error) {
	var n int64
	err := d.db.QueryRow(
		`SELECT COUNT(*) FROM parse_sessions
		  WHERE created_at < ? AND source_text <> ''`,
		sqliteTime(cutoff),
	).Scan(&n)
	return n, err
}

func (d *DB) PurgeParseSessionSourceText(cutoff time.Time) (int64, error) {
	result, err := d.db.Exec(
		`UPDATE parse_sessions
		    SET source_text = ''
		  WHERE created_at < ? AND source_text <> ''`,
		sqliteTime(cutoff),
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (d *DB) DeleteUserParseSession(userID, parseSessionID int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`UPDATE decks SET parse_session_id = NULL
		  WHERE user_id = ? AND parse_session_id = ?`,
		userID, parseSessionID,
	); err != nil {
		return err
	}
	if err := deleteParseFeedback(tx, `parse_session_id IN (
			SELECT id FROM parse_sessions WHERE id = ? AND user_id = ?
		  )`,
		parseSessionID, userID,
	); err != nil {
		return err
	}
	result, err := tx.Exec(
		`DELETE FROM parse_sessions WHERE id = ? AND user_id = ?`,
		parseSessionID, userID,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func (d *DB) DeleteUserParseSessions(userID int64) (int64, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`UPDATE decks SET parse_session_id = NULL
		  WHERE user_id = ? AND parse_session_id IN (
			SELECT id FROM parse_sessions WHERE user_id = ?
		  )`,
		userID, userID,
	); err != nil {
		return 0, err
	}
	if err := deleteParseFeedback(tx, `parse_session_id IN (
			SELECT id FROM parse_sessions WHERE user_id = ?
		  )`,
		userID,
	); err != nil {
		return 0, err
	}
	result, err := tx.Exec(`DELETE FROM parse_sessions WHERE user_id = ?`, userID)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return rowsAffected, nil
}

// CreateParseFeedback stores a raw report and groups it into a global
// correction issue (Phase 1c). Grouping runs in the same transaction as the
// insert: the feedback row is linked to a found-or-created issue by the
// conservative scope fingerprint, and the issue's report/distinct-reporter
// counts are recomputed. A report against a previously-fixed issue reopens it.
// This wraps AROUND the existing intake - the parse_feedback columns and the
// accepted-correction writeback (ReviewParseFeedback) are unchanged.
func (d *DB) CreateParseFeedback(feedback ParseFeedback) (int64, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	result, err := tx.Exec(
		`INSERT INTO parse_feedback (
			parse_session_id, user_id, lang, parser, surface, occurrence,
			original_lemma, original_pos, original_grammar_label,
			proposed_lemma, proposed_pos, proposed_grammar_label, flag_only, note, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'submitted')`,
		feedback.ParseSessionID,
		feedback.UserID,
		feedback.Lang,
		feedback.Parser,
		feedback.Surface,
		feedback.Occurrence,
		feedback.OriginalLemma,
		feedback.OriginalPOS,
		feedback.OriginalGrammarLabel,
		feedback.ProposedLemma,
		feedback.ProposedPOS,
		feedback.ProposedGrammarLabel,
		boolToInt(feedback.FlagOnly),
		feedback.Note,
	)
	if err != nil {
		return 0, err
	}
	feedbackID, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}

	issueID, err := groupFeedbackIntoIssue(
		tx, feedback.Lang, feedback.Parser, feedback.Surface,
		feedback.ProposedLemma, feedback.ProposedPOS, time.Now(),
	)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(
		`UPDATE parse_feedback SET correction_issue_id = ? WHERE id = ?`,
		issueID, feedbackID,
	); err != nil {
		return 0, err
	}
	if err := recountIssue(tx, issueID); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return feedbackID, nil
}

// ParseFeedbackFilter narrows the admin feedback list. Empty Status means
// "any status". FlagOnly restricts to flag-only ("any"), only flag-only
// ("true"), or only concrete-correction rows ("false").
type ParseFeedbackFilter struct {
	Status   string
	FlagOnly string // "", "true", or "false"
}

func (d *DB) ListParseFeedback(filter ParseFeedbackFilter) ([]ParseFeedback, error) {
	query := `SELECT id, parse_session_id, user_id, lang, parser, surface, occurrence,
		COALESCE(original_lemma, ''), COALESCE(original_pos, ''), COALESCE(original_grammar_label, ''),
		proposed_lemma, proposed_pos, COALESCE(proposed_grammar_label, ''), flag_only, COALESCE(note, ''),
		status, COALESCE(review_note, ''), reviewed_by_user_id, reviewed_at, created_at
		FROM parse_feedback`
	conds := []string{}
	args := []any{}
	if filter.Status != "" {
		conds = append(conds, `status = ?`)
		args = append(args, filter.Status)
	}
	switch filter.FlagOnly {
	case "true":
		conds = append(conds, `flag_only = 1`)
	case "false":
		conds = append(conds, `flag_only = 0`)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	query += ` ORDER BY created_at DESC, id DESC`

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	feedback := []ParseFeedback{}
	for rows.Next() {
		var item ParseFeedback
		var reviewedBy sql.NullInt64
		var reviewedAt sql.NullTime
		var flagOnly int
		if err := rows.Scan(
			&item.ID,
			&item.ParseSessionID,
			&item.UserID,
			&item.Lang,
			&item.Parser,
			&item.Surface,
			&item.Occurrence,
			&item.OriginalLemma,
			&item.OriginalPOS,
			&item.OriginalGrammarLabel,
			&item.ProposedLemma,
			&item.ProposedPOS,
			&item.ProposedGrammarLabel,
			&flagOnly,
			&item.Note,
			&item.Status,
			&item.ReviewNote,
			&reviewedBy,
			&reviewedAt,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		item.FlagOnly = flagOnly != 0
		if reviewedBy.Valid {
			item.ReviewedByUserID = &reviewedBy.Int64
		}
		if reviewedAt.Valid {
			item.ReviewedAt = &reviewedAt.Time
		}
		feedback = append(feedback, item)
	}

	return feedback, rows.Err()
}

// ProposedCorrection is an admin-supplied concrete correction attached to a
// flag-only feedback row at accept time. Supplying one converts the flag-only
// report into a normal parser-identity correction that then flows through the
// eval-gated custom_overrides writeback (USER_FLOWS §10 path b).
type ProposedCorrection struct {
	Lemma        string
	POS          string
	GrammarLabel string
}

// ErrCorrectionOnNonFlagOnly is returned when an admin supplies a concrete
// correction while accepting a row that is already a concrete correction. Such
// rows carry their own proposed lemma/POS; there is nothing to convert.
var ErrCorrectionOnNonFlagOnly = errors.New("cannot attach a proposed correction to a non-flag-only feedback row")

// ReviewParseFeedback sets the review status of a feedback row. When status is
// "accepted":
//   - a concrete-correction row writes a custom_overrides lexical row (the
//     existing eval-gated path);
//   - a flag-only row with no supplied correction records the decision but
//     performs NO lexical writeback - flag-only reports never touch the
//     lexicon, gold-candidate, or gold-guard paths on their own;
//   - a flag-only row with a supplied correction is converted in place (its
//     proposed fields are filled and flag_only cleared) and then flows through
//     the same eval-gated writeback as a normal correction.
//
// correction may be nil. It is only valid for flag-only rows.
func (d *DB) ReviewParseFeedback(feedbackID, reviewerUserID int64, status, reviewNote string, correction *ProposedCorrection) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var feedback ParseFeedback
	var proposedGrammarLabel sql.NullString
	var flagOnly int
	var currentStatus string
	err = tx.QueryRow(
		`SELECT id, lang, surface, proposed_lemma, proposed_pos, proposed_grammar_label, flag_only, status
		 FROM parse_feedback
		 WHERE id = ?`,
		feedbackID,
	).Scan(&feedback.ID, &feedback.Lang, &feedback.Surface, &feedback.ProposedLemma, &feedback.ProposedPOS, &proposedGrammarLabel, &flagOnly, &currentStatus)
	if err == sql.ErrNoRows {
		return sql.ErrNoRows
	}
	if err != nil {
		return err
	}

	// The identity transition is allowed for note edits. Rejection after
	// acceptance requires an explicit retraction.
	if err := ValidateFeedbackTransition(currentStatus, status); err != nil {
		return err
	}
	if proposedGrammarLabel.Valid {
		feedback.ProposedGrammarLabel = proposedGrammarLabel.String
	}
	feedback.FlagOnly = flagOnly != 0

	// Path b: an admin supplies a concrete correction on a flag-only row.
	// Persist the proposed fields and clear flag_only so the row converts into
	// a normal parser-identity correction (and is counted by the Phase-3
	// gold-candidate query, which matches proposed_lemma/proposed_pos).
	if correction != nil {
		if !feedback.FlagOnly {
			return ErrCorrectionOnNonFlagOnly
		}
		feedback.ProposedLemma = strings.TrimSpace(correction.Lemma)
		feedback.ProposedPOS = strings.TrimSpace(correction.POS)
		feedback.ProposedGrammarLabel = strings.TrimSpace(correction.GrammarLabel)
		feedback.FlagOnly = false
		if _, err := tx.Exec(
			`UPDATE parse_feedback
			 SET proposed_lemma = ?, proposed_pos = ?, proposed_grammar_label = ?, flag_only = 0
			 WHERE id = ?`,
			feedback.ProposedLemma, feedback.ProposedPOS, feedback.ProposedGrammarLabel, feedbackID,
		); err != nil {
			return err
		}
	}

	result, err := tx.Exec(
		`UPDATE parse_feedback
		 SET status = ?, review_note = ?, reviewed_by_user_id = ?, reviewed_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		status, reviewNote, reviewerUserID, feedbackID,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return sql.ErrNoRows
	}
	// A repeated acceptance must not overwrite the original snapshot or
	// steal ownership from a later correction. A flag-only report writes
	// nothing until the admin supplies its first concrete correction.
	if status == FeedbackStatusAccepted && !feedback.FlagOnly && (currentStatus != status || correction != nil) {
		if err := writeAcceptedParseFeedbackOverride(tx, feedback); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ErrFeedbackNotAccepted is returned when a retraction targets a feedback row
// that was never accepted, so there is no override to take back.
var ErrFeedbackNotAccepted = errors.New("only an accepted correction can be retracted")

// RetractParseFeedbackOverride moves the review back to "rejected" or
// "needs_follow_up", recording the reason. Restore only rows still owned by
// this report. For rows a later correction owns, update its undo record so
// a subsequent retraction won't bring back this correction.
//
// What this does NOT undo: a gold candidate already promoted off the back of
// this acceptance. maybePromoteGoldCandidate counts distinct accepted reporters,
// so dropping this row below the threshold does not retract an exported
// candidate. That is reported, not silently patched - see the returned
// goldCandidateAffected flag.
func (d *DB) RetractParseFeedbackOverride(feedbackID, reviewerUserID int64, newStatus, reviewNote string) (goldCandidateAffected bool, err error) {
	if newStatus != FeedbackStatusRejected && newStatus != FeedbackStatusNeedsFollowUp {
		return false, fmt.Errorf("%w: retraction must land on %q or %q, got %q",
			ErrInvalidState, FeedbackStatusRejected, FeedbackStatusNeedsFollowUp, newStatus)
	}

	tx, err := d.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var (
		status  string
		lang    string
		surface string
		lemma   string
		pos     string
	)
	if err := tx.QueryRow(
		`SELECT status, lang, surface, proposed_lemma, proposed_pos
		   FROM parse_feedback WHERE id = ?`,
		feedbackID,
	).Scan(&status, &lang, &surface, &lemma, &pos); err != nil {
		return false, err
	}
	if status != FeedbackStatusAccepted {
		return false, ErrFeedbackNotAccepted
	}

	// Restore from the accept-time snapshot rather than deleting by
	// parse_feedback_id. Deleting was wrong: neither lemmas nor forms has
	// source in its primary key, so an override on an entry an importer
	// already produced rewrote that row in place - and the delete then removed
	// the imported dictionary entry, gloss and all, affecting every other
	// surface form that resolved through that lemma.
	hasSnapshots, err := restoreDisplacedRows(tx, feedbackID)
	if err != nil {
		return false, err
	}
	// Before snapshots, the only possible undo was to delete the rows
	// this report owns. Apply that rule to later backups too, so another
	// undo cannot bring the retracted correction back.
	if !hasSnapshots {
		if _, err := tx.Exec(
			`UPDATE parse_feedback_override_backup
			    SET existed = 0, prior_source = NULL, prior_source_priority = NULL,
			        prior_parse_feedback_id = NULL, prior_gloss = NULL, prior_feats = NULL
			  WHERE prior_parse_feedback_id = ?`, feedbackID,
		); err != nil {
			return false, err
		}
		keyForm, keyLemma, keyPOS, keyLang := overrideKey(surface, lemma, pos, lang)
		if _, err := tx.Exec(
			`DELETE FROM forms
			  WHERE form = ? AND lang = ? AND lemma = ? AND pos = ?
			    AND source = ? AND parse_feedback_id = ?`,
			keyForm, keyLang, keyLemma, keyPOS, SourceCustomOverrides, feedbackID,
		); err != nil {
			return false, err
		}
		if _, err := tx.Exec(
			`DELETE FROM lemmas
			  WHERE lemma = ? AND pos = ? AND lang = ?
			    AND source = ? AND parse_feedback_id = ?`,
			keyLemma, keyPOS, keyLang, SourceCustomOverrides, feedbackID,
		); err != nil {
			return false, err
		}
	}

	// Report (do not silently mutate) whether a gold candidate rests on this
	// acceptance. Un-promoting is a maintainer decision: the candidate may
	// already have been exported into the frozen gold sets, where removing it
	// would change eval baselines.
	if err := tx.QueryRow(
		`SELECT EXISTS (
			SELECT 1 FROM gold_candidates
			 WHERE lang = ? AND surface = ? AND lemma = ? AND pos = ?
		)`,
		lang, NormalizeCardSurface(surface), lemma, pos,
	).Scan(&goldCandidateAffected); err != nil {
		return false, err
	}

	res, err := tx.Exec(
		`UPDATE parse_feedback
		    SET status = ?, review_note = ?, reviewed_by_user_id = ?, reviewed_at = CURRENT_TIMESTAMP
		  WHERE id = ? AND status = ?`,
		newStatus, reviewNote, reviewerUserID, feedbackID, FeedbackStatusAccepted,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, ErrFeedbackNotAccepted
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return goldCandidateAffected, nil
}

// overrideKey spells the dictionary key an accepted correction is stored under.
// Accepting and retracting share it: a retraction that spelled the key any other
// way (SQL lower() leaves Ä/Ö/Õ/Ü alone) would leave the correction live.
func overrideKey(surface, proposedLemma, proposedPOS, feedbackLang string) (form, lemma, pos, lang string) {
	return NormalizeCardSurface(surface),
		strings.TrimSpace(proposedLemma),
		strings.TrimSpace(proposedPOS),
		strings.TrimSpace(feedbackLang)
}

func writeAcceptedParseFeedbackOverride(tx *sql.Tx, feedback ParseFeedback) error {
	form, lemma, pos, lang := overrideKey(
		feedback.Surface, feedback.ProposedLemma, feedback.ProposedPOS, feedback.Lang)
	if lemma == "" || pos == "" || lang == "" || form == "" {
		return fmt.Errorf("accepted parse feedback %d is missing override fields", feedback.ID)
	}

	// Phase 4: eval-gated safety check. Refuse the override when the frozen
	// gold sets know this surface and unanimously disagree with the proposal
	// across enough occurrences - applying it would regress the eval. The
	// whole acceptance rolls back, so the feedback stays reviewable.
	if err := checkOverrideAgainstGold(tx, lang, form, lemma, pos); err != nil {
		return err
	}

	// Phase 2: accepted grammar-label corrections ride the same override
	// row as FEATS. The corrected feats live ONLY on the custom_overrides
	// row - upstream imported rows stay pristine so a dictionary re-import
	// never silently reverts or duplicates a correction (deliberate
	// deviation from the TODO sketch of editing the upstream row in place).
	feats := featsFromCaseLabel(strings.ToLower(strings.TrimSpace(feedback.ProposedGrammarLabel)))

	// Record what these upserts are about to displace, BEFORE displacing it.
	// Because neither primary key includes source, an override on an entry an
	// importer already produced rewrites that row in place - so without this
	// snapshot there is no way to tell "the override created this row" from
	// "the override took over a kaikki/Ekilex row", and retraction cannot do
	// anything better than delete.
	if err := backupDisplacedLemmaRow(tx, feedback.ID, lang, lemma, pos); err != nil {
		return err
	}
	if err := backupDisplacedFormRow(tx, feedback.ID, lang, form, lemma, pos); err != nil {
		return err
	}

	if _, err := tx.Exec(
		`INSERT INTO lemmas (lemma, pos, gloss, lang, source, source_priority, parse_feedback_id)
		 VALUES (?, ?, NULL, ?, ?, ?, ?)
		 ON CONFLICT(lemma, pos, lang) DO UPDATE SET
			source = excluded.source,
			source_priority = excluded.source_priority,
			parse_feedback_id = excluded.parse_feedback_id
		 WHERE lemmas.source_priority <= excluded.source_priority`,
		lemma, pos, lang, SourceCustomOverrides, CustomOverridesSourcePriority, feedback.ID,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`DELETE FROM forms
		 WHERE form = ? AND lang = ? AND source = ? AND source_priority = ?`,
		form, lang, SourceCustomOverrides, CustomOverridesSourcePriority,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO forms (form, lemma, pos, lang, source, source_priority, parse_feedback_id, feats)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(form, lang, lemma, pos) DO UPDATE SET
			source = excluded.source,
			source_priority = excluded.source_priority,
			parse_feedback_id = excluded.parse_feedback_id,
			feats = excluded.feats
		 WHERE forms.source_priority <= excluded.source_priority`,
		form, lemma, pos, lang, SourceCustomOverrides, CustomOverridesSourcePriority, feedback.ID, feats,
	); err != nil {
		return err
	}

	// Phase 3: promote to a gold-case candidate once enough distinct users
	// have independently submitted (and had accepted) the same correction.
	return maybePromoteGoldCandidate(tx, lang, form, lemma, pos, feats)
}

// backupDisplacedLemmaRow snapshots the lemmas row an override is about to
// overwrite, or records that no such row existed.
func backupDisplacedLemmaRow(tx *sql.Tx, feedbackID int64, lang, lemma, pos string) error {
	var (
		priorSource   sql.NullString
		priorPriority sql.NullInt64
		priorFeedback sql.NullInt64
		priorGloss    sql.NullString
	)
	err := tx.QueryRow(
		`SELECT source, source_priority, parse_feedback_id, gloss
		   FROM lemmas WHERE lemma = ? AND pos = ? AND lang = ?`,
		lemma, pos, lang,
	).Scan(&priorSource, &priorPriority, &priorFeedback, &priorGloss)
	existed := 1
	if err == sql.ErrNoRows {
		existed = 0
	} else if err != nil {
		return err
	}
	_, err = tx.Exec(
		`INSERT INTO parse_feedback_override_backup
			(parse_feedback_id, kind, lang, form, lemma, pos, existed,
			 prior_source, prior_source_priority, prior_parse_feedback_id, prior_gloss, prior_feats)
		 VALUES (?, 'lemma', ?, '', ?, ?, ?, ?, ?, ?, ?, NULL)`,
		feedbackID, lang, lemma, pos, existed,
		priorSource, priorPriority, priorFeedback, priorGloss,
	)
	return err
}

// backupDisplacedFormRow snapshots the forms row an override is about to
// overwrite, or records that no such row existed.
func backupDisplacedFormRow(tx *sql.Tx, feedbackID int64, lang, form, lemma, pos string) error {
	var (
		priorSource   sql.NullString
		priorPriority sql.NullInt64
		priorFeedback sql.NullInt64
		priorFeats    sql.NullString
	)
	err := tx.QueryRow(
		`SELECT source, source_priority, parse_feedback_id, feats
		   FROM forms WHERE form = ? AND lang = ? AND lemma = ? AND pos = ?`,
		form, lang, lemma, pos,
	).Scan(&priorSource, &priorPriority, &priorFeedback, &priorFeats)
	existed := 1
	if err == sql.ErrNoRows {
		existed = 0
	} else if err != nil {
		return err
	}
	_, err = tx.Exec(
		`INSERT INTO parse_feedback_override_backup
			(parse_feedback_id, kind, lang, form, lemma, pos, existed,
			 prior_source, prior_source_priority, prior_parse_feedback_id, prior_gloss, prior_feats)
		 VALUES (?, 'form', ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
		feedbackID, lang, form, lemma, pos, existed,
		priorSource, priorPriority, priorFeedback, priorFeats,
	)
	return err
}

// restoreDisplacedRows undoes one acceptance's lexical writeback using the
// snapshot taken at accept time: rows the override created are deleted, rows it
// overwrote are returned to their recorded source/priority/gloss/feats.
//
// Returns whether snapshots existed, even for rows created by this report.
func restoreDisplacedRows(tx *sql.Tx, feedbackID int64) (bool, error) {
	rows, err := tx.Query(
		`SELECT kind, lang, form, lemma, pos, existed,
		        prior_source, prior_source_priority, prior_parse_feedback_id, prior_gloss, prior_feats
		   FROM parse_feedback_override_backup
		  WHERE parse_feedback_id = ?`,
		feedbackID,
	)
	if err != nil {
		return false, err
	}
	type entry struct {
		kind, lang, form, lemma, pos string
		existed                      int
		source                       sql.NullString
		priority                     sql.NullInt64
		feedback                     sql.NullInt64
		gloss                        sql.NullString
		feats                        sql.NullString
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.kind, &e.lang, &e.form, &e.lemma, &e.pos, &e.existed,
			&e.source, &e.priority, &e.feedback, &e.gloss, &e.feats); err != nil {
			rows.Close()
			return false, err
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	for _, e := range entries {
		// An acceptance always writes a pair. A repeated acceptance on an
		// older build could also overwrite its own original snapshot.
		if len(entries) != 2 || (e.feedback.Valid && e.feedback.Int64 == feedbackID) {
			return false, fmt.Errorf("%w: correction %d has a damaged undo record. Recover it from backup before retracting", ErrInvalidState, feedbackID)
		}
		// If B replaced A and we retract A first, B must now restore the
		// state *before* A. Each form and lemma has its own chain because
		// two different forms can also override the same lemma.
		if _, err := tx.Exec(
			`UPDATE parse_feedback_override_backup
			    SET existed = ?, prior_source = ?, prior_source_priority = ?,
			        prior_parse_feedback_id = ?, prior_gloss = ?, prior_feats = ?
			  WHERE prior_parse_feedback_id = ? AND kind = ? AND lang = ?
			    AND form = ? AND lemma = ? AND pos = ?`,
			e.existed, e.source, e.priority, e.feedback, e.gloss, e.feats,
			feedbackID, e.kind, e.lang, e.form, e.lemma, e.pos,
		); err != nil {
			return false, err
		}
		// Only the current owner can change a live dictionary row.
		switch {
		case e.kind == "lemma" && e.existed == 1:
			if _, err := tx.Exec(
				`UPDATE lemmas SET source = ?, source_priority = ?, parse_feedback_id = ?, gloss = ?
				  WHERE lemma = ? AND pos = ? AND lang = ? AND source = ? AND parse_feedback_id = ?`,
				e.source, e.priority, e.feedback, e.gloss, e.lemma, e.pos, e.lang, SourceCustomOverrides, feedbackID,
			); err != nil {
				return false, err
			}
		case e.kind == "lemma":
			if _, err := tx.Exec(
				`DELETE FROM lemmas WHERE lemma = ? AND pos = ? AND lang = ? AND source = ? AND parse_feedback_id = ?`,
				e.lemma, e.pos, e.lang, SourceCustomOverrides, feedbackID,
			); err != nil {
				return false, err
			}
		case e.kind == "form" && e.existed == 1:
			if _, err := tx.Exec(
				`UPDATE forms SET source = ?, source_priority = ?, parse_feedback_id = ?, feats = ?
				  WHERE form = ? AND lang = ? AND lemma = ? AND pos = ? AND source = ? AND parse_feedback_id = ?`,
				e.source, e.priority, e.feedback, e.feats, e.form, e.lang, e.lemma, e.pos, SourceCustomOverrides, feedbackID,
			); err != nil {
				return false, err
			}
		default:
			if _, err := tx.Exec(
				`DELETE FROM forms WHERE form = ? AND lang = ? AND lemma = ? AND pos = ? AND source = ? AND parse_feedback_id = ?`,
				e.form, e.lang, e.lemma, e.pos, SourceCustomOverrides, feedbackID,
			); err != nil {
				return false, err
			}
		}
	}

	_, err = tx.Exec(`DELETE FROM parse_feedback_override_backup WHERE parse_feedback_id = ?`, feedbackID)
	return len(entries) != 0, err
}

// checkOverrideAgainstGold implements the correction-loop Phase 4 guard.
// Empty gold_surfaces (importer never run) means no check - the guard cannot
// invent gold knowledge it doesn't have.
func checkOverrideAgainstGold(tx *sql.Tx, lang, form, lemma, pos string) error {
	var total, matching int
	if err := tx.QueryRow(
		`SELECT COALESCE(SUM(case_count), 0),
		        COALESCE(SUM(CASE WHEN lemma = ? AND pos = ? THEN case_count ELSE 0 END), 0)
		   FROM gold_surfaces
		  WHERE lang = ? AND surface = ?`,
		lemma, pos, lang, form,
	).Scan(&total, &matching); err != nil {
		return err
	}
	if total >= goldConflictMinCases && matching == 0 {
		return fmt.Errorf("%w: %d gold occurrence(s) of %q analyze it differently than %s/%s",
			ErrOverrideConflictsWithGold, total, form, lemma, pos)
	}
	return nil
}

// maybePromoteGoldCandidate upserts a pending gold-case candidate when the
// same (surface → lemma/pos) correction has been accepted for at least
// GoldPromotionThreshold distinct submitting users. Counting runs inside the
// acceptance transaction, so the row being accepted is included.
func maybePromoteGoldCandidate(tx *sql.Tx, lang, form, lemma, pos, feats string) error {
	var supporters int
	if err := tx.QueryRow(
		`SELECT COUNT(DISTINCT user_id)
		   FROM parse_feedback
		  WHERE lang = ? AND normalize_surface(surface) = ? AND proposed_lemma = ? AND proposed_pos = ?
		    AND status = 'accepted'`,
		lang, form, lemma, pos,
	).Scan(&supporters); err != nil {
		return err
	}
	if supporters < GoldPromotionThreshold {
		return nil
	}
	_, err := tx.Exec(
		`INSERT INTO gold_candidates (lang, surface, lemma, pos, feats, supporter_count)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(lang, surface, lemma, pos) DO UPDATE SET
			supporter_count = excluded.supporter_count`,
		lang, form, lemma, pos, feats, supporters,
	)
	return err
}

// ReplaceGoldSurfaces atomically replaces the Phase-4 guard data for a
// language with the given aggregated gold analyses. Used by
// cmd/importgoldsurfaces.
func (d *DB) ReplaceGoldSurfaces(lang string, rows []GoldSurface) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM gold_surfaces WHERE lang = ?`, lang); err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO gold_surfaces (lang, surface, lemma, pos, case_count) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.Exec(lang, NormalizeCardSurface(row.Surface), row.Lemma, row.POS, row.CaseCount); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GoldSurface is one aggregated gold analysis for the Phase-4 guard.
type GoldSurface struct {
	Surface   string
	Lemma     string
	POS       string
	CaseCount int
}

// GoldCandidate is one pending Phase-3 gold-case promotion.
type GoldCandidate struct {
	ID             int64
	Lang           string
	Surface        string
	Lemma          string
	POS            string
	Feats          string
	SupporterCount int
	Status         string
}

// ListGoldCandidates returns promotion candidates with the given status
// (all statuses when empty), newest first.
func (d *DB) ListGoldCandidates(status string) ([]GoldCandidate, error) {
	query := `SELECT id, lang, surface, lemma, pos, feats, supporter_count, status
	            FROM gold_candidates`
	args := []any{}
	if status != "" {
		query += ` WHERE status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY id DESC`
	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoldCandidate{}
	for rows.Next() {
		var c GoldCandidate
		if err := rows.Scan(&c.ID, &c.Lang, &c.Surface, &c.Lemma, &c.POS, &c.Feats, &c.SupporterCount, &c.Status); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkGoldCandidatesExported flips pending candidates to exported so the next
// export run only shows new arrivals.
func (d *DB) MarkGoldCandidatesExported(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE gold_candidates SET status = 'exported' WHERE id = ? AND status = 'pending'`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) Close() error {
	return d.db.Close()
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func isAdminEmail(email string) bool {
	email = normalizeEmail(email)
	if email == "" {
		return false
	}
	for _, candidate := range strings.Split(os.Getenv("FINNESTDB_ADMIN_EMAILS"), ",") {
		if normalizeEmail(candidate) == email {
			return true
		}
	}
	return false
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func getOwnedCardSchedule(q sqlQueryRower, userID, cardID int64) (*Card, ReviewSchedule, error) {
	var card Card
	var fsrsJSON sql.NullString
	err := q.QueryRow(
		`SELECT c.id, c.user_id, c.lang, c.surface_norm, c.lemma, c.pos, c.mwe_id, cs.fsrs_json
		   FROM cards c
		   JOIN card_state cs ON cs.card_id = c.id
		  WHERE c.id = ? AND c.user_id = ?`,
		cardID, userID,
	).Scan(&card.ID, &card.UserID, &card.Lang, &card.Surface, &card.Lemma, &card.POS, &card.MWEID, &fsrsJSON)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ReviewSchedule{}, nil
		}
		return nil, ReviewSchedule{}, err
	}

	schedule := ReviewSchedule{}
	if fsrsJSON.Valid && strings.TrimSpace(fsrsJSON.String) != "" {
		_ = json.Unmarshal([]byte(fsrsJSON.String), &schedule)
	}
	return &card, schedule, nil
}

func (d *DB) remainingNewCardsToday(userID int64) (int, error) {
	newPerDay, err := d.userNewCardsPerDay(userID)
	if err != nil {
		return 0, err
	}

	var introducedToday int
	err = d.db.QueryRow(
		`SELECT COUNT(*)
		   FROM card_state cs
	 CROSS JOIN cards c ON c.id = cs.card_id AND c.user_id = cs.user_id
		  WHERE cs.user_id = ?
		    AND c.mwe_id IS NULL
		    AND cs.introduced_at IS NOT NULL
		    AND date(cs.introduced_at) = date(CURRENT_TIMESTAMP)`,
		userID,
	).Scan(&introducedToday)
	if err != nil {
		return 0, err
	}

	remaining := newPerDay - introducedToday
	if remaining < 0 {
		return 0, nil
	}
	return remaining, nil
}

// SupportedLanguages is the closed set of languages the app knows. Used by
// settings reads/writes to validate active_language and learning_languages.
var SupportedLanguages = []string{"FI", "ET"}

// IsSupportedLanguage reports whether lang is one of the app's supported
// language codes. Codes are case-sensitive uppercase ("FI", "ET").
func IsSupportedLanguage(lang string) bool {
	for _, supported := range SupportedLanguages {
		if lang == supported {
			return true
		}
	}
	return false
}

// UserLanguages extracts the learning_languages list and active_language from a
// user's settings, applying defaults so callers never see an empty list. The
// defaults match the schema: ["FI","ET"] with "FI" active.
func UserLanguages(settings map[string]interface{}) (learning []string, active string) {
	learning = nil
	if raw, ok := settings["learning_languages"].([]interface{}); ok {
		for _, item := range raw {
			if s, ok := item.(string); ok && IsSupportedLanguage(s) {
				learning = append(learning, s)
			}
		}
	}
	if len(learning) == 0 {
		learning = append([]string{}, SupportedLanguages...)
	}

	if s, ok := settings["active_language"].(string); ok && IsSupportedLanguage(s) {
		active = s
	}
	if active == "" || !containsString(learning, active) {
		active = learning[0]
	}
	return learning, active
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

// UpdateUserLanguages writes learning_languages and active_language into the
// user's settings_json, leaving other keys (new_per_day, retention, theme)
// untouched. Validation: each entry in learning must be a supported code,
// learning must be non-empty, and active must be one of learning.
func (d *DB) UpdateUserLanguages(userID int64, learning []string, active string) error {
	if len(learning) == 0 {
		return fmt.Errorf("at least one learning language is required")
	}
	seen := map[string]bool{}
	cleaned := make([]string, 0, len(learning))
	for _, lang := range learning {
		if !IsSupportedLanguage(lang) {
			return fmt.Errorf("unsupported language: %s", lang)
		}
		if seen[lang] {
			continue
		}
		seen[lang] = true
		cleaned = append(cleaned, lang)
	}
	if !IsSupportedLanguage(active) {
		return fmt.Errorf("unsupported language: %s", active)
	}
	if !seen[active] {
		return fmt.Errorf("active language %s is not in learning_languages", active)
	}

	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var settingsJSON string
	if err := tx.QueryRow(`SELECT settings_json FROM users WHERE id = ?`, userID).Scan(&settingsJSON); err != nil {
		return err
	}
	settings := map[string]interface{}{}
	if strings.TrimSpace(settingsJSON) != "" {
		_ = json.Unmarshal([]byte(settingsJSON), &settings)
	}
	settings["learning_languages"] = cleaned
	settings["active_language"] = active
	updated, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE users SET settings_json = ? WHERE id = ?`, string(updated), userID); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) userNewCardsPerDay(userID int64) (int, error) {
	var settingsJSON string
	if err := d.db.QueryRow(`SELECT settings_json FROM users WHERE id = ?`, userID).Scan(&settingsJSON); err != nil {
		return 0, err
	}

	settings := map[string]any{}
	if strings.TrimSpace(settingsJSON) != "" {
		_ = json.Unmarshal([]byte(settingsJSON), &settings)
	}

	// An explicit zero pauses introductions. Absent or malformed settings
	// retain the default, and already-introduced reviews are unaffected.
	if v, ok := settings["new_per_day"].(float64); ok && v >= 0 && float64(int(v)) == v {
		return int(v), nil
	}
	return 20, nil
}

// nextAlphaStepScheduleForRating is the public-alpha review scheduler. It uses
// fixed steps and intentionally does not implement FSRS; the existing
// card_state.fsrs_json column stores this small JSON state until the FSRS
// migration replaces it.
func nextAlphaStepScheduleForRating(schedule ReviewSchedule, rating string) (time.Time, ReviewSchedule) {
	return nextAlphaStepScheduleForRatingAt(schedule, rating, time.Now().UTC())
}

// nextAlphaStepScheduleForRatingAt is nextAlphaStepScheduleForRating with an
// injectable clock, so the FSRS rollback path and tests can schedule against a
// fixed now. Behavior is byte-identical to the original for a given now.
func nextAlphaStepScheduleForRatingAt(schedule ReviewSchedule, rating string, now time.Time) (time.Time, ReviewSchedule) {
	now = now.UTC()
	if schedule.Step < 0 {
		schedule.Step = 0
	}
	if schedule.Streak < 0 {
		schedule.Streak = 0
	}

	switch rating {
	case "again":
		schedule.Step = 0
		schedule.Streak = 0
		return now.Add(10 * time.Minute), schedule
	case "hard":
		if schedule.Step < 1 {
			schedule.Step = 1
		}
		schedule.Streak++
		return now.Add(8 * time.Hour), schedule
	case "easy":
		schedule.Step += 2
		if schedule.Step > 5 {
			schedule.Step = 5
		}
		schedule.Streak++
		return now.Add(reviewIntervalForStep(schedule.Step, true)), schedule
	default: // good
		schedule.Step++
		if schedule.Step > 5 {
			schedule.Step = 5
		}
		schedule.Streak++
		return now.Add(reviewIntervalForStep(schedule.Step, false)), schedule
	}
}

func reviewIntervalForStep(step int, easy bool) time.Duration {
	days := []int{1, 3, 7, 14, 30, 60}
	if easy {
		days = []int{3, 7, 14, 30, 60, 90}
	}
	if step < 0 {
		step = 0
	}
	if step >= len(days) {
		step = len(days) - 1
	}
	return time.Duration(days[step]) * 24 * time.Hour
}

func sqliteTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05")
}

// ensureUserKnownLemmasSource adds the `source` column to user_known_lemmas
// on existing databases. New columns are added with DEFAULT 'manual' so any
// pre-migration row is treated as user-provided and survives an Anki sync
// with scope='anki' (the default replace behaviour).
func (d *DB) ensureUserKnownLemmasSource() error {
	has, err := d.tableHasColumn("user_known_lemmas", "source")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err = d.db.Exec(`ALTER TABLE user_known_lemmas ADD COLUMN source TEXT NOT NULL DEFAULT 'manual'`)
	return err
}

func (d *DB) ensureLangScopedKnownTable(table string) error {
	hasLang, err := d.tableHasColumn(table, "lang")
	if err != nil {
		return err
	}
	inPrimaryKey, err := d.columnInPrimaryKey(table, "lang")
	if err != nil {
		return err
	}
	if hasLang && inPrimaryKey {
		return nil
	}

	tmpTable := table + "_new"
	createStmt := fmt.Sprintf(`
		CREATE TABLE %s (
			user_id INTEGER NOT NULL,
			lang TEXT NOT NULL DEFAULT 'FI',
			lemma TEXT NOT NULL,
			pos TEXT NOT NULL,
			PRIMARY KEY(user_id, lang, lemma, pos),
			FOREIGN KEY(user_id) REFERENCES users(id)
		)`, tmpTable)
	// One transaction for the whole rebuild, with deferred foreign keys. This
	// ran as four bare d.db.Exec calls before: besides tripping foreign-key
	// enforcement on the DROP, an error partway through left the database with
	// both <table> and <table>_new present, or with <table> dropped and
	// nothing renamed into its place - a half-migrated schema that the next
	// startup could not recognize either.
	conn, tx, err := beginRebuildTx(d.db)
	if err != nil {
		return err
	}
	defer endRebuildTx(conn)
	defer tx.Rollback()

	if _, err := tx.Exec(createStmt); err != nil {
		return err
	}

	insertStmt := fmt.Sprintf(
		`INSERT OR IGNORE INTO %s (user_id, lang, lemma, pos)
		 SELECT user_id, 'FI', lemma, pos FROM %s`,
		tmpTable, table,
	)
	if _, err := tx.Exec(insertStmt); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE ` + table); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE ` + tmpTable + ` RENAME TO ` + table); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) ensureLangScopedCardsTable() error {
	// A schema that already has surface_norm is at or beyond the surface-card
	// identity migration, which supersedes this lang-scoping step and owns the
	// (user, lang, surface_norm, lemma, pos, mwe_id) unique key. Skip so we
	// don't rebuild the table back to the older 5-column key and drop the
	// surface_norm column. ensureSurfaceScopedCardsTable runs immediately after.
	hasSurface, err := d.tableHasColumn("cards", "surface_norm")
	if err != nil {
		return err
	}
	if hasSurface {
		return nil
	}
	hasLang, err := d.tableHasColumn("cards", "lang")
	if err != nil {
		return err
	}
	hasUnique, err := d.tableHasUniqueIndex("cards", []string{"user_id", "lang", "lemma", "pos", "mwe_id"})
	if err != nil {
		return err
	}
	if hasLang && hasUnique {
		return nil
	}

	conn, tx, err := beginRebuildTx(d.db)
	if err != nil {
		return err
	}
	defer endRebuildTx(conn)
	defer tx.Rollback()

	if _, err := tx.Exec(`
		CREATE TABLE cards_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			lang TEXT NOT NULL DEFAULT '',
			lemma TEXT NOT NULL,
			pos TEXT NOT NULL,
			mwe_id INTEGER,
			FOREIGN KEY(user_id) REFERENCES users(id),
			UNIQUE(user_id, lang, lemma, pos, mwe_id)
		)`); err != nil {
		return err
	}

	insertLangExpr := `'FI'`
	copyLangExpr := `'FI'`
	if hasLang {
		insertLangExpr = `COALESCE(NULLIF(lang, ''), 'FI')`
		copyLangExpr = `COALESCE(NULLIF(cold.lang, ''), 'FI')`
	}
	insertCards := fmt.Sprintf(
		`INSERT OR IGNORE INTO cards_new (id, user_id, lang, lemma, pos, mwe_id)
		 SELECT id, user_id, %s, lemma, pos, mwe_id FROM cards`,
		insertLangExpr,
	)
	if _, err := tx.Exec(insertCards); err != nil {
		return err
	}
	// Preserve existing scheduling state while backfilling FI onto legacy
	// pre-language cards. The app was Finnish-only before this migration.
	if _, err := tx.Exec(`
		CREATE TABLE card_state_new (
			card_id INTEGER PRIMARY KEY,
			fsrs_json TEXT,
			next_due DATETIME,
			last_answer_at DATETIME,
			introduced_at DATETIME,
			FOREIGN KEY(card_id) REFERENCES cards_new(id)
		)`); err != nil {
		return err
	}

	copyCardState := fmt.Sprintf(
		`INSERT OR IGNORE INTO card_state_new (card_id, fsrs_json, next_due, last_answer_at, introduced_at)
		 SELECT cnew.id, cs.fsrs_json, cs.next_due, cs.last_answer_at, NULL
		 FROM card_state cs
		 JOIN cards cold ON cold.id = cs.card_id
		 JOIN cards_new cnew
		   ON cnew.user_id = cold.user_id
		  AND cnew.lang = %s
		  AND cnew.lemma = cold.lemma
		  AND cnew.pos = cold.pos
		  AND ((cnew.mwe_id IS NULL AND cold.mwe_id IS NULL) OR cnew.mwe_id = cold.mwe_id)`,
		copyLangExpr,
	)
	if _, err := tx.Exec(copyCardState); err != nil {
		return err
	}

	if _, err := tx.Exec(`DROP TABLE card_state`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE cards`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE cards_new RENAME TO cards`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE card_state_new RENAME TO card_state`); err != nil {
		return err
	}

	return tx.Commit()
}

// Older subscriptions used SQLite lower() for the stored key. Change the
// partial index name once so opening a current database never scans all cards.
// If both spellings already have progress, retain both IDs and histories.
// The unique index keeps future writes on the canonical card.
func (d *DB) ensureUnicodeCardSurfaces() error {
	var current bool
	if err := d.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_cards_user_lang_normalized_surface_lemma_pos')
		AND NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_cards_user_lang_surface_lemma_pos_null_mwe')`).Scan(&current); err != nil || current {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_cards_user_lang_normalized_surface_lemma_pos
		ON cards(user_id, lang, surface_norm, lemma, pos) WHERE mwe_id IS NULL`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE OR IGNORE cards SET surface_norm = normalize_surface(surface_norm)
		WHERE mwe_id IS NULL AND surface_norm <> normalize_surface(surface_norm)`); err != nil {
		return err
	}
	var collisions int
	if err := tx.QueryRow(`SELECT count(*) FROM cards WHERE mwe_id IS NULL AND surface_norm <> normalize_surface(surface_norm)`).Scan(&collisions); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_cards_user_lang_surface_lemma_pos_null_mwe`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if collisions > 0 {
		log.Printf("warning: retained %d legacy cards with conflicting normalized surfaces to preserve review history", collisions)
	}
	return nil
}

// ensureSurfaceScopedCardsTable migrates the review-card identity from
// (user_id, lang, lemma, pos) to (user_id, lang, surface_norm, lemma, pos):
// the normalized surface form the learner encountered joins the key while
// (lemma, pos) stays as the sense discriminator, so clear homographs get
// distinct sense cards and are not collapsed. This is the documented
// resolution of the sense-key open decision in docs/srs-deck-spec.md.
//
// Migration follows the established table-rebuild pattern
// (ensureLangScopedCardsTable is the model). For each legacy card the surface
// is backfilled from the most frequent occurrence surface for that card's
// (lang, lemma, pos) across the user's own + subscribed decks, falling back to
// the lemma itself when no occurrence exists. MWE cards keep surface_norm=” -
// they key on mwe_id. card_state rows are preserved by carrying the same card
// ids forward.
//
// No two legacy cards can collide onto one new key: the legacy UNIQUE key was
// (user_id, lang, lemma, pos, mwe_id), and surface_norm is a deterministic
// function of (user_id, lang, lemma, pos), so the mapping is injective. The
// migration still asserts the card count is preserved to prove no scheduler
// state was dropped, and dedupes defensively with INSERT OR IGNORE so a
// hypothetical collision would keep the row with review history / earliest
// history rather than corrupt state.
func (d *DB) ensureSurfaceScopedCardsTable() error {
	hasSurface, err := d.tableHasColumn("cards", "surface_norm")
	if err != nil {
		return err
	}
	hasUnique, err := d.tableHasUniqueIndex("cards", []string{"user_id", "lang", "surface_norm", "lemma", "pos", "mwe_id"})
	if err != nil {
		return err
	}
	if hasSurface && hasUnique {
		return nil
	}

	var cardsBefore int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM cards`).Scan(&cardsBefore); err != nil {
		return err
	}

	conn, tx, err := beginRebuildTx(d.db)
	if err != nil {
		return err
	}
	defer endRebuildTx(conn)
	defer tx.Rollback()

	if _, err := tx.Exec(`
		CREATE TABLE cards_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			lang TEXT NOT NULL DEFAULT '',
			surface_norm TEXT NOT NULL DEFAULT '',
			lemma TEXT NOT NULL,
			pos TEXT NOT NULL,
			mwe_id INTEGER,
			FOREIGN KEY(user_id) REFERENCES users(id),
			UNIQUE(user_id, lang, surface_norm, lemma, pos, mwe_id)
		)`); err != nil {
		return err
	}

	// Backfill surface_norm from the most frequent occurrence surface for this
	// card's (lang, lemma, pos) across decks the user owns or is subscribed to.
	// Ties break on the lexicographically smallest surface for determinism.
	// Fall back to the normalized lemma when no matching surface exists.
	// MWE cards (mwe_id NOT NULL) always get surface_norm=''.
	//
	// ORDER BY id ASC + INSERT OR IGNORE means that, in the impossible event two
	// legacy cards resolved to one new key, the earliest-created card (its
	// card_state has the review history / earliest introduced_at) wins.
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO cards_new (id, user_id, lang, surface_norm, lemma, pos, mwe_id)
		SELECT c.id, c.user_id, c.lang,
		       CASE
		         WHEN c.mwe_id IS NOT NULL THEN ''
		         ELSE COALESCE((
		           SELECT normalize_surface(o.surface)
		             FROM occurrence o
		             JOIN decks d ON d.id = o.deck_id
		            WHERE (d.user_id = c.user_id
		                   OR EXISTS (SELECT 1 FROM user_deck_subscriptions s
		                               WHERE s.user_id = c.user_id AND s.deck_id = d.id))
		              AND d.lang = c.lang
		              AND o.lemma = c.lemma
		              AND o.pos = c.pos
		              AND o.surface <> ''
		            GROUP BY normalize_surface(o.surface)
		            ORDER BY COUNT(*) DESC, normalize_surface(o.surface) ASC
		            LIMIT 1
		         ), normalize_surface(c.lemma))
		       END,
		       c.lemma, c.pos, c.mwe_id
		  FROM cards c
		 ORDER BY c.id ASC`); err != nil {
		return err
	}

	var cardsAfter int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM cards_new`).Scan(&cardsAfter); err != nil {
		return err
	}
	if cardsAfter != cardsBefore {
		// A collision dropped a card. This should be impossible (see the doc
		// comment); abort so the transaction rolls back rather than silently
		// losing scheduler state on a real database.
		return fmt.Errorf("surface-card migration: %d card(s) would be merged during backfill (before=%d after=%d); aborting", cardsBefore-cardsAfter, cardsBefore, cardsAfter)
	}

	// Preserve scheduler state by carrying card ids forward. Only ids that
	// survived into cards_new keep their state (any merged-away id's state is
	// intentionally dropped with its card).
	if _, err := tx.Exec(`
		CREATE TABLE card_state_new (
			card_id INTEGER PRIMARY KEY,
			fsrs_json TEXT,
			next_due DATETIME,
			last_answer_at DATETIME,
			introduced_at DATETIME,
			FOREIGN KEY(card_id) REFERENCES cards_new(id)
		)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO card_state_new (card_id, fsrs_json, next_due, last_answer_at, introduced_at)
		SELECT cs.card_id, cs.fsrs_json, cs.next_due, cs.last_answer_at, cs.introduced_at
		  FROM card_state cs
		  JOIN cards_new cn ON cn.id = cs.card_id`); err != nil {
		return err
	}

	if _, err := tx.Exec(`DROP TABLE card_state`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE cards`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE cards_new RENAME TO cards`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE card_state_new RENAME TO card_state`); err != nil {
		return err
	}

	return tx.Commit()
}

func (d *DB) tableHasColumn(table, column string) (bool, error) {
	rows, err := d.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (d *DB) columnInPrimaryKey(table, column string) (bool, error) {
	rows, err := d.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == column && primaryKey > 0 {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (d *DB) tableHasUniqueIndex(table string, columns []string) (bool, error) {
	rows, err := d.db.Query(`PRAGMA index_list(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var seq int
		var name string
		var unique int
		var origin, partial string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			return false, err
		}
		if unique == 0 {
			continue
		}
		matches, err := d.indexMatchesColumns(name, columns)
		if err != nil {
			return false, err
		}
		if matches {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (d *DB) indexMatchesColumns(indexName string, columns []string) (bool, error) {
	rows, err := d.db.Query(`PRAGMA index_info(` + indexName + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	found := []string{}
	for rows.Next() {
		var seqno, cid int
		var name string
		if err := rows.Scan(&seqno, &cid, &name); err != nil {
			return false, err
		}
		found = append(found, name)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(found) != len(columns) {
		return false, nil
	}
	for i := range found {
		if found[i] != columns[i] {
			return false, nil
		}
	}
	return true, nil
}
