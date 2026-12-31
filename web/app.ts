// FinnEst - frontend with three role-aware surfaces:
//   anonymous landing/about/signin, authenticated user product, admin workbench.

const MAX_CHARS = 1_500_000;

// Client-side fallback for the anonymous /api/parse text-size cap. The server
// is authoritative (FINNESTDB_ANON_MAX_CHARS, default 300,000) and surfaces the
// live value on /api/me → state.anonMaxChars; this default only applies if that
// response is missing the field (e.g. a stale server).
const DEFAULT_ANON_MAX_CHARS = 300_000;

// Keep the signal alive through body reads, not just until the headers arrive.
// Transfers can legitimately run up to the server's six-minute ceiling.
async function fetchWithDeadline(url: string, init: RequestInit): Promise<Response> {
    // The visible learner must own the current login before any write.
    // A replacement's identity check may still be pending or have failed.
    if (state.user && learnerLogin !== historyView()
        && !['GET', 'HEAD'].includes((init.method || 'GET').toUpperCase())) {
        throw new Error('Your sign-in changed. Reload the page before making changes.');
    }
    const transfer = url === '/api/parse' || url === '/api/import/extract'
        || url.startsWith('/api/known-words') || /^\/api\/decks(\/\d+)?$/.test(url);
    const timeout = AbortSignal.timeout(transfer ? 420_000 : 60_000);
    const signal = init.signal ? AbortSignal.any([init.signal, timeout]) : timeout;
    const send = () => fetch(url, { ...init, signal });
    const session = learnerSession;
    const route = currentRoute();
    const response = await send();
    // Only the read-only parser promises a capacity refusal before doing work.
    // Never replay a write, a rate-limited request or a previous learner's text.
    if (url !== '/api/parse' || response.status !== 503) return response;
    const delay = response.headers.get('Retry-After') ?? '2';
    if (!/^\d+$/.test(delay) || Number(delay) > 10) return response;
    await new Promise(resolve => setTimeout(resolve, Number(delay) * 1000));
    if (signal.aborted || !sameLearner(session) || currentRoute() !== route) return response;
    await response.body?.cancel();
    return send();
}

const POS_LABELS: Record<string, string> = {
    NOUN:  'Noun',
    VERB:  'Verb',
    ADJ:   'Adjective',
    ADV:   'Adverb',
    PRON:  'Pronoun',
    DET:   'Determiner',
    ADP:   'Adposition',
    NUM:   'Numeral',
    PUNCT: 'Punctuation',
    SYM:   'Symbol',
    INTJ:  'Interjection',
    CCONJ: 'Conjunction',
    SCONJ: 'Conjunction',
    PART:  'Particle',
    AUX:   'Auxiliary',
    PROPN: 'Proper noun',
    X:     'Other',
};

const POS_ABBREV: Record<string, string> = {
    NOUN:  'n',
    VERB:  'v',
    ADJ:   'adj',
    ADV:   'adv',
    PRON:  'pron',
    DET:   'det',
    ADP:   'adp',
    NUM:   'num',
    PUNCT: 'punct',
    SYM:   'sym',
    INTJ:  'intj',
    CCONJ: 'conj',
    SCONJ: 'conj',
    PART:  'part',
    AUX:   'aux',
    PROPN: 'pn',
    X:     '?',
};

interface WordEntry {
    lemma:             string;
    pos:               string;
    forms:             string[];
    count:             number;
    gloss?:            string;
    grammar_label?:    string;
    example_sentence?: string;
    learning_state?:   LemmaStateStatus;
}

interface ChapterResponseEntry {
    title:             string;
    char_count:        number;
    sentence_count:    number;
    token_count:       number;
    resolved_tokens:   number;
    unresolved_tokens: number;
    lemma_count:       number;
    words:             WordEntry[];
}

// One supported meaning of an ambiguous surface (Multiple possible meanings).
// gloss may be empty for FST-only homograph senses; source distinguishes dict
// from fst candidates.
interface AmbiguityCandidate {
    lemma:  string;
    pos:    string;
    gloss?: string;
    source: string;
}

// A surface with more than one supported meaning, delivered inline with the
// parse for signed-in learners. Anonymous parses omit this entirely.
interface AmbiguousSurface {
    known?: LemmaStateLookupResponse['states'];
    surface:    string;
    example?:   string;
    candidates: AmbiguityCandidate[];
}

interface ParseResponse {
    reading?: ReadingCredit;
    lang:              string;
    parse_id?:         number;
    total_tokens:      number;
    parse_duration_ms: number;
    words:             WordEntry[];
    // Present only when /api/parse was called with a chapters payload (EPUB
    // import flow). Each entry's words list is independently displayable, so
    // chapter switches don't require a second /api/parse round-trip.
    chapters?:         ChapterResponseEntry[];
    // Signed-in only. Surfaces with multiple supported meanings, driving the
    // "Multiple possible meanings" chip + expansion on results rows.
    ambiguous_surfaces?: AmbiguousSurface[];
}

interface CorrectionRowContext {
    lemma:                  string;
    pos:                    string;
    surface:                string;
    occurrence:             number;
    original_grammar_label: string;
}

interface SessionUser {
    id:       number;
    email:    string;
    is_admin: boolean;
}

interface DashboardData {
    known_count:        number;
    due_count:          number;
    new_capacity_today: number;
    cards_in_review?:   number;
    reviews_today?:     number;
    review_activity?:   { day: string; count: number }[];
    decks:              DeckSummary[];
}

interface DeckSummary {
    id:          number;
    title:       string;
    lang:        string;
    known:       number;
    unique:      number;
    due:         number;
    is_public:   boolean;
    is_owner?:   boolean;
    subscribed?: boolean;
    comprehension_pct?: number | null;
}

// An entry of the Official tab. The server does not count known words there.
type OfficialDeckSummary = Omit<DeckSummary, 'known' | 'comprehension_pct'>;

interface DeckComprehension {
    coverage_pct: number;
    total_tokens: number;
    known_tokens: number;
    top_unlocks:  { lemma: string; pos: string; token_count: number; gain_pct: number }[];
}

interface LanguageStats {
    decks:       number;
    known_words: number;
}

interface UserLanguagesResponse {
    learning: string[];
    active:   string;
    stats?:   Record<string, LanguageStats>;
}

interface MeResponse {
    authenticated: boolean;
    user:          SessionUser | null;
    dashboard?:    DashboardData;
    languages?:    UserLanguagesResponse;
    // anon_max_chars is the anonymous /api/parse text-size cap surfaced by the
    // server so the landing form can render an accurate char counter. Absent on
    // very old responses; the client falls back to DEFAULT_ANON_MAX_CHARS.
    anon_max_chars?: number;
}

// Closed set of language codes the app supports today. Source of truth for
// the Languages page checkboxes and any code that needs to enumerate options
// without hitting the server. Keep in sync with store.SupportedLanguages.
const SUPPORTED_LANGUAGES = ['FI', 'ET'] as const;
const LANGUAGE_NAMES: Record<string, string> = { FI: 'Finnish', ET: 'Estonian' };
function languageName(lang: string): string {
    return LANGUAGE_NAMES[lang] || lang;
}

// Inline SVG flags - flat, cartoony, system-font-independent. Returned as a
// string and injected via innerHTML next to language labels. Each flag uses
// `class="lang-flag"`; CSS sizes them via the parent's font-size (height: 1em)
// and adds the rounded-corner / soft-shadow treatment that gives them a
// sticker-like look. Pass `tooltip` to attach data-tooltip directly to the
// SVG element so the portal tooltip fires only over actual flag pixels -
// not the surrounding flexbox gap of any wrapper. Keep in sync with
// SUPPORTED_LANGUAGES.
function languageFlag(lang: string, tooltip?: string): string {
    const tipAttr = tooltip ? ` data-tooltip="${escapeAttr(tooltip)}"` : '';
    if (lang === 'FI') {
        // Finland: 18:11 white field with a blue Nordic cross.
        // Cross arms: 4:3:4 vertical, 5:3:10 horizontal (spec proportions).
        return `<svg class="lang-flag" viewBox="0 0 18 11" preserveAspectRatio="xMidYMid meet" aria-hidden="true" focusable="false"${tipAttr}>
            <rect width="18" height="11" fill="#ffffff"/>
            <rect y="4" width="18" height="3" fill="#003580"/>
            <rect x="5" width="3" height="11" fill="#003580"/>
        </svg>`;
    }
    if (lang === 'ET') {
        // Estonia: 11:7 horizontal triband, blue / black / white.
        return `<svg class="lang-flag" viewBox="0 0 33 21" preserveAspectRatio="xMidYMid meet" aria-hidden="true" focusable="false"${tipAttr}>
            <rect width="33" height="21" fill="#ffffff"/>
            <rect width="33" height="7" fill="#0072CE"/>
            <rect y="7" width="33" height="7" fill="#000000"/>
        </svg>`;
    }
    return '';
}

interface LoginResponse {
    authenticated: boolean;
    user:          SessionUser | null;
}

interface CreateDeckResponse {
    deck_id: number;
}

interface DeckListResponse {
    decks: DeckSummary[];
}

interface DeckDetailResponse {
    id:           number;
    title:        string;
    lang:         string;
    parser:       string;
    parse_id?:    number;
    created_at:   string;
    total_tokens: number;
    words:        WordEntry[];
    is_public?:   boolean;
    is_owner?:    boolean;
    subscribed?:  boolean;
}

interface KnownLemma {
    surface?: string;
    pending?: boolean;
    lemma: string;
    pos:   string;
    lang:  string;
}

interface KnownWordsImportResponse {
    needs_sense_confirmation?: number;
    imported:   KnownLemma[];
    unresolved: string[];
}

// PUT /api/known-words response - used by the Anki sync/replace flow. Splits
// the diff result so the UI can report adds vs removes separately.
interface KnownWordsReplaceResponse {
    added:      KnownLemma[];
    removed:    KnownLemma[];
    unresolved: string[];
}

interface KnownWordsListResponse {
    known_words: KnownLemma[];
}

interface LemmaStateLookupResponse {
    states: Array<{
        surface?: string;
        lemma:  string;
        pos:    string;
        status: LemmaStateStatus;
    }>;
}

interface ReviewCardResponse {
    card_id:     string;
    mode:        string;
    deck_counts: string[][];
    front: {
        type:      string;
        text:      string;
        highlight?: string;
    };
    back: {
        surface?: string;
        lemma:   string;
        pos?:    string;
        lang?:   string;
        meaning: string;
        grammar: string;
        homograph_note?: string;
        examples: Array<{
            text: string;
            source_deck: string;
        }>;
    };
    // The card that comes next once this one is answered, if one is due.
    after?: ReviewCardResponse;
}

interface ParseFeedbackItem {
    id:                       number;
    parse_session_id:         number;
    user_id:                  number;
    lang:                     string;
    parser:                   string;
    surface:                  string;
    occurrence:               number;
    original_lemma:           string;
    original_pos:             string;
    original_grammar_label?:  string;
    proposed_lemma:           string;
    proposed_pos:             string;
    proposed_grammar_label?:  string;
    flag_only:                boolean;
    note?:                    string;
    status:                   string;
    review_note?:             string;
    reviewed_by_user_id?:     number;
    reviewed_at?:             string;
    created_at:               string;
}

interface ParseFeedbackListResponse {
    feedback: ParseFeedbackItem[];
}

interface CorrectionIssue {
    id:                       number;
    lang:                     string;
    parser:                   string;
    norm_surface:             string;
    lemma:                    string;
    pos:                      string;
    status:                   string;
    alpha_class?:             string;
    report_count:             number;
    distinct_reporter_count:  number;
    first_reported_at?:       string;
    last_reported_at?:        string;
    quarantine_reason?:       string;
    fix_note?:                string;
    reopened_count:           number;
    admin_note?:              string;
    threshold_candidate:      boolean;
}

interface CorrectionIssueListResponse {
    issues: CorrectionIssue[];
}

interface ParseSessionHistoryItem {
    id:             number;
    lang:           string;
    parser:         string;
    // Derived-only display title (see store.DeriveTitle server-side).
    // Parse sessions have no title column; the server computes this at read
    // time from source text, same as the deck-save modal's prefill.
    title:          string;
    source_preview: string;
    total_tokens:   number;
    unique_words:   number;
    deck_count:     number;
    feedback_count: number;
    created_at:     string;
}

interface ParseSessionsResponse {
    sessions: ParseSessionHistoryItem[];
}

type Role = 'anon' | 'user' | 'admin';
type SortKey = 'row' | 'lemma' | 'pos' | 'forms' | 'definition' | 'tokens';
type POSFilter = 'all' | 'NOUN' | 'VERB' | 'ADJ' | 'ADV' | 'other';
type ParserMode = 'basic' | 'custom';
// 'landing' is the anonymous demo parse from the public landing page. It reuses
// the results page but drives anon-only chrome (sign-up ribbon, privacy footer)
// and never persists a deck.
type ResultsContext = 'inspect' | 'workbench' | 'deck' | 'landing';
type ResultsTab = 'read' | 'words';
type LemmaStateStatus = 'known' | 'ignored';

interface SortState { key: SortKey; dir: 'asc' | 'desc'; }
interface DisplayWordEntry extends WordEntry { originalIndex: number; }

// Curated Embedded Text catalog (cold-start empty states). Metadata only; the
// full text is lazy-loaded from /api/catalog/{id}/text when a text is picked.
interface CatalogCoverage {
    known_pct:    number;
    known_lemmas: number;
    total_lemmas: number;
}
interface CatalogEntry {
    id:                string;
    language:          string;   // "fi" | "et"
    title:             string;
    author?:           string;
    genre:             string;   // story | article | poem
    difficulty:        string;   // easy | easy-medium | medium | medium-hard | hard
    difficulty_review: string;   // "pending" until human-checked
    source_url?:       string;
    corpus_source:     string;
    license:           string;
    attribution?:      string;
    text_length:       number;
    word_count:        number;
    coverage?:         CatalogCoverage;
}
interface CatalogResponse {
    entries:         CatalogEntry[];
    has_known_words: Record<string, boolean>;
}

// ── App-wide state ─────────────────────────────────────────────────────────

type DecksTab = 'mine' | 'official';

const state = {
    user:        null as SessionUser | null,
    dashboard:   null as DashboardData | null,
    decks:       [] as DeckSummary[],
    officialDecks:    [] as OfficialDeckSummary[],
    officialDecksLoaded: false,
    decksTab:    'mine' as DecksTab,
    role:        'anon' as Role,
    currentResults:     null as ParseResponse | null,
    currentContext:     'inspect' as ResultsContext,
    currentParserMode:  'basic' as ParserMode,
    currentTextPreview: '',
    currentSourceText:  '',
    // What the Read view shows of it: the chosen chapter of a book, or all.
    currentReadText:    '',
    currentDeckID:      null as number | null,
    currentDeckCreatedAt: '' as string,
    currentRow:         null as CorrectionRowContext | null,
    currentSort:        { key: 'row', dir: 'asc' } as SortState,
    currentPOSFilter:   'all' as POSFilter,
    currentLemmaStates: new Map<string, LemmaStateStatus>(),
    pendingLemmaStates: new Set<string>(),
    // Multiple-possible-meanings state for the current parse results.
    // ambiguityBySurface: candidate metadata keyed by surface form.
    ambiguityBySurface: new Map<string, AmbiguousSurface>(),
    // ambiguityExpanded: surfaces whose meaning-check panel is open.
    ambiguityExpanded:  new Set<string>(),
    // selectedSenses: senses the learner explicitly chose to "Study" (or left
    // as "Not sure"). Keyed by `${surface}\x00${lemma}\x00${pos}`. These are
    // threaded into the deck save so an FST-only sense still creates its card.
    selectedSenses:     new Set<string>(),
    // ambiguityKnownPending: per-candidate in-flight guard for "I know this
    // meaning" so a double-click can't double-record.
    ambiguityKnownPending: new Set<string>(),
    // ── Reading surface (Read / Words tabs) ──
    // resultsTab: which results view is showing. Read = the living text,
    // Words = the existing lemma table. Persisted in localStorage; defaults to
    // 'read'. In deck context there's no source text, so the Words table shows
    // regardless of this and the tab bar is hidden.
    resultsTab: 'read' as ResultsTab,
    // formIndex: surface form (exact, case-preserved) → the WordEntry rows it
    // resolves to, for the current parse. A homograph surface maps to >1 row.
    // Rebuilt in showResults; drives Read-view token coloring + popover content.
    formIndex: new Map<string, WordEntry[]>(),
    // readPopoverSurface: the surface currently shown in the reading popover
    // (empty when closed). One popover at a time.
    readPopoverSurface: '' as string,
    currentReviewCard:  null as ReviewCardResponse | null,
    reviewDeckFilter:   '',
    parseSessions:      [] as ParseSessionHistoryItem[],
    parseSessionsLoaded: false,
    adminFeedback:      [] as ParseFeedbackItem[],
    adminFeedbackStatus: 'submitted',
    adminFeedbackFlagOnly: '' as '' | 'true' | 'false',
    adminIssues:        [] as CorrectionIssue[],
    adminIssuesStatus:  '',
    // Active language drives the deck list filter, Inspect/Known-Words defaults,
    // and Review queue. learningLanguages is the user's opt-in set; the nav
    // dropdown only shows entries from this list. Both are hydrated from
    // /api/me; defaults are FI active, both languages learning.
    learningLanguages:  ['FI', 'ET'] as string[],
    activeLanguage:     'FI',
    languageStats:      {} as Record<string, LanguageStats>,
    // Anonymous /api/parse text-size cap, hydrated from /api/me. Drives the
    // landing char counter and client-side pre-submit guard.
    anonMaxChars:       DEFAULT_ANON_MAX_CHARS,
    // Sign-up ribbon on anonymous results is dismissible per session, but
    // reappears on the next parse (USER_FLOWS §2). Tracked in memory (reset on
    // reload) rather than sessionStorage so "next parse" always re-shows it.
    anonRibbonDismissed: false,
    knownWords:         [] as KnownLemma[],
    // resultsEpub: the EPUB whose parse is currently displayed on the
    // results page (drives the chapter sidebar + cache). Each form's
    // "loaded but not yet parsed" EPUB lives on its own ParseFormElements.
    // The global slot is set when a form's Parse press completes against
    // a loaded EPUB; cleared on the next text-only parse.
    resultsEpub:        null as LoadedEpub | null,
    // Per-chapter ParseResponse cache for the results-context EPUB. Key
    // -1 = whole book, 0..N-1 = chapter index.
    epubChapterCache:   new Map<number, ParseResponse>(),
    // Sidebar selection: -1 = whole book, 0..N-1 = chapter, null = no EPUB
    // context (sidebar hidden).
    activeChapterIdx:   null as number | null,
    // Curated Embedded Text catalog, hydrated lazily from /api/catalog the
    // first time a cold-start empty state renders. null = not yet loaded.
    catalog:            null as CatalogResponse | null,
};

// EPUB held in app state between upload and parse press. The full text is the
// concatenation of chapter texts (what /api/parse will receive). Chapters keep
// individual bodies so per-chapter parsing in a follow-up PR can reuse them
// without a second upload.
interface LoadedEpubChapter {
    title: string;
    text: string;
    char_count: number;
    // Client-side whitespace-split word count. Available immediately after
    // upload; doesn't require the chapter to be parsed.
    word_count: number;
}
interface LoadedEpub {
    filename: string;
    fullText: string;
    chapters: LoadedEpubChapter[];
    totalChars: number;
    totalWords: number;
    bookTitle: string;   // from <dc:title>, falls back to filename without extension
    bookAuthor: string;  // from <dc:creator>, may be empty
}
interface ImportExtractResponse {
    text: string;
    filename: string;
    char_count: number;
    truncated?: boolean;
    book_title?: string;
    book_author?: string;
    chapters?: LoadedEpubChapter[];
}

const NOUN_POS = ['NOUN', 'PROPN'];
const VERB_POS = ['VERB', 'AUX'];
const ADJ_POS = ['ADJ'];
const ADV_POS = ['ADV'];
const OTHER_POS = ['PRON', 'DET', 'ADP', 'NUM', 'CCONJ', 'SCONJ', 'PART', 'INTJ', 'X', 'SYM', 'PUNCT'];

// ── Theme ──────────────────────────────────────────────────────────────────
//
// Theming is two-dimensional: a *skin* (`ink` = the original INK/PAPER look,
// `aalto` = the Alvar-Aalto "Paimio"/"Sanatorium" prototype) crossed with a
// *mode* (`light`/`dark`). Skin is a `data-skin` attribute; mode is the
// existing `data-theme` attribute.
//
// The Aalto skin is now the *default* face of the product (owner decision:
// the Claude Design prototype is the product's look). A first-time visitor with
// no saved choice gets Aalto · Paimio light. Saved choices are always honored -
// only the fallback default changed. The Ink skin stays fully selectable in the
// picker.

type ThemeSkin = 'ink' | 'aalto';
type ThemeMode = 'light' | 'dark';

const THEME_MODE_KEY = 'theme';
const THEME_SKIN_KEY = 'skin';

function initTheme(): void {
    // theme.js has already applied the stored choice before first paint.
    const { skin, theme } = document.documentElement.dataset;
    applyTheme(skin === 'ink' ? 'ink' : 'aalto', theme === 'dark' ? 'dark' : 'light');
}

// Web fonts are decoration, so index.html loads their stylesheet as
// media="print", which never holds back the first paint. Apply it once it has
// arrived. Done here, not in an inline onload, because the production
// Content-Security-Policy blocks inline handlers.
function initWebFonts(): void {
    const link = document.getElementById('web-fonts') as HTMLLinkElement | null;
    if (!link) return;
    const apply = () => { link.media = 'all'; };
    if (link.sheet) apply();
    else link.addEventListener('load', apply, { once: true });
}

function applyTheme(skin: ThemeSkin, mode: ThemeMode): void {
    const root = document.documentElement;
    root.setAttribute('data-skin', skin);
    root.setAttribute('data-theme', mode);
    // Trigger icon mirrors the active mode (a sun in dark mode invites switching
    // to light, and vice versa - matching the prior single-toggle affordance).
    document.querySelectorAll('.theme-icon').forEach(el => {
        el.textContent = mode === 'light' ? '🌙' : '☀️';
    });
    updateThemeMenuSelection(skin, mode);
}

function setTheme(skin: ThemeSkin, mode: ThemeMode): void {
    localStorage.setItem(THEME_SKIN_KEY, skin);
    localStorage.setItem(THEME_MODE_KEY, mode);
    applyTheme(skin, mode);
}

function updateThemeMenuSelection(skin: ThemeSkin, mode: ThemeMode): void {
    document.querySelectorAll<HTMLButtonElement>('.theme-option').forEach(btn => {
        const isActive = btn.dataset.skin === skin && btn.dataset.mode === mode;
        btn.setAttribute('aria-selected', isActive ? 'true' : 'false');
        btn.classList.toggle('selected', isActive);
    });
}

function isThemeMenuOpen(): boolean {
    const menu = document.getElementById('theme-menu');
    return !!menu && !menu.classList.contains('hidden');
}

function openThemeMenu(): void {
    const toggle = document.getElementById('theme-toggle');
    const menu = document.getElementById('theme-menu');
    if (!toggle || !menu) return;
    menu.classList.remove('hidden');
    toggle.setAttribute('aria-expanded', 'true');
}

function closeThemeMenu(): void {
    const toggle = document.getElementById('theme-toggle');
    const menu = document.getElementById('theme-menu');
    if (!toggle || !menu) return;
    menu.classList.add('hidden');
    toggle.setAttribute('aria-expanded', 'false');
}

function toggleThemeMenu(): void {
    if (isThemeMenuOpen()) {
        closeThemeMenu();
    } else {
        openThemeMenu();
    }
}

function initThemePicker(): void {
    const toggle = document.getElementById('theme-toggle');
    const menu = document.getElementById('theme-menu');
    if (!toggle || !menu) return;

    toggle.addEventListener('click', (e) => {
        e.stopPropagation();
        toggleThemeMenu();
    });

    menu.querySelectorAll<HTMLButtonElement>('.theme-option').forEach(btn => {
        btn.addEventListener('click', () => {
            const skin = btn.dataset.skin === 'aalto' ? 'aalto' : 'ink';
            const mode = btn.dataset.mode === 'light' ? 'light' : 'dark';
            setTheme(skin, mode);
            closeThemeMenu();
        });
    });

    // Dismiss on outside click or Escape, matching the language dropdown.
    document.addEventListener('click', (e) => {
        if (!isThemeMenuOpen()) return;
        const target = e.target as Node;
        if (!toggle.contains(target) && !menu.contains(target)) {
            closeThemeMenu();
        }
    });
    document.addEventListener('keydown', (e) => {
        if (e.key === 'Escape' && isThemeMenuOpen()) {
            closeThemeMenu();
            (toggle as HTMLElement).focus();
        }
    });
}

// ── Toast notifications ────────────────────────────────────────────────────

function showToast(message: string, type: 'info' | 'success' | 'error' = 'info', duration = 3000): void {
    const container = document.getElementById('toast-container');
    if (!container) return;

    const toast = document.createElement('div');
    toast.className = `toast ${type}`;
    toast.textContent = message;
    container.appendChild(toast);

    setTimeout(() => {
        toast.classList.add('hiding');
        setTimeout(() => toast.remove(), 300);
    }, duration);
}

// ── Site-standard dialogs (replaces window.alert/.confirm/.prompt) ────────
//
// Every confirmation, prompt, or "are you sure?" message must go through
// showConfirm() / showPrompt(). The dialog markup lives in #dialog-modal in
// index.html and is reused for both call types. Browser-native dialogs
// (window.alert / confirm / prompt) are forbidden - see .claude/CLAUDE.md.
// For non-blocking info/error notifications, use showToast() above.

interface ConfirmOptions {
    title?:        string;
    message:       string;
    confirmLabel?: string;
    cancelLabel?:  string;
    /** Visually emphasise the confirm button as a destructive action. */
    danger?:       boolean;
    /** When set, surfaces an optional checkbox below the message (e.g. "Don't
     * show this again"). Only honoured by `showConfirmWithRemember`. */
    rememberLabel?: string;
}

interface PromptOptions extends ConfirmOptions {
    label?:        string;
    initialValue?: string;
    placeholder?:  string;
}

// Tracks the currently-open dialog so a superseding open() can resolve the
// prior one to null (cancel-equivalent) before stealing the modal markup.
// Without this, the first Promise would hang forever - listeners get torn
// down, but the resolve() function was never called.
let activeDialog: { cancel: () => void } | null = null;

// Last dialog's "Don't show this again" checkbox state - captured by
// openDialog when a rememberLabel is provided so showConfirmWithRemember can
// surface it alongside the confirm/cancel result.
let lastDialogRemember = false;

function openDialog(opts: PromptOptions & { prompt: boolean }): Promise<string | null> {
    return new Promise(resolve => {
        const modal         = document.getElementById('dialog-modal');
        const titleEl       = document.getElementById('dialog-modal-title');
        const messageEl     = document.getElementById('dialog-modal-message');
        const inputWrap     = document.getElementById('dialog-modal-input-wrap');
        const inputLabel    = document.getElementById('dialog-modal-input-label');
        const input         = document.getElementById('dialog-modal-input') as HTMLInputElement | null;
        const rememberWrap  = document.getElementById('dialog-modal-remember-wrap');
        const rememberInput = document.getElementById('dialog-modal-remember') as HTMLInputElement | null;
        const rememberLabel = document.getElementById('dialog-modal-remember-label');
        const backdrop      = document.getElementById('dialog-modal-backdrop');
        const confirmBtn    = document.getElementById('dialog-modal-confirm') as HTMLButtonElement | null;
        const cancelBtn     = document.getElementById('dialog-modal-cancel')  as HTMLButtonElement | null;
        if (!modal || !titleEl || !messageEl || !inputWrap || !input || !confirmBtn || !cancelBtn || !backdrop) {
            // Markup missing - fall back to native dialogs so the user never
            // gets a silently dropped confirmation.
            if (opts.prompt) resolve(window.prompt(opts.message, opts.initialValue) ?? null);
            else resolve(window.confirm(opts.message) ? '' : null);
            return;
        }

        // If a previous dialog is still open, cancel it first. cancel()
        // both removes its listeners AND resolves its promise so awaiters
        // unblock instead of hanging.
        if (activeDialog) activeDialog.cancel();

        titleEl.textContent   = opts.title   ?? (opts.prompt ? 'Edit' : 'Confirm');
        messageEl.textContent = opts.message;
        confirmBtn.textContent = opts.confirmLabel ?? (opts.prompt ? 'Save' : 'OK');
        cancelBtn.textContent  = opts.cancelLabel  ?? 'Cancel';
        confirmBtn.classList.toggle('btn-danger', !!opts.danger);

        if (opts.prompt) {
            inputWrap.classList.remove('hidden');
            if (inputLabel) inputLabel.textContent = opts.label ?? 'Value';
            input.value = opts.initialValue ?? '';
            input.placeholder = opts.placeholder ?? '';
        } else {
            inputWrap.classList.add('hidden');
        }

        // Optional "Don't show this again"-style checkbox. Hidden by default
        // - only callers passing rememberLabel see it, and only that caller
        // reads lastDialogRemember afterwards.
        lastDialogRemember = false;
        if (rememberWrap && rememberInput) {
            if (opts.rememberLabel) {
                rememberWrap.classList.remove('hidden');
                rememberInput.checked = false;
                if (rememberLabel) rememberLabel.textContent = opts.rememberLabel;
            } else {
                rememberWrap.classList.add('hidden');
            }
        }

        let settled = false;
        const detachListeners = (): void => {
            confirmBtn.removeEventListener('click', onConfirm);
            cancelBtn.removeEventListener('click', onCancel);
            backdrop.removeEventListener('click', onCancel);
            document.removeEventListener('keydown', onKey);
        };
        const finish = (value: string | null) => {
            if (settled) return;
            settled = true;
            // Snapshot the remember checkbox before tearing down. Only
            // meaningful when the dialog was opened with rememberLabel; other
            // callers ignore lastDialogRemember.
            if (opts.rememberLabel && rememberInput) lastDialogRemember = rememberInput.checked;
            modal.classList.add('hidden');
            detachListeners();
            if (activeDialog && activeDialog.cancel === onCancel) {
                activeDialog = null;
            }
            resolve(value);
        };
        const onConfirm = () => finish(opts.prompt ? input.value.trim() : '');
        const onCancel  = () => finish(null);
        const onKey = (e: KeyboardEvent) => {
            if (e.key === 'Escape') { e.preventDefault(); onCancel(); }
            else if (e.key === 'Enter' && opts.prompt && document.activeElement === input) {
                e.preventDefault();
                onConfirm();
            }
        };

        confirmBtn.addEventListener('click', onConfirm);
        cancelBtn.addEventListener('click', onCancel);
        backdrop.addEventListener('click', onCancel);
        document.addEventListener('keydown', onKey);

        activeDialog = { cancel: onCancel };

        modal.classList.remove('hidden');
        if (opts.prompt) input.focus();
        else confirmBtn.focus();
    });
}

async function showConfirm(opts: ConfirmOptions): Promise<boolean> {
    const result = await openDialog({ ...opts, prompt: false });
    return result !== null;
}

// Same as showConfirm but the result includes whether the user checked the
// "Don't show this again" box. Pass `rememberLabel` to customise the wording.
async function showConfirmWithRemember(opts: ConfirmOptions & { rememberLabel: string }): Promise<{ confirmed: boolean; remember: boolean }> {
    const result = await openDialog({ ...opts, prompt: false });
    return { confirmed: result !== null, remember: lastDialogRemember };
}

// Confirm dialog whose Confirm button doubles as the loading indicator. The
// caller supplies a `classify` function that maps the resolved value to a
// success/error state. The button is disabled the moment the dialog opens
// and stays disabled until classify returns success - at which point it
// flips to its normal confirmLabel and re-enables. On failure the button
// label switches to the error text and stays disabled, so the user can only
// cancel out.
//
// Used by the Anki sync flow: the dialog opens immediately, the Confirm
// button reads "Checking Anki…" with an inline spinner, and only flips to
// "Sync and replace" once discovery comes back clean.
async function showConfirmWithStatus<T>(
    opts: ConfirmOptions & { rememberLabel?: string; loadingText: string },
    statusPromise: Promise<T>,
    classify: (val: T) => { state: 'success' | 'error'; text: string },
): Promise<{ confirmed: boolean; remember: boolean; status: T | undefined; succeeded: boolean }> {
    const confirmBtn = document.getElementById('dialog-modal-confirm') as HTMLButtonElement | null;
    const finalLabel = opts.confirmLabel ?? 'OK';

    // Renders <spinner> + text inside the button. Used for both the loading
    // and error states (error skips the spinner). On success the button
    // resets to the caller's confirmLabel.
    const setButton = (state: 'loading' | 'success' | 'error', text: string) => {
        if (!confirmBtn) return;
        if (state === 'success') {
            confirmBtn.textContent = text;
            confirmBtn.disabled = false;
        } else if (state === 'loading') {
            confirmBtn.innerHTML = '<span class="dialog-btn-spinner" aria-hidden="true"></span>';
            confirmBtn.append(text);
            confirmBtn.disabled = true;
        } else {
            confirmBtn.textContent = text;
            confirmBtn.disabled = true;
        }
    };

    // Important: kick off openDialog FIRST (its Promise body runs sync up to
    // `modal.classList.remove('hidden')`, which sets confirmBtn.textContent
    // and shows the dialog). Then override the button with our spinner. If
    // we called setButton before, openDialog's textContent assignment would
    // wipe the spinner and the dialog would appear with a plain disabled
    // button - looking unresponsive to the user.
    const dialogPromise = openDialog({ ...opts, prompt: false });
    setButton('loading', opts.loadingText);

    let resolvedValue: T | undefined;
    let succeeded = false;
    statusPromise.then(
        (val) => {
            resolvedValue = val;
            const decision = classify(val);
            if (decision.state === 'success') {
                succeeded = true;
                setButton('success', finalLabel);
            } else {
                setButton('error', decision.text);
            }
        },
        (err) => {
            const msg = err && (err as { message?: string }).message ? (err as { message: string }).message : 'Failed.';
            setButton('error', msg);
        },
    );

    const result = await dialogPromise;

    // Reset the button so the next openDialog caller doesn't inherit our
    // spinner / disabled state / temporary label.
    if (confirmBtn) {
        confirmBtn.innerHTML = '';
        confirmBtn.textContent = finalLabel;
        confirmBtn.disabled = false;
    }

    return {
        confirmed: result !== null,
        remember:  lastDialogRemember,
        status:    resolvedValue,
        succeeded,
    };
}

async function showPrompt(opts: PromptOptions): Promise<string | null> {
    return openDialog({ ...opts, prompt: true });
}

// ── Helpers ────────────────────────────────────────────────────────────────

function escapeHtml(str: string): string {
    const d = document.createElement('div');
    d.textContent = str;
    return d.innerHTML;
}

function escapeAttr(str: string): string {
    return str
        .replace(/&/g, '&amp;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&#39;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;');
}

function escapeRegExp(str: string): string {
    return str.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

function posLabel(pos: string): string {
    return POS_LABELS[pos] || pos;
}

function posAbbrev(pos: string): string {
    return POS_ABBREV[pos] || pos.toLowerCase();
}

function wordSurface(word: WordEntry): string {
    return word.forms?.[0] || word.lemma;
}

function uniqueLemmaCount(words: WordEntry[]): number {
    return new Set(words.map(word => lemmaStateKey('', word.lemma, word.pos))).size;
}

function lemmaStateKey(lang: string, lemma: string, pos: string, surface = ''): string {
    return `${lang}\u0000${lemma}\u0000${pos}\u0000${surface.trim().toLowerCase()}`;
}

function currentLemmaState(lemma: string, pos: string, surface: string): LemmaStateStatus | undefined {
    const lang = state.currentResults?.lang || '';
    if (!lang) return undefined;
    return state.currentLemmaStates.get(lemmaStateKey(lang, lemma, pos, surface))
        ?? state.currentLemmaStates.get(lemmaStateKey(lang, lemma, pos));
}

// Ignore applies to the whole meaning. Knowing, or undoing knowledge,
// applies only to the spelling the learner chose.
function recordWordState(lang: string, lemma: string, pos: string, surface: string, status: LemmaStateUpdate): void {
    const group = lemmaStateKey(lang, lemma, pos);
    const key = lemmaStateKey(lang, lemma, pos, surface);
    if (status === 'ignored') {
        for (const saved of state.currentLemmaStates.keys()) {
            if (saved.startsWith(group)) state.currentLemmaStates.delete(saved);
        }
        state.currentLemmaStates.set(group, status);
    } else {
        state.currentLemmaStates.delete(group);
        if (status === 'known') state.currentLemmaStates.set(key, status);
        else state.currentLemmaStates.delete(key);
    }
}

// One shared collator: localeCompare sets one up again for every comparison.
const baseCollator = new Intl.Collator(undefined, { sensitivity: 'base' });

function compareStrings(a: string, b: string): number {
    return baseCollator.compare(a, b);
}

function setParseButtonsDisabled(disabled: boolean): void {
    document.querySelectorAll<HTMLButtonElement>('.btn-parse').forEach(btn => {
        btn.disabled = disabled;
    });
}

function formatParserMode(parserMode: ParserMode): string {
    return parserMode === 'custom' ? 'Custom parser' : 'Basic parser';
}

function formatParseDuration(parseDurationMs: number): string {
    if (parseDurationMs < 1000) return `${parseDurationMs} ms`;
    return `${(parseDurationMs / 1000).toFixed(parseDurationMs >= 10_000 ? 1 : 2)} s`;
}

// ── Auth / role ────────────────────────────────────────────────────────────

function computeRole(user: SessionUser | null): Role {
    if (!user) return 'anon';
    return user.is_admin ? 'admin' : 'user';
}

function applyRoleVisibility(): void {
    const role = state.role;
    document.body.dataset.authState = role;
    document.body.dataset.role = role;

    document.querySelectorAll<HTMLElement>('[data-role-show]').forEach(el => {
        const allowed = (el.dataset.roleShow || '').split(/\s+/).filter(Boolean);
        const visible = allowed.includes(role);
        el.classList.toggle('role-hidden', !visible);
    });
}

// Background recounts make /api/me requests overlap, so replies can arrive late.
let meAsked = 0;        // requests started
let meShown = 0;        // newest request on the page; anything older is dropped
let languagesFrom = 0;  // requests up to this one may carry a language since changed

async function fetchMe(background = false, sessionOnly = false): Promise<void> {
    const asked = ++meAsked;
    const login = historyView();
    if (!sessionOnly) countsStale = false;
    try {
        const resp = await fetchWithDeadline(sessionOnly ? '/api/me?session=1' : '/api/me', { credentials: 'same-origin' });
        if (!resp.ok) throw new Error(`/api/me ${resp.status}`);
        const data: MeResponse = await resp.json();
        if (asked < meShown || login !== historyView()) return;
        meShown = asked;
        if (data.languages && asked <= languagesFrom) {
            data.languages.learning = state.learningLanguages;
            data.languages.active = state.activeLanguage;
        }
        const language = state.activeLanguage;
        const firstCounts = !state.dashboard;
        applyMeResponse(data);
        if (!background) return;
        if (routed) showNewCounts(state.activeLanguage !== language, firstCounts);
        else startRouting();
    } catch (err) {
        if (asked < meShown || login !== historyView()) return;
        if (background) {
            // The last numbers are known to be out of date: say so, don't show them.
            state.dashboard = null;
            countsStale = true; // an older reply may still land
            return;
        }
        meShown = asked;
        // Treat any failure as anonymous; we don't want to lock people out.
        applyMeResponse({ authenticated: false, user: null });
    }
}

// What a page says where counts belong but aren't there: it must not read as
// "you have none". Empty once they are in.
function missingCountsText(): string {
    if (!state.user || state.dashboard) return '';
    return recounting ? 'Loading…' : "Couldn't load this. Reload the page to try again.";
}

function applyMeResponse(data: MeResponse): void {
    const user = data.authenticated ? (data.user || null) : null;
    const switched = state.user && user && user.id !== state.user.id;
    if (user?.id !== state.user?.id) {
        if (state.user) forgetLearnerLists();
        forgetParseSessions();
    }
    learnerLogin = historyView();
    state.user = user;
    state.dashboard = data.dashboard || null;
    state.decks = data.dashboard?.decks || [];
    state.role = computeRole(state.user);
    if (typeof data.anon_max_chars === 'number' && data.anon_max_chars > 0) {
        state.anonMaxChars = data.anon_max_chars;
    }
    // Keep the landing char counter accurate once the real cap arrives.
    const landingEls = getLandingEls();
    if (landingEls) updateCharCount(landingEls);

    if (data.languages) {
        applyLanguagesResponse(data.languages);
    }

    const emailEl = document.getElementById('nav-user-email');
    if (emailEl) emailEl.textContent = state.user?.email || '';

    applyRoleVisibility();
    renderNavLanguageSelector();
    updateInspectLede();
    renderDashboard();
    // The old list was discarded. Reopen this view for the new account.
    if (switched) {
        // History's old-owner request was discarded; no request is loading now.
        if (currentRoute() === '/history') renderHistoryPage(true);
        else reopenLearnerView();
    }
}

function reopenLearnerView(): void {
    const route = currentRoute();
    // History owns its own freshness check. Reopening it here would duplicate
    // the request already made while the replacement identity was on its way.
    if (['/vocab', '/review', '/results', '/inspect'].includes(route) || DECK_DETAIL_RE.test(route)) renderRoute();
}

// ── Language settings ──────────────────────────────────────────────────────

function applyLanguagesResponse(langs: UserLanguagesResponse): void {
    const cleaned = (langs.learning || []).filter(l => (SUPPORTED_LANGUAGES as readonly string[]).includes(l));
    state.learningLanguages = cleaned.length > 0 ? cleaned : ['FI'];
    state.activeLanguage = state.learningLanguages.includes(langs.active) ? langs.active : state.learningLanguages[0];
    state.languageStats = langs.stats || {};
}

// Build the top-bar dropdown so it lists exactly the user's learning
// languages plus a trailing "Manage languages…" entry that routes to the
// dedicated page. The toggle button shows the current active language;
// clicking opens a custom listbox menu (we style it ourselves so it
// matches the rest of the app - native <select> popups can't be themed).
// Toggling *which* languages are studied happens on /languages.
function renderNavLanguageSelector(): void {
    const toggle = document.getElementById('nav-language-toggle');
    const current = document.getElementById('nav-language-current');
    const menu = document.getElementById('nav-language-menu');
    if (!toggle || !current || !menu) return;
    if (state.role === 'anon') {
        current.innerHTML = '';
        menu.innerHTML = '';
        delete menu.dataset.shows;
        closeNavLanguageMenu();
        return;
    }
    // Late counts end up here too: leave a menu in use alone if nothing changed.
    const shows = `${state.activeLanguage} ${state.learningLanguages}`;
    if (menu.dataset.shows === shows) return;
    menu.dataset.shows = shows;
    // Flag-only on the toggle. No tooltip here: the dropdown opens directly
    // below the trigger and would obscure (or push offscreen) any tooltip.
    const flag = languageFlag(state.activeLanguage);
    current.innerHTML = flag || escapeHtml(languageName(state.activeLanguage));

    const items = [...state.learningLanguages].sort((a, b) =>
        languageName(a).localeCompare(languageName(b))
    ).map(l => {
        const isActive = l === state.activeLanguage;
        const name = languageName(l);
        // Flag-only options. data-tooltip lives on the whole button so the
        // portal tooltip fires anywhere on the row, not just the flag.
        // aria-label keeps the option discoverable for screen readers.
        return `<li role="presentation">
            <button type="button" class="nav-lang-option nav-lang-option-flagonly" role="option" data-lang="${l}" aria-selected="${isActive ? 'true' : 'false'}" data-tooltip="${escapeAttr(name)}" aria-label="${escapeAttr(name)}">
                <span class="nav-lang-option-flag" aria-hidden="true">${languageFlag(l)}</span>
                ${isActive ? '<span class="nav-lang-option-check" aria-hidden="true">✓</span>' : ''}
            </button>
        </li>`;
    });
    items.push(`<li class="nav-lang-menu-divider" role="presentation" aria-hidden="true"></li>`);
    items.push(`<li role="presentation">
        <button type="button" class="nav-lang-option nav-lang-menu-manage" role="option" data-manage="1">More…</button>
    </li>`);
    menu.innerHTML = items.join('');
}

function isNavLanguageMenuOpen(): boolean {
    const menu = document.getElementById('nav-language-menu');
    return !!menu && !menu.classList.contains('hidden');
}

function openNavLanguageMenu(): void {
    const toggle = document.getElementById('nav-language-toggle');
    const menu = document.getElementById('nav-language-menu');
    if (!toggle || !menu) return;
    menu.classList.remove('hidden');
    toggle.setAttribute('aria-expanded', 'true');
    // Don't auto-focus an option here: focusin fires the portal tooltip, and
    // showing the active language's tooltip immediately on every menu open is
    // noisy. Mouse users hover to see it; keyboard users press ArrowDown
    // from the toggle (wired below) to step into the menu.
}

function closeNavLanguageMenu(): void {
    const toggle = document.getElementById('nav-language-toggle');
    const menu = document.getElementById('nav-language-menu');
    if (!toggle || !menu) return;
    menu.classList.add('hidden');
    toggle.setAttribute('aria-expanded', 'false');
}

// PATCH user settings. Caller passes whichever fields it wants to change;
// success applies the canonical server response (which dedups, reorders, and
// re-anchors the active language). Failure surfaces a toast and leaves state
// untouched. Returns true on success so callers can branch (e.g. don't navigate
// after a failed toggle).
async function patchUserLanguages(patch: { learning?: string[]; active?: string }): Promise<boolean> {
    languagesFrom = Infinity;
    try {
        const resp = await fetchWithDeadline('/api/me/languages', {
            method: 'PATCH',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(patch),
        });
        if (!resp.ok) {
            const msg = await resp.text();
            throw new Error(msg || 'Failed to update languages');
        }
        const data = await resp.json() as UserLanguagesResponse;
        applyLanguagesResponse(data);
        return true;
    } catch (err: any) {
        showToast(err?.message || 'Failed to update languages.', 'error');
        return false;
    } finally {
        languagesFrom = meAsked;
    }
}

// Switch the site's active language. Persists to the server, then refreshes
// derived views: nav selector, decks list, known words (per-language fetch),
// review queue, and Inspect's language-warning gate. Safe to call when the
// requested language is already active (no-op fast path).
async function setActiveLanguage(lang: string): Promise<void> {
    if (!state.learningLanguages.includes(lang) || state.activeLanguage === lang) {
        renderNavLanguageSelector();
        return;
    }
    const prev = state.activeLanguage;
    state.activeLanguage = lang;
    renderNavLanguageSelector();
    const ok = await patchUserLanguages({ active: lang });
    if (!ok) {
        state.activeLanguage = prev;
        renderNavLanguageSelector();
        return;
    }
    onActiveLanguageChanged();
}

// Re-render anything that depends on the active language. Called after a
// successful PATCH; consolidated so the inspect/dropdown/languages-page paths
// don't drift.
function onActiveLanguageChanged(): void {
    renderNavLanguageSelector();
    renderDashboard();
    if (currentRoute() === '/decks' || currentRoute() === '/decks/official') {
        renderDecksPage();
    }
    if (currentRoute() === '/vocab') {
        // Vocab page reads from state.activeLanguage for stats, hint, and the
        // POST/DELETE bodies - re-render and re-fetch the per-language list.
        renderVocabPage();
        void loadKnownWords();
    }
    if (currentRoute() === '/review') {
        // Old card is for whatever language was active before - re-fetch.
        state.currentReviewCard = null;
        renderReviewPage();
        void loadNextReviewCard(false);
    }
    if (currentRoute() === '/languages') {
        renderLanguagesPage();
    }
    refreshInspectFormForActiveLanguage();
}

function languageStatsLine(lang: string): string {
    const stats = state.languageStats[lang] || { decks: 0, known_words: 0 };
    return missingCountsText()
        || `${stats.decks} deck${stats.decks === 1 ? '' : 's'} · ${stats.known_words.toLocaleString()} known word${stats.known_words === 1 ? '' : 's'}`;
}

// Languages page: split rows into "Studying" (active set) and "Other"
// (inactive). Within each group, sort alphabetically by display name. The
// active section comes first so the language the user is focused on is
// always at the top; the divider makes it visually clear which set a
// language belongs to. The user can't drop their last language - its
// checkbox is disabled to prevent ending up in a zero-language state.
function renderLanguagesPage(): void {
    const list = document.getElementById('languages-list');
    if (!list) return;
    list.dataset.shows = String(state.learningLanguages);
    const learning = new Set(state.learningLanguages);
    const onlyOne = learning.size <= 1;
    const byName = (a: string, b: string) => languageName(a).localeCompare(languageName(b));
    const activeLangs = SUPPORTED_LANGUAGES.filter(l => learning.has(l)).sort(byName);
    const inactiveLangs = SUPPORTED_LANGUAGES.filter(l => !learning.has(l)).sort(byName);

    const renderRow = (lang: string): string => {
        const isLearning = learning.has(lang);
        const isActive = state.activeLanguage === lang;
        const activeBadge = isActive
            ? '<span class="language-row-active-badge">Active</span>'
            : '';
        const setActiveBtn = isLearning && !isActive
            ? `<button type="button" class="btn btn-link btn-sm" data-set-active="${lang}">Set active</button>`
            : '';
        // Button-driven add/remove instead of a native checkbox so the action
        // matches the rest of the site's button styling and so we can disable
        // (with a tooltip) the row that would leave the user with zero
        // languages.
        let toggleBtn: string;
        if (isLearning) {
            const disabledAttr = onlyOne ? ' disabled data-tooltip="At least one language is required"' : '';
            toggleBtn = `<button type="button" class="btn btn-outline btn-sm" data-toggle-learning="${lang}" data-studying="1"${disabledAttr}>Remove</button>`;
        } else {
            toggleBtn = `<button type="button" class="btn btn-primary btn-sm" data-toggle-learning="${lang}" data-studying="0">Add</button>`;
        }
        return `<div class="language-row${isActive ? ' is-active' : ''}">
            <div class="language-row-info">
                <span class="language-row-flag" aria-hidden="true">${languageFlag(lang)}</span>
                <div class="language-row-text">
                    <span class="language-row-name">${escapeHtml(languageName(lang))} ${activeBadge}</span>
                    <span class="language-row-sub" data-stats-lang="${lang}">${languageStatsLine(lang)}</span>
                </div>
            </div>
            <div class="language-row-actions">
                ${setActiveBtn}
                ${toggleBtn}
            </div>
        </div>`;
    };

    const sections: string[] = [];
    sections.push(`<h2 class="languages-section-heading">Studying</h2>`);
    sections.push(activeLangs.length === 0
        ? `<p class="empty-state">You're not studying any languages yet.</p>`
        : activeLangs.map(renderRow).join(''));
    if (inactiveLangs.length > 0) {
        sections.push(`<h2 class="languages-section-heading">Other languages</h2>`);
        sections.push(inactiveLangs.map(renderRow).join(''));
    }
    list.innerHTML = sections.join('');
}

async function toggleLearningLanguage(lang: string, studying: boolean): Promise<void> {
    const set = new Set(state.learningLanguages);
    if (studying) set.add(lang);
    else set.delete(lang);
    if (set.size === 0) {
        showToast('You must study at least one language.', 'error');
        renderLanguagesPage();
        return;
    }
    const next: string[] = SUPPORTED_LANGUAGES.filter(l => set.has(l));
    const nextActive = next.includes(state.activeLanguage) ? state.activeLanguage : next[0];
    const prev = { learning: state.learningLanguages.slice(), active: state.activeLanguage };
    state.learningLanguages = next;
    state.activeLanguage = nextActive;
    const ok = await patchUserLanguages({ learning: next, active: nextActive });
    if (!ok) {
        state.learningLanguages = prev.learning;
        state.activeLanguage = prev.active;
        renderLanguagesPage();
        renderNavLanguageSelector();
        return;
    }
    onActiveLanguageChanged();
    showToast(studying ? `Added ${languageName(lang)} to your languages.` : `Removed ${languageName(lang)} from your languages.`, 'success');
}

function initLanguagesPage(): void {
    const list = document.getElementById('languages-list');
    list?.addEventListener('click', (e) => {
        const target = (e.target as HTMLElement | null)?.closest('button');
        if (!target) return;
        const setActive = target.getAttribute('data-set-active');
        if (setActive) {
            void setActiveLanguage(setActive);
            return;
        }
        const toggle = target.getAttribute('data-toggle-learning');
        if (toggle) {
            // data-studying reflects the *current* state, so the new value
            // is the negation. Disabled buttons (the "last language" case)
            // don't fire clicks at all.
            const studyingNow = target.getAttribute('data-studying') === '1';
            void toggleLearningLanguage(toggle, !studyingNow);
        }
    });
}

function initNavLanguageSelector(): void {
    const toggle = document.getElementById('nav-language-toggle');
    const menu = document.getElementById('nav-language-menu');
    if (!toggle || !menu) return;

    toggle.addEventListener('click', (e) => {
        e.stopPropagation();
        if (isNavLanguageMenuOpen()) closeNavLanguageMenu();
        else openNavLanguageMenu();
    });

    menu.addEventListener('click', (e) => {
        const btn = (e.target as HTMLElement | null)?.closest<HTMLButtonElement>('.nav-lang-option');
        if (!btn) return;
        e.stopPropagation();
        if (btn.dataset.manage === '1') {
            closeNavLanguageMenu();
            navigate('/languages');
            return;
        }
        const lang = btn.dataset.lang;
        if (lang) {
            closeNavLanguageMenu();
            void setActiveLanguage(lang);
        }
    });

    // Arrow-key navigation between options inside the open menu. Wired to
    // the menu container (not each button) so re-renders don't need to
    // re-attach listeners.
    menu.addEventListener('keydown', (e) => {
        if (!isNavLanguageMenuOpen()) return;
        const options = Array.from(menu.querySelectorAll<HTMLButtonElement>('.nav-lang-option'));
        const idx = options.indexOf(document.activeElement as HTMLButtonElement);
        if (e.key === 'ArrowDown') {
            e.preventDefault();
            options[(idx + 1 + options.length) % options.length]?.focus();
        } else if (e.key === 'ArrowUp') {
            e.preventDefault();
            options[(idx - 1 + options.length) % options.length]?.focus();
        } else if (e.key === 'Escape') {
            e.preventDefault();
            closeNavLanguageMenu();
            (toggle as HTMLElement).focus();
        }
    });

    // Click-outside / Escape from the toggle close the menu.
    document.addEventListener('click', (e) => {
        if (!isNavLanguageMenuOpen()) return;
        const target = e.target as Node | null;
        const dropdown = toggle.closest('.nav-lang-dropdown');
        if (target && dropdown && !dropdown.contains(target)) {
            closeNavLanguageMenu();
        }
    });
    toggle.addEventListener('keydown', (e) => {
        if (e.key === 'Escape' && isNavLanguageMenuOpen()) {
            e.preventDefault();
            closeNavLanguageMenu();
            return;
        }
        if (e.key === 'ArrowDown' || e.key === 'Enter' || e.key === ' ') {
            e.preventDefault();
            if (!isNavLanguageMenuOpen()) openNavLanguageMenu();
            if (e.key === 'ArrowDown') {
                // Step from the toggle into the menu's first option. Active
                // option (if present) is preferred so keyboard users land on
                // a useful default.
                const active = menu.querySelector<HTMLButtonElement>('.nav-lang-option[aria-selected="true"]')
                    || menu.querySelector<HTMLButtonElement>('.nav-lang-option');
                active?.focus();
            }
        }
    });
}

// Only the readable change marker is ours to clear. The server revoked
// the HttpOnly token and must never overwrite a later sign-in's cookies.
function clearLoginMarker(login: string): void {
    if (login && historyView() === login) {
        document.cookie = 'history_view=; Max-Age=0; Path=/; SameSite=Lax' + (location.protocol === 'https:' ? '; Secure' : '');
    }
}

async function handleSignout(): Promise<void> {
    const session = learnerSession;
    const login = learnerLogin;
    if (!sameLearner(session)) return;
    try {
        const response = await fetchWithDeadline('/api/auth/logout', {
            method: 'POST', credentials: 'same-origin', headers: { 'X-Session-View': login || 'none' },
        });
        if (!response.ok) throw new Error();
    } catch {
        if (sameLearner(session) && learnerLogin === login) showToast('Could not confirm sign-out. Reload and try again.', 'error');
        return;
    }
    // A recount can confirm another login without changing the learner ID.
    if (!sameLearner(session) || learnerLogin !== login) return;
    clearLoginMarker(login);
    resetClientSessionState();
    showToast('Signed out', 'info');
    navigate('/');
}

// A login can change while a request is in flight, even back to the same
// account. A reply belongs to the login that started it.
let learnerSession = 0;
let learnerLogin = '';

function sameLearner(session: number): boolean {
    return learnerSession === session && learnerLogin === historyView();
}

function forgetLearnerLists(): void {
    forgetCatalogFit();
    ++learnerSession;
    state.decks = [];
    state.knownWords = [];
    knownWordsLang = '';
    nextWordRemoval = 0;
    showKnownWords();
    renderKnownWordsUnresolved([]);
    document.querySelector<HTMLFormElement>('#known-words-form')?.reset();
    closeAnkiImportModal();
    activeDialog?.cancel();
    for (const id of ['vocab-file-status', 'vocab-anki-status', 'decks-list', 'dashboard-decks-list', 'official-decks-list']) {
        document.getElementById(id)?.replaceChildren();
    }
    state.officialDecks = [];
    state.officialDecksLoaded = false;
    state.languageStats = {};
    lastDeck = null;
    state.currentDeckID = null;
    state.currentDeckCreatedAt = '';
    state.formIndex.clear();
    state.currentResults = null;
    state.currentTextPreview = '';
    state.currentSourceText = '';
    state.currentReadText = '';
    state.currentContext = 'inspect';
    state.currentParserMode = 'basic';
    state.currentLemmaStates.clear();
    state.pendingLemmaStates.clear();
    state.ambiguityBySurface.clear();
    state.ambiguityExpanded.clear();
    state.selectedSenses.clear();
    state.ambiguityKnownPending.clear();
    state.resultsEpub = null;
    state.epubChapterCache.clear();
    state.activeChapterIdx = null;
    closeCorrectionModal();
    closeReadPopover();
    clearPendingDeck();
    clearLastParse();
    clearResultsDom();
    renderChapterNav();
    renderResultsSaveState();
    renderResultsExport(null, 'inspect');
    for (const id of ['inspect-form', 'parse-form', 'landing-form', 'results-save-form']) {
        document.querySelector<HTMLFormElement>(`#${id}`)?.reset();
    }
    ++newestCardRequest;
    state.currentReviewCard = null;
    state.reviewDeckFilter = '';
    cardAhead = answeredCard = null;
    nextCardAt = -Infinity;
    renderReviewPage();
}

// Clears all signed-in client state and flips the UI back to the anonymous
// role. Shared by sign-out and account deletion - the server has already
// invalidated (or deleted) the session by the time this runs.
function resetClientSessionState(): void {
    meShown = ++meAsked; // a recount still on its way must not sign them back in
    state.user = null;
    state.dashboard = null;
    state.decks = [];
    forgetLearnerLists();
    learnerLogin = historyView(); // New anonymous requests belong to the cleared login.
    state.decksTab = 'mine';
    state.role = 'anon';
    state.learningLanguages = ['FI', 'ET'];
    state.activeLanguage = 'FI';
    forgetParseSessions();
    applyRoleVisibility();
}

// Account deletion (Languages page → Account section). DELETE /api/me
// cascades all user data server-side and clears the session cookie; the
// confirmation dialog mirrors the vocab delete-all pattern (the strongest
// destructive-confirm precedent in the app).
async function handleDeleteAccount(): Promise<void> {
    const owner = state.user?.id;
    const session = learnerSession;
    const login = learnerLogin;
    if (!owner || !sameLearner(session)) return;
    const email = state.user?.email;
    const confirmed = await showConfirm({
        title:        'Delete your account?',
        message:      `This permanently deletes ${email ? `the account ${email}` : 'your account'} and everything in it - all decks, review history, parse history, parser feedback, and known and ignored words. This cannot be undone.`,
        confirmLabel: 'Delete my account',
        danger:       true,
    });
    if (!confirmed || !sameLearner(session) || learnerLogin !== login || state.user?.id !== owner) return;

    const button = document.getElementById('account-delete') as HTMLButtonElement | null;
    if (button) button.disabled = true;
    try {
        const resp = await fetchWithDeadline('/api/me', {
            method: 'DELETE',
            credentials: 'same-origin',
            headers: { 'X-Learner-ID': String(owner), 'X-Session-View': login || 'none' },
        });
        if (!resp.ok) throw new Error(await resp.text() || 'Failed to delete account');
        const receipt = await resp.json();
        if (!((resp.status === 200 && receipt?.status === 'deleted')
            || (resp.status === 202 && receipt?.status === 'deleting'))) {
            throw new Error('Account deletion was not confirmed. Reload to check your sign-in.');
        }
        // Older servers may clear history_view themselves. Accept that clearance,
        // including checkLogin having already signed out, but never reset a
        // replacement login or its private views on this old request's receipt.
        const currentLogin = historyView();
        if (learnerLogin !== login && learnerLogin !== '') return;
        if (currentLogin !== login && currentLogin !== '') return;
        if (learnerSession === session && state.user?.id === owner) {
            clearLoginMarker(login);
            resetClientSessionState();
        } else if (state.user || currentLogin) {
            return;
        }
        if (resp.status === 202) {
            showToast('You are signed out. Account cleanup is incomplete. Contact support if you need help.', 'error');
        } else {
            showToast('Your account and data have been deleted.', 'info');
        }
        navigate('/');
    } catch (err: any) {
        if (sameLearner(session) && learnerLogin === login && state.user?.id === owner) {
            showToast(err.message || 'Failed to delete account.', 'error');
        }
    } finally {
        if (button) button.disabled = false;
    }
}

function clearResultsDom(): void {
    hidePortalTooltip();
    portalTip?.replaceChildren();
    const tbody = document.getElementById('word-table-body');
    if (tbody) tbody.innerHTML = '';
    const setText = (id: string, text: string) => {
        const el = document.getElementById(id);
        if (el) el.textContent = text;
    };
    setText('results-title', '');
    setText('results-duration', '');
    setText('results-stats', '');
    setText('results-parser', '');
    setText('results-created', '');
    setText('deck-comprehension', '');
    for (const id of ['read-text', 'read-popover-body', 'coverage-reveal']) {
        document.getElementById(id)?.replaceChildren();
    }
    clearReadingPage();
    document.getElementById('deck-comprehension')?.classList.add('hidden');
    const inspectInput  = document.getElementById('inspect-text') as HTMLTextAreaElement | null;
    const workbenchText = document.getElementById('parse-text')   as HTMLTextAreaElement | null;
    if (inspectInput)  inspectInput.value = '';
    if (workbenchText) workbenchText.value = '';
}

// ── Hash router ────────────────────────────────────────────────────────────

const ROUTE_TO_PAGE: Record<string, string> = {
    '/':                 'landing-page',
    '/about':            'about-page',
    '/signin':           'signin-page',
    '/dashboard':        'dashboard-page',
    '/inspect':          'inspect-page',
    '/history':          'history-page',
    '/decks':            'decks-page',
    '/decks/official':   'decks-page',
    '/languages':        'languages-page',
    '/vocab':            'vocab-page',
    '/review':           'review-page',
    '/admin/workbench':  'admin-workbench-page',
    '/admin/feedback':   'admin-feedback-page',
    '/admin/users':      'admin-users-page',
    '/results':          'results-page',
};

// /decks → My Decks (default), /decks/official → Official Decks.
// Mapping is centralised so the hash router and the tab buttons agree.
function tabForDecksRoute(route: string): DecksTab {
    return route === '/decks/official' ? 'official' : 'mine';
}
function routeForDecksTab(tab: DecksTab): string {
    return tab === 'official' ? '/decks/official' : '/decks';
}

function currentRoute(): string {
    const hash = window.location.hash || '#/';
    return hash.startsWith('#') ? hash.slice(1) : hash;
}

function navigate(route: string): void {
    const target = route.startsWith('/') ? route : `/${route}`;
    if (currentRoute() === target) {
        renderRoute();
        return;
    }
    window.location.hash = `#${target}`;
}

function showPage(id: string): void {
    document.querySelectorAll('.page').forEach(p => p.classList.remove('active'));
    const el = document.getElementById(id);
    if (el) el.classList.add('active');
    window.scrollTo({ top: 0, behavior: 'instant' as ScrollBehavior });
}

function setActiveNavLink(route: string): void {
    document.querySelectorAll<HTMLElement>('[data-route]').forEach(el => {
        el.classList.toggle('active', el.dataset.route === route);
    });
}

const DECK_DETAIL_RE = /^\/decks\/(\d+)$/;

function isRouteAllowed(route: string): { allowed: boolean; redirect?: string } {
    const role = state.role;

    // Admin-only routes
    if (route.startsWith('/admin/')) {
        if (role === 'admin') return { allowed: true };
        if (role === 'anon')  return { allowed: false, redirect: '/signin' };
        return { allowed: false, redirect: '/dashboard' };
    }

    // Authenticated-only routes. /results is intentionally NOT here: anonymous
    // visitors reach it via the landing demo parse. Its signed-in-only chrome
    // (save-as-deck, known/ignore, feedback) is gated by data-role-show, and
    // deck detail (/decks/:id) below still requires sign-in.
    const userOnly = ['/dashboard', '/inspect', '/history', '/decks', '/decks/official', '/languages', '/vocab', '/review'];
    const isDeckDetail = DECK_DETAIL_RE.test(route);
    if (userOnly.includes(route) || isDeckDetail) {
        if (role === 'anon') return { allowed: false, redirect: '/signin' };
        return { allowed: true };
    }

    // Anonymous-only: signed-in users hitting / or /signin land on dashboard
    if ((route === '/' || route === '/signin') && (role === 'user' || role === 'admin')) {
        return { allowed: false, redirect: '/dashboard' };
    }

    return { allowed: true };
}

// Draws the first page once either /api/me reply has said who the user is.
let routed = false;
function startRouting(): void {
    if (routed) return;
    routed = true;
    renderRoute();
    window.addEventListener('hashchange', renderRoute);
}

function renderRoute(): void {
    // The counts never came: ask again now that the learner is moving on.
    if (!recounting && missingCountsText()) void refreshDashboardSoon();
    recountIfShown();
    let route = currentRoute();
    const deckMatch = route.match(DECK_DETAIL_RE);
    if (!deckMatch && !ROUTE_TO_PAGE[route]) route = '/';

    const guard = isRouteAllowed(route);
    if (!guard.allowed && guard.redirect) {
        window.location.hash = `#${guard.redirect}`;
        return;
    }

    if (deckMatch) {
        // Deck detail reuses the results page. Load first: that clears the last
        // deck's rows, which showPage would otherwise lay out just to drop them.
        void loadDeckDetail(Number(deckMatch[1]));
        showPage('results-page');
        setActiveNavLink('/decks');
        closeMobileNav();
        return;
    }

    showPage(ROUTE_TO_PAGE[route]);
    setActiveNavLink(route);
    closeMobileNav();

    // Per-page hooks
    if (route === '/dashboard') renderDashboard();
    if (route === '/inspect') renderInspectColdStart();
    if (route === '/history') {
        void loadParseSessions();
    }
    if (route === '/decks' || route === '/decks/official') {
        // Tab state is derived from the route so refreshing the page or
        // sharing a link keeps the same tab open. Both routes share the
        // same page; only the active tab differs.
        state.decksTab = tabForDecksRoute(route);
        // Highlight the /decks nav link for the Official subroute too.
        setActiveNavLink('/decks');
        renderDecksPage();
        if (state.decksTab === 'official' && !state.officialDecksLoaded) {
            void (async () => {
                await loadOfficialDecks();
                if (state.decksTab === 'official') renderDecksPage();
            })();
        }
    }
    if (route === '/languages') {
        renderLanguagesPage();
    }
    if (route === '/vocab') {
        renderVocabPage();
        void loadKnownWords();
    }
    if (route === '/review') {
        renderReviewPage();
        void loadNextReviewCard(false);
    }
    if (route === '/admin/feedback') {
        renderAdminFeedbackPage();
        void loadAdminFeedback();
        renderAdminIssuesPage();
        void loadAdminIssues();
    }
    if (route === '/admin/users') {
        void loadAdminUsers();
    }
    if (route === '/results' && !state.currentResults) {
        // Hard refresh / direct navigation: re-hydrate from sessionStorage so
        // the user doesn't land on an empty page. If nothing is cached, send
        // them back to /inspect rather than leaving the shell empty.
        void (async () => {
            const session = learnerSession;
            if (!await restoreLastParse() && sameLearner(session) && currentRoute() === '/results' && !state.currentResults) {
                // Anonymous visitors can't reach /inspect (sign-in gated); send
                // them back to the landing parse form instead.
                window.location.hash = state.role === 'anon' ? '#/' : '#/inspect';
            }
        })();
    }
}

// ── Mobile nav ─────────────────────────────────────────────────────────────

function initMobileNav(): void {
    const hamburger = document.getElementById('nav-hamburger');
    const overlay   = document.getElementById('nav-mobile-overlay');
    if (!hamburger || !overlay) return;

    hamburger.addEventListener('click', () => {
        const isOpen = !overlay.classList.contains('hidden');
        overlay.classList.toggle('hidden', isOpen);
        hamburger.classList.toggle('open', !isOpen);
        document.body.classList.toggle('nav-open', !isOpen);
    });

    overlay.addEventListener('click', e => {
        if (e.target === overlay) closeMobileNav();
    });

    overlay.querySelectorAll('.nav-mobile-link').forEach(link => {
        link.addEventListener('click', closeMobileNav);
    });
}

function closeMobileNav(): void {
    const hamburger = document.getElementById('nav-hamburger');
    const overlay   = document.getElementById('nav-mobile-overlay');
    overlay?.classList.add('hidden');
    hamburger?.classList.remove('open');
    document.body.classList.remove('nav-open');
}

// ── Sign-in flow ───────────────────────────────────────────────────────────

type SigninMode = 'login' | 'register';
let signinMode: SigninMode = 'login';
let signingIn = false; // it opens the next page itself, once it knows who signed in

function setSigninMode(mode: SigninMode): void {
    signinMode = mode;
    const heading  = document.getElementById('signin-heading');
    const lede     = document.getElementById('signin-lede');
    const submit   = document.getElementById('signin-submit') as HTMLButtonElement | null;
    const password = document.getElementById('signin-password') as HTMLInputElement | null;
    const errorEl  = document.getElementById('signin-error');
    document.querySelectorAll<HTMLElement>('.signin-tab').forEach(tab => {
        const isActive = tab.dataset.mode === mode;
        tab.classList.toggle('active', isActive);
        tab.setAttribute('aria-selected', isActive ? 'true' : 'false');
    });
    if (mode === 'register') {
        if (heading)  heading.textContent  = 'Create account';
        if (lede)     lede.textContent     = 'An account lets you save decks, upload whole EPUBs and books, track the words you already know, and review with spaced repetition. Pick an email and a password (8+ characters).';
        if (submit)   submit.textContent   = 'Create account';
        if (password) password.autocomplete = 'new-password';
    } else {
        if (heading)  heading.textContent  = 'Sign in';
        if (lede)     lede.textContent     = 'Welcome back. Enter your email and password.';
        if (submit)   submit.textContent   = 'Sign in';
        if (password) password.autocomplete = 'current-password';
    }
    if (errorEl) errorEl.classList.add('hidden');
}

function initSigninForm(): void {
    const form = document.getElementById('signin-form') as HTMLFormElement | null;
    if (!form) return;

    document.querySelectorAll<HTMLElement>('.signin-tab').forEach(tab => {
        tab.addEventListener('click', () => {
            const mode = tab.dataset.mode as SigninMode | undefined;
            if (mode) setSigninMode(mode);
        });
    });
    setSigninMode('login');

    form.addEventListener('submit', async (e) => {
        e.preventDefault();
        const emailEl    = document.getElementById('signin-email')    as HTMLInputElement;
        const passwordEl = document.getElementById('signin-password') as HTMLInputElement;
        const errorEl    = document.getElementById('signin-error')!;
        const submitBtn  = document.getElementById('signin-submit')   as HTMLButtonElement;

        const email = emailEl.value.trim();
        const password = passwordEl.value;
        if (!email) {
            errorEl.textContent = 'Please enter your email.';
            errorEl.classList.remove('hidden');
            return;
        }
        if (password.length < 8) {
            errorEl.textContent = 'Password must be at least 8 characters.';
            errorEl.classList.remove('hidden');
            return;
        }

        errorEl.classList.add('hidden');
        submitBtn.disabled = true;
        const origLabel = submitBtn.textContent || '';
        submitBtn.textContent = signinMode === 'register' ? 'Creating account…' : 'Signing in…';

        signingIn = true;
        try {
            const endpoint = signinMode === 'register' ? '/api/auth/register' : '/api/auth/login';
            const resp = await fetchWithDeadline(endpoint, {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                credentials: 'same-origin',
                body: JSON.stringify({ email, password }),
            });

            if (!resp.ok) {
                const msg = (await resp.text()).trim();
                throw new Error(msg || (signinMode === 'register' ? 'Sign-up failed' : 'Sign-in failed'));
            }

            const data: LoginResponse = await resp.json();
            if (!data.authenticated || !data.user) {
                throw new Error('Sign-in failed');
            }

            // Who it is comes first; the counts follow, as when the app opens.
            const signedOutRecount = recounting;
            const session = fetchMe(false, true);
            const counts = refreshDashboardSoon();
            await session;
            // If that reply was lost, the counts name the user too, unless they were asked for before signing in.
            if (!state.user) await (signedOutRecount ? fetchMe() : counts);
            showToast(signinMode === 'register' ? `Welcome, ${data.user.email}` : `Welcome back, ${data.user.email}`, 'success');
            // Carry-forward (USER_FLOWS "Carry-forward of anonymous parses"):
            // if the visitor had a parse open before signing in, return them to
            // it with learner enrichments now applied - not the dashboard.
            await landAfterAuth();
        } catch (err: any) {
            errorEl.textContent = err.message || 'Sign-in failed';
            errorEl.classList.remove('hidden');
        } finally {
            signingIn = false;
            submitBtn.disabled = false;
            submitBtn.textContent = origLabel;
        }
    });
}

// ── Dashboard ──────────────────────────────────────────────────────────────

function renderDashboard(): void {
    const greeting = document.getElementById('dashboard-greeting-suffix');
    if (greeting) {
        greeting.textContent = state.user ? `, ${state.user.email.split('@')[0]}` : '';
    }

    const setStat = (id: string, value: number | undefined): void => {
        const el = document.getElementById(id);
        if (!el) return;
        el.textContent = value === undefined ? '-' : value.toLocaleString();
    };

    setStat('stat-known',           state.dashboard?.known_count);
    setStat('stat-due',             state.dashboard?.due_count);
    setStat('stat-new-capacity',    state.dashboard?.new_capacity_today);
    setStat('stat-cards-in-review', state.dashboard?.cards_in_review);
    setStat('stat-reviews-today',   state.dashboard?.reviews_today);

    renderReviewActivityChart(state.dashboard?.review_activity || []);

    // Cold start: learners with no decks at all get the embedded-text catalog
    // (USER_FLOWS §4). Returning learners with decks don't need it on the
    // dashboard - Inspect still offers it.
    const missing = missingCountsText();
    const noDecks = !missing && (state.dashboard?.decks || []).length === 0;
    renderCatalogSection('dashboard-cold-start', 'dashboard-catalog', noDecks);

    const decksList = document.getElementById('dashboard-decks-list');
    if (!decksList) return;
    if (missing) {
        decksList.innerHTML = `<p class="empty-state">${missing}</p>`;
        return;
    }

    const allDecks = state.dashboard?.decks || [];
    const decks = allDecks.filter(d => d.lang === state.activeLanguage);
    if (decks.length === 0) {
        const langLabel = languageName(state.activeLanguage);
        const hint = allDecks.length === 0
            ? `No decks yet - paste some text under <a href="#/inspect">Parse</a>, or add a <a href="#/decks/official">Top 1000 starter deck</a>.`
            : `No ${escapeHtml(langLabel)} decks yet. Switch the language in the top bar to see your other decks, or <a href="#/inspect">parse a ${escapeHtml(langLabel)} text</a>.`;
        decksList.innerHTML = `<p class="empty-state">${hint}</p>`;
        return;
    }

    setDeckList(decksList, decks.map(d => {
        const langName = d.lang === 'FI' ? 'Finnish' : d.lang === 'ET' ? 'Estonian' : escapeHtml(d.lang);
        const knownPct = d.unique > 0 ? Math.round((d.known / d.unique) * 100) : 0;
        const comprehensionPart = typeof d.comprehension_pct === 'number'
            ? ` · ${d.comprehension_pct}% comprehension`
            : '';
        return `<a href="#/decks" class="deck-card">
            <h4>${escapeHtml(d.title)}</h4>
            <p class="deck-meta">${langName} · ${d.known}/${d.unique} known (${knownPct}%) · ${d.due} due${comprehensionPart}</p>
        </a>`;
    }).join(''));
}

// A recount often arrives just after a deck list is opened. If only its numbers
// changed, keep the links and buttons: a click or the focus may be on one.
function setDeckList(list: HTMLElement, html: string): void {
    const next = document.createElement('div');
    next.innerHTML = html;
    const numbers = next.querySelectorAll('.deck-meta, .deck-list-meta');
    list.querySelectorAll('.deck-meta, .deck-list-meta').forEach((el, i) => {
        el.textContent = numbers[i]?.textContent ?? '';
    });
    if (list.innerHTML !== next.innerHTML) list.innerHTML = html;
}

// ── Embedded Text catalog (cold start) ─────────────────────────────────────

const GENRE_LABEL: Record<string, string> = {
    story: 'Story', article: 'Article', poem: 'Poem',
};
const DIFFICULTY_LABEL: Record<string, string> = {
    'easy': 'Easy', 'easy-medium': 'Easy\u2013Medium', 'medium': 'Medium',
    'medium-hard': 'Medium\u2013Hard', 'hard': 'Hard',
};

// renderCatalogSection toggles a cold-start section on/off and paints the
// catalog grid inside it. It lazy-loads /api/catalog on first show. Both the
// dashboard and Inspect empty states call this with their own container ids.
function renderCatalogSection(sectionId: string, gridId: string, show: boolean): void {
    const section = document.getElementById(sectionId);
    if (!section) return;
    section.classList.toggle('hidden', !show);
    if (!show) return;

    const grid = document.getElementById(gridId);
    if (grid && !state.catalog) {
        grid.innerHTML = '<p class="empty-state">Loading texts…</p>';
    }
    void loadCatalog().then(() => paintCatalogGrid(gridId));
}

// loadCatalog fetches the metadata + per-learner coverage once and caches it.
// Concurrent callers share one in-flight fetch (tracked in catalogPromise) so
// a second render doesn't resolve early and paint before the data arrives.
let catalogPromise: Promise<void> | null = null;
let catalogVersion = 0;
function forgetCatalogFit(): void {
    ++catalogVersion;
    catalogPromise = null;
    state.catalog = null;
}
async function loadCatalog(): Promise<void> {
    if (state.catalog) return;
    if (catalogPromise) return catalogPromise;
    const version = catalogVersion;
    catalogPromise = (async () => {
        try {
            const resp = await fetchWithDeadline('/api/catalog', { credentials: 'same-origin' });
            if (!resp.ok) return;
            const catalog = await resp.json() as CatalogResponse;
            if (version === catalogVersion) state.catalog = catalog;
        } catch {
            // Leave state.catalog null; paintCatalogGrid renders an error line.
        } finally {
            // Allow a retry on the next render if the fetch failed.
            if (version === catalogVersion && !state.catalog) catalogPromise = null;
        }
    })();
    return catalogPromise;
}

function paintCatalogGrid(gridId: string): void {
    const grid = document.getElementById(gridId);
    if (!grid) return;
    if (!state.catalog) {
        grid.innerHTML = '<p class="empty-state">Couldn\'t load the text catalog. <a href="#/inspect">Paste your own text</a> instead.</p>';
        return;
    }

    // Show texts for the active language first; if none, fall back to all.
    const active = state.activeLanguage.toLowerCase();
    let entries = state.catalog.entries.filter(e => e.language === active);
    if (entries.length === 0) entries = state.catalog.entries;
    if (entries.length === 0) {
        grid.innerHTML = '<p class="empty-state">No curated texts yet.</p>';
        return;
    }

    const hasKnown = !!state.catalog.has_known_words[state.activeLanguage];
    grid.innerHTML = entries.map(e => renderCatalogCard(e, hasKnown)).join('');

    grid.querySelectorAll<HTMLButtonElement>('[data-catalog-id]').forEach(btn => {
        const entry = entries.find(e => e.id === btn.dataset.catalogId);
        if (!entry) return;
        // A Known save can invalidate fit data while this card is still shown.
        const { id, language, attribution, source_url, license } = entry;
        btn.addEventListener('click', () => {
            void pickCatalogText({ id, language, attribution, source_url, license });
        });
    });
}

type ReadingCredit = Pick<CatalogEntry, 'attribution' | 'source_url' | 'license'>;

function readingCredit(entry: ReadingCredit): string {
    const source = entry.source_url?.startsWith('https://')
        ? ` <a href="${escapeAttr(entry.source_url)}" target="_blank" rel="noopener noreferrer">Source</a>` : '';
    const license = entry.license?.includes('CC BY-SA 4.0')
        ? ' · <a href="https://creativecommons.org/licenses/by-sa/4.0/" target="_blank" rel="noopener noreferrer">CC BY-SA 4.0</a>'
        : entry.license ? ' · ' + escapeHtml(entry.license) : '';
    return escapeHtml(entry.attribution || '') + source + license;
}

function renderCatalogCard(e: CatalogEntry, hasKnownForLang: boolean): string {
    const genre = GENRE_LABEL[e.genre] || escapeHtml(e.genre);
    const difficulty = DIFFICULTY_LABEL[e.difficulty] || escapeHtml(e.difficulty);
    const author = e.author ? ` · ${escapeHtml(e.author)}` : '';
    // Personalized Text Fit overlay when we have coverage; otherwise prompt
    // import (only meaningful if the learner truly has no known words).
    let fit: string;
    if (e.coverage) {
        fit = `<span class="catalog-fit">≈${e.coverage.known_pct}% words you know</span>`;
    } else if (!hasKnownForLang) {
        fit = `<a class="catalog-fit catalog-fit-prompt" href="#/vocab">Import known words for a fit estimate</a>`;
    } else {
        fit = '';
    }
    return `<div class="catalog-card">
        <div class="catalog-card-head">
            <span class="catalog-tag catalog-tag-genre">${genre}</span>
            <span class="catalog-tag catalog-tag-difficulty catalog-diff-${escapeHtml(e.difficulty)}">${difficulty}${e.difficulty_review === 'approved' ? '' : ' (estimated)'}</span>
        </div>
        <h4 class="catalog-title">${escapeHtml(e.title)}</h4>
        <p class="catalog-meta">${escapeHtml(String(e.word_count))} words${author}</p>
        ${fit}
        <button type="button" class="btn btn-primary btn-sm catalog-load" data-catalog-id="${escapeHtml(e.id)}">Read this text</button>
        <p class="catalog-attribution">${readingCredit(e)}</p>
    </div>`;
}

// pickCatalogText lazy-loads the full text and opens it "like a book": it drops
// the text into the Inspect textarea (so re-parse/edit still works via the
// Words/Inspect path), then parses immediately and lands on the Read tab - zero
// intermediate clicks. The owner hit a dead end here before: the text stopped at
// the textarea and there was no obvious next step (USER_FLOWS §"catalog").
async function pickCatalogText(meta: Pick<CatalogEntry, 'id' | 'language'> & ReadingCredit): Promise<void> {
    const id = meta.id;
    if (!id) return;
    const session = learnerSession;
    try {
        const resp = await fetchWithDeadline(`/api/catalog/${encodeURIComponent(id)}/text`, { credentials: 'same-origin' });
        if (!resp.ok) {
            showToast('Could not load that text. Please try another.', 'error');
            return;
        }
        const data = await resp.json() as { language: string; text: string };
        if (!sameLearner(session)) return;
        const lang = (data.language || meta.language || 'fi').toUpperCase();
        if (lang !== state.activeLanguage && state.learningLanguages.includes(lang)) {
            await setActiveLanguage(lang);
        }
        if (!sameLearner(session)) return;
        navigate('/inspect');
        // Populate after navigation so the inspect page exists in the DOM. The
        // text stays in the textarea state so the learner can edit and re-parse
        // from Inspect afterwards.
        const els = getInspectEls();
        const ta = els?.text ?? null;
        if (els && ta) {
            // Reset the live upload/submit handlers' state and the file input.
            ta.form?.reset();
            ta.value = data.text;
            trustedTextLanguages.set(ta, { text: data.text, lang, credit: meta });
            ta.dispatchEvent(new Event('input', { bubbles: true }));
            // Open the text like a book: parse now and land on the Read tab
            // (forced below), instead of leaving the learner at the textarea.
            await runParse(els, 'custom', 'inspect', 'inspect-submit');
            if (state.currentResults) switchResultsTab('read');
        }
    } catch {
        showToast('Could not load that text. Please try another.', 'error');
    }
}

// renderInspectColdStart shows the catalog picker on the Inspect page while
// the textarea is empty (an empty-state cold-start affordance). Once the
// learner has pasted or loaded text, it hides so it doesn't crowd the parse
// action. Called on entering /inspect; the textarea's input handler hides it
// as soon as content appears.
function renderInspectColdStart(): void {
    const ta = document.getElementById('inspect-text') as HTMLTextAreaElement | null;
    const empty = !ta || ta.value.trim() === '';
    renderCatalogSection('inspect-catalog-section', 'inspect-catalog', empty);
}

// Renders the trailing-14-day review activity as plain CSS bars. Hidden until
// the user has answered at least one review in the window - an all-zero chart
// on a fresh account reads as "something is broken", not "get started".
function renderReviewActivityChart(days: { day: string; count: number }[]): void {
    const section = document.getElementById('dashboard-activity');
    const chart = document.getElementById('dashboard-activity-chart');
    if (!section || !chart) return;
    const max = days.reduce((m, d) => Math.max(m, d.count), 0);
    if (max === 0) {
        section.classList.add('hidden');
        chart.innerHTML = '';
        return;
    }
    chart.innerHTML = days.map(d => {
        const heightPct = Math.max(4, Math.round((d.count / max) * 100));
        const date = new Date(`${d.day}T00:00:00Z`);
        const label = Number.isNaN(date.getTime())
            ? d.day
            : date.toLocaleDateString(undefined, { month: 'short', day: 'numeric', timeZone: 'UTC' });
        return `<div class="activity-bar-slot" data-tooltip="${escapeHtml(label)}: ${d.count}">
            <div class="activity-bar" style="height: ${heightPct}%"></div>
            <span class="activity-count">${d.count > 0 ? d.count : ''}</span>
        </div>`;
    }).join('');
    section.classList.remove('hidden');
}

// Word marks and review answers change the counts, but the pages they are made on
// show none. The recount waits until a page that does is opened.
let countsStale = false;
function countsChanged(): void {
    forgetCatalogFit();
    countsStale = true;
    recountIfShown(); // the learner may have moved on while the click was saved
}

function recountIfShown(): void {
    const shown = ['/dashboard', '/decks', '/vocab', '/languages'].includes(currentRoute());
    if (countsStale && shown) void refreshDashboardSoon();
}

// The recount takes seconds on large accounts, so no page waits for it. One runs
// at a time; changes made meanwhile share the next one.
let recounting = false;
let recountAgain = false;
async function refreshDashboardSoon(): Promise<void> {
    recountAgain = true;
    if (recounting) return;
    recounting = true;
    try {
        do {
            recountAgain = false;
            await fetchMe(true);
        } while (recountAgain && state.role !== 'anon');
    } finally {
        recounting = false;
    }
    if (missingCountsText()) {
        renderDashboard();
        showNewCounts(false, false);
    }
}

// Call once the server has saved a change and state holds what is known of it.
// The page shows that now and the recount follows. Replies asked for before now
// don't have the change, so they are dropped.
function showSavedChange(): void {
    meShown = meAsked + 1;
    void refreshDashboardSoon();
    renderDashboard();
    showNewCounts(false, true);
}

// Redraws what the open page shows of the counts, and nothing the learner may be
// using. The review deck filter gets its decks from the first counts only.
function showNewCounts(languageChanged: boolean, firstCounts: boolean): void {
    if (state.role === 'anon') { // the session ended: no more marking
        refreshResultsViews();
        if (state.currentResults) redrawReadPopover(state.currentResults);
    }
    const route = currentRoute();
    if (!isRouteAllowed(route).allowed) {
        if (!signingIn) renderRoute(); // the session ended
    } else if (languageChanged) {
        onActiveLanguageChanged(); // switched in another tab
    } else if (route === '/decks') {
        renderDecksPage();
    } else if (route === '/vocab') {
        renderVocabPage();
    } else if (route === '/languages') {
        const list = document.getElementById('languages-list');
        if (list?.dataset.shows !== String(state.learningLanguages)) renderLanguagesPage(); // changed in another tab
        else list.querySelectorAll<HTMLElement>('[data-stats-lang]').forEach(el => {
            el.textContent = languageStatsLine(el.dataset.statsLang || '');
        });
    } else if (route === '/review' && firstCounts) {
        renderReviewDeckFilter();
    }
}

// Results appear within milliseconds of a click, so without a pause the second
// half of a double click would undo a mark or answer the next card.
const STRAY_CLICK_MS = 400;

function formatHistoryDate(value: string): string {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return value;
    return date.toLocaleString(undefined, {
        year:   'numeric',
        month:  'short',
        day:    'numeric',
        hour:   '2-digit',
        minute: '2-digit',
    });
}

function renderHistoryPage(failed = false): void {
    const list = document.getElementById('history-list');
    const empty = document.getElementById('history-empty');
    const deleteAll = document.getElementById('history-delete-all') as HTMLButtonElement | null;
    if (!list || !empty) return;

    if (!state.parseSessionsLoaded) {
        empty.classList.add('hidden');
        list.innerHTML = failed
            ? '<p class="empty-state">Could not load parse history. Reload to try again.</p>'
            : '<p class="empty-state">Loading parse history...</p>';
        if (deleteAll) deleteAll.disabled = true;
        return;
    }

    // A newer list is on its way and may move the rows: no deleting until it is in.
    const waiting = !historyFresh;
    const sessions = state.parseSessions;
    if (deleteAll) deleteAll.disabled = waiting || sessions.length === 0;
    empty.classList.toggle('hidden', sessions.length > 0);
    if (sessions.length === 0) {
        list.innerHTML = '';
        return;
    }

    list.innerHTML = sessions.map(item => {
        const lang = escapeHtml(languageName(item.lang));
        const parser = escapeHtml(item.parser || 'custom');
        // item.title is the derived display title (store.DeriveTitle, same
        // rule set as the deck-save modal's prefill) - it replaces the raw
        // truncated source_preview as the row's headline so raw pastes read
        // as cleanly here as a deliberately-named deck.
        const title = escapeHtml(item.title || '(empty text)');
        const deckPart = `${item.deck_count.toLocaleString()} deck${item.deck_count === 1 ? '' : 's'}`;
        const feedbackPart = `${item.feedback_count.toLocaleString()} feedback item${item.feedback_count === 1 ? '' : 's'}`;
        return `<article class="history-row">
            <div class="history-row-main">
                <p class="history-row-meta">${lang} · ${parser} · ${formatHistoryDate(item.created_at)}</p>
                <p class="history-row-preview">${title}</p>
                <p class="history-row-counts">${item.total_tokens.toLocaleString()} tokens · ${item.unique_words.toLocaleString()} unique words · ${deckPart} · ${feedbackPart}</p>
            </div>
            <button type="button" class="btn btn-outline btn-sm" data-delete-parse-session="${item.id}"${waiting ? ' disabled' : ''}>Delete</button>
        </article>`;
    }).join('');
}

// A login change in another tab replaces this non-secret cookie. The session
// itself stays HttpOnly. Without a marker (e.g. an older login), wait for GET.
function historyView(): string {
    return document.cookie.match(/(?:^|; *)history_view=([^;]+)/)?.[1] || '';
}

let historyLogin: string | null = null;
let historyRequest = 0;
let historyFresh = false;
let historyDeleting = false;
let historyDialog: { cancel: () => void } | null = null;

function forgetParseSessions(): void {
    ++historyRequest;
    if (historyDialog && historyDialog === activeDialog) historyDialog.cancel();
    historyLogin = null;
    historyDeleting = historyFresh = false;
    state.parseSessions = [];
    state.parseSessionsLoaded = false;
    renderHistoryPage();
}

function checkHistoryLogin(): boolean {
    if (historyLogin === null || historyLogin === historyView()) return true;
    forgetParseSessions();
    renderHistoryPage(true);
    return false;
}

function checkLogin(): void {
    checkHistoryLogin();
    const login = historyView();
    if (!state.user || learnerLogin === login) return;
    if (!login) {
        resetClientSessionState();
        navigate('/');
        return;
    }
    // A replacement login in another tab needs a fresh identity and counts.
    // Invalidate pending replies before the next page can draw anything.
    meShown = ++meAsked;
    // Only a matching /api/me reply may confirm this marker.
    state.decks = [];
    state.dashboard = null;
    forgetLearnerLists();
    const session = learnerSession;
    void fetchMe(true).then(() => {
        // A different learner reopens in applyMeResponse; a fresh login for
        // the same learner must reopen Review and Inspect too.
        if (sameLearner(session)) reopenLearnerView();
    });
}

window.cookieStore?.addEventListener('change', checkLogin);
window.addEventListener('focus', checkLogin);
window.addEventListener('hashchange', checkLogin);
document.addEventListener('visibilitychange', checkLogin);

// Back can restore a whole document without a single server request. Freeze
// signed-in pages hidden and reopen them through the normal session check,
// including older logins without a marker.
window.addEventListener('pagehide', event => {
    if (event.persisted && state.user) document.body.style.display = 'none';
});
window.addEventListener('pageshow', event => {
    if (event.persisted && document.body.style.display === 'none') {
        window.location.reload();
        return;
    }
    checkLogin();
});

async function loadParseSessions(): Promise<void> {
    const owner = state.user?.id;
    const login = historyView();
    if (historyDeleting && login === historyLogin) return;
    if (!owner || !login || login !== historyLogin) forgetParseSessions();
    if (!owner) return;
    if (historyDialog && historyDialog === activeDialog) historyDialog.cancel();
    const asked = ++historyRequest;
    historyLogin = login;
    historyFresh = false;
    // A cached empty list may already be out of date after a new parse.
    state.parseSessionsLoaded = state.parseSessions.length > 0;
    renderHistoryPage();
    let denied = false;
    try {
        const resp = await fetchWithDeadline('/api/parse/sessions', {
            credentials: 'same-origin',
            headers: { 'X-History-Owner': String(owner) },
        });
        denied = resp.status === 401 || resp.status === 403 || resp.status === 409;
        if (!resp.ok) throw new Error(await resp.text() || 'Failed to load parse history');
        const data = await resp.json() as ParseSessionsResponse;
        if (asked !== historyRequest || !checkHistoryLogin()) return;
        state.parseSessions = data.sessions || [];
        state.parseSessionsLoaded = historyFresh = true;
        renderHistoryPage();
    } catch (err: any) {
        if (asked !== historyRequest || !checkHistoryLogin()) return;
        if (denied) forgetParseSessions();
        renderHistoryPage(true);
        showToast(err.message || 'Failed to load parse history.', 'error');
    }
}

async function deleteParseSession(id?: number): Promise<void> {
    const owner = state.user?.id;
    if (!owner || !historyFresh || !checkHistoryLogin()) return;
    const count = state.parseSessions.length;
    const item = state.parseSessions.find(s => s.id === id);
    if (!count || (id !== undefined && !item)) return;
    const asked = historyRequest;
    const question = showConfirm({
        title:        item ? 'Delete parse session?' : 'Delete all parse history?',
        message:      item
            ? `Delete this retained ${languageName(item.lang)} parse${item.title ? `, “${item.title}”` : ''}? Linked decks stay, but feedback tied to this parse is removed.`
            : `Delete ${count.toLocaleString()} retained parse session${count === 1 ? '' : 's'}? Linked decks stay, but feedback tied to these parses is removed.`,
        confirmLabel: item ? 'Delete' : 'Delete all',
        danger:       true,
    });
    historyDialog = activeDialog;
    const confirmed = await question;
    historyDialog = null;
    if (!confirmed || asked !== historyRequest || !checkHistoryLogin()) return;

    historyDeleting = true;
    historyFresh = false;
    renderHistoryPage();
    try {
        const resp = await fetchWithDeadline(item ? `/api/parse/sessions/${item.id}` : '/api/parse/sessions', {
            method:      'DELETE',
            credentials: 'same-origin',
            headers:     { 'X-History-Owner': String(owner) },
        });
        if (!resp.ok) throw new Error(await resp.text() || 'Delete failed');
        if (asked !== historyRequest || !checkHistoryLogin()) return;
        showToast(item ? 'Parse session deleted.' : 'Parse history deleted.', 'success');
        state.parseSessions = item ? state.parseSessions.filter(s => s.id !== item.id) : [];
        historyDeleting = false;
        await loadParseSessions();
    } catch (err: any) {
        if (asked !== historyRequest) return;
        // A lost response may have already deleted the text. Do not retry
        // against the old list or offer a second destructive action.
        forgetParseSessions();
        renderHistoryPage(true);
        showToast(err.message || 'Delete failed.', 'error');
    }
}

type LemmaStateUpdate = LemmaStateStatus | 'neutral';

let lastMark = { key: '', at: 0 };

async function markResultLemma(status: LemmaStateUpdate, lemma: string, pos: string, surface: string, trigger: HTMLButtonElement): Promise<void> {
    const session = learnerSession;
    const lang = state.currentResults?.lang;
    if (!lang) return;

    // Serialize saves across this meaning because Ignore still affects every form.
    const stateKey = lemmaStateKey(lang, lemma, pos);
    if (state.pendingLemmaStates.has(stateKey)) return;
    if (lastMark.key === stateKey && performance.now() - lastMark.at < STRAY_CLICK_MS) return;
    state.pendingLemmaStates.add(stateKey);
    trigger.disabled = true;
    if (state.currentResults) {
        refreshWordInTable(state.currentResults, lemma, pos);
    }
    try {
        const body = { lang, lemma, pos, surface, status: status === 'neutral' ? '' : status };
        const resp = await fetchWithDeadline('/api/lemma-state', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            body: JSON.stringify(body),
        });
        if (!sameLearner(session)) return;
        if (!resp.ok) {
            throw new Error(await resp.text() || 'Failed to update word');
        }

        recordWordState(lang, lemma, pos, surface, status);
        countsChanged();
        const toastMsg = status === 'known'
            ? 'Word marked known.'
            : status === 'ignored'
                ? 'Word ignored.'
                : 'Word reset to unknown.';
        showToast(toastMsg, 'success');
    } catch (err: any) {
        if (!sameLearner(session)) return;
        showToast(err.message || 'Failed to update word.', 'error');
        trigger.disabled = false;
    } finally {
        if (!sameLearner(session)) return;
        state.pendingLemmaStates.delete(stateKey);
        // Keep the table, Read view, and coverage reveal in step with the new
        // known-state, settling instantly rather than replaying the entrance
        // animation.
        refreshResultsViews({ lemma, pos });
        lastMark = { key: stateKey, at: performance.now() };
    }
}

function renderDecksPage(): void {
    const tabMine = document.getElementById('decks-tab-mine');
    const tabOfficial = document.getElementById('decks-tab-official');
    tabMine?.classList.toggle('active', state.decksTab === 'mine');
    tabOfficial?.classList.toggle('active', state.decksTab === 'official');
    tabMine?.setAttribute('aria-selected', state.decksTab === 'mine' ? 'true' : 'false');
    tabOfficial?.setAttribute('aria-selected', state.decksTab === 'official' ? 'true' : 'false');

    if (state.decksTab === 'mine') {
        renderMyDecksTab();
    } else {
        renderOfficialDecksTab();
    }
    renderKnownWordsPanel();
}

function renderMyDecksTab(): void {
    const empty = document.getElementById('decks-empty');
    const list = document.getElementById('decks-list');
    const officialEmpty = document.getElementById('official-decks-empty');
    const officialList = document.getElementById('official-decks-list');
    if (!empty || !list || !officialEmpty || !officialList) return;

    officialEmpty.classList.add('hidden');
    officialList.classList.add('hidden');

    const missing = missingCountsText();
    if (missing) {
        empty.classList.add('hidden');
        list.classList.remove('hidden');
        list.innerHTML = `<p class="empty-state">${missing}</p>`;
        return;
    }

    const decks = (state.decks || []).filter(d => d.lang === state.activeLanguage);
    empty.classList.toggle('hidden', decks.length > 0);
    list.classList.toggle('hidden', decks.length === 0);

    if (decks.length === 0) {
        list.innerHTML = '';
        return;
    }

    const isAdmin = state.role === 'admin';
    setDeckList(list, decks.map(deck => {
        const langName = deck.lang === 'FI' ? 'Finnish' : 'Estonian';
        const knownPct = deck.unique > 0 ? Math.round((deck.known / deck.unique) * 100) : 0;
        const isOwner = !deck.subscribed;
        const badges = [];
        if (deck.is_public && isOwner) badges.push('<span class="deck-badge deck-badge-official">Official</span>');
        if (deck.is_public && !isOwner) badges.push('<span class="deck-badge deck-badge-official">Official · added</span>');
        const actions = [
            `<button type="button" class="btn btn-link btn-sm" data-open-review="${deck.id}">Review</button>`,
        ];
        if (isOwner) {
            actions.push(`<button type="button" class="btn btn-link btn-sm" data-rename-deck="${deck.id}">Rename</button>`);
            if (isAdmin) {
                const label = deck.is_public ? 'Unpublish' : 'Publish';
                actions.push(`<button type="button" class="btn btn-link btn-sm" data-toggle-public="${deck.id}" data-current-public="${deck.is_public ? '1' : '0'}">${label}</button>`);
            }
            actions.push(`<button type="button" class="btn btn-link btn-sm" data-delete-deck="${deck.id}">Delete</button>`);
        } else {
            actions.push(`<button type="button" class="btn btn-link btn-sm" data-unsubscribe-deck="${deck.id}">Remove</button>`);
        }
        const comprehensionPart = typeof deck.comprehension_pct === 'number'
            ? ` · ${deck.comprehension_pct}% comprehension`
            : '';
        return `<article class="deck-list-item">
            <div>
                <h2><a href="#/decks/${deck.id}" class="deck-list-title">${escapeHtml(deck.title)}</a> ${badges.join(' ')}</h2>
                <p class="deck-list-meta">${langName} · ${deck.known}/${deck.unique} known (${knownPct}%) · ${deck.due} due${comprehensionPart}</p>
            </div>
            <div class="deck-list-actions">
                ${actions.join('')}
            </div>
        </article>`;
    }).join(''));
}

function renderOfficialDecksTab(): void {
    const empty = document.getElementById('decks-empty');
    const list = document.getElementById('decks-list');
    const officialEmpty = document.getElementById('official-decks-empty');
    const officialList = document.getElementById('official-decks-list');
    if (!empty || !list || !officialEmpty || !officialList) return;

    empty.classList.add('hidden');
    list.classList.add('hidden');

    const decks = (state.officialDecks || []).filter(d => d.lang === state.activeLanguage);
    if (!state.officialDecksLoaded) {
        officialEmpty.classList.add('hidden');
        officialList.classList.remove('hidden');
        officialList.innerHTML = '<p class="empty-state">Loading official decks…</p>';
        return;
    }
    officialEmpty.classList.toggle('hidden', decks.length > 0);
    officialList.classList.toggle('hidden', decks.length === 0);

    if (decks.length === 0) {
        officialList.innerHTML = '';
        return;
    }

    officialList.innerHTML = decks.map(deck => {
        const langName = deck.lang === 'FI' ? 'Finnish' : 'Estonian';
        const subscribed = !!deck.subscribed;
        const isOwner = !!deck.is_owner;
        // Owner of the deck doesn't subscribe to their own publication - they
        // can manage it from "My decks". Other users get the studying-list
        // toggle.
        let actionBtn: string;
        let badge: string;
        if (isOwner) {
            actionBtn = '';
            badge = '<span class="deck-badge deck-badge-subscribed">You published this</span>';
        } else if (subscribed) {
            actionBtn = `<button type="button" class="btn btn-link btn-sm" data-unsubscribe-deck="${deck.id}">Remove from studying</button>`;
            badge = '<span class="deck-badge deck-badge-subscribed">Added</span>';
        } else {
            actionBtn = `<button type="button" class="btn btn-primary btn-sm" data-subscribe-deck="${deck.id}">Add to studying list</button>`;
            badge = '';
        }
        return `<article class="deck-list-item">
            <div>
                <h2><a href="#/decks/${deck.id}" class="deck-list-title">${escapeHtml(deck.title)}</a> ${badge}</h2>
                <p class="deck-list-meta">${langName} · ${deck.unique} unique words</p>
            </div>
            <div class="deck-list-actions">
                ${actionBtn}
            </div>
        </article>`;
    }).join('');
}

// The Official list is cached separately from the dashboard. Tell the other
// tabs only that the catalog changed, never the title or the learner's ID.
const OFFICIAL_CHANGED = 'finnestdb:officialChanged';
let officialRequest = 0;
function refreshOfficialDecks(): void {
    ++officialRequest;
    state.officialDecksLoaded = false;
    if (state.user && currentRoute() === '/decks/official') renderRoute();
}
window.addEventListener('storage', event => {
    if (event.key === OFFICIAL_CHANGED && event.newValue) refreshOfficialDecks();
});

async function loadOfficialDecks(): Promise<void> {
    const session = learnerSession;
    const request = ++officialRequest;
    try {
        const resp = await fetchWithDeadline('/api/decks/public', { credentials: 'same-origin' });
        if (!resp.ok) throw new Error(await resp.text() || 'Failed to load official decks');
        const data = await resp.json() as { decks: OfficialDeckSummary[] };
        if (!sameLearner(session) || request !== officialRequest) return;
        state.officialDecks = data.decks || [];
        state.officialDecksLoaded = true;
    } catch (err: any) {
        if (!sameLearner(session) || request !== officialRequest) return;
        // Surface the failure via toast but DON'T wipe state.officialDecks or
        // mark the cache as loaded - wiping would render the misleading
        // "No official decks have been published yet" empty state on a
        // network blip, and flipping officialDecksLoaded would suppress the
        // automatic retry on next visit. Keep what we had; let the user try
        // again.
        if (!state.officialDecksLoaded) {
            const list = document.getElementById('official-decks-list');
            if (list) list.textContent = 'Could not load official decks. Reopen this tab to try again.';
        }
        showToast(err.message || 'Failed to load official decks.', 'error');
    }
}

function getDeckByID(deckID: number): OfficialDeckSummary | undefined {
    return state.decks.find(deck => deck.id === deckID)
        ?? state.officialDecks.find(deck => deck.id === deckID);
}

function dropDeck(deckID: number): void {
    state.decks = state.decks.filter(deck => deck.id !== deckID);
    if (state.dashboard) state.dashboard.decks = state.decks;
}

// The counts of a deck just added are not known yet: "Loading…" until they are,
// not a list without it.
function deckAdded(): void {
    state.dashboard = null;
    showSavedChange();
}

function renderVocabPage(): void {
    const total = document.getElementById('vocab-stat-total');
    if (total) {
        const v = state.dashboard?.known_count;
        total.textContent = v === undefined ? '-' : v.toLocaleString();
    }
    renderVocabLangStat();
    renderVocabAnkiSyncButton();
}

// Visible only after a successful import for the active language. Clicking
// it opens the Anki modal in sync mode (skips deck + field pickers). The
// "Skip confirmation on next sync" toggle lives inside the Anki import
// settings popup now.
function renderVocabAnkiSyncButton(): void {
    const btn = document.getElementById('vocab-anki-sync');
    if (!btn) return;
    const prefs = loadAnkiPrefs(state.activeLanguage);
    const visible = prefs.lastSyncAt > 0 && (prefs.decks?.length ?? 0) > 0;
    btn.classList.toggle('hidden', !visible);
}

function confirmedFormCount(): number {
    return state.knownWords.filter(word => !word.pending).length;
}

function renderVocabLangStat(): void {
    const langNameEl = document.getElementById('vocab-stat-lang-name');
    if (langNameEl) {
        langNameEl.textContent = languageName(state.activeLanguage);
    }
    const langCount = document.getElementById('vocab-stat-lang');
    if (langCount) {
        // Prefer the server-side stat (it's the source of truth and stays
        // accurate even before the in-memory list is loaded). Fall back to
        // the loaded list length once it lands.
        const fromStats = state.languageStats?.[state.activeLanguage]?.known_words;
        const fallback = confirmedFormCount();
        const value = fromStats !== undefined ? fromStats : fallback;
        langCount.textContent = missingCountsText() ? '-' : value.toLocaleString();
    }
}

function renderKnownWordsPanel(): void {
    const list = document.getElementById('known-words-list');
    const empty = document.getElementById('known-words-empty');
    const summary = document.getElementById('known-words-summary');
    const hint = document.getElementById('known-words-lang-hint');
    if (hint) {
        hint.textContent = `Importing in ${languageName(state.activeLanguage)} - switch the dropdown at the top to import in another language.`;
    }
    if (!list || !empty) return;

    const words = state.knownWords;
    empty.classList.toggle('hidden', words.length > 0);
    list.classList.toggle('hidden', words.length === 0);
    if (summary && !summary.textContent) {
        summary.textContent = words.length === 0 ? '' : `${confirmedFormCount().toLocaleString()} known`;
    }

    if (words.length === 0) {
        list.innerHTML = '';
        return;
    }

    list.innerHTML = words.map(word => `<div class="known-word-chip">
        <span>${escapeHtml(word.surface || word.lemma)}</span>
        <span class="known-word-pos">${word.pending ? 'Choose a meaning in Inspect' :
            (word.surface ? (word.surface !== word.lemma ? escapeHtml(word.lemma) + ' · ' : '') : 'Legacy · ') + escapeHtml(posLabel(word.pos))}</span>
        <button type="button" class="known-word-delete" aria-label="Remove ${escapeAttr(word.surface || word.lemma)}" data-known-surface="${escapeAttr(word.surface || '')}" data-known-lemma="${escapeAttr(word.lemma)}" data-known-pos="${escapeAttr(word.pos)}">×</button>
    </div>`).join('');

    renderVocabLangStat();
}

function parseKnownWordsInput(raw: string): string[] {
    const seen = new Set<string>();
    const words: string[] = [];
    for (const part of raw.split(/[\n,;]+/)) {
        const word = part.trim();
        if (!word) continue;
        const key = word.toLocaleLowerCase();
        if (seen.has(key)) continue;
        seen.add(key);
        words.push(word);
    }
    return words;
}

function renderKnownWordsUnresolved(unresolved: string[]): void {
    const el = document.getElementById('known-words-unresolved');
    if (!el) return;
    el.classList.toggle('hidden', unresolved.length === 0);
    el.textContent = unresolved.length === 0
        ? ''
        : `Could not resolve: ${unresolved.join(', ')}`;
}

let knownWordsLang = '';   // language state.knownWords was loaded for, '' if that failed
let knownWordsChanges = 0; // changes saved from this page

async function loadKnownWords(): Promise<void> {
    if (state.role === 'anon') return;
    const lang = state.activeLanguage;
    const session = learnerSession;
    const changes = knownWordsChanges;
    try {
        const resp = await fetchWithDeadline(`/api/known-words?lang=${encodeURIComponent(lang)}`, { credentials: 'same-origin' });
        if (!resp.ok) throw new Error(await resp.text() || 'Failed to load known words');
        const data = await resp.json() as KnownWordsListResponse;
        if (!sameLearner(session)) return;
        if (changes !== knownWordsChanges) return loadKnownWords(); // this list may lack the change
        state.knownWords = data.known_words || [];
        knownWordsLang = lang;
        showKnownWords();
    } catch (err: any) {
        if (!sameLearner(session)) return;
        state.knownWords = [];
        knownWordsLang = '';
        renderKnownWordsPanel();
        showToast(err.message || 'Failed to load known words.', 'error');
    }
}

function showKnownWords(): void {
    const summary = document.getElementById('known-words-summary');
    if (summary) summary.textContent = state.knownWords.length === 0 ? '' : `${confirmedFormCount().toLocaleString()} known`;
    renderKnownWordsPanel();
}

// Call once a change is saved and in state.knownWords. That is every known word
// of its language, so the known counts are right without waiting for the recount.
function knownWordsChanged(): void {
    forgetCatalogFit();
    knownWordsChanges++;
    const stats = state.languageStats[knownWordsLang];
    if (state.dashboard && stats) {
        state.dashboard.known_count += confirmedFormCount() - stats.known_words;
        stats.known_words = confirmedFormCount();
    }
    showSavedChange();
}

async function postKnownWords(words: string[], source: 'manual' | 'anki' = 'manual', lang: string = state.activeLanguage, signal?: AbortSignal): Promise<KnownWordsImportResponse> {
    const resp = await fetchWithDeadline('/api/known-words', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        credentials: 'same-origin',
        body: JSON.stringify({ lang, words, source }),
        signal,
    });
    if (!resp.ok) throw new Error(await resp.text() || 'Failed to import known words');
    return await resp.json() as KnownWordsImportResponse;
}

function describeImportResult(data: KnownWordsImportResponse): string {
    const importedCount = data.imported?.length || 0;
    const pending = data.needs_sense_confirmation || 0;
    const unresolvedCount = data.unresolved?.length || 0;
    return `${importedCount} imported${pending ? `, ${pending} awaiting confirmation in Inspect` : ''}${unresolvedCount ? `, ${unresolvedCount} unresolved` : ''}`;
}

async function putKnownWords(words: string[], scope: 'anki' | 'all' = 'anki', lang: string = state.activeLanguage, signal?: AbortSignal): Promise<KnownWordsReplaceResponse> {
    const resp = await fetchWithDeadline('/api/known-words', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        credentials: 'same-origin',
        body: JSON.stringify({ lang, words, scope }),
        signal,
    });
    if (!resp.ok) throw new Error(await resp.text() || 'Failed to sync known words');
    return await resp.json() as KnownWordsReplaceResponse;
}

function describeReplaceResult(data: KnownWordsReplaceResponse): string {
    const added       = data.added?.length || 0;
    const removed     = data.removed?.length || 0;
    const unresolved  = data.unresolved?.length || 0;
    const parts: string[] = [];
    parts.push(`${added} added`);
    parts.push(`${removed} removed`);
    if (unresolved > 0) parts.push(`${unresolved} unresolved`);
    return parts.join(', ');
}

async function importKnownWords(): Promise<void> {
    const session = learnerSession;
    if (!sameLearner(session)) return;
    const input = document.getElementById('known-words-input') as HTMLTextAreaElement | null;
    const submitBtn = document.getElementById('known-words-submit') as HTMLButtonElement | null;
    const summary = document.getElementById('known-words-summary');
    if (!input || !submitBtn) return;

    const words = parseKnownWordsInput(input.value);
    if (words.length === 0) {
        showToast('Paste at least one word to import.', 'error');
        return;
    }

    submitBtn.disabled = true;
    const label = submitBtn.textContent || '';
    submitBtn.textContent = 'Importing...';
    try {
        const data = await postKnownWords(words);
        if (!sameLearner(session)) return;
        input.value = '';
        renderKnownWordsUnresolved(data.unresolved || []);
        if (summary) summary.textContent = describeImportResult(data);
        await loadKnownWords();
        if (!sameLearner(session)) return;
        knownWordsChanged();
        showToast('Known words imported.', 'success');
    } catch (err: any) {
        if (!sameLearner(session)) return;
        showToast(err.message || 'Failed to import known words.', 'error');
    } finally {
        submitBtn.disabled = false;
        submitBtn.textContent = label;
    }
}

// CSV/TSV first-column extraction. Also handles bare one-per-line word lists.
function parseFileWords(raw: string): string[] {
    const seen = new Set<string>();
    const words: string[] = [];
    const lines = raw.replace(/^﻿/, '').split(/\r?\n/);
    for (const line of lines) {
        if (!line) continue;
        const firstCol = line.split(/[\t,;]/)[0] || '';
        const trimmed = firstCol.trim().replace(/^"(.*)"$/, '$1').trim();
        if (!trimmed) continue;
        const key = trimmed.toLocaleLowerCase();
        if (seen.has(key)) continue;
        seen.add(key);
        words.push(trimmed);
    }
    return words;
}

async function importKnownWordsFromFile(file: File): Promise<void> {
    const session = learnerSession;
    const status = document.getElementById('vocab-file-status');
    if (status) status.textContent = `Reading ${file.name}…`;
    try {
        const text = await file.text();
        if (!sameLearner(session)) return;
        const words = parseFileWords(text);
        if (words.length === 0) {
            if (status) status.textContent = '';
            showToast('No words found in file.', 'error');
            return;
        }
        if (status) status.textContent = `Importing ${words.length.toLocaleString()} words from ${file.name}…`;
        const data = await postKnownWords(words);
        if (!sameLearner(session)) return;
        renderKnownWordsUnresolved(data.unresolved || []);
        if (status) status.textContent = `${file.name}: ${describeImportResult(data)}`;
        await loadKnownWords();
        if (!sameLearner(session)) return;
        knownWordsChanged();
        showToast('Known words imported.', 'success');
    } catch (err: any) {
        if (!sameLearner(session)) return;
        if (status) status.textContent = '';
        showToast(err.message || 'Failed to import file.', 'error');
    }
}

// ── AnkiConnect ────────────────────────────────────────────────────────────
//
// AnkiConnect exposes Anki via http://127.0.0.1:8765 with a JSON-RPC-ish API.
// We pull deck names, then notes from the chosen deck, then the chosen field's
// value from each note, and pipe the result through the standard import path.

const ANKI_CONNECT_URL = 'http://127.0.0.1:8765';

interface AnkiResponse<T> { result: T; error: string | null; }

async function ankiInvoke<T>(action: string, params: Record<string, unknown> = {}): Promise<T> {
    let resp: Response;
    try {
        resp = await fetchWithDeadline(ANKI_CONNECT_URL, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ action, version: 6, params }),
        });
    } catch {
        throw new Error('Could not reach Anki on localhost:8765. Is Anki open with the AnkiConnect add-on installed?');
    }
    if (!resp.ok) throw new Error(`AnkiConnect HTTP ${resp.status}`);
    const data = await resp.json() as AnkiResponse<T>;
    if (data.error) throw new Error(`AnkiConnect: ${data.error}`);
    return data.result;
}

// Strip Anki's HTML formatting (cards often contain <b>, <img>, …) so we send
// a clean text value to the parser.
function stripHtml(s: string): string {
    const doc = new DOMParser().parseFromString(s, 'text/html');
    return (doc.body.textContent || '').trim();
}

// Anki decks built from textbooks routinely include pedagogical notation that
// our parser can't lemmatise: `anna/n` for "stem + 1sg ending", `diréktor`
// with an acute-accent stress mark, `iial(gi)` for an optional suffix, etc.
// Each rewrite here is grounded in a real textbook convention and confirmed
// to recover entries that were otherwise dropped as unresolved.
//
// Returns "" to drop a surface form entirely (used for phrase-pattern slots
// like `… all` that can never resolve).
function cleanAnkiSurfaceForm(word: string): string {
    let s = word.trim();
    if (!s) return '';

    // Phrase-pattern slots: anything containing an ellipsis isn't a word.
    if (s.includes('…') || s.includes('...')) return '';

    // Drop combining acute accents over vowels (`é`, `á`, `ó`, …). Neither
    // Estonian nor Finnish orthography uses acutes for stress; textbooks do.
    // NFD decomposes precomposed letters; the regex strips just the acute.
    s = s.normalize('NFD').replace(/́/g, '').normalize('NFC');

    // 1sg verb-stem notation: `anna/n` means "stem 'anna' + 1sg suffix '-n'"
    // = the actual surface form `annan`. Concatenate by rewriting `/n` (at a
    // word boundary) into a bare `n`.
    s = s.replace(/([\p{L}])\/n(\b|$)/gu, '$1n');

    // Parenthetical alternates: `iial(gi)` ≈ "iial, optionally with -gi";
    // `tool (n)` ≈ "tool, noun". Strip the parenthetical and any leading
    // whitespace that was holding it apart.
    s = s.replace(/\s*\([^)]*\)/g, '');

    // Trailing sentence punctuation: `mine!` → `mine`. Keeps the bare imperative
    // resolvable. Doesn't affect mid-word punctuation (none expected here).
    s = s.replace(/[!?.,;:]+$/, '');

    return s.trim();
}

// ── Anki import preferences (persisted across sessions) ────────────────────
//
// Filter, selected decks, and the field-per-card-type mapping all persist per
// language, so a user studying both FI and ET keeps a separate Anki preset for
// each. localStorage is the right place: the data is small, lives entirely
// client-side, and there's no reason for the server to know about Anki
// internals.

interface AnkiImportPrefs {
    filter:       string;
    decks:        string[];                 // Anki deck names ("Estonian::A1")
    fieldByModel: Record<string, string>;   // model name → field name, "" = skip
    // Off by default: a "new" card in Anki is one the user has never reviewed.
    // The default interpretation of "known vocabulary" is "vocabulary you've
    // actually studied", so we exclude new cards unless the user opts in.
    includeNew:       boolean;
    // Off by default: suspended cards are explicitly paused by the user, so
    // they're not actively studied. Same opt-in principle.
    includeSuspended: boolean;
    // Replace mode: when true, the import deletes lemmas that aren't in the
    // new Anki state (diff-based). When false, only adds new ones (current
    // behaviour). Off by default because it's destructive.
    replaceMode:      boolean;
    // Set on every successful import. When non-zero, the vocab page shows a
    // "Sync from Anki" quick-action button that re-runs the import using
    // these saved prefs without walking through the popup.
    lastSyncAt:       number;
    // The user ticked "Don't show this again" on the replace-mode
    // confirmation dialog. Once true, future replace-mode runs skip the
    // confirmation. Cleared automatically if the user re-enables replace
    // mode from scratch (e.g. after disconnecting and reconnecting).
    replaceConfirmSkip: boolean;
    // When replace mode is on, only diff rows that were originally imported
    // from Anki (source='anki'). Rows the user added through textbox / file /
    // inspect / review survive the sync. Default true.
    preserveManualOnReplace: boolean;
}

function ankiPrefsKey(lang: string): string {
    return `finest:anki-import:${lang}`;
}

// Default filter is a case-insensitive substring/regex match that picks up the
// language's English and native names. Users override by typing in the filter.
function defaultAnkiFilter(lang: string): string {
    if (lang === 'ET') return 'estonian|eesti';
    if (lang === 'FI') return 'finnish|suomi';
    return '';
}

function loadAnkiPrefs(lang: string): AnkiImportPrefs {
    const empty: AnkiImportPrefs = {
        filter:                  defaultAnkiFilter(lang),
        decks:                   [],
        fieldByModel:            {},
        includeNew:              false,
        includeSuspended:        false,
        replaceMode:             false,
        lastSyncAt:              0,
        replaceConfirmSkip:      false,
        preserveManualOnReplace: true,
    };
    try {
        const raw = localStorage.getItem(ankiPrefsKey(lang));
        if (!raw) return empty;
        const parsed = JSON.parse(raw) as Partial<AnkiImportPrefs>;
        return {
            filter:                  typeof parsed.filter === 'string' ? parsed.filter : empty.filter,
            decks:                   Array.isArray(parsed.decks) ? parsed.decks : empty.decks,
            fieldByModel:            parsed.fieldByModel && typeof parsed.fieldByModel === 'object' ? parsed.fieldByModel : empty.fieldByModel,
            includeNew:              typeof parsed.includeNew === 'boolean' ? parsed.includeNew : empty.includeNew,
            includeSuspended:        typeof parsed.includeSuspended === 'boolean' ? parsed.includeSuspended : empty.includeSuspended,
            replaceMode:             typeof parsed.replaceMode === 'boolean' ? parsed.replaceMode : empty.replaceMode,
            lastSyncAt:              typeof parsed.lastSyncAt === 'number' ? parsed.lastSyncAt : empty.lastSyncAt,
            replaceConfirmSkip:      typeof parsed.replaceConfirmSkip === 'boolean' ? parsed.replaceConfirmSkip : empty.replaceConfirmSkip,
            preserveManualOnReplace: typeof parsed.preserveManualOnReplace === 'boolean' ? parsed.preserveManualOnReplace : empty.preserveManualOnReplace,
        };
    } catch {
        return empty;
    }
}

function saveAnkiPrefs(lang: string, prefs: AnkiImportPrefs): void {
    try {
        localStorage.setItem(ankiPrefsKey(lang), JSON.stringify(prefs));
    } catch {
        // localStorage may be unavailable (private browsing). Silently skip -
        // the user just loses the preset for this session.
    }
}

// ── Anki deck tree ─────────────────────────────────────────────────────────
//
// AnkiConnect returns deck names as a flat array, but the names embed the
// hierarchy with "::" separators (Anki's own convention). We rebuild a tree
// so the picker matches the structure users see inside Anki itself.

interface AnkiDeckNode {
    name:     string;            // leaf segment ("A1")
    fullName: string;            // full path ("Estonian::A1")
    children: AnkiDeckNode[];
}

function buildAnkiDeckTree(deckNames: string[]): AnkiDeckNode[] {
    const root: AnkiDeckNode = { name: '', fullName: '', children: [] };
    const sorted = deckNames.slice().sort((a, b) => a.localeCompare(b));
    for (const name of sorted) {
        const parts = name.split('::');
        let node = root;
        let path = '';
        for (const part of parts) {
            path = path ? `${path}::${part}` : part;
            let child = node.children.find(c => c.name === part);
            if (!child) {
                child = { name: part, fullName: path, children: [] };
                node.children.push(child);
            }
            node = child;
        }
    }
    return root.children;
}

// ── Anki import modal state + flow ─────────────────────────────────────────

interface AnkiNoteSnapshot {
    noteId:    number;
    modelName: string;
    fields:    Record<string, string>;   // HTML-stripped values, indexed by field name
    studied:   boolean;                  // true if at least one of the note's cards is not new
    suspended: boolean;                  // true if every card on this note is suspended
}

interface AnkiImportState {
    open:         boolean;
    sessionID:    number;
    cancelRequested: boolean;
    abortController: AbortController | null;
    lang:         string;
    deckNames:    string[];
    tree:         AnkiDeckNode[];
    selected:     Set<string>;             // full deck names checked
    expanded:     Set<string>;             // full deck names whose children are visible
    filter:       string;
    models:       string[];                // models discovered in selected decks
    fieldsByModel: Record<string, string[]>;  // model → ordered field names
    fieldByModel: Record<string, string>;     // current picks (carries over to saved prefs)
    // Sampled real-note examples per (model, field). Up to a couple of
    // non-empty values per field, used both to auto-pick the right field and
    // to show as tooltip examples next to each option.
    examplesByModel: Record<string, Record<string, string[]>>;
    // Every note from the selected decks, with fields HTML-stripped and a
    // studied/suspended flag pair. Populated during discovery so the estimate
    // can be computed in-memory (no extra Anki round-trips on toggle/field
    // changes) and so the import step can reuse it without a second fetch.
    allNotes: AnkiNoteSnapshot[];
    includeNew:              boolean;
    includeSuspended:        boolean;
    replaceMode:             boolean;
    preserveManualOnReplace: boolean;
    // Sync-mode opens the modal pre-armed: after discovery, skip the deck
    // and field-picker stages and run the import directly. Set by the
    // "Sync from Anki" quick action on the vocab page.
    syncMode:         boolean;
    // When the quick-sync flow already showed its own replace confirmation
    // dialog, runAnkiImport must not pop the same dialog again. Reset after
    // each runAnkiImport invocation.
    replaceConfirmedThisRun: boolean;
}

const ankiImport: AnkiImportState = {
    open: false,
    sessionID: 0,
    cancelRequested: false,
    abortController: null,
    lang: 'FI',
    deckNames: [],
    tree: [],
    selected: new Set<string>(),
    expanded: new Set<string>(),
    filter: '',
    models: [],
    fieldsByModel: {},
    fieldByModel: {},
    examplesByModel: {},
    allNotes: [],
    includeNew: false,
    includeSuspended: false,
    replaceMode: false,
    preserveManualOnReplace: true,
    syncMode: false,
    replaceConfirmedThisRun: false,
};

// Field names that hint "this is the bare word/lemma", per active language.
// Universal English terms first so any English-labeled deck works; then the
// native-language equivalents so users whose deck templates use Estonian or
// Finnish names get a sensible guess too. Matched by case-insensitive
// substring so variants like "Word (FI)" or "Sõna (lihtne)" still hit.
const PREFERRED_FIELD_NAMES: Record<string, string[]> = {
    FI: ['word', 'expression', 'term', 'lemma', 'headword', 'vocab', 'sana', 'ilmaisu', 'käsite', 'termi'],
    ET: ['word', 'expression', 'term', 'lemma', 'headword', 'vocab', 'sõna', 'väljend', 'mõiste', 'termin'],
};

// Pick the field most likely to hold a single bare word for this model.
// Strategy: rank candidates by what fraction of sampled non-empty values are
// a single token (no internal whitespace). Among the ones that pass the
// single-word bar, prefer field names matching the language's word/expression
// vocabulary. Fall back to the field with the highest single-word ratio, or
// to the model's first field if we have no examples at all.
function pickBestField(
    fields: string[],
    examples: Record<string, string[]>,
    lang: string,
): string {
    if (fields.length === 0) return '';

    const singleWordRatio: Record<string, number> = {};
    for (const f of fields) {
        const nonEmpty = (examples[f] || []).filter(v => v.trim() !== '');
        if (nonEmpty.length === 0) {
            singleWordRatio[f] = 0;
            continue;
        }
        const singleCount = nonEmpty.filter(v => !/\s/.test(v.trim())).length;
        singleWordRatio[f] = singleCount / nonEmpty.length;
    }

    const candidates = fields.filter(f => singleWordRatio[f] >= 0.5);

    if (candidates.length === 1) return candidates[0];

    const preferred = PREFERRED_FIELD_NAMES[lang] || PREFERRED_FIELD_NAMES.FI;
    const pool = candidates.length > 0 ? candidates : fields;
    for (const hint of preferred) {
        const match = pool.find(f => f.toLowerCase().includes(hint.toLowerCase()));
        if (match) return match;
    }

    if (candidates.length > 0) return candidates[0];

    // No single-word fields and no name hints - pick whichever field at least
    // had any non-empty content, falling back to the first.
    const withContent = fields.find(f => (examples[f] || []).some(v => v.trim() !== ''));
    return withContent || fields[0];
}

type AnkiStage = 'loading' | 'decks' | 'fields' | 'running';
const ANKI_STAGE_IDS: Record<AnkiStage, string> = {
    loading: 'anki-import-stage-loading',
    decks:   'anki-import-stage-decks',
    fields:  'anki-import-stage-fields',
    running: 'anki-import-stage-running',
};

function showAnkiStage(stage: AnkiStage): void {
    for (const s of Object.keys(ANKI_STAGE_IDS) as AnkiStage[]) {
        document.getElementById(ANKI_STAGE_IDS[s])?.classList.toggle('hidden', s !== stage);
    }
}

function openAnkiImportModal(): void {
    openAnkiModal(false);
}

// Quick-action "Sync from Anki" entry point. Same setup as the manual flow,
// but flags `syncMode = true` so once discovery completes we skip past the
// deck picker and field-picker stages and go straight to import using the
// saved prefs. Fails over to the manual flow if discovery turns up no
// matching decks.
// Quick-action sync flow. Doesn't show the "Connect to Anki" modal up
// front - instead surfaces the replace-mode confirmation dialog (if
// applicable) with a status indicator that flips from a spinner to a check
// mark once discovery completes. The full modal only appears at the running
// stage, or when discovery surfaces a state change that needs review.
async function openAnkiSyncModal(): Promise<void> {
    // Disable the trigger button for the duration of the sync so a frantic
    // double-click can't kick off two parallel imports. Re-enabled in the
    // finally below - guarantees the button isn't left stuck on any error
    // or early-return path.
    const syncBtn = document.getElementById('vocab-anki-sync') as HTMLButtonElement | null;
    if (syncBtn) syncBtn.disabled = true;
    try {
        await runAnkiSyncFlow();
    } finally {
        if (syncBtn) syncBtn.disabled = false;
    }
}

// The replace-mode confirmation must describe what the current
// preserve-manual setting will actually do: in the default preserve-manual
// mode, textbox/file words survive the sync, and warning that they'll be
// removed trains users to distrust (and disable) the safe setting.
function ankiReplaceConfirmMessage(langName: string, preserveManual: boolean): string {
    if (preserveManual) {
        return `This will sync your ${langName} Anki-imported known-words to exactly what's in the selected Anki decks. Words you added through the textbox or a file will be kept; Anki-imported words not in this selection will be removed.`;
    }
    return `This will sync your ${langName} known-words to exactly what's in the selected Anki decks. Forms not in this selection - including ones you added through the textbox or a file - will be removed.`;
}

async function runAnkiSyncFlow(): Promise<void> {
    const prefs = loadAnkiPrefs(state.activeLanguage);
    // Sync needs a prior successful import and at least one saved deck.
    // Anything else routes to the manual flow.
    if (!prefs.lastSyncAt || prefs.decks.length === 0) {
        openAnkiModal(false);
        return;
    }

    initializeAnkiState(prefs, /* sync */ true);
    const sessionID = ankiImport.sessionID;

    // Kick off discovery immediately - runs concurrently with whatever dialog
    // is shown so the user never waits for sequential steps. The promise
    // resolves to a structured result rather than throwing so the dialog can
    // surface "Anki ready" vs an actionable error without separate paths.
    const discovery = runSyncDiscovery(sessionID);

    const needsConfirm = ankiImport.replaceMode && !prefs.replaceConfirmSkip;
    let validation: SyncDiscoveryResultOrFailure;
    let dialogConfirmed = true;

    if (needsConfirm) {
        const langName = languageName(ankiImport.lang);
        // No rememberLabel here - the "Skip confirmation on next sync" toggle
        // lives below the sync button on the vocab page now, so the dialog
        // stays focused on the confirm action.
        const dialog = await showConfirmWithStatus<SyncDiscoveryResultOrFailure>({
            title:         `Replace ${langName} vocabulary?`,
            message:       ankiReplaceConfirmMessage(langName, ankiImport.preserveManualOnReplace),
            confirmLabel:  'Sync and replace',
            danger:        true,
            loadingText:   'Checking Anki…',
        }, discovery, (val) => val.ok
            ? { state: 'success', text: 'Anki ready.' }
            : { state: 'error',   text: val.detail });
        dialogConfirmed = dialog.confirmed;
        // status is the SyncDiscoveryResultOrFailure from runSyncDiscovery -
        // undefined only if the promise itself failed (shouldn't happen
        // since runSyncDiscovery catches everything).
        validation = dialog.status || { ok: false, reason: 'connect-failed', detail: 'Discovery did not complete.' };
        // If validation failed, fall through to the failure-handling
        // branch below regardless of whether the user cancelled - the
        // Confirm button was disabled so they could only cancel anyway.
        if (validation.ok && !dialogConfirmed) return; // user cancelled a healthy validation
    } else {
        // No confirm dialog → the import modal IS the immediate feedback.
        // Open it at the loading stage with the sync-flavoured "Syncing
        // from Anki…" label so the user sees something the moment they
        // click. Once discovery completes we transition to the running
        // stage (or to a manual stage on a state-change error).
        openAnkiModalAtStage('loading');
        const loadingMsg = document.getElementById('anki-import-loading-msg');
        if (loadingMsg) loadingMsg.textContent = 'Syncing from Anki…';
        validation = await discovery;
        if (!validation.ok && validation.reason === 'cancelled') return;
    }

    if (isAnkiImportCancelled(sessionID)) return;
    if (!validation.ok) {
        if (validation.reason === 'cancelled') return;
        // Discovery turned up something the user should see - open the modal
        // in the appropriate manual-flow stage with the toast we'd normally
        // show in the auto-advance path.
        if (validation.reason === 'connect-failed') {
            showToast(validation.detail || 'Could not reach Anki.', 'error');
            openAnkiSetupModal();
            return;
        }
        // Deck-related issues (missing decks, fully empty selection) route to
        // the deck-picker stage so the user can re-select. A model-set change
        // routes to the field-picker stage so they can review the new card
        // types.
        const stage = validation.reason === 'model-changed' ? 'fields' : 'decks';
        openAnkiModalAtStage(stage);
        showToast(validation.detail || 'Anki state has changed. Review your selection.', 'info', 6000);
        return;
    }

    // All clear - show the modal at the running stage and execute the
    // import. The note snapshots are already in memory from discovery.
    // Flag the run as already-confirmed so runAnkiImport doesn't pop a
    // second replace dialog on top of the one the user just dismissed.
    if (needsConfirm) ankiImport.replaceConfirmedThisRun = true;
    openAnkiModalAtStage('running');
    // Await the import so the sync-button disabled-window in
    // openAnkiSyncModal's finally extends through the entire run.
    await runAnkiImport();
}

function openAnkiModal(sync: boolean): void {
    const modal = document.getElementById('anki-import-modal');
    if (!modal) return;
    initializeAnkiState(loadAnkiPrefs(state.activeLanguage), sync);
    modal.classList.remove('hidden');
    showAnkiStage('loading');
    const loadingMsg = document.getElementById('anki-import-loading-msg');
    if (loadingMsg) loadingMsg.textContent = sync ? 'Syncing from Anki…' : 'Connecting to AnkiConnect…';
    void connectAndLoadDecks();
}

// Pre-populate `ankiImport` state from saved prefs without touching the DOM.
// Shared between the manual and the silent (quick-sync) entry points.
function initializeAnkiState(prefs: AnkiImportPrefs, sync: boolean): void {
    ankiImport.abortController?.abort();
    ankiImport.sessionID += 1;
    ankiImport.open = true;
    ankiImport.cancelRequested = false;
    ankiImport.abortController = null;
    ankiImport.lang = state.activeLanguage;
    ankiImport.filter = prefs.filter;
    ankiImport.selected = new Set(prefs.decks);
    ankiImport.fieldByModel = { ...prefs.fieldByModel };
    ankiImport.includeNew = prefs.includeNew;
    ankiImport.includeSuspended = prefs.includeSuspended;
    ankiImport.replaceMode = prefs.replaceMode;
    ankiImport.preserveManualOnReplace = prefs.preserveManualOnReplace;
    ankiImport.syncMode = sync;
    ankiImport.allNotes = [];
    ankiImport.expanded = new Set<string>();
}

function isAnkiImportCancelled(sessionID: number): boolean {
    return ankiImport.cancelRequested || ankiImport.sessionID !== sessionID;
}

// Open the modal at a specific stage. Used by the sync flow once discovery
// has populated `ankiImport.allNotes` etc - we skip the "loading" stage
// because there's nothing left to load.
function openAnkiModalAtStage(stage: AnkiStage): void {
    const modal = document.getElementById('anki-import-modal');
    if (!modal) return;
    modal.classList.remove('hidden');
    // The sync flow has already populated state but didn't render any
    // section - fill in everything the target stage needs to look right.
    if (stage === 'decks') {
        // Build the deck tree from the deckNames we cached during discovery.
        if (ankiImport.tree.length === 0) {
            ankiImport.tree = buildAnkiDeckTree(ankiImport.deckNames);
        }
        // Auto-expand ancestors of every preselected deck so they're
        // visible without the user having to drill in.
        for (const deck of ankiImport.selected) {
            for (const ancestor of ancestorPaths(deck)) ankiImport.expanded.add(ancestor);
        }
        renderAnkiFilter();
        renderAnkiDeckTree();
        renderAnkiDeckSummary();
    } else if (stage === 'fields') {
        renderAnkiFieldPickers();
        renderAnkiImportEstimate();
    } else if (stage === 'running') {
        const msg = document.getElementById('anki-import-running-msg');
        const bar = document.getElementById('anki-import-progress-bar');
        if (msg) msg.textContent = 'Starting…';
        if (bar) bar.style.width = '0%';
    }
    showAnkiStage(stage);
}

interface SyncDiscoveryResult {
    ok:     true;
}
interface SyncDiscoveryFailure {
    ok:     false;
    reason: 'connect-failed' | 'deck-missing' | 'model-changed' | 'empty-selection' | 'cancelled';
    detail: string;
}
type SyncDiscoveryResultOrFailure = SyncDiscoveryResult | SyncDiscoveryFailure;

// Runs the full discovery pipeline silently (no modal side effects beyond
// populating `ankiImport.allNotes` / `ankiImport.fieldByModel` / etc). Used
// by the quick-sync flow. Mirrors connectAndLoadDecks +
// loadAnkiModelsForSelection but condensed and returns a structured result
// instead of branching into stages.
async function runSyncDiscovery(sessionID: number): Promise<SyncDiscoveryResultOrFailure> {
    const cancelled = (): SyncDiscoveryFailure => ({ ok: false, reason: 'cancelled', detail: '' });
    try {
        await ankiInvoke<number>('version');
        if (isAnkiImportCancelled(sessionID)) return cancelled();
        const deckNames = await ankiInvoke<string[]>('deckNames');
        if (isAnkiImportCancelled(sessionID)) return cancelled();
        ankiImport.deckNames = deckNames;
        ankiImport.tree = buildAnkiDeckTree(deckNames);
        const valid = new Set(deckNames);
        const savedDecks = Array.from(ankiImport.selected);
        const missingDecks = savedDecks.filter(d => !valid.has(d));
        for (const d of missingDecks) ankiImport.selected.delete(d);
        if (ankiImport.selected.size === 0) {
            return { ok: false, reason: 'empty-selection', detail: missingDecks.length > 0
                ? `${missingDecks.length} previously-imported deck${missingDecks.length === 1 ? '' : 's'} no longer exist in Anki. Pick a new selection.`
                : 'No previously-imported decks exist in Anki any more.' };
        }
        if (missingDecks.length > 0) {
            return { ok: false, reason: 'deck-missing', detail: `${missingDecks.length} previously-imported deck${missingDecks.length === 1 ? '' : 's'} no longer exist${missingDecks.length === 1 ? 's' : ''} in Anki. Review your selection.` };
        }

        // Fetch notes (all + studied + non-suspended sets per deck).
        const perDeck = await findSelectedAnkiNotes();
        if (isAnkiImportCancelled(sessionID)) return cancelled();
        const studiedSet = new Set<number>();
        const notSuspendedSet = new Set<number>();
        const seenIDs = new Set<number>();
        const allIDs: number[] = [];
        for (const { all, studied, notSuspended } of perDeck) {
            for (const id of all) {
                if (seenIDs.has(id)) continue;
                seenIDs.add(id);
                allIDs.push(id);
            }
            for (const id of studied) studiedSet.add(id);
            for (const id of notSuspended) notSuspendedSet.add(id);
        }

        const snapshots: AnkiNoteSnapshot[] = [];
        const CHUNK = 500;
        for (let i = 0; i < allIDs.length; i += CHUNK) {
            if (isAnkiImportCancelled(sessionID)) return cancelled();
            const chunk = allIDs.slice(i, i + CHUNK);
            const notes = await ankiInvoke<Array<{ noteId: number; modelName: string; fields: Record<string, { value: string }> }>>(
                'notesInfo',
                { notes: chunk },
            );
            if (isAnkiImportCancelled(sessionID)) return cancelled();
            for (const note of notes) {
                if (!note?.modelName) continue;
                const stripped: Record<string, string> = {};
                for (const [name, info] of Object.entries(note.fields || {})) {
                    stripped[name] = stripHtml(info.value || '');
                }
                snapshots.push({
                    noteId:    note.noteId,
                    modelName: note.modelName,
                    fields:    stripped,
                    studied:   studiedSet.has(note.noteId),
                    suspended: !notSuspendedSet.has(note.noteId),
                });
            }
        }
        ankiImport.allNotes = snapshots;

        const savedModelKeys = new Set(Object.keys(ankiImport.fieldByModel));
        const modelSet = new Set<string>();
        for (const n of snapshots) modelSet.add(n.modelName);
        const models = Array.from(modelSet).sort((a, b) => a.localeCompare(b));
        ankiImport.models = models;

        // Field lists per model.
        const fieldsByModel: Record<string, string[]> = {};
        await Promise.all(models.map(async (model) => {
            try {
                fieldsByModel[model] = await ankiInvoke<string[]>('modelFieldNames', { modelName: model });
            } catch {
                fieldsByModel[model] = [];
            }
        }));
        if (isAnkiImportCancelled(sessionID)) return cancelled();
        ankiImport.fieldsByModel = fieldsByModel;

        // Per-(model, field) examples - same as loadAnkiModelsForSelection,
        // also auto-picks a field for models the user hasn't seen yet.
        const examplesByModel: Record<string, Record<string, string[]>> = {};
        for (const model of models) {
            const fieldList = fieldsByModel[model] || [];
            const examples: Record<string, string[]> = {};
            for (const f of fieldList) examples[f] = [];
            for (const note of snapshots) {
                if (note.modelName !== model) continue;
                for (const f of fieldList) {
                    const v = (note.fields[f] || '').trim();
                    if (!v) continue;
                    const bucket = examples[f];
                    if (bucket.length < 2 && !bucket.includes(v)) bucket.push(v);
                }
            }
            examplesByModel[model] = examples;
            if (!(model in ankiImport.fieldByModel)) {
                ankiImport.fieldByModel[model] = pickBestField(fieldList, examples, ankiImport.lang);
            }
        }
        ankiImport.examplesByModel = examplesByModel;
        if (isAnkiImportCancelled(sessionID)) return cancelled();
        persistAnkiPrefs();

        // Detect model-set drift (new card type / removed one). Same contract
        // as the modal-driven sync flow.
        const newModels = models.filter(m => !savedModelKeys.has(m));
        const goneModels = Array.from(savedModelKeys).filter(m => !modelSet.has(m));
        if (newModels.length > 0 || goneModels.length > 0) {
            const parts: string[] = [];
            if (newModels.length > 0) parts.push(`${newModels.length} new card type${newModels.length === 1 ? '' : 's'}`);
            if (goneModels.length > 0) parts.push(`${goneModels.length} card type${goneModels.length === 1 ? '' : 's'} removed`);
            return { ok: false, reason: 'model-changed', detail: `Anki state has changed (${parts.join(', ')}). Review the field selection before syncing.` };
        }

        if (selectedAnkiNotes().length === 0) {
            return { ok: false, reason: 'empty-selection', detail: 'No notes match the current selection.' };
        }

        return { ok: true };
    } catch (err: unknown) {
        const msg = err && (err as { message?: string }).message
            ? (err as { message: string }).message
            : 'Failed to reach Anki.';
        return { ok: false, reason: 'connect-failed', detail: msg };
    }
}

function closeAnkiImportModal(): void {
    ankiImport.cancelRequested = true;
    ankiImport.abortController?.abort();
    ankiImport.abortController = null;
    ankiImport.open = false;
    document.getElementById('anki-import-modal')?.classList.add('hidden');
}

async function connectAndLoadDecks(): Promise<void> {
    const loadingMsg = document.getElementById('anki-import-loading-msg');
    try {
        await ankiInvoke<number>('version');
        if (loadingMsg) loadingMsg.textContent = 'Fetching decks…';
        const deckNames = await ankiInvoke<string[]>('deckNames');
        ankiImport.deckNames = deckNames;
        ankiImport.tree = buildAnkiDeckTree(deckNames);
        // Forget previously-selected decks that no longer exist.
        const valid = new Set(deckNames);
        // Snapshot which saved decks no longer exist BEFORE dropping them.
        // The sync flow uses that to bail to the manual picker rather than
        // silently importing a smaller set than the user expects.
        const savedDecks = Array.from(ankiImport.selected);
        const missingDecks = savedDecks.filter(d => !valid.has(d));
        for (const d of missingDecks) ankiImport.selected.delete(d);
        // Sync mode: route to the manual picker on ANY state mismatch
        // (missing deck, or zero remaining decks). This is the "no surprises"
        // contract - the user explicitly hit Sync, they should review changes
        // before we apply a destructive replace. The deck-picker stage opens
        // pre-populated with whatever still exists.
        if (ankiImport.syncMode) {
            if (missingDecks.length > 0 || ankiImport.selected.size === 0) {
                ankiImport.syncMode = false;
                const msg = missingDecks.length > 0
                    ? `${missingDecks.length} previously-imported deck${missingDecks.length === 1 ? '' : 's'} no longer exist${missingDecks.length === 1 ? 's' : ''} in Anki. Review your selection.`
                    : 'No previously-imported decks exist in Anki any more. Pick a new selection.';
                showToast(msg, 'info', 5000);
                // Fall through to the manual deck picker below.
            } else {
                void loadAnkiModelsForSelection();
                return;
            }
        }
        ankiImport.syncMode = false; // sync prereqs not met → manual flow
        // Expand ancestors of every preselected deck so the user sees them
        // immediately rather than having to drill in.
        for (const deck of ankiImport.selected) {
            for (const ancestor of ancestorPaths(deck)) ankiImport.expanded.add(ancestor);
        }
        showAnkiStage('decks');
        renderAnkiFilter();
        renderAnkiDeckTree();
        renderAnkiDeckSummary();
    } catch (err: any) {
        closeAnkiImportModal();
        showToast(err.message || 'Failed to connect to Anki.', 'error');
        openAnkiSetupModal();
    }
}

// The selected decks that need a `deck:"X"` search of their own. That search
// already returns the notes of every deck inside X, and AnkiConnect accepts only
// about one call per 25 ms, so a deck is left out when a deck it sits in comes
// earlier in the selection. "Earlier" keeps the notes in the same order as
// searching every deck: that order decides the example words and the field
// picked for a card type. Kept as they are: decks inside "filtered" or "current"
// (Anki reads those two names as commands, not as a parent deck) and quoted names.
async function findSelectedAnkiNotes() {
    const { selected, deckNames, sessionID } = ankiImport;
    const literal = (name: string) => name.replace(/["\\*]/g, '\\$&');
    // A checked parent includes its own notes. Exclude only the unchecked
    // branches. A rechecked grandchild below a gap needs a separate search.
    function selectedParents(name: string): string[] {
        const parents: string[] = [];
        for (const parent of ancestorPaths(name).reverse()) {
            if (!selected.has(parent)) break;
            parents.push(parent);
        }
        return parents;
    }
    const exclusions = new Map<string, string>();
    for (const name of deckNames) {
        if (selected.has(name)) continue;
        for (const parent of selectedParents(name)) {
            exclusions.set(parent, (exclusions.get(parent) || '') + ` -deck:"${literal(name)}"`);
        }
    }
    const earlier = new Set<string>();
    const decks = Array.from(selected).filter(name => {
        const covered = selectedParents(name).some(outer => earlier.has(outer));
        earlier.add(name);
        return !covered || /^(filtered|current)::|"/i.test(name);
    });
    const queries = decks.flatMap(name => {
        const query = 'deck:"' + literal(name) + '"' + (exclusions.get(name) || '');
        return [query, query + ' -is:new', query + ' -is:suspended'];
    });
    // Multi runs on Anki’s UI thread. Bound each turn to 20 decks and keep
    // deck order, since the first examples decide the default field.
    const found: number[][] = [];
    let batch = decks.length > 1;
    while (found.length < queries.length) {
        if (isAnkiImportCancelled(sessionID)) return [];
        const group = queries.slice(found.length, found.length + (batch ? 60 : 3));
        if (!batch) {
            found.push(...await Promise.all(group.map(query => ankiInvoke<number[]>('findNotes', { query }))));
            continue;
        }
        let replies: AnkiResponse<number[]>[];
        try {
            const actions = group.map(query => ({ action: 'findNotes', version: 6, params: { query } }));
            replies = await ankiInvoke('multi', { actions });
        } catch (err) {
            if (!(err instanceof Error) || err.message !== 'AnkiConnect: unsupported action') throw err;
            batch = false;
            continue;
        }
        // Never replace a learner's words with an incomplete search.
        if (!Array.isArray(replies) || replies.length !== group.length) throw new Error('Incomplete Anki search.');
        for (const reply of replies) {
            if (reply?.error) throw new Error('AnkiConnect: ' + reply.error);
            if (!Array.isArray(reply?.result) || !reply.result.every(Number.isSafeInteger)) throw new Error('Invalid Anki search.');
            found.push(reply.result);
        }
    }
    return decks.map((_, i) => ({ all: found[i * 3], studied: found[i * 3 + 1], notSuspended: found[i * 3 + 2] }));
}

function ancestorPaths(deckName: string): string[] {
    const parts = deckName.split('::');
    const out: string[] = [];
    for (let i = 1; i < parts.length; i++) out.push(parts.slice(0, i).join('::'));
    return out;
}

function renderAnkiFilter(): void {
    const input = document.getElementById('anki-import-filter') as HTMLInputElement | null;
    if (input && input.value !== ankiImport.filter) input.value = ankiImport.filter;
}

// Split filter on `|` and treat each chunk as a case-insensitive substring.
// Matches the way the user expressed the default ("estonian|eesti") without
// forcing them to know regex.
function deckMatchesFilter(name: string, filter: string): boolean {
    const f = filter.trim().toLowerCase();
    if (!f) return true;
    const haystack = name.toLowerCase();
    return f.split('|').some(part => part.trim() !== '' && haystack.includes(part.trim()));
}

// A node is visible if it (or any descendant) matches the filter. We compute
// this once per render so descendants of a matching ancestor still show even
// if their leaf name doesn't itself match.
function collectVisible(tree: AnkiDeckNode[], filter: string): Set<string> {
    const visible = new Set<string>();
    const walk = (node: AnkiDeckNode): boolean => {
        let anyDescendantMatches = false;
        for (const child of node.children) {
            if (walk(child)) anyDescendantMatches = true;
        }
        const matches = deckMatchesFilter(node.fullName, filter) || anyDescendantMatches;
        if (matches) visible.add(node.fullName);
        return matches;
    };
    for (const node of tree) walk(node);
    return visible;
}

function renderAnkiDeckTree(): void {
    const container = document.getElementById('anki-import-tree');
    const empty = document.getElementById('anki-import-tree-empty');
    if (!container || !empty) return;

    const visible = collectVisible(ankiImport.tree, ankiImport.filter);
    if (visible.size === 0) {
        container.innerHTML = '';
        empty.classList.remove('hidden');
        return;
    }
    empty.classList.add('hidden');

    const renderNode = (node: AnkiDeckNode, depth: number): string => {
        if (!visible.has(node.fullName)) return '';
        const hasChildren = node.children.length > 0;
        // Auto-expand a folder when filter is active so matches deeper in the
        // tree aren't hidden by collapsed parents.
        const filterActive = ankiImport.filter.trim() !== '';
        const expanded = ankiImport.expanded.has(node.fullName) || filterActive;
        const checked = ankiImport.selected.has(node.fullName);
        const id = `anki-deck-${node.fullName.replace(/[^A-Za-z0-9_-]/g, '_')}`;
        const children = hasChildren && expanded
            ? `<div class="anki-deck-children">${node.children.map(c => renderNode(c, depth + 1)).join('')}</div>`
            : '';
        return `<div class="anki-deck-row" style="--anki-depth: ${depth};" role="treeitem">
            <button type="button" class="anki-deck-toggle${hasChildren ? '' : ' is-leaf'}" data-deck-toggle="${escapeAttr(node.fullName)}" aria-label="${expanded ? 'Collapse' : 'Expand'} ${escapeAttr(node.name)}">
                ${hasChildren ? (expanded ? '▾' : '▸') : ''}
            </button>
            <label class="anki-deck-label">
                <input type="checkbox" class="anki-deck-check" data-deck-check="${escapeAttr(node.fullName)}" id="${id}" ${checked ? 'checked' : ''} />
                <span class="anki-deck-name">${escapeHtml(node.name)}</span>
            </label>
        </div>${children}`;
    };

    container.innerHTML = ankiImport.tree.map(n => renderNode(n, 0)).join('');
}

function renderAnkiDeckSummary(): void {
    const el = document.getElementById('anki-import-deck-summary');
    if (!el) return;
    const n = ankiImport.selected.size;
    el.textContent = n === 0
        ? 'No decks selected.'
        : `${n.toLocaleString()} deck${n === 1 ? '' : 's'} selected.`;
}

function persistAnkiPrefs(): void {
    // Preserve lastSyncAt + replaceConfirmSkip across writes - those are
    // managed by separate code paths (successful import / dismiss-dialog).
    const existing = loadAnkiPrefs(ankiImport.lang);
    saveAnkiPrefs(ankiImport.lang, {
        filter:                  ankiImport.filter,
        decks:                   Array.from(ankiImport.selected),
        fieldByModel:            ankiImport.fieldByModel,
        includeNew:              ankiImport.includeNew,
        includeSuspended:        ankiImport.includeSuspended,
        replaceMode:             ankiImport.replaceMode,
        preserveManualOnReplace: ankiImport.preserveManualOnReplace,
        lastSyncAt:              existing.lastSyncAt,
        replaceConfirmSkip:      existing.replaceConfirmSkip,
    });
}

function recordReplaceConfirmSkip(): void {
    const prefs = loadAnkiPrefs(ankiImport.lang);
    prefs.replaceConfirmSkip = true;
    saveAnkiPrefs(ankiImport.lang, prefs);
}

function recordAnkiSyncTime(): void {
    const prefs = loadAnkiPrefs(ankiImport.lang);
    prefs.lastSyncAt = Date.now();
    saveAnkiPrefs(ankiImport.lang, prefs);
}

function onAnkiFilterInput(value: string): void {
    ankiImport.filter = value;
    renderAnkiDeckTree();
    persistAnkiPrefs();
}

function onAnkiDeckToggle(fullName: string): void {
    if (ankiImport.expanded.has(fullName)) ankiImport.expanded.delete(fullName);
    else ankiImport.expanded.add(fullName);
    renderAnkiDeckTree();
}

function findAnkiNode(roots: AnkiDeckNode[], fullName: string): AnkiDeckNode | null {
    for (const node of roots) {
        if (node.fullName === fullName) return node;
        const hit = findAnkiNode(node.children, fullName);
        if (hit) return hit;
    }
    return null;
}

function collectAnkiSubtree(node: AnkiDeckNode): string[] {
    const out: string[] = [node.fullName];
    for (const child of node.children) out.push(...collectAnkiSubtree(child));
    return out;
}

// Checking a parent deck cascades to every descendant, and unchecking
// cascades the same way. This matches the user's mental model: "select the
// Estonian folder" means "import everything under Estonian", not just the
// parent placeholder deck (which often has zero notes of its own).
function onAnkiDeckCheck(fullName: string, checked: boolean): void {
    const node = findAnkiNode(ankiImport.tree, fullName);
    const names = node ? collectAnkiSubtree(node) : [fullName];
    if (checked) {
        for (const name of names) ankiImport.selected.add(name);
    } else {
        for (const name of names) ankiImport.selected.delete(name);
    }
    // Re-render so cascaded descendant checkboxes reflect the new state.
    renderAnkiDeckTree();
    renderAnkiDeckSummary();
    persistAnkiPrefs();
}

// Step 2: discover the note models (card types) used in the user's selected
// decks, then ask which field of each model holds the word. We sample a
// handful of notes per deck rather than every note - fast enough that even a
// 50-deck selection feels instant, and we'd never offer the user a field that
// no real note has, since `modelFieldNames` returns the canonical schema.
async function loadAnkiModelsForSelection(): Promise<void> {
    const sessionID = ankiImport.sessionID;
    const summary = document.getElementById('anki-import-field-summary');
    if (summary) summary.textContent = 'Inspecting card types…';
    showAnkiStage('fields');
    const fieldsContainer = document.getElementById('anki-import-fields');
    if (fieldsContainer) fieldsContainer.innerHTML = '';

    try {
        // For each selected deck, fetch the full note set plus two subsets:
        //   - "studied"      = notes with at least one non-new card (-is:new)
        //   - "notSuspended" = notes with at least one non-suspended card
        // We invert the suspended set so the snapshot's `suspended` flag is
        // true only when every card on the note is paused.
        const perDeck = await findSelectedAnkiNotes();
        if (isAnkiImportCancelled(sessionID)) return;
        const studiedSet = new Set<number>();
        const notSuspendedSet = new Set<number>();
        const allIDsSeen = new Set<number>();
        const allIDs: number[] = [];
        for (const { all, studied, notSuspended } of perDeck) {
            for (const id of all) {
                if (allIDsSeen.has(id)) continue;
                allIDsSeen.add(id);
                allIDs.push(id);
            }
            for (const id of studied) studiedSet.add(id);
            for (const id of notSuspended) notSuspendedSet.add(id);
        }

        // Fetch every note in the selected decks (chunked to keep payloads
        // reasonable). We need the full data - not just a sample - so that
        // (a) rare models that only appear later don't go missing and (b) the
        // estimate at the bottom of step 2 reflects the real set, not a
        // projection.
        const snapshots: AnkiNoteSnapshot[] = [];
        const CHUNK = 500;
        for (let i = 0; i < allIDs.length; i += CHUNK) {
            const chunk = allIDs.slice(i, i + CHUNK);
            const notes = await ankiInvoke<Array<{ noteId: number; modelName: string; fields: Record<string, { value: string }> }>>(
                'notesInfo',
                { notes: chunk },
            );
            for (const note of notes) {
                if (!note?.modelName) continue;
                const stripped: Record<string, string> = {};
                for (const [name, info] of Object.entries(note.fields || {})) {
                    stripped[name] = stripHtml(info.value || '');
                }
                snapshots.push({
                    noteId:    note.noteId,
                    modelName: note.modelName,
                    fields:    stripped,
                    studied:   studiedSet.has(note.noteId),
                    suspended: !notSuspendedSet.has(note.noteId),
                });
            }
            if (summary) {
                const scanned = Math.min(i + CHUNK, allIDs.length);
                summary.textContent = `Inspecting card types… (${scanned.toLocaleString()} / ${allIDs.length.toLocaleString()} notes scanned)`;
            }
        }
        ankiImport.allNotes = snapshots;

        // Enumerate models from the full set (not just a sample) and grab
        // each model's canonical field list. modelFieldNames is the source
        // of truth for which fields exist and in what order - sampled notes
        // may omit empty fields entirely depending on the model definition.
        const modelSet = new Set<string>();
        for (const n of snapshots) modelSet.add(n.modelName);
        const models = Array.from(modelSet).sort((a, b) => a.localeCompare(b));
        ankiImport.models = models;

        const fieldsByModel: Record<string, string[]> = {};
        await Promise.all(models.map(async (model) => {
            try {
                const fields = await ankiInvoke<string[]>('modelFieldNames', { modelName: model });
                fieldsByModel[model] = fields;
            } catch {
                fieldsByModel[model] = [];
            }
        }));
        ankiImport.fieldsByModel = fieldsByModel;

        // Snapshot the saved field-by-model keys BEFORE auto-pick mutates
        // them. Sync-mode change detection compares this against the
        // discovered model set so newly-added card types force a manual
        // review.
        const savedModelKeys = new Set(Object.keys(ankiImport.fieldByModel));

        // Build the per-(model, field) example list from the in-memory
        // snapshots, then auto-pick a field for any model the user hasn't
        // manually picked in a previous session. Saved picks always win.
        const examplesByModel: Record<string, Record<string, string[]>> = {};
        for (const model of models) {
            const fieldList = fieldsByModel[model] || [];
            const examples: Record<string, string[]> = {};
            for (const f of fieldList) examples[f] = [];
            for (const note of snapshots) {
                if (note.modelName !== model) continue;
                for (const f of fieldList) {
                    const v = (note.fields[f] || '').trim();
                    if (!v) continue;
                    const bucket = examples[f];
                    if (bucket.length < 2 && !bucket.includes(v)) bucket.push(v);
                }
            }
            examplesByModel[model] = examples;
            if (!(model in ankiImport.fieldByModel)) {
                ankiImport.fieldByModel[model] = pickBestField(fieldList, examples, ankiImport.lang);
            }
        }
        ankiImport.examplesByModel = examplesByModel;
        persistAnkiPrefs();

        renderAnkiFieldPickers();
        renderAnkiImportEstimate();

        // Sync mode: skip the manual confirmation and run the import using
        // the saved prefs - UNLESS Anki state has drifted in a way the user
        // should review. Specifically:
        //   - A new card type has appeared in the discovered set that
        //     wasn't in the saved fieldByModel
        //   - A previously-saved card type is no longer present
        // Either case routes back to the field-picker stage with a toast so
        // the user can decide whether to import the new model and what
        // field to use.
        if (ankiImport.syncMode) {
            // savedModelKeys may include models from earlier-different deck
            // selections, but if the deck set is unchanged it's exactly the
            // models the user previously saw.
            const discoveredSet = new Set(models);
            const newModels = models.filter(m => !savedModelKeys.has(m));
            const goneModels = Array.from(savedModelKeys).filter(m => !discoveredSet.has(m));

            if (newModels.length > 0 || goneModels.length > 0) {
                ankiImport.syncMode = false;
                const parts: string[] = [];
                if (newModels.length > 0) parts.push(`${newModels.length} new card type${newModels.length === 1 ? '' : 's'}`);
                if (goneModels.length > 0) parts.push(`${goneModels.length} card type${goneModels.length === 1 ? '' : 's'} removed`);
                showToast(`Anki state has changed (${parts.join(', ')}). Review the field selection before syncing.`, 'info', 6000);
                // Stay on the fields stage - the picker is already rendered.
                return;
            }

            if (selectedAnkiNotes().length > 0) {
                ankiImport.syncMode = false;
                void runAnkiImport();
            }
        }
    } catch (err: any) {
        if (summary) summary.textContent = err.message || 'Failed to read card types.';
        showToast(err.message || 'Failed to read card types from Anki.', 'error');
    }
}

// Label for the picker trigger button. Empty string = "Skip this card type",
// otherwise the field name itself.
function fieldDisplayLabel(field: string): string {
    return field === '' ? 'Skip this card type' : field;
}

function renderAnkiFieldPickers(): void {
    const container = document.getElementById('anki-import-fields');
    const summary = document.getElementById('anki-import-field-summary');
    if (!container || !summary) return;
    if (ankiImport.models.length === 0) {
        container.innerHTML = '<p class="anki-import-empty">No card types found in the selected decks.</p>';
        summary.textContent = '';
        return;
    }
    summary.textContent = `${ankiImport.models.length} card type${ankiImport.models.length === 1 ? '' : 's'} found.`;

    container.innerHTML = ankiImport.models.map(model => {
        const fields = ankiImport.fieldsByModel[model] || [];
        const examples = ankiImport.examplesByModel[model] || {};
        const current = ankiImport.fieldByModel[model] ?? '';
        // Skip option always sits at the top so an "ignore this card type"
        // choice is one click away. We attach data-examples even on real
        // fields so the hover-tooltip handler doesn't need a separate lookup.
        const options: string[] = [];
        options.push(renderFieldOption(model, '', current === '', []));
        for (const f of fields) {
            options.push(renderFieldOption(model, f, current === f, examples[f] || []));
        }
        return `<div class="anki-import-field-row" data-model-row="${escapeAttr(model)}">
            <div class="anki-import-field-label">${escapeHtml(model)}</div>
            <div class="field-picker" data-field-picker="${escapeAttr(model)}">
                <button type="button" class="field-picker-toggle" data-field-toggle="${escapeAttr(model)}" aria-haspopup="listbox" aria-expanded="false">
                    <span class="field-picker-current">${escapeHtml(fieldDisplayLabel(current))}</span>
                    <span class="field-picker-caret" aria-hidden="true"></span>
                </button>
                <ul class="field-picker-menu hidden" role="listbox" aria-label="Field for ${escapeAttr(model)}">
                    ${options.join('')}
                </ul>
            </div>
        </div>`;
    }).join('');
}

function renderFieldOption(model: string, field: string, isSelected: boolean, examples: string[]): string {
    // Encode examples in a data attribute so the hover handler can read them
    // without a separate state lookup. Newline-joined and escaped - the
    // showFieldExamplesTip handler splits on \n when rendering.
    const exAttr = examples.length > 0 ? escapeAttr(examples.join('\n')) : '';
    const label = fieldDisplayLabel(field);
    return `<li role="presentation">
        <button type="button" class="field-picker-option${isSelected ? ' is-active' : ''}" role="option" aria-selected="${isSelected ? 'true' : 'false'}" data-field-option="${escapeAttr(model)}" data-field-value="${escapeAttr(field)}" data-field-examples="${exAttr}">
            <span class="field-picker-option-label">${escapeHtml(label)}</span>
            ${isSelected ? '<span class="field-picker-option-check" aria-hidden="true">✓</span>' : ''}
        </button>
    </li>`;
}

function onAnkiFieldPick(model: string, field: string): void {
    ankiImport.fieldByModel[model] = field;
    persistAnkiPrefs();
    renderAnkiFieldPickers();
    renderAnkiImportEstimate();
}

// ── Anki import settings popup ─────────────────────────────────────────────
//
// All sync-affecting prefs live in a single popup so the user can tweak them
// from the vocab page (before clicking Sync) OR from step 2 of the import
// modal (during the manual flow). The popup reads the active language's
// prefs each time it opens; change handlers write back to prefs AND to
// ankiImport state so an open import modal sees the new values immediately.

function openAnkiSettingsModal(): void {
    const modal = document.getElementById('anki-settings-modal');
    if (!modal) return;
    renderAnkiSettings();
    modal.classList.remove('hidden');
}

function closeAnkiSettingsModal(): void {
    document.getElementById('anki-settings-modal')?.classList.add('hidden');
    // If the import modal is open at the fields stage, refresh the estimate
    // - toggle changes might have shifted what gets imported.
    if (ankiImport.open) renderAnkiImportEstimate();
}

function renderAnkiSettings(): void {
    const prefs = loadAnkiPrefs(state.activeLanguage);
    const setCb = (id: string, checked: boolean): void => {
        const cb = document.getElementById(id) as HTMLInputElement | null;
        if (cb) cb.checked = checked;
    };
    setCb('anki-settings-include-new',       prefs.includeNew);
    setCb('anki-settings-include-suspended', prefs.includeSuspended);
    setCb('anki-settings-replace-mode',      prefs.replaceMode);
    setCb('anki-settings-preserve-manual',   prefs.preserveManualOnReplace);
    setCb('anki-settings-skip-confirm',      prefs.replaceConfirmSkip);
    const preserveWrap = document.getElementById('anki-settings-preserve-manual-wrap');
    if (preserveWrap) preserveWrap.classList.toggle('expanded', prefs.replaceMode);
}

// Generic helper: update a single boolean pref + mirror it onto ankiImport
// state so any open import modal stays in sync.
function updateAnkiPref<K extends keyof AnkiImportPrefs>(key: K, value: AnkiImportPrefs[K]): void {
    const prefs = loadAnkiPrefs(state.activeLanguage);
    prefs[key] = value;
    saveAnkiPrefs(state.activeLanguage, prefs);
    // Mirror onto ankiImport so an open import modal's filter / estimate
    // reflect the change without waiting for a re-open.
    if (key === 'includeNew')              ankiImport.includeNew = value as boolean;
    if (key === 'includeSuspended')        ankiImport.includeSuspended = value as boolean;
    if (key === 'replaceMode')             ankiImport.replaceMode = value as boolean;
    if (key === 'preserveManualOnReplace') ankiImport.preserveManualOnReplace = value as boolean;
    // replaceConfirmSkip lives in prefs only - runAnkiImport reads it
    // directly at confirm time.
}

function onSettingsIncludeNewToggle(checked: boolean): void {
    updateAnkiPref('includeNew', checked);
}

function onSettingsIncludeSuspendedToggle(checked: boolean): void {
    updateAnkiPref('includeSuspended', checked);
}

function onSettingsReplaceModeToggle(checked: boolean): void {
    updateAnkiPref('replaceMode', checked);
    // The "Preserve manually-imported words" sub-option is only relevant
    // when Replace is on - animate it in/out via the .expanded class.
    const wrap = document.getElementById('anki-settings-preserve-manual-wrap');
    if (wrap) wrap.classList.toggle('expanded', checked);
}

function onSettingsPreserveManualToggle(checked: boolean): void {
    updateAnkiPref('preserveManualOnReplace', checked);
}

function onSettingsSkipConfirmToggle(checked: boolean): void {
    updateAnkiPref('replaceConfirmSkip', checked);
}

// Restore the five behavioural prefs to their out-of-the-box values for the
// active language. Filter / decks / fieldByModel / lastSyncAt are left
// untouched - "Reset defaults" is about the import behaviour, not which
// decks you've picked or whether you've synced before.
function onSettingsResetDefaults(): void {
    updateAnkiPref('includeNew', false);
    updateAnkiPref('includeSuspended', false);
    updateAnkiPref('replaceMode', false);
    updateAnkiPref('preserveManualOnReplace', true);
    updateAnkiPref('replaceConfirmSkip', false);
    renderAnkiSettings();
    if (ankiImport.open) renderAnkiImportEstimate();
}

// Returns the set of notes that would actually be imported given the current
// toggle + field choices. Used both for the estimate (count + unique word
// preview) and the import step itself, so the two can't drift.
function selectedAnkiNotes(): AnkiNoteSnapshot[] {
    return ankiImport.allNotes.filter(note => {
        if (!ankiImport.includeNew && !note.studied) return false;
        if (!ankiImport.includeSuspended && note.suspended) return false;
        const field = ankiImport.fieldByModel[note.modelName];
        if (!field) return false;
        return (note.fields[field] || '').trim() !== '';
    });
}

// Run the same surface-form extraction + dedupe the actual import does. With
// every snapshot already in memory this is a few milliseconds even for many
// thousand notes.
function estimateImportWords(notes: AnkiNoteSnapshot[]): number {
    const seen = new Set<string>();
    for (const note of notes) {
        const field = ankiImport.fieldByModel[note.modelName];
        if (!field) continue;
        const text = note.fields[field] || '';
        if (!text) continue;
        for (const raw of parseKnownWordsInput(text)) {
            const w = cleanAnkiSurfaceForm(raw);
            if (!w) continue;
            seen.add(w.toLocaleLowerCase());
        }
    }
    return seen.size;
}

function renderAnkiImportEstimate(): void {
    const el = document.getElementById('anki-import-estimate');
    if (!el) return;
    if (ankiImport.allNotes.length === 0) {
        el.textContent = '';
        return;
    }
    // Three filter steps, each attributed separately so no note ever shows up
    // under more than one reason:
    //   step 1: new-card toggle      → `afterNew`
    //   step 2: suspended toggle     → `afterSuspended`
    //   step 3: field-empty / Skip   → `active`
    const afterNew = ankiImport.allNotes.filter(n => ankiImport.includeNew || n.studied);
    const afterSuspended = afterNew.filter(n => ankiImport.includeSuspended || !n.suspended);
    const active = afterSuspended.filter(n => {
        const field = ankiImport.fieldByModel[n.modelName];
        if (!field) return false;
        return (n.fields[field] || '').trim() !== '';
    });
    const newExcluded       = ankiImport.allNotes.length - afterNew.length;
    const suspendedExcluded = afterNew.length - afterSuspended.length;
    const fieldSkipped      = afterSuspended.length - active.length;
    const words = estimateImportWords(active);

    const detailParts: string[] = [];
    if (newExcluded > 0) {
        detailParts.push(`${newExcluded.toLocaleString()} new card${newExcluded === 1 ? '' : 's'} excluded`);
    }
    if (suspendedExcluded > 0) {
        detailParts.push(`${suspendedExcluded.toLocaleString()} suspended card${suspendedExcluded === 1 ? '' : 's'} excluded`);
    }
    if (fieldSkipped > 0) {
        detailParts.push(`${fieldSkipped.toLocaleString()} note${fieldSkipped === 1 ? '' : 's'} with empty or skipped field`);
    }
    const detail = detailParts.length ? ' · ' + detailParts.join(' · ') : '';
    el.textContent = `${active.length.toLocaleString()} note${active.length === 1 ? '' : 's'} → ≈ ${words.toLocaleString()} word${words === 1 ? '' : 's'} to import${detail}`;
}

// ── Field-picker open/close + hover examples ───────────────────────────────

// Look up a field picker by model name without going through a CSS attribute
// selector. Anki ships with model names that contain spaces and parentheses
// (e.g. "Basic (and reversed card)"); CSS.escape on those would emit
// backslash-escapes that the browser then treats literally inside a quoted
// attribute selector, so the lookup silently returns nothing.
function findFieldPicker(model: string): HTMLElement | null {
    const els = document.querySelectorAll<HTMLElement>('[data-field-picker]');
    for (const el of Array.from(els)) {
        if (el.getAttribute('data-field-picker') === model) return el;
    }
    return null;
}

function toggleFieldPicker(model: string): void {
    closeAllFieldPickers(model);
    const picker = findFieldPicker(model);
    if (!picker) return;
    const menu = picker.querySelector<HTMLElement>('.field-picker-menu');
    const toggle = picker.querySelector<HTMLElement>('.field-picker-toggle');
    if (!menu || !toggle) return;
    const willOpen = menu.classList.contains('hidden');
    if (willOpen) {
        positionFieldPickerMenu(toggle, menu);
        menu.classList.remove('hidden');
        toggle.setAttribute('aria-expanded', 'true');
    } else {
        menu.classList.add('hidden');
        toggle.setAttribute('aria-expanded', 'false');
        hideFieldExamplesTip();
    }
}

// Anchor the fixed-position menu just below its toggle, matched to the
// toggle's width. If the menu would run off the bottom of the viewport,
// flip it above instead.
function positionFieldPickerMenu(toggle: HTMLElement, menu: HTMLElement): void {
    const rect = toggle.getBoundingClientRect();
    menu.style.left = `${rect.left}px`;
    menu.style.width = `${rect.width}px`;
    menu.style.top = `${rect.bottom + 4}px`;

    // Measure with visibility:hidden so the layout cost is paid without a
    // visible flash; then restore. The `hidden` class is left in place - the
    // caller flips it after we return.
    const prevVisibility = menu.style.visibility;
    menu.style.visibility = 'hidden';
    menu.classList.remove('hidden');
    const menuRect = menu.getBoundingClientRect();
    menu.classList.add('hidden');
    menu.style.visibility = prevVisibility;

    if (rect.bottom + 4 + menuRect.height > window.innerHeight - 8) {
        menu.style.top = `${Math.max(8, rect.top - menuRect.height - 4)}px`;
    }
}

function closeAllFieldPickers(except?: string): void {
    document.querySelectorAll<HTMLElement>('[data-field-picker]').forEach(picker => {
        if (except !== undefined && picker.getAttribute('data-field-picker') === except) return;
        picker.querySelector<HTMLElement>('.field-picker-menu')?.classList.add('hidden');
        picker.querySelector<HTMLElement>('.field-picker-toggle')?.setAttribute('aria-expanded', 'false');
    });
    hideFieldExamplesTip();
}

let fieldExamplesTip: HTMLElement | null = null;

function ensureFieldExamplesTip(): HTMLElement {
    if (fieldExamplesTip) return fieldExamplesTip;
    fieldExamplesTip = document.createElement('div');
    fieldExamplesTip.className = 'field-examples-tip';
    fieldExamplesTip.setAttribute('role', 'tooltip');
    document.body.appendChild(fieldExamplesTip);
    return fieldExamplesTip;
}

// Position the tooltip to the right of the hovered option so it doesn't
// overlap the dropdown itself. If the menu is too close to the right edge,
// flip the tooltip to the left of the menu.
function showFieldExamplesTip(option: HTMLElement): void {
    const data = option.getAttribute('data-field-examples') || '';
    if (!data) { hideFieldExamplesTip(); return; }
    const examples = data.split('\n').filter(Boolean);
    if (examples.length === 0) { hideFieldExamplesTip(); return; }

    const tip = ensureFieldExamplesTip();
    tip.innerHTML = `<div class="field-examples-tip-title">Examples</div>` +
        examples.map(e => `<div class="field-examples-tip-row">${escapeHtml(e)}</div>`).join('');

    // Position relative to the parent picker so the tooltip stays anchored
    // even as the menu scrolls internally.
    const picker = option.closest<HTMLElement>('[data-field-picker]') || option;
    const rect = picker.getBoundingClientRect();
    tip.style.visibility = 'hidden';
    tip.classList.add('visible');
    const tipRect = tip.getBoundingClientRect();
    const margin = 12;
    const flipLeft = rect.right + tipRect.width + margin > window.innerWidth;
    if (flipLeft) {
        tip.style.left = `${rect.left - tipRect.width - margin}px`;
    } else {
        tip.style.left = `${rect.right + margin}px`;
    }
    // Vertically align with the hovered option, but clamp to viewport.
    const optionRect = option.getBoundingClientRect();
    let top = optionRect.top;
    const maxTop = window.innerHeight - tipRect.height - 8;
    if (top > maxTop) top = Math.max(8, maxTop);
    tip.style.top = `${top}px`;
    tip.style.visibility = '';
}

function hideFieldExamplesTip(): void {
    fieldExamplesTip?.classList.remove('visible');
}

// Step 3: actually run the import. For each selected deck, fetch all note IDs,
// then notesInfo in chunks (AnkiConnect handles big batches but chunking lets
// us update the progress bar). For each note, look up the field its model
// maps to (or skip if "Skip"). Extract the field text, run through the same
// parser as the textbox import so multi-word fields split sensibly.
async function runAnkiImport(): Promise<void> {
    const sessionID = ankiImport.sessionID;
    const runBtn = document.getElementById('anki-import-run') as HTMLButtonElement | null;
    const backBtn = document.getElementById('anki-import-back') as HTMLButtonElement | null;
    const detail = document.getElementById('anki-import-running-detail');
    const msg = document.getElementById('anki-import-running-msg');
    const bar = document.getElementById('anki-import-progress-bar');
    const doneActions = document.getElementById('anki-import-done-actions');

    // Skip-only sanity check.
    const usedModels = ankiImport.models.filter(m => (ankiImport.fieldByModel[m] || '').trim() !== '');
    if (usedModels.length === 0) {
        showToast('Pick a field for at least one card type, or set all to Skip and cancel.', 'error');
        return;
    }

    // Replace-mode confirmation: a destructive operation that deletes lemmas
    // not in the new selection (textbox/file-added lemmas survive when
    // preserve-manual mode is on, so the copy is keyed to that setting).
    // Skipped on a per-language basis once the user has explicitly checked
    // "Don't show this again" on the dialog. Also skipped when the
    // quick-sync flow has already shown its own status-bearing version of
    // the same dialog (replaceConfirmedThisRun).
    if (ankiImport.replaceMode && !ankiImport.replaceConfirmedThisRun) {
        const langName = languageName(ankiImport.lang);
        const prefs = loadAnkiPrefs(ankiImport.lang);
        if (!prefs.replaceConfirmSkip) {
            const result = await showConfirmWithRemember({
                title:         `Replace ${langName} vocabulary?`,
                message:       ankiReplaceConfirmMessage(langName, ankiImport.preserveManualOnReplace),
                confirmLabel:  'Sync and replace',
                danger:        true,
                rememberLabel: "Don't show this again",
            });
            if (!result.confirmed) return;
            if (result.remember) recordReplaceConfirmSkip();
        }
    }
    if (isAnkiImportCancelled(sessionID)) return;
    // Reset for the next run regardless of which path we took.
    ankiImport.replaceConfirmedThisRun = false;

    const abortController = new AbortController();
    ankiImport.abortController?.abort();
    ankiImport.abortController = abortController;

    if (runBtn) runBtn.disabled = true;
    if (backBtn) backBtn.disabled = true;
    showAnkiStage('running');
    if (msg) msg.textContent = 'Fetching notes…';
    if (bar) bar.style.width = '0%';
    if (doneActions) doneActions.classList.add('hidden');

    persistAnkiPrefs();

    try {
        // The note snapshots - including the studied/new flag - were fetched
        // during discovery, so we don't hit Anki again here. The filter
        // applies both the toggle and the per-model field choice.
        const notes = selectedAnkiNotes();
        if (notes.length === 0) {
            if (msg) msg.textContent = 'No notes match the current selection.';
            if (detail) {
                // Diagnose which filter is responsible so the user knows
                // which toggle (or field choice) to revisit.
                const hasNew       = ankiImport.allNotes.some(n => !n.studied);
                const hasSuspended = ankiImport.allNotes.some(n => n.suspended);
                if (ankiImport.allNotes.length === 0) {
                    detail.textContent = 'Selected decks are empty.';
                } else if (!ankiImport.includeNew && hasNew && !ankiImport.allNotes.some(n => n.studied)) {
                    detail.textContent = 'Every note in the selected decks is still "new" - turn on “Mark new cards as known” to import them.';
                } else if (!ankiImport.includeSuspended && hasSuspended && !ankiImport.allNotes.some(n => !n.suspended)) {
                    detail.textContent = 'Every note in the selected decks is suspended - turn on “Include suspended cards” to import them.';
                } else {
                    detail.textContent = 'No notes had a non-empty value for the chosen fields.';
                }
            }
            if (doneActions) doneActions.classList.remove('hidden');
            return;
        }

        // Process snapshots in chunks so the progress bar still moves on
        // very large imports. The work is in-memory and fast - the chunk
        // boundary mostly exists to keep the UI thread responsive.
        const CHUNK = 500;
        const seen = new Set<string>();
        const words: string[] = [];
        for (let i = 0; i < notes.length; i += CHUNK) {
            if (isAnkiImportCancelled(sessionID)) return;
            const chunk = notes.slice(i, i + CHUNK);
            for (const note of chunk) {
                const field = ankiImport.fieldByModel[note.modelName];
                if (!field) continue;
                const text = note.fields[field] || '';
                if (!text) continue;
                for (const raw of parseKnownWordsInput(text)) {
                    const w = cleanAnkiSurfaceForm(raw);
                    if (!w) continue;
                    const key = w.toLocaleLowerCase();
                    if (seen.has(key)) continue;
                    seen.add(key);
                    words.push(w);
                }
            }
            const processed = Math.min(i + CHUNK, notes.length);
            const pct = Math.round((processed / notes.length) * 100);
            if (bar) bar.style.width = `${pct}%`;
            if (detail) detail.textContent = `${processed.toLocaleString()} / ${notes.length.toLocaleString()} notes processed`;
            // Yield to the event loop so the progress bar repaints.
            await new Promise(r => setTimeout(r, 0));
            if (isAnkiImportCancelled(sessionID)) return;
        }

        if (words.length === 0) {
            if (msg) msg.textContent = 'No words extracted.';
            if (detail) detail.textContent = 'The chosen fields were empty for every note in the selected decks.';
            if (doneActions) doneActions.classList.remove('hidden');
            return;
        }

        if (msg) msg.textContent = ankiImport.replaceMode
            ? `Syncing ${words.length.toLocaleString()} words…`
            : `Importing ${words.length.toLocaleString()} words…`;

        if (isAnkiImportCancelled(sessionID)) return;
        if (ankiImport.replaceMode) {
            // scope='anki' (default) preserves words the user added through
            // the textbox / file / inspect / review flows; scope='all' wipes
            // every row not in the new Anki state.
            const scope = ankiImport.preserveManualOnReplace ? 'anki' : 'all';
            const data = await putKnownWords(words, scope, ankiImport.lang, abortController.signal);
            if (isAnkiImportCancelled(sessionID)) return;
            renderKnownWordsUnresolved(data.unresolved || []);
            if (msg) msg.textContent = 'Done.';
            if (detail) detail.textContent = describeReplaceResult(data);
            await loadKnownWords();
            knownWordsChanged();
            showToast('Vocabulary synced from Anki.', 'success');
        } else {
            // Additive Anki import - tag new rows so a later sync can diff
            // them. Manual rows (textbox/file/inspect/review) keep their
            // own source.
            const data = await postKnownWords(words, 'anki', ankiImport.lang, abortController.signal);
            if (isAnkiImportCancelled(sessionID)) return;
            renderKnownWordsUnresolved(data.unresolved || []);
            if (msg) msg.textContent = 'Done.';
            if (detail) detail.textContent = describeImportResult(data);
            await loadKnownWords();
            knownWordsChanged();
            showToast('Known words imported from Anki.', 'success');
        }

        // Record the successful run so the vocab page can offer the
        // one-click "Sync from Anki" shortcut next time.
        recordAnkiSyncTime();
        renderVocabAnkiSyncButton();

        if (doneActions) doneActions.classList.remove('hidden');
    } catch (err: any) {
        if (isAnkiImportCancelled(sessionID) || err?.name === 'AbortError') return;
        if (msg) msg.textContent = err.message || 'Import failed.';
        showToast(err.message || 'Failed to import from Anki.', 'error');
        if (doneActions) doneActions.classList.remove('hidden');
    } finally {
        if (ankiImport.abortController === abortController) ankiImport.abortController = null;
        if (!isAnkiImportCancelled(sessionID)) {
            if (runBtn) runBtn.disabled = false;
            if (backBtn) backBtn.disabled = false;
        }
    }
}

function openAnkiSetupModal(): void {
    const modal = document.getElementById('anki-setup-modal');
    if (!modal) return;

    // OS-aware Add-ons shortcut. Anki uses Cmd on macOS, Ctrl elsewhere.
    const shortcut = document.getElementById('anki-setup-shortcut');
    if (shortcut) {
        const isMac = /Mac|iPhone|iPad/.test(navigator.platform);
        shortcut.textContent = isMac ? '⌘+Shift+A' : 'Ctrl+Shift+A';
    }

    modal.classList.remove('hidden');
    document.getElementById('anki-setup-modal-done')?.focus();
}

function closeAnkiSetupModal(): void {
    document.getElementById('anki-setup-modal')?.classList.add('hidden');
}

async function copyAnkiSetupConfig(): Promise<void> {
    const source = document.getElementById('anki-setup-copy-source');
    const button = document.getElementById('anki-setup-copy-btn') as HTMLButtonElement | null;
    if (!source || !button) return;
    const text = source.textContent || '';
    try {
        await navigator.clipboard.writeText(text);
        const original = button.textContent || 'Copy';
        button.textContent = 'Copied!';
        button.disabled = true;
        setTimeout(() => {
            button.textContent = original;
            button.disabled = false;
        }, 1500);
    } catch {
        showToast('Could not access the clipboard - copy manually.', 'error');
    }
}

// The next chip can move under the pointer between the two clicks of a
// double click. Guard the request and a short interval after the list moves.
let nextWordRemoval = 0;

async function deleteKnownWord(lemma: string, pos: string, surface: string): Promise<void> {
    const session = learnerSession;
    if (!sameLearner(session) || performance.now() < nextWordRemoval) return;
    nextWordRemoval = Infinity;
    const lang = state.activeLanguage;
    try {
        const params = new URLSearchParams({ lang, lemma, pos });
        if (surface) params.set('surface', surface);
        const resp = await fetchWithDeadline(`/api/known-words?${params.toString()}`, {
            method: 'DELETE',
            credentials: 'same-origin',
        });
        if (!resp.ok) throw new Error(await resp.text() || 'Failed to remove known word');
        if (!sameLearner(session)) return;
        nextWordRemoval = performance.now() + STRAY_CLICK_MS;
        state.knownWords = state.knownWords.filter(word => !(word.lemma === lemma && word.pos === pos && word.lang === lang && (word.surface || '') === surface));
        showKnownWords();
        knownWordsChanged();
        showToast('Known word removed.', 'success');
    } catch (err: any) {
        if (!sameLearner(session)) return;
        nextWordRemoval = 0;
        showToast(err.message || 'Failed to remove known word.', 'error');
    }
}

async function deleteAllKnownWords(): Promise<void> {
    const session = learnerSession;
    const lang = state.activeLanguage;
    const langName = languageName(lang);
    const count = state.knownWords.length;
    if (count === 0) {
        showToast(`No ${langName} vocabulary to delete.`, 'info');
        return;
    }
    const confirmed = await showConfirm({
        title:        `Delete all ${langName} vocabulary?`,
        message:      `This removes all ${count.toLocaleString()} known ${langName} words from your account. Deck coverage and review selection will reset to "nothing known". This cannot be undone.`,
        confirmLabel: 'Delete all',
        danger:       true,
    });
    if (!confirmed || !sameLearner(session)) return;

    const button = document.getElementById('vocab-delete-all') as HTMLButtonElement | null;
    if (button) button.disabled = true;
    try {
        const params = new URLSearchParams({ lang, all: '1' });
        const resp = await fetchWithDeadline(`/api/known-words?${params.toString()}`, {
            method: 'DELETE',
            credentials: 'same-origin',
        });
        if (!resp.ok) throw new Error(await resp.text() || 'Failed to delete vocabulary');
        if (!sameLearner(session)) return;
        state.knownWords = state.knownWords.filter(word => word.lang !== lang);
        showKnownWords();
        renderKnownWordsUnresolved([]);
        knownWordsChanged();
        showToast(`${langName} vocabulary cleared.`, 'success');
    } catch (err: any) {
        if (!sameLearner(session)) return;
        showToast(err.message || 'Failed to delete vocabulary.', 'error');
    } finally {
        if (button) button.disabled = false;
    }
}

// ── Language detection (shared between inspect + workbench) ────────────────

const LANG_DETECT_MIN_CHARS = 20;
const LANG_DETECT_SAMPLE_CHARS = 4096;

function detectLang(text: string): 'FI' | 'ET' | 'unknown' {
    const lower = text.slice(0, LANG_DETECT_SAMPLE_CHARS).toLowerCase();
    const letters = lower.match(/[a-zäöüõ]/g) || [];
    if (letters.length === 0) return 'unknown';
    if (/õ/.test(lower)) return 'ET';
    const nordicCount = (lower.match(/[äö]/g) || []).length;
    if (nordicCount / letters.length > 0.015) return 'FI';
    return 'unknown';
}

interface LangWarningState {
    detected: 'FI' | 'ET' | 'unknown';
    message: string | null;
    canSwitch: boolean;
    blocksParse: boolean;
}

function getLangWarningState(text: string, selectedLang: string): LangWarningState {
    if (text.trim().length < LANG_DETECT_MIN_CHARS) {
        return { detected: 'unknown', message: null, canSwitch: false, blocksParse: false };
    }
    const detected = detectLang(text.trim());
    if (detected === 'unknown') {
        const langName = selectedLang === 'FI' ? 'Finnish' : 'Estonian';
        return {
            detected,
            message: `Warning: this text doesn't contain Finnish or Estonian characters (ä, ö, õ). Is it really ${langName}?`,
            canSwitch: false,
            blocksParse: false,
        };
    }
    if (detected === 'FI' && selectedLang === 'ET') {
        return {
            detected,
            message: 'Warning: you selected Estonian, but this text looks like Finnish. Would you like to switch to Finnish instead?',
            canSwitch: true,
            blocksParse: true,
        };
    }
    if (detected === 'ET' && selectedLang === 'FI') {
        return {
            detected,
            message: 'Warning: you selected Finnish, but this text looks like Estonian. Would you like to switch to Estonian instead?',
            canSwitch: true,
            blocksParse: true,
        };
    }
    return { detected, message: null, canSwitch: false, blocksParse: false };
}

// ── Reusable button-radio (segmented control) ─────────────────────────────
//
// Wraps a <div class="btn-radio" id="…" role="radiogroup"> containing
// <button data-value="…">. Exposes a select-like API: a `.value` getter/setter
// and `.addEventListener('change', …)`. Source of truth is the container's
// data-value attribute, so multiple bindBtnRadio() calls on the same element
// stay coherent (click handlers are attached only once).
interface BtnRadioLike {
    value: string;
    addEventListener(type: 'change', listener: () => void): void;
}

function bindBtnRadio(rootId: string): BtnRadioLike | null {
    const root = document.getElementById(rootId);
    if (!root) return null;
    const buttons = Array.from(root.querySelectorAll<HTMLButtonElement>('button[data-value]'));
    if (buttons.length === 0) return null;

    const apply = (v: string) => {
        for (const b of buttons) {
            const active = b.dataset.value === v;
            b.setAttribute('aria-checked', active ? 'true' : 'false');
            b.classList.toggle('is-active', active);
        }
        root.dataset.value = v;
    };

    apply(root.dataset.value || buttons[0].dataset.value!);

    if (root.dataset.btnRadioBound !== '1') {
        root.dataset.btnRadioBound = '1';
        for (const b of buttons) {
            b.addEventListener('click', () => {
                if (root.dataset.value === b.dataset.value) return;
                apply(b.dataset.value!);
                root.dispatchEvent(new Event('change'));
            });
        }
    }

    return {
        get value() { return root.dataset.value || ''; },
        set value(v: string) { apply(v); },
        addEventListener(type: 'change', listener: () => void) {
            root.addEventListener(type, listener);
        },
    };
}

// ── Inspect form (user surface) ────────────────────────────────────────────

interface ParseFormElements {
    lang:        BtnRadioLike;
    text:        HTMLTextAreaElement;
    file:        HTMLInputElement;
    charCount:   HTMLElement;
    warning:     HTMLElement;
    switchBtn:   HTMLButtonElement;
    dropzone:    HTMLElement;
    loadedPill:  HTMLElement;
    chapterList: HTMLElement;
    // EPUB held in THIS form between upload and Parse press. Per-form so
    // that loading a book in inspect doesn't cause workbench's Parse to
    // analyze the wrong text (and vice-versa).
    loadedEpub:  LoadedEpub | null;
    // anonCapped marks a form (the landing demo) that must enforce the stricter
    // anonymous text-size cap (state.anonMaxChars) instead of MAX_CHARS.
    anonCapped?: boolean;
    // submitBtnId is the single submit button to gate when a lang mismatch
    // blocks parsing (inspect + landing use one button; workbench gates its
    // whole button group instead). Defaults to 'inspect-submit'.
    submitBtnId?: string;
}

// The active text-size cap for a form: the anonymous demo cap for the landing
// form, the full signed-in ceiling everywhere else.
function formMaxChars(els: ParseFormElements): number {
    return els.anonCapped ? state.anonMaxChars : MAX_CHARS;
}

// Inspect's "language" is the site-wide active language - there's no
// per-form radio anymore. We expose it as a read-only BtnRadioLike so the
// shared parse runner / warning code can stay generic across inspect and the
// admin workbench (which still has a radio for parser testing).
const inspectLangBinding: BtnRadioLike = {
    get value() { return state.activeLanguage; },
    set value(_v: string) { /* no-op: site-wide language changes go through setActiveLanguage */ },
    addEventListener(_type: 'change', _listener: () => void) { /* no-op */ },
};

function getInspectEls(): ParseFormElements | null {
    const text     = document.getElementById('inspect-text')         as HTMLTextAreaElement | null;
    const file     = document.getElementById('inspect-file')         as HTMLInputElement | null;
    const cc       = document.getElementById('inspect-char-count');
    const warn     = document.getElementById('inspect-lang-warning');
    const swBtn    = document.getElementById('inspect-lang-switch') as HTMLButtonElement | null;
    const dz       = document.getElementById('inspect-dropzone');
    const pill     = document.getElementById('inspect-loaded');
    const chap     = document.getElementById('inspect-chapters');
    if (!text || !file || !cc || !warn || !swBtn || !dz || !pill || !chap) return null;
    return { lang: inspectLangBinding, text, file, charCount: cc, warning: warn, switchBtn: swBtn, dropzone: dz, loadedPill: pill, chapterList: chap, loadedEpub: null };
}

// The anonymous landing demo is paste-only (no file upload, no EPUB) - file
// upload is a signed-in Inspect capability (USER_FLOWS §1). The shared
// ParseFormElements interface still wants dropzone/file/pill/chapter nodes, so
// we hand it detached stubs the landing path never wires or shows.
let landingStubNodes: { file: HTMLInputElement; dropzone: HTMLElement; pill: HTMLElement; chap: HTMLElement } | null = null;
function landingStubs() {
    if (!landingStubNodes) {
        landingStubNodes = {
            file:     document.createElement('input'),
            dropzone: document.createElement('div'),
            pill:     document.createElement('div'),
            chap:     document.createElement('div'),
        };
    }
    return landingStubNodes;
}

function getLandingEls(): ParseFormElements | null {
    const lang = bindBtnRadio('landing-lang');
    const text = document.getElementById('landing-text')         as HTMLTextAreaElement | null;
    const cc   = document.getElementById('landing-char-count');
    const warn = document.getElementById('landing-lang-warning');
    const swBtn = document.getElementById('landing-lang-switch') as HTMLButtonElement | null;
    if (!lang || !text || !cc || !warn || !swBtn) return null;
    const stubs = landingStubs();
    return {
        lang, text, file: stubs.file, charCount: cc, warning: warn, switchBtn: swBtn,
        dropzone: stubs.dropzone, loadedPill: stubs.pill, chapterList: stubs.chap,
        loadedEpub: null, anonCapped: true, submitBtnId: 'landing-submit',
    };
}

function initLandingForm(): void {
    const els = getLandingEls();
    if (!els) return;

    updateCharCount(els);

    els.text.addEventListener('input', () => {
        updateCharCount(els);
        updateLangWarning(els, true);
        autoGrowTextarea(els.text);
    });
    autoGrowTextarea(els.text);
    window.addEventListener('resize', () => autoGrowTextarea(els.text));

    els.lang.addEventListener('change', () => {
        trustedTextLanguages.delete(els.text);
        updateLangWarning(els, true);
    });

    els.switchBtn.addEventListener('click', () => {
        const ws = getLangWarningState(effectiveSourceText(els), els.lang.value);
        if (ws.canSwitch) {
            els.lang.value = ws.detected;
            updateLangWarning(els, true);
        }
    });

    const form = document.getElementById('landing-form') as HTMLFormElement | null;
    form?.addEventListener('submit', async (e) => {
        e.preventDefault();
        await runParse(els, 'custom', 'landing', 'landing-submit');
    });

    initLandingDemoChips(els);
}

// Landing "or try →" demo chips. Each chip pulls one curated embedded text from
// the anonymous /api/demo/text/{id} allowlist, drops it into the paste box, sets
// the FI/ET selector to the text's language, and scrolls the box into view. It
// deliberately does NOT auto-parse - the visitor sees the text land in the box
// (and the char meter tick up) before pressing Parse, matching the prototype.
function initLandingDemoChips(els: ParseFormElements): void {
    const chips = document.querySelectorAll<HTMLButtonElement>('.demo-chip[data-demo-id]');
    chips.forEach(chip => {
        chip.addEventListener('click', async () => {
            const id = chip.dataset.demoId;
            if (!id) return;
            const origLabel = chip.textContent || '';
            chip.disabled = true;
            chip.textContent = 'Loading…';
            try {
                const resp = await fetchWithDeadline(`/api/demo/text/${encodeURIComponent(id)}`, { credentials: 'same-origin' });
                if (!resp.ok) {
                    showToast('Could not load that sample. Please try another.', 'error');
                    return;
                }
                const data = await resp.json() as { language?: string; text?: string };
                const lang = (data.language || chip.dataset.demoLang || 'FI').toUpperCase();
                els.lang.value = lang === 'ET' ? 'ET' : 'FI';
                els.text.value = data.text || '';
                trustedTextLanguages.set(els.text, { text: els.text.value, lang: els.lang.value });
                // Drive the same input path a paste would, so the char meter,
                // language-warning gate, and Parse-button enable/disable all
                // update exactly as if the visitor had pasted the text.
                els.text.dispatchEvent(new Event('input', { bubbles: true }));
                const box = document.getElementById('landing-paste-box');
                (box || els.text).scrollIntoView({ behavior: 'smooth', block: 'center' });
                els.text.focus();
            } catch {
                showToast('Could not load that sample. Please try another.', 'error');
            } finally {
                chip.disabled = false;
                chip.textContent = origLabel;
            }
        });
    });
}

// Re-run the language-warning gate when the site active language changes.
// Used by setActiveLanguage so an already-pasted text immediately re-evaluates
// against the new language (e.g. the user accepts a switch, warning clears).
function refreshInspectFormForActiveLanguage(): void {
    updateInspectLede();
    const els = getInspectEls();
    if (!els) return;
    updateLangWarning(els, true);
}

// The Inspect page lede references the active language by name (e.g.
// "Paste Finnish text…"). Re-rendered whenever the active language changes
// so the copy keeps pace with the dropdown.
function updateInspectLede(): void {
    const lede = document.getElementById('inspect-lede');
    if (!lede) return;
    lede.textContent = `Paste ${languageName(state.activeLanguage)} text. We'll show unique lemmas, forms, definitions, examples, token counts, and row-level known/ignore actions.`;
}

function getWorkbenchEls(): ParseFormElements | null {
    const lang  = bindBtnRadio('parse-lang');
    const text  = document.getElementById('parse-text')    as HTMLTextAreaElement | null;
    const file  = document.getElementById('parse-file')    as HTMLInputElement | null;
    const cc    = document.getElementById('char-count');
    const warn  = document.getElementById('lang-warning');
    const swBtn = document.getElementById('lang-switch-btn') as HTMLButtonElement | null;
    const dz    = document.getElementById('parse-dropzone');
    const pill  = document.getElementById('parse-loaded');
    const chap  = document.getElementById('parse-chapters');
    if (!lang || !text || !file || !cc || !warn || !swBtn || !dz || !pill || !chap) return null;
    return { lang, text, file, charCount: cc, warning: warn, switchBtn: swBtn, dropzone: dz, loadedPill: pill, chapterList: chap, loadedEpub: null };
}

function updateCharCount(els: ParseFormElements): void {
    // When an EPUB is held, the textarea is empty - count from the loaded
    // book's totalChars so the user sees the real size, not "0 / 1,000,000".
    const count = els.loadedEpub
        ? els.loadedEpub.totalChars
        : els.text.value.length;
    const cap = formMaxChars(els);
    els.charCount.textContent = `${count.toLocaleString()} / ${cap.toLocaleString()}`;
    els.charCount.classList.toggle('char-count-warn', count > cap * 0.9);
    els.charCount.classList.toggle('char-count-over', count > cap);
}

// autoGrowTextarea grows a textarea to fit its content instead of scrolling
// inside a fixed small box while the page below sits empty (the owner's "why am
// I scrolling if there's space on the page" complaint). It grows up to ~70vh,
// then lets the textarea scroll internally for very long pastes. Driven on input
// and on load; a manual vertical resize (resize: vertical stays on) persists
// until the next keystroke, so we don't fight the user's explicit drag.
function autoGrowTextarea(ta: HTMLTextAreaElement): void {
    // Reset first so shrinking works when text is deleted, then measure the
    // content's natural height from scrollHeight.
    ta.style.height = 'auto';
    const maxPx = Math.round(window.innerHeight * 0.7);
    const next = Math.min(ta.scrollHeight, maxPx);
    ta.style.height = `${next}px`;
    // Only scroll internally once we've hit the cap; below it there's no
    // overflow so the box shows all content with room to spare.
    ta.style.overflowY = ta.scrollHeight > maxPx ? 'auto' : 'hidden';
}

// Text the parser will actually see - the held EPUB when one is loaded, else
// whatever's in the textarea. Used for lang detection and submit gating.
function effectiveSourceText(els: ParseFormElements): string {
    if (els.loadedEpub) return els.loadedEpub.fullText;
    return els.text.value;
}

// Catalog and demo texts have a supplied language, and catalog texts have
// credit. Keep both only while the exact text is unchanged.
const trustedTextLanguages = new WeakMap<HTMLTextAreaElement, { text: string; lang: string; credit?: ReadingCredit }>();
function trustedTextLanguage(els: ParseFormElements): string | undefined {
    const trusted = trustedTextLanguages.get(els.text);
    if (trusted && !els.loadedEpub && trusted.text === els.text.value) return trusted.lang;
    trustedTextLanguages.delete(els.text);
    return undefined;
}

function updateLangWarning(els: ParseFormElements, gateInspectButton: boolean): void {
    const source = effectiveSourceText(els);
    if (trustedTextLanguage(els) || source.trim().length < LANG_DETECT_MIN_CHARS) {
        els.warning.classList.add('hidden');
        els.switchBtn.classList.add('hidden');
        if (gateInspectButton) gateSubmit(els.submitBtnId || 'inspect-submit', false);
        else setParseButtonsDisabled(false);
        return;
    }

    const ws = getLangWarningState(source, els.lang.value);
    if (ws.message) {
        els.warning.textContent = ws.message;
        els.warning.classList.remove('hidden');
        if (ws.canSwitch) {
            els.switchBtn.textContent = `Switch to ${ws.detected === 'FI' ? 'Finnish' : 'Estonian'}`;
            els.switchBtn.classList.remove('hidden');
        } else {
            els.switchBtn.classList.add('hidden');
        }
    } else {
        els.warning.classList.add('hidden');
        els.switchBtn.classList.add('hidden');
    }

    if (gateInspectButton) gateSubmit(els.submitBtnId || 'inspect-submit', ws.blocksParse);
    else setParseButtonsDisabled(ws.blocksParse);
}

function gateSubmit(id: string, disabled: boolean): void {
    const btn = document.getElementById(id) as HTMLButtonElement | null;
    if (btn) btn.disabled = disabled;
}

// Pictures, fonts, sound and film inside an EPUB. The server never opens them:
// it reads META-INF/container.xml, the index that file names, *.opf and the
// (X)HTML chapters. internal/epub tests this list against the server's reader.
const EPUB_LEFT_OUT = /\.(jpg|jpeg|png|gif|webp|avif|bmp|tif|tiff|svg|otf|ttf|woff|woff2|mp3|m4a|aac|ogg|opus|wav|mp4|m4v|webm)$/i;

// Copy of an EPUB without the files above, so that a book with many pictures
// uploads in the time its text needs. An EPUB is a zip: the other entries are
// copied byte for byte and the zip's directory is written again without the
// ones left out. The server must get the same text from the copy as from the
// file, so anything unusual (damaged, Zip64, overlapping entries, an index that
// would be left out, an old browser) returns the file itself.
async function epubWithoutPictures(file: File): Promise<File> {
    try {
        // The end record: the last one in the file, its comment ending the file.
        const tailAt = Math.max(0, file.size - 65_557);
        const tail = new DataView(await file.slice(tailAt).arrayBuffer());
        let e = tail.byteLength - 22;
        while (e >= 0 && tail.getUint32(e, true) !== 0x06054b50) e--;
        if (e < 0 || e + 22 + tail.getUint16(e + 20, true) !== tail.byteLength) return file;
        const count = tail.getUint16(e + 10, true);
        const dirSize = tail.getUint32(e + 12, true);
        const dirAt = tail.getUint32(e + 16, true);
        // One disk, no Zip64 (0xffff marks it), nothing between directory and end.
        if (tail.getUint32(e + 4, true) !== 0 || tail.getUint16(e + 8, true) !== count) return file;
        if (count === 0xffff || dirSize === 0xffff || dirAt + dirSize !== tailAt + e) return file;

        const dir = new DataView(await file.slice(dirAt, tailAt + e).arrayBuffer());
        const entries = [];
        for (let p = 0; p < dirSize;) {
            const nameLen = dir.getUint16(p + 28, true);
            const to = p + 46 + nameLen + dir.getUint16(p + 30, true) + dir.getUint16(p + 32, true);
            const packed = dir.getUint32(p + 20, true);
            const at = dir.getUint32(p + 42, true);
            if (dir.getUint32(p, true) !== 0x02014b50 || to > dirSize) return file;
            if (Math.max(packed, dir.getUint32(p + 24, true), at) === 0xffffffff) return file; // Zip64
            entries.push({
                from: p, to, at, packed, next: 0, newAt: 0,
                flags: dir.getUint16(p + 8, true),
                method: dir.getUint16(p + 10, true),
                name: new TextDecoder().decode(new Uint8Array(dir.buffer, p + 46, nameLen)),
            });
            p = to;
        }
        if (entries.length !== count) return file;

        // Each entry owns the bytes up to the next one; none may reach further.
        const byPlace = [...entries].sort((x, y) => x.at - y.at);
        byPlace.forEach((it, i) => { it.next = i + 1 < count ? byPlace[i + 1].at : dirAt; });
        if (byPlace[0].at !== 0 || byPlace.some(it => it.at + 30 + it.packed > it.next)) return file;

        let size = 0;
        const parts: Blob[] = [];
        for (const it of byPlace) {
            if (EPUB_LEFT_OUT.test(it.name)) continue;
            it.newAt = size;
            size += it.next - it.at;
            parts.push(file.slice(it.at, it.next));
        }
        // Little to save, or more text than the server's 16 MiB limit anyway.
        if (dirAt - size < 100_000 || size > 16 << 20) return file;
        const data = await new Blob(parts).arrayBuffer();
        const view = new DataView(data);

        // The server finds an entry's data through the header in front of it and
        // reads the checksum that may follow (flag 8). Both must be in the copy.
        const kept = entries.filter(it => !EPUB_LEFT_OUT.test(it.name));
        const dataAt = (it: typeof kept[0]) => it.newAt + 30 + view.getUint16(it.newAt + 26, true) + view.getUint16(it.newAt + 28, true);
        for (const it of kept) {
            const end = dataAt(it) + it.packed + (it.flags & 8 ? 12 : 0);
            if (view.getUint32(it.newAt, true) !== 0x04034b50 || end > it.newAt + it.next - it.at) return file;
        }

        // The index can have any name, so look it up: container.xml quotes it.
        const containers = kept.filter(it => it.name === 'META-INF/container.xml');
        if (containers.length !== 1 || containers[0].packed > 4096) return file;
        const c = containers[0];
        let xml = new Blob([new Uint8Array(data, dataAt(c), c.packed)]).stream();
        if (c.method === 8) xml = xml.pipeThrough(new DecompressionStream('deflate-raw'));
        else if (c.method !== 0) return file;
        if ((await new Response(xml).text()).split(/["']/).some(s => EPUB_LEFT_OUT.test(s))) return file;

        const newDir = kept.map(it => {
            dir.setUint32(it.from + 42, it.newAt, true);
            return new Uint8Array(dir.buffer, it.from, it.to - it.from);
        });
        const newDirSize = newDir.reduce((n, d) => n + d.length, 0);
        if (newDirSize === 0xffff) return file;
        const end = new DataView(new ArrayBuffer(22));
        end.setUint32(0, 0x06054b50, true);
        end.setUint16(8, kept.length, true);
        end.setUint16(10, kept.length, true);
        end.setUint32(12, newDirSize, true);
        end.setUint32(16, size, true);
        return new File([data, ...newDir, end], file.name, { type: file.type });
    } catch {
        return file;
    }
}

// Upload an EPUB to /api/import/extract and return its parsed structure, or
// null on failure (caller surfaces toast).
async function uploadEpubForExtraction(file: File, current: () => boolean): Promise<ImportExtractResponse | null> {
    const form = new FormData();
    form.append('file', await epubWithoutPictures(file));
    if (!current()) return null;
    try {
        const resp = await fetchWithDeadline('/api/import/extract', {
            method: 'POST',
            credentials: 'same-origin',
            body: form,
        });
        if (!current()) return null;
        if (!resp.ok) {
            const msg = await resp.text();
            if (!current()) return null;
            showToast(msg || 'Failed to extract EPUB.', 'error');
            return null;
        }
        return await resp.json() as ImportExtractResponse;
    } catch (err: any) {
        if (!current()) return null;
        showToast(err?.message || 'EPUB upload failed.', 'error');
        return null;
    }
}

// Render the "EPUB loaded" pill above the textarea. Caller is responsible for
// the loadedEpub being non-null on the form.
function renderLoadedPill(els: ParseFormElements, gateInspectButton: boolean): void {
    const epub = els.loadedEpub;
    if (!epub) {
        els.loadedPill.classList.add('hidden');
        els.loadedPill.innerHTML = '';
        return;
    }
    const chapWord = epub.chapters.length === 1 ? 'chapter' : 'chapters';
    const subParts: string[] = [];
    if (epub.bookAuthor) subParts.push(escapeHtml(epub.bookAuthor));
    subParts.push(`${epub.chapters.length} ${chapWord}`);
    subParts.push(`${epub.totalChars.toLocaleString()} characters`);
    subParts.push('ready to parse');
    els.loadedPill.innerHTML = `
        <span class="loaded-icon" aria-hidden="true">📖</span>
        <div class="loaded-meta">
            <span class="loaded-filename" title="${escapeHtml(epub.filename)}">${escapeHtml(epub.bookTitle)}</span>
            <span class="loaded-sub">${subParts.join(' · ')}</span>
        </div>
        <button type="button" class="loaded-clear" aria-label="Clear loaded EPUB">Clear</button>
    `;
    els.loadedPill.classList.remove('hidden');
    const clearBtn = els.loadedPill.querySelector('.loaded-clear') as HTMLButtonElement | null;
    clearBtn?.addEventListener('click', () => clearLoadedEpub(els, gateInspectButton));
}

// Rough word count: whitespace-separated runs. Good enough for the chapter
// sidebar's at-a-glance count; the parser's tokenizer is authoritative for
// anything that actually depends on token boundaries.
function countWords(text: string): number {
    const trimmed = text.trim();
    if (!trimmed) return 0;
    return trimmed.split(/\s+/).length;
}

// Build a single-line "first 75 chars [...] last 75 chars" preview for a
// chapter. Whitespace is collapsed so line breaks in the source don't waste
// space. Short chapters (≤150 chars after collapse) are shown in full.
function chapterPreviewSnippet(text: string): string {
    const collapsed = text.replace(/\s+/g, ' ').trim();
    if (collapsed.length <= 150) return collapsed;
    const head = collapsed.slice(0, 75).trim();
    const tail = collapsed.slice(-75).trim();
    return `${head} [...] ${tail}`;
}

// Render the loaded EPUB's chapter list in place of the textarea. The chapter
// list is scrollable so a 100-chapter book doesn't blow the layout.
function renderChapterList(els: ParseFormElements): void {
    const epub = els.loadedEpub;
    if (!epub) {
        els.chapterList.classList.add('hidden');
        els.chapterList.innerHTML = '';
        return;
    }
    els.chapterList.innerHTML = epub.chapters.map(ch => {
        const snippet = chapterPreviewSnippet(ch.text);
        return `
            <li data-tooltip-snippet="${escapeHtml(snippet)}">
                <span class="chapter-title">${escapeHtml(ch.title)}</span>
                <span class="chapter-size">${ch.char_count.toLocaleString()} chars</span>
            </li>
        `;
    }).join('');
    els.chapterList.classList.remove('hidden');
}

function hideChapterList(els: ParseFormElements): void {
    els.chapterList.classList.add('hidden');
    els.chapterList.innerHTML = '';
}

// Render the results-page chapter-filter sidebar. Hidden when no EPUB is held
// or no results are in view. Wires click handlers to selectChapter on each
// row.
function renderChapterNav(): void {
    const nav = document.getElementById('results-chapter-nav');
    if (!nav) return;
    const epub = state.resultsEpub;
    if (!epub || !state.currentResults || state.activeChapterIdx === null) {
        nav.classList.add('hidden');
        nav.innerHTML = '';
        return;
    }
    const active = state.activeChapterIdx;
    // "X words" available immediately, "Y lemmas" only once the chapter has
    // been parsed (i.e. is in the cache). Em-dash placeholder until then.
    const subFor = (idx: number, words: number): string => {
        const wordsLabel = `${words.toLocaleString()} word${words === 1 ? '' : 's'}`;
        const cached = state.epubChapterCache.get(idx);
        const lemmasLabel = cached
            ? `${uniqueLemmaCount(cached.words).toLocaleString()} lemma${uniqueLemmaCount(cached.words) === 1 ? '' : 's'}`
            : '- lemmas';
        return `${wordsLabel} · ${lemmasLabel}`;
    };
    const rowFor = (idx: number, label: string, sub: string, extraCls = ''): string => {
        const cls = ['chapter-nav-item'];
        if (idx === active) cls.push('active');
        return `<li class="${extraCls}"><button type="button" class="${cls.join(' ')}" data-chapter-idx="${idx}">
            <span class="chapter-nav-label">${label}</span>
            <span class="chapter-nav-sub">${sub}</span>
        </button></li>`;
    };
    const chapterRows: string[] = [];
    for (let i = 0; i < epub.chapters.length; i++) {
        const ch = epub.chapters[i];
        chapterRows.push(rowFor(i, escapeHtml(ch.title), subFor(i, ch.word_count)));
    }
    nav.innerHTML = `
        <ol class="chapter-nav-list">
            ${rowFor(-1, '📖 Whole book', subFor(-1, epub.totalWords), 'chapter-nav-whole-book')}
            ${chapterRows.join('')}
        </ol>
    `;
    nav.classList.remove('hidden');

    nav.querySelectorAll<HTMLButtonElement>('.chapter-nav-item').forEach(btn => {
        btn.addEventListener('click', () => {
            const idx = parseInt(btn.dataset.chapterIdx || '-1', 10);
            void selectChapter(idx);
        });
    });
}

// Switch the displayed results to a different EPUB chapter (or the whole
// book at idx = -1). Cached parses render instantly; uncached parses fetch
// /api/parse with the chapter text. Lang and parser mode are inherited from
// the existing whole-book parse.
async function selectChapter(idx: number): Promise<void> {
    const session = learnerSession;
    const epub = state.resultsEpub;
    if (!epub) return;
    if (state.activeChapterIdx === idx && state.epubChapterCache.has(idx)) return;
    if (idx !== -1 && (idx < 0 || idx >= epub.chapters.length)) return;

    const text = idx === -1 ? epub.fullText : epub.chapters[idx].text;
    if (!text.trim()) {
        showToast('That chapter has no parseable text.', 'info');
        return;
    }
    const readText = idx === -1 ? state.currentSourceText : text;

    // Apply the active highlight IMMEDIATELY and yield so the browser paints
    // it before we do anything expensive. Otherwise the heavy table render
    // inside showResults blocks the next paint and the click feels laggy.
    state.activeChapterIdx = idx;
    renderChapterNav();
    await afterNextPaint();
    if (!sameLearner(session)) return;

    const cached = state.epubChapterCache.get(idx);
    if (cached) {
        const preview = idx === -1 ? epub.bookTitle : epub.chapters[idx].title;
        showResults(cached, preview, state.currentParserMode, state.currentContext, readText, true);
        return;
    }

    const lang = state.currentResults?.lang || 'FI';
    try {
        const resp = await fetchWithDeadline('/api/parse', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            // Chapter parses are auxiliary data - no parse_sessions row.
            // The whole-book parse (-1) remains persistent; we never reach
            // this branch for -1 because the whole-book cache is seeded by
            // the user-initiated runParse before any chapter click.
            body: JSON.stringify({ lang, text, parser: state.currentParserMode }),
        });
        if (!resp.ok) throw new Error(await resp.text() || resp.statusText);
        const data: ParseResponse = await resp.json();
        if (!sameLearner(session)) return;
        state.epubChapterCache.set(idx, data);
        const preview = idx === -1 ? epub.bookTitle : epub.chapters[idx].title;
        showResults(data, preview, state.currentParserMode, state.currentContext, readText, true);
    } catch (err: any) {
        if (!sameLearner(session)) return;
        showToast(err?.message || 'Chapter parse failed.', 'error');
        const fallback = state.epubChapterCache.has(-1) ? -1 : null;
        state.activeChapterIdx = fallback;
        renderChapterNav();
    }
}

// Resolves after the next browser paint. Double rAF: the first callback fires
// before the upcoming paint, the second fires before the paint AFTER that -
// guaranteeing at least one paint has happened in between.
function afterNextPaint(): Promise<void> {
    return new Promise(resolve =>
        requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
    );
}

// synthesizeChapterResponse wraps one ChapterResponseEntry into a
// ParseResponse-shaped value so the chapter cache stays uniform with the
// whole-book entry. lang and parser_duration_ms come from the parent response
// since the chapter's words were produced inside the same parse call.
function synthesizeChapterResponse(parent: ParseResponse, chapter: ChapterResponseEntry): ParseResponse {
    const surfaces = new Set(chapter.words.flatMap(word => (word.forms?.length ? word.forms : [word.lemma])
        .map(form => form.trim().toLowerCase())));
    return {
        lang:              parent.lang,
        // No parse_id: chapters are derived data inside a non-persisted parse.
        total_tokens:      chapter.token_count,
        parse_duration_ms: parent.parse_duration_ms,
        words:             chapter.words,
        ambiguous_surfaces: parent.ambiguous_surfaces?.filter(amb => surfaces.has(amb.surface.trim().toLowerCase())),
    };
}

// A slow extraction and a local file read may finish in either order. The
// text area identifies the form across both the file picker and drop zone.
const latestFile = new WeakMap<HTMLTextAreaElement, symbol>();

// Drop the held EPUB from THIS form and re-enable normal textarea editing.
// Results-page state (state.resultsEpub + chapter cache) is left alone since
// the user might still be reading the prior parse's results; the next Parse
// press is what invalidates them.
function clearLoadedEpub(els: ParseFormElements, gateInspectButton: boolean): void {
    latestFile.delete(els.text);
    trustedTextLanguages.delete(els.text);
    els.loadedEpub = null;
    renderLoadedPill(els, gateInspectButton);
    hideChapterList(els);
    els.text.classList.remove('hidden');
    els.text.disabled = false;
    els.text.placeholder = els.text.dataset.originalPlaceholder || '';
    els.text.value = '';
    updateCharCount(els);
    updateLangWarning(els, gateInspectButton);
}

// Load a user-uploaded file. .epub is uploaded to the server, held in state,
// and surfaced as a pill - the textarea is left empty and disabled until the
// user clears it. .txt/.md is read client-side and pasted into the textarea
// (existing behavior).
async function loadFileIntoForm(
    els: ParseFormElements,
    file: File,
    gateInspectButton: boolean,
): Promise<void> {
    const session = learnerSession;
    const lower = file.name.toLowerCase();
    if (!lower.endsWith('.epub') && els.loadedEpub) clearLoadedEpub(els, gateInspectButton);
    const selection = Symbol();
    latestFile.set(els.text, selection);
    const current = () => sameLearner(session) && latestFile.get(els.text) === selection;

    if (lower.endsWith('.epub')) {
        const data = await uploadEpubForExtraction(file, current);
        if (!current()) return;
        if (!data) return;
        trustedTextLanguages.delete(els.text);
        const chaptersRaw = data.chapters ?? [];
        const chapters: LoadedEpubChapter[] = chaptersRaw.map(ch => ({
            ...ch,
            word_count: countWords(ch.text),
        }));
        const filename = data.filename || file.name;
        const bookTitle = (data.book_title || '').trim() || filename.replace(/\.epub$/i, '');
        els.loadedEpub = {
            filename,
            fullText: data.text,
            chapters,
            totalChars: data.char_count || data.text.length,
            totalWords: countWords(data.text),
            bookTitle,
            bookAuthor: (data.book_author || '').trim(),
        };
        if (data.truncated) {
            showToast(`EPUB is large - kept the first ${MAX_CHARS.toLocaleString()} characters for analysis.`, 'info');
        }
        // Hide the textarea entirely while a book is held and show the
        // chapter list in its place. The pill's Clear button restores both.
        if (els.text.dataset.originalPlaceholder === undefined) {
            els.text.dataset.originalPlaceholder = els.text.placeholder;
        }
        els.text.value = '';
        els.text.disabled = true;
        els.text.classList.add('hidden');
        renderChapterList(els);
        renderLoadedPill(els, gateInspectButton);
        updateCharCount(els);
        // Auto-detect language from the first chapter body.
        const sniff = chapters[0]?.text || data.text.slice(0, 4000);
        runLangDetectOnText(els, sniff, gateInspectButton, 'file');
        return;
    }

    // .txt / .md and unknown extensions - read client-side and populate the
    // textarea, dropping any previously held EPUB on this form.
    try {
        const raw = await file.text();
        if (!current()) return;
        trustedTextLanguages.delete(els.text);
        els.text.value = raw.slice(0, MAX_CHARS);
        updateCharCount(els);
        maybeAutoSwitchFromIngest(els, gateInspectButton, 'file');
    } catch (err: any) {
        if (!current()) return;
        showToast(err?.message || 'Could not read file.', 'error');
    }
}

// Wire drag/drop on the dropzone wrapper. preventDefault on dragover is
// unconditional - gating it on a types.includes('Files') check is unreliable
// because some browsers (notably Firefox) hide types during dragover for
// security and the drop event then never fires. The only thing we actually
// need to gate is whether to process the dropped payload, which we do by
// looking at e.dataTransfer.files at drop time.
function wireDragDrop(els: ParseFormElements, gateInspectButton: boolean): void {
    const zone = els.dropzone;

    const setDragging = (on: boolean) => zone.classList.toggle('drag-over', on);

    zone.addEventListener('dragenter', (e) => {
        e.preventDefault();
        setDragging(true);
    });
    zone.addEventListener('dragover', (e) => {
        e.preventDefault();
        if (e.dataTransfer) e.dataTransfer.dropEffect = 'copy';
        setDragging(true);
    });
    zone.addEventListener('dragleave', (e) => {
        // Only clear when the cursor actually leaves the dropzone - not when
        // it crosses an internal child boundary (textarea → CTA, etc.).
        // relatedTarget is where the cursor is going next; if it's still
        // inside the zone, ignore.
        const related = e.relatedTarget as Node | null;
        if (related && zone.contains(related)) return;
        setDragging(false);
    });
    zone.addEventListener('drop', async (e) => {
        e.preventDefault();
        setDragging(false);
        const file = e.dataTransfer?.files?.[0];
        if (!file) return;
        await loadFileIntoForm(els, file, gateInspectButton);
    });
}

// Page-level safety net: when a user drops a file anywhere on the page, the
// browser's default is to navigate to (or download) the file, losing the
// session. Run in CAPTURE phase so preventDefault fires before anything along
// the dispatch path can act on the default. Each dropzone's own bubble-phase
// drop handler still runs and processes the dropped file.
function preventStrayFileDrops(): void {
    const stop = (e: DragEvent) => {
        if (e.type === 'drop' && !e.dataTransfer?.files?.length) return;
        e.preventDefault();
    };
    document.addEventListener('dragenter', stop, true);
    document.addEventListener('dragover', stop, true);
    document.addEventListener('drop', stop, true);
}

function maybeAutoSwitchFromIngest(
    els: ParseFormElements,
    gateInspectButton: boolean,
    source: 'paste' | 'file',
): void {
    runLangDetectOnText(els, els.text.value, gateInspectButton, source);
}

// Inspect: never auto-switch the site's active language behind the user's
// back. updateLangWarning surfaces a "Switch to X" button when detection
// disagrees with the active language, and the button (wired in
// initInspectForm) routes through setActiveLanguage so the change persists
// site-wide.
//
// Workbench (admin): the form's lang radio is local-only, so on a paste/file
// that looks like the other language we still auto-switch the radio - it
// doesn't touch site state and saves an extra click for the parser-testing
// flow.
function runLangDetectOnText(
    els: ParseFormElements,
    sourceText: string,
    gateInspectButton: boolean,
    source: 'paste' | 'file',
): void {
    if (sourceText.trim().length < LANG_DETECT_MIN_CHARS) {
        updateLangWarning(els, gateInspectButton);
        return;
    }
    if (!gateInspectButton) {
        const detected = detectLang(sourceText);
        if (detected !== 'unknown' && detected !== els.lang.value) {
            els.lang.value = detected;
            const sourceLabel = source === 'paste' ? 'pasted text' : 'file content';
            showToast(`Switched to ${detected === 'FI' ? 'Finnish' : 'Estonian'} - detected from ${sourceLabel}`, 'info');
        }
    }
    updateLangWarning(els, gateInspectButton);
}

function initInspectForm(): void {
    const els = getInspectEls();
    if (!els) return;

    els.text.addEventListener('input', () => {
        latestFile.delete(els.text);
        updateCharCount(els);
        updateLangWarning(els, true);
        autoGrowTextarea(els.text);
        // Hide the cold-start catalog once the learner has text to parse.
        const section = document.getElementById('inspect-catalog-section');
        if (section) section.classList.toggle('hidden', els.text.value.trim() !== '');
    });
    autoGrowTextarea(els.text);
    window.addEventListener('resize', () => autoGrowTextarea(els.text));

    els.text.addEventListener('paste', () => {
        setTimeout(() => {
            maybeAutoSwitchFromIngest(els, true, 'paste');
        }, 0);
    });

    els.switchBtn.addEventListener('click', async () => {
        const ws = getLangWarningState(effectiveSourceText(els), els.lang.value);
        if (ws.canSwitch && (ws.detected === 'FI' || ws.detected === 'ET')) {
            // The site-wide setter handles persistence + dropdown re-render +
            // re-running the warning. We just need to make sure the language
            // is in the user's learning set first; otherwise add it for them.
            if (!state.learningLanguages.includes(ws.detected)) {
                const next = SUPPORTED_LANGUAGES.filter(l => state.learningLanguages.includes(l) || l === ws.detected);
                const ok = await patchUserLanguages({ learning: next, active: ws.detected });
                if (ok) onActiveLanguageChanged();
                return;
            }
            await setActiveLanguage(ws.detected);
        }
    });

    els.file.addEventListener('change', async (e) => {
        const input = e.target as HTMLInputElement;
        const file = input.files?.[0];
        if (!file) return;
        await loadFileIntoForm(els, file, true);
    });

    wireDragDrop(els, true);

    const form = document.getElementById('inspect-form') as HTMLFormElement | null;
    const submit = document.getElementById('inspect-submit');
    const label = submit?.textContent || '';
    form?.addEventListener('reset', () => {
        clearLoadedEpub(els, true);
        if (submit) submit.textContent = label;
    });
    form?.addEventListener('submit', async (e) => {
        e.preventDefault();
        await runParse(els, 'custom', 'inspect', 'inspect-submit');
    });
}

// ── Workbench form (admin surface - keeps prior behavior) ──────────────────

function initWorkbenchForm(): void {
    const els = getWorkbenchEls();
    if (!els) return;
    const buttons = Array.from(document.querySelectorAll<HTMLButtonElement>('.btn-parse'));
    const labels = buttons.map(button => button.textContent || '');
    document.getElementById('parse-form')?.addEventListener('reset', () => {
        clearLoadedEpub(els, false);
        buttons.forEach((button, i) => { button.disabled = false; button.textContent = labels[i]; });
    });

    els.text.addEventListener('input', () => {
        latestFile.delete(els.text);
        updateCharCount(els);
        updateLangWarning(els, false);
    });

    els.text.addEventListener('paste', () => {
        setTimeout(() => {
            maybeAutoSwitchFromIngest(els, false, 'paste');
        }, 0);
    });

    els.lang.addEventListener('change', () => updateLangWarning(els, false));

    els.switchBtn.addEventListener('click', () => {
        const ws = getLangWarningState(effectiveSourceText(els), els.lang.value);
        if (ws.canSwitch) {
            els.lang.value = ws.detected;
            updateLangWarning(els, false);
        }
    });

    els.file.addEventListener('change', async (e) => {
        const input = e.target as HTMLInputElement;
        const file = input.files?.[0];
        if (!file) return;
        await loadFileIntoForm(els, file, false);
    });

    wireDragDrop(els, false);

    const handle = (mode: ParserMode, btnId: string) => async (e: Event) => {
        e.preventDefault();
        await runParse(els, mode, 'workbench', btnId);
    };

    document.getElementById('parse-btn-basic') ?.addEventListener('click', handle('basic',  'parse-btn-basic'));
    document.getElementById('parse-btn-custom')?.addEventListener('click', handle('custom', 'parse-btn-custom'));

    document.getElementById('parse-form')?.addEventListener('submit', (e) => {
        e.preventDefault();
        // Submitting via Enter behaves like the basic button.
        runParse(els, 'basic', 'workbench', 'parse-btn-basic');
    });
}

// ── Shared parse runner ────────────────────────────────────────────────────

// Most answers come sooner, and nothing below happens. Shorter texts can be read in
// the form's own box.
const READING_PAGE_DELAY_MS = 3_250;
const READING_PAGE_MIN_CHARS = 10_000;

let readingText = '';

// openReadingPage shows a text to read while its words are looked up, laid out as on
// the results page. No word can be tapped or saved, so the answer has nothing to
// overwrite. The route stays the form's, and whichever page is shown next replaces it.
function openReadingPage(text: string, title: string): void {
    readingText = text;
    document.getElementById('reading-title')!.textContent = title;
    drawReadText(document.getElementById('reading-text')!, text);
    showPage('reading-page');
    // Last, because a screen reader announces only what changes on a shown page.
    document.getElementById('reading-note')!.textContent = 'Looking up the words… You can start reading.';
}

function isReadingPageShown(text = readingText): boolean {
    return text === readingText && document.getElementById('reading-page')!.classList.contains('active');
}

function clearReadingPage(): void {
    readingText = '';
    document.getElementById('reading-title')!.textContent = '';
    document.getElementById('reading-text')!.innerHTML = '';
    document.getElementById('reading-note')!.textContent = '';
}

// keepReadingPlace is for the moment before the results replace the reading page. They
// open at their top; a reader who had scrolled gets the paragraph they were at back at
// the same height.
function keepReadingPlace(): void {
    const paras = Array.from(document.getElementById('reading-text')!.children);
    const at = window.scrollY > 0 ? paras.findIndex(para => para.getBoundingClientRect().bottom > 0) : -1;
    const top = paras[at]?.getBoundingClientRect().top;
    window.addEventListener('hashchange', () => { // after renderRoute
        clearReadingPage();
        const para = document.getElementById('read-text')!.children[at];
        if (para) window.scrollBy({ top: para.getBoundingClientRect().top - top, behavior: 'instant' as ScrollBehavior });
    }, { once: true });
}

async function runParse(
    els: ParseFormElements,
    parserMode: ParserMode,
    context: ResultsContext,
    activeBtnId: string,
): Promise<void> {
    const session = learnerSession;
    // EPUB scope is per-form: only THIS form's loaded book contributes to
    // the parse input. A book held in inspect won't be parsed when the user
    // hits Parse from the workbench, and vice versa.
    const epub = els.loadedEpub;
    const text = (epub ? epub.fullText : els.text.value).trim();
    const trustedLang = trustedTextLanguage(els);
    const credit = trustedLang ? trustedTextLanguages.get(els.text)?.credit : undefined;
    const lang = trustedLang || els.lang.value;
    const ws = getLangWarningState(text, lang);

    if (!text) return;
    const cap = formMaxChars(els);
    if (text.length > cap) {
        if (els.anonCapped) {
            showToast(`Anonymous parsing is limited to ${cap.toLocaleString()} characters. Sign up to parse longer texts.`, 'error');
        } else {
            showToast(`Text must be ${cap.toLocaleString()} characters or fewer.`, 'error');
        }
        return;
    }
    if (!trustedLang && ws.blocksParse) return;

    // A fresh anonymous parse re-shows the sign-up ribbon even if the visitor
    // dismissed it on the previous results view (USER_FLOWS §2).
    if (context === 'landing') state.anonRibbonDismissed = false;

    const activeBtn = document.getElementById(activeBtnId) as HTMLButtonElement | null;
    const origLabel = activeBtn?.textContent || '';

    // Disable all parse buttons in the current form
    if (context === 'workbench') setParseButtonsDisabled(true);
    if (activeBtn) {
        activeBtn.disabled = true;
        activeBtn.textContent = 'Parsing…';
    }

    // When an EPUB is loaded, send the chapter array so the server can
    // produce per-chapter Words in a single response. Plain-text parses still
    // send `text`. Server rejects both being populated, so they're mutually
    // exclusive on this side too.
    const body = epub
        ? { lang, parser: parserMode, chapters: epub.chapters.map(ch => ({ title: ch.title, text: ch.text })) }
        : { lang, parser: parserMode, text };

    const preview = epub ? epub.bookTitle : text.slice(0, 60);
    const formRoute = currentRoute();
    const readingTimer = window.setTimeout(() => {
        // Not if they have left the form or last chose the Words tab.
        if (sameLearner(session) && context === 'inspect' && text.length >= READING_PAGE_MIN_CHARS
            && currentRoute() === formRoute && loadResultsTab() === 'read') {
            openReadingPage(text, quotedTitle(preview, lang));
        }
    }, READING_PAGE_DELAY_MS);

    try {
        const resp = await fetchWithDeadline('/api/parse', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            body: JSON.stringify(body),
        });
        if (!resp.ok) {
            // The anonymous over-cap path returns a JSON body with an `error`
            // field; older/plain errors return text. Prefer the JSON message.
            const raw = await resp.text();
            let msg = raw;
            try {
                const parsed = JSON.parse(raw);
                if (parsed && typeof parsed.error === 'string') msg = parsed.error;
            } catch { /* not JSON - use raw text */ }
            throw new Error(msg || resp.statusText);
        }
        const data: ParseResponse = await resp.json();
        if (!sameLearner(session)) return;
        if (credit) {
            const { attribution, source_url, license } = credit;
            data.reading = { attribution, source_url, license };
        }
        state.currentSourceText = text;
        setResultsBook(data, epub);
        persistLastParse(data, preview, parserMode, context);
        if (isReadingPageShown(text)) keepReadingPlace();
        showResults(data, preview, parserMode, context);
    } catch (err: any) {
        if (!sameLearner(session)) return;
        if (isReadingPageShown(text)) renderRoute(); // back to the form
        showToast(`Parse failed: ${err.message}`, 'error');
    } finally {
        clearTimeout(readingTimer);
        if (!sameLearner(session)) return;
        if (!isReadingPageShown()) clearReadingPage();
        if (activeBtn) {
            activeBtn.disabled = false;
            activeBtn.textContent = origLabel;
        }
        if (context === 'workbench') {
            updateLangWarning(els, false);
        } else {
            updateLangWarning(els, true);
        }
    }
}

// ── Post-parse coverage reveal (aha moment #1) ─────────────────────────────
//
// The reveal is a self-contained unit: computeCoverageReveal() derives every
// number from the parse response, renderCoverageReveal() draws + animates it.
// A queued reading-surface redesign will re-home the panel; keep these two
// functions and the .coverage-reveal CSS block as one movable component.
//
// Number source is the *same formula* the server uses for saved-deck
// comprehension (store.DeckComprehension): token-weighted coverage over
// content tokens, where a token counts as covered when its (lemma, pos) is
// known OR ignored. Here that maps to:
//
//   coveredMass = Σ count  over words whose live state is 'known' | 'ignored'
//   totalMass   = Σ count  over all words
//   X%          = coveredMass / totalMass
//
// Top-unlocks mirror DeckComprehension's ranking: over the *unknown* words
// (not known/ignored), order by token count desc (ties: lemma, pos), take the
// top N, and sum their mass. Learning them lifts coverage to
//   Y% = (coveredMass + unlockMass_N) / totalMass.
// We compute N = 10 and N = 20 and show whichever adds the more compelling
// jump - the larger marginal gain, preferring the smaller N on a tie so the
// ask stays small. All live-state reads go through currentLemmaState so an
// in-session "mark known" keeps the reveal honest on re-render.

interface CoverageRevealModel {
    anonymous:    boolean; // no known-state axis; project from frequency
    totalMass:    number;  // Σ token count over all words
    coveredMass:  number;  // Σ token count over known/ignored words
    knownPct:     number;  // rounded X%
    unlockCount:  number;  // chosen N (0 when nothing left to unlock)
    unlockMass:   number;  // token mass carried by the top-N unknown words
    projectedPct: number;  // rounded Y% (or Z% anonymous) after the top-N
    estimated:    boolean; // true when rounding hides a nonzero remainder
}

// A single top-unlock candidate as ranked for the projection.
interface RevealUnlock { lemma: string; pos: string; count: number }

// rankRevealUnlocks orders the unknown words by token mass exactly as
// DeckComprehension's SQL does (COUNT(*) DESC, lemma ASC, pos ASC), so the
// projection lines up with what the saved-deck comprehension endpoint would
// later report for the same words.
function rankRevealUnlocks(unknown: RevealUnlock[]): RevealUnlock[] {
    return [...unknown].sort((a, b) => {
        if (a.count !== b.count) return b.count - a.count;
        const byLemma = compareStrings(a.lemma, b.lemma);
        if (byLemma !== 0) return byLemma;
        return compareStrings(a.pos, b.pos);
    });
}

function computeCoverageReveal(data: ParseResponse): CoverageRevealModel {
    const anonymous = state.role === 'anon';
    let totalMass = 0;
    let coveredMass = 0;
    const unknown: RevealUnlock[] = [];
    for (const word of data.words) {
        const count = word.count;
        if (count <= 0) continue;
        totalMass += count;
        // Signed-in: covered = known OR ignored, read through the live map so
        // in-session changes are reflected. Anonymous has no known state, so
        // every word is an unlock candidate and coverage starts at zero.
        const stateNow = anonymous ? undefined : currentLemmaState(word.lemma, word.pos, wordSurface(word));
        if (stateNow === 'known' || stateNow === 'ignored') {
            coveredMass += count;
        } else {
            unknown.push({ lemma: word.lemma, pos: word.pos, count });
        }
    }

    const knownPct = totalMass === 0 ? 0 : Math.round((coveredMass / totalMass) * 100);

    const ranked = rankRevealUnlocks(unknown);
    const massForTopN = (n: number): number => {
        let sum = 0;
        for (let i = 0; i < n && i < ranked.length; i++) sum += ranked[i].count;
        return sum;
    };
    // Choose the step size. When there are 10 or fewer unknowns, offer exactly
    // those - a clean "learn these and you're done" ask. When there are more,
    // the step is 10 or 20 (never an in-between count): prefer the smaller ask
    // of 10, and only escalate to 20 when the full set of 20 exists AND the
    // extra 10 words buy a materially larger coverage jump (≥5 more points of
    // total token mass). This keeps the projection honest and the ask minimal.
    let unlockCount: number;
    let unlockMass: number;
    if (ranked.length <= 10) {
        unlockCount = ranked.length;
        unlockMass = massForTopN(ranked.length);
    } else {
        const mass10 = massForTopN(10);
        unlockCount = 10;
        unlockMass = mass10;
        if (ranked.length >= 20) {
            const mass20 = massForTopN(20);
            const extraPoints = totalMass === 0 ? 0 : ((mass20 - mass10) / totalMass) * 100;
            if (extraPoints >= 5) {
                unlockCount = 20;
                unlockMass = mass20;
            }
        }
    }

    const projectedMass = coveredMass + unlockMass;
    const projectedPct = totalMass === 0 ? 0 : Math.round((projectedMass / totalMass) * 100);

    // "estimated" flags the copy to hedge (≈/roughly): true whenever the shown
    // whole-percent hides a fraction, i.e. the ratio isn't exact.
    const exact = totalMass !== 0
        && (coveredMass * 100) % totalMass === 0
        && (projectedMass * 100) % totalMass === 0;

    return {
        anonymous,
        totalMass,
        coveredMass,
        knownPct,
        unlockCount,
        unlockMass,
        projectedPct,
        estimated: !exact,
    };
}

// renderCoverageReveal fills the #coverage-reveal panel and runs the count-up +
// bar-fill animation. It is idempotent per parse: showResults clears any prior
// run before calling it, and the animation cancels its own frame on re-entry.
let coverageRevealRaf = 0;
function renderCoverageReveal(data: ParseResponse, animate = true): void {
    const host = document.getElementById('coverage-reveal');
    if (!host) return;
    if (coverageRevealRaf) { cancelAnimationFrame(coverageRevealRaf); coverageRevealRaf = 0; }

    // Deck-detail view has its own comprehension panel; the reveal is for the
    // fresh-parse moment (inspect / landing). No mass means nothing honest to
    // show. Hide in both cases.
    const model = computeCoverageReveal(data);
    if (state.currentContext === 'deck' || model.totalMass === 0) {
        host.classList.add('hidden');
        host.innerHTML = '';
        return;
    }

    const approx = model.estimated ? '≈' : '';
    // knownPct is the bar floor and, for signed-in, the count-up target - the
    // "you already know X%" number. The gain segment previews the projected
    // lift to Y%. For anonymous there is no known floor (0), so the count-up
    // target is the frequency figure Z% itself.
    const knownPct = model.anonymous ? 0 : model.knownPct;
    const projectedPct = model.projectedPct;
    const gainWidth = Math.max(0, projectedPct - knownPct);
    const figureTarget = model.anonymous ? projectedPct : knownPct;

    let headline: string;
    let projection: string;
    if (model.anonymous) {
        // Projection-from-zero: no known state exists, so the honest reveal is
        // frequency-based. Doubles as the signup hook (ribbon follows).
        headline = `The ${model.unlockCount} most frequent words in this text carry `
            + `<strong class="coverage-reveal-figure" id="coverage-reveal-figure">${approx}${figureTarget}%</strong> of it`;
        projection = `Learn those first to read most of what is here. `
            + `An account tracks the words you already know and shows how much of any text you will understand.`;
    } else {
        headline = `You already know <strong class="coverage-reveal-figure" id="coverage-reveal-figure">`
            + `${approx}${figureTarget}%</strong> of this text`;
        projection = model.unlockCount > 0 && projectedPct > knownPct
            ? `Learn the top <strong>${model.unlockCount}</strong> words `
              + `<span aria-hidden="true">→</span> ${approx}${projectedPct}%`
            : `You know every word here that this parse can attach.`;
    }

    host.innerHTML = `
        <div class="coverage-reveal-inner">
            <p class="coverage-reveal-headline">${headline}</p>
            <div class="coverage-reveal-bar" role="img"
                 aria-label="${model.anonymous
                    ? `Roughly ${projectedPct} percent of tokens are carried by the ${model.unlockCount} most frequent words`
                    : `You know roughly ${knownPct} percent of this text; learning ${model.unlockCount} more words reaches roughly ${projectedPct} percent`}">
                <div class="coverage-reveal-known" id="coverage-reveal-known"></div>
                <div class="coverage-reveal-gain" id="coverage-reveal-gain"></div>
            </div>
            <p class="coverage-reveal-projection">${projection}</p>
        </div>`;
    host.classList.remove('hidden');

    const figureEl = document.getElementById('coverage-reveal-figure');
    const knownBar = document.getElementById('coverage-reveal-known');
    const gainBar  = document.getElementById('coverage-reveal-gain');
    if (!figureEl || !knownBar || !gainBar) return;

    const setBars = (knownW: number, gainW: number): void => {
        knownBar.style.width = `${knownW}%`;
        gainBar.style.width = `${gainW}%`;
    };
    const setFigure = (pct: number): void => {
        figureEl.textContent = `${approx}${pct}%`;
    };

    const reduce = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
    if (reduce || !animate) {
        // Collapse to the final state instantly: reduced-motion users, and
        // in-session refreshes (a known/ignore toggle updates the numbers
        // without re-playing the entrance animation).
        setBars(knownPct, gainWidth);
        setFigure(figureTarget);
        return;
    }

    // Count-up the headline figure to figureTarget while the bar fills from 0 to
    // its known floor + projected gain, ~1.2s ease-out. The full bar animates
    // from the known level up to the projected level - the preview of the lift.
    const durationMs = 1200;
    setBars(0, 0);
    setFigure(0);
    const t0 = performance.now();
    const easeOut = (t: number): number => 1 - Math.pow(1 - t, 3);
    const tick = (now: number): void => {
        const raw = Math.min(1, (now - t0) / durationMs);
        const e = easeOut(raw);
        const knownNow = knownPct * e;
        const gainNow = gainWidth * e;
        setBars(knownNow, gainNow);
        // The headline figure counts to figureTarget - the number the user is
        // meant to feel - settling exactly on the API-derived value.
        setFigure(Math.round(figureTarget * e));
        if (raw < 1) {
            coverageRevealRaf = requestAnimationFrame(tick);
        } else {
            setBars(knownPct, gainWidth);
            setFigure(figureTarget);
            coverageRevealRaf = 0;
        }
    };
    coverageRevealRaf = requestAnimationFrame(tick);
}

// ── Results rendering (shared) ─────────────────────────────────────────────

function computeCoverageScore(data: ParseResponse): {
    score: number;
    definedRows: number;
    definedTokens: number;
    rowCoverage: number;
    tokenCoverage: number;
} {
    const definedRows = data.words.filter(word => Boolean(word.gloss)).length;
    const definedTokens = data.words.reduce((sum, word) => sum + (word.gloss ? word.count : 0), 0);
    const expandedTokens = data.words.reduce((sum, word) => sum + word.count, 0);
    const tokenDenominator = Math.max(data.total_tokens, expandedTokens);
    const rowCoverage = data.words.length === 0 ? 0 : definedRows / data.words.length;
    const tokenCoverage = tokenDenominator === 0 ? 0 : definedTokens / tokenDenominator;
    const score = Math.min(100, Math.round(((tokenCoverage * 0.7) + (rowCoverage * 0.3)) * 100));
    return { score, definedRows, definedTokens, rowCoverage, tokenCoverage };
}

function matchesPOSFilter(pos: string, filter: POSFilter): boolean {
    if (filter === 'all') return true;
    if (filter === 'NOUN') return NOUN_POS.includes(pos);
    if (filter === 'VERB') return VERB_POS.includes(pos);
    if (filter === 'ADJ') return ADJ_POS.includes(pos);
    if (filter === 'ADV') return ADV_POS.includes(pos);
    if (filter === 'other') return OTHER_POS.includes(pos);
    return true;
}

function filterWords(words: DisplayWordEntry[], filter: POSFilter): DisplayWordEntry[] {
    return filter === 'all' ? words : words.filter(w => matchesPOSFilter(w.pos, filter));
}

function sortWords(words: DisplayWordEntry[], sort: SortState): DisplayWordEntry[] {
    const sorted = [...words];
    const direction = sort.dir === 'asc' ? 1 : -1;
    sorted.sort((a, b) => {
        let cmp = 0;
        switch (sort.key) {
            case 'row':   cmp = a.originalIndex - b.originalIndex; break;
            case 'lemma': cmp = compareStrings(a.lemma, b.lemma); break;
            case 'pos':   cmp = compareStrings(posLabel(a.pos), posLabel(b.pos)); break;
            case 'forms': cmp = compareStrings(a.forms.join(', '), b.forms.join(', ')); break;
            case 'definition': {
                const aMissing = a.gloss ? 0 : 1;
                const bMissing = b.gloss ? 0 : 1;
                cmp = aMissing - bMissing;
                if (cmp === 0) cmp = compareStrings(a.gloss || '', b.gloss || '');
                break;
            }
            case 'tokens': cmp = a.count - b.count; break;
        }
        if (cmp !== 0) return cmp * direction;
        return a.originalIndex - b.originalIndex;
    });
    return sorted;
}

function highlightFormsInSentence(sentence: string, forms: string[]): string {
    let result = escapeHtml(sentence);
    for (const form of forms) {
        const escaped = escapeRegExp(escapeHtml(form));
        const regex = new RegExp(`\\b(${escaped})\\b`, 'gi');
        result = result.replace(regex, '<span class="highlight-form">$1</span>');
    }
    return result;
}

function updateSortButtons(): void {
    document.querySelectorAll<HTMLButtonElement>('.sort-btn').forEach(btn => {
        const key = btn.dataset.sort as SortKey | undefined;
        if (!key) return;
        const active = state.currentSort.key === key;
        btn.classList.toggle('active', active);
        btn.setAttribute('aria-sort', active ? state.currentSort.dir : 'none');
        const arrow = btn.querySelector<HTMLElement>('.sort-arrow');
        if (arrow) arrow.textContent = active ? (state.currentSort.dir === 'asc' ? ' ↑' : ' ↓') : '';
    });
}

function updatePOSFilterButtons(): void {
    document.querySelectorAll<HTMLButtonElement>('.pos-filter-chip').forEach(btn => {
        const filter = btn.dataset.filter as POSFilter | undefined;
        const active = filter === state.currentPOSFilter;
        btn.classList.toggle('active', active);
        btn.setAttribute('aria-pressed', active ? 'true' : 'false');
    });
}

// senseKey identifies a selected study sense within the current parse.
const SENSE_KEY_SEP = '\x00';
function senseKey(surface: string, lemma: string, pos: string): string {
    return [surface, lemma, pos].join(SENSE_KEY_SEP);
}

// ambiguousSurfacesForRow returns the ambiguous surfaces (with candidates) that
// this results row's forms touch. A row aggregates by (lemma, pos) but the chip
// is per surface, so a row can surface more than one ambiguous form.
function ambiguousSurfacesForRow(w: WordEntry): AmbiguousSurface[] {
    if (state.ambiguityBySurface.size === 0) return [];
    const out: AmbiguousSurface[] = [];
    const seen = new Set<string>();
    for (const form of w.forms) {
        if (seen.has(form)) continue;
        const amb = state.ambiguityBySurface.get(form);
        if (amb) {
            seen.add(form);
            out.push(amb);
        }
    }
    return out;
}

// renderAmbiguityPanel builds the expanded "Multiple possible meanings" content
// for one ambiguous surface: the sentence context, the candidate meanings, and
// per-candidate actions. Copy is verbatim from USER_FLOWS §5 / srs-deck-spec.
function renderAmbiguityPanel(lang: string, amb: AmbiguousSurface): string {
    const example = amb.example
        ? `<p class="ambiguity-example">${highlightFormsInSentence(amb.example, [amb.surface])}</p>`
        : '';
    const rows = amb.candidates.map(c => {
        const key = senseKey(amb.surface, c.lemma, c.pos);
        const isKnown = currentLemmaState(c.lemma, c.pos, amb.surface) === 'known';
        const isStudy = state.selectedSenses.has(key);
        const pending = state.ambiguityKnownPending.has(key);
        const glossHtml = c.gloss
            ? escapeHtml(c.gloss)
            : '<span class="no-gloss">meaning unavailable</span>';
        const posPill = `<span class="pos-pill" data-pos="${escapeHtml(c.pos)}" data-tooltip="${escapeHtml(posLabel(c.pos))}">${escapeHtml(posAbbrev(c.pos))}</span>`;
        // "Study this meaning" helper copy is fixed by the grill in parse
        // results: "Creates a review card when you save."
        return `<div class="ambiguity-candidate${isKnown ? ' is-known' : ''}"
                data-surface="${escapeAttr(amb.surface)}"
                data-lemma="${escapeAttr(c.lemma)}"
                data-pos="${escapeAttr(c.pos)}">
            <div class="ambiguity-candidate-head">
                <span class="ambiguity-candidate-lemma">${escapeHtml(c.lemma)}</span>
                ${posPill}
                <span class="ambiguity-candidate-gloss">${glossHtml}</span>
            </div>
            <div class="ambiguity-candidate-actions">
                <button type="button" class="ambiguity-know-btn${isKnown ? ' is-active' : ''}"
                    data-ambiguity-action="know"
                    ${pending || isKnown ? 'disabled' : ''}>
                    ${isKnown ? 'You know this meaning' : 'I know this meaning'}
                </button>
                <button type="button" class="ambiguity-study-btn${isStudy ? ' is-active' : ''}"
                    data-ambiguity-action="study"
                    ${isKnown ? 'disabled' : ''}
                    data-tooltip="Creates a review card when you save.">
                    ${isStudy ? 'Selected to study' : 'Study this meaning'}
                </button>
                <button type="button" class="ambiguity-notsure-btn${isStudy ? ' is-active' : ''}"
                    data-ambiguity-action="notsure"
                    ${isKnown ? 'disabled' : ''}>
                    Not sure
                </button>
            </div>
        </div>`;
    }).join('');
    return `<div class="ambiguity-panel" data-ambiguity-panel="${escapeAttr(amb.surface)}">
        <p class="ambiguity-panel-title">Multiple possible meanings for “${escapeHtml(amb.surface)}”</p>
        ${example}
        <div class="ambiguity-candidates">${rows}</div>
        <div class="ambiguity-panel-foot">
            <span class="ambiguity-study-hint">Creates a review card when you save.</span>
            <button type="button" class="ambiguity-flag-btn"
                data-ambiguity-action="flag"
                data-surface="${escapeAttr(amb.surface)}">None of these looks right</button>
        </div>
    </div>`;
}

// wordStateButton is a row's Known or Ignore button. The full table render and
// refreshWordInTable both use it, so the two can't drift apart.
function wordStateButton(lang: string, lemma: string, pos: string, surface: string, target: LemmaStateStatus): string {
    const active = currentLemmaState(lemma, pos, surface) === target;
    const attrs = `data-surface="${escapeAttr(surface)}" data-lemma-status="${active ? 'neutral' : target}"
                    data-lemma="${escapeAttr(lemma)}"
                    data-pos="${escapeAttr(pos)}"
                    ${state.pendingLemmaStates.has(lemmaStateKey(lang, lemma, pos)) ? 'disabled' : ''}`;
    if (target === 'known') {
        const icon = active
            ? '<svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true"><path d="M3.5 8.5l3 3 6-6.5" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/></svg>'
            : '<svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true"><circle cx="8" cy="8" r="6" fill="none" stroke="currentColor" stroke-width="1.5"/></svg>';
        return `<button type="button"
                    class="word-pill word-pill-known${active ? ' is-active' : ''}"
                    data-tooltip="${active ? 'Mark as unknown' : 'Mark as known'}"
                    ${attrs}>
                    ${icon}<span>${active ? 'Known' : 'Unknown'}</span>
                </button>`;
    }
    const tooltip = active ? 'Stop ignoring' : 'Ignore';
    const trashIcon = '<svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true"><path d="M3 4h10M6.5 4V2.5h3V4M5 4l.7 9.5a1 1 0 001 .9h2.6a1 1 0 001-.9L11 4M7 7v5M9 7v5" fill="none" stroke="currentColor" stroke-width="1.3" stroke-linecap="round" stroke-linejoin="round"/></svg>';
    return `<button type="button"
                    class="word-icon-btn word-icon-ignore${active ? ' is-active' : ''}"
                    data-tooltip="${tooltip} all forms of this meaning"
                    aria-label="${tooltip}"
                    ${attrs}>${trashIcon}</button>`;
}

// A big deck's rows are added in slices: the first ones show at once and the
// page stays usable meanwhile. Every slice makes the browser lay out the whole
// table again, so smaller slices take longer in total.
const FIRST_ROWS = 60;
const ROWS_PER_SLICE = 300;

// finishTable adds all rows still missing, for things that need every row.
let finishTable = (): void => {};
// The page loses focus when the browser's find bar opens, by key or by menu.
for (const event of ['blur', 'beforeprint', 'copy']) {
    window.addEventListener(event, () => finishTable());
}

function renderResultsTable(data: ParseResponse): void {
    const tbody = document.getElementById('word-table-body');
    const table = document.getElementById('word-table');
    const help  = document.getElementById('results-help');
    if (!tbody || !table || !help) return;

    const baseWords = data.words.map((word, index) => ({ ...word, originalIndex: index }));
    const filteredWords = filterWords(baseWords, state.currentPOSFilter);
    const sortedWords = sortWords(filteredWords, state.currentSort);
    const hasGrammar = data.words.some(word => Boolean(word.grammar_label));
    const showActions = state.role === 'user' || state.role === 'admin';

    help.textContent = hasGrammar
        ? `Coverage = dictionary-backed tokens. Grammar labels shown as badges when case/morphology was inferred.`
        : `Coverage = dictionary-backed tokens. Grammar labels appear when case/morphology inference is available.`;

    // If a tooltip is currently visible, its trigger is about to be wiped by
    // the innerHTML reassignment below. The browser won't fire mouseout for
    // a removed-then-replaced element, so we hide explicitly to avoid a
    // stuck tooltip when the user hasn't moved the mouse.
    hidePortalTooltip();

    const rowHtml = (w: DisplayWordEntry, index: number): string => {
        const grammarBadge = w.grammar_label
            ? `<span class="grammar-badge">${escapeHtml(w.grammar_label)}</span>`
            : '';

        const rowKey = `${index}`;
        // Example sentence is NOT rendered into the DOM until the user clicks
        // the toggle. Storing the highlighted HTML in a data-* attribute keeps
        // the text out of the searchable document, so browser find (Ctrl+F)
        // can't match against collapsed examples.
        const exampleToggle = w.example_sentence
            ? `<button type="button" class="example-toggle" data-example-toggle="${rowKey}" aria-expanded="false" data-example-html="${escapeAttr(highlightFormsInSentence(w.example_sentence, w.forms))}">▸ example</button>`
            : '';
        const exampleBlock = w.example_sentence
            ? `<div class="example-text hidden" data-example-text="${rowKey}" hidden></div>`
            : '';

        const glossHtml = w.gloss
            ? escapeHtml(w.gloss)
            : '<span class="no-gloss">Missing</span>';

        const posPill = `<span class="pos-pill" data-pos="${escapeHtml(w.pos)}" data-tooltip="${escapeHtml(posLabel(w.pos))}">${escapeHtml(posAbbrev(w.pos))}</span>`;

        const surfaceForm = w.forms[0] || w.lemma;
        const pencilIcon = '<svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true"><path d="M11.5 2.5l2 2-7.5 7.5-2.5.5.5-2.5 7.5-7.5z" fill="none" stroke="currentColor" stroke-width="1.3" stroke-linecap="round" stroke-linejoin="round"/></svg>';
        const actionCell = showActions
            ? `<td class="col-actions"><div class="word-actions">
                ${wordStateButton(data.lang, w.lemma, w.pos, surfaceForm, 'known')}
                ${wordStateButton(data.lang, w.lemma, w.pos, surfaceForm, 'ignored')}
                <button type="button" class="word-icon-btn correction-btn"
                    data-lemma="${escapeHtml(w.lemma)}"
                    data-pos="${escapeHtml(w.pos)}"
                    data-surface="${escapeHtml(surfaceForm)}"
                    data-grammar="${escapeHtml(w.grammar_label || '')}"
                    data-tooltip="Suggest fix"
                    aria-label="Suggest fix">${pencilIcon}</button>
               </div></td>`
            : '';
        // Multiple-possible-meanings chip (signed-in only). One chip per
        // ambiguous surface this row touches; expanding shows the meaning check.
        const ambRows = showActions ? ambiguousSurfacesForRow(w) : [];
        const ambChips = ambRows.map(amb => {
            const expanded = state.ambiguityExpanded.has(amb.surface);
            return `<button type="button" class="ambiguity-chip${expanded ? ' is-open' : ''}"
                data-ambiguity-chip="${escapeAttr(amb.surface)}"
                aria-expanded="${expanded ? 'true' : 'false'}">
                ${expanded ? '▾' : '▸'} Multiple possible meanings</button>`;
        }).join('');
        const ambPanels = ambRows
            .filter(amb => state.ambiguityExpanded.has(amb.surface))
            .map(amb => `<tr class="ambiguity-row"><td class="col-row"></td><td colspan="4">${renderAmbiguityPanel(data.lang, amb)}</td></tr>`)
            .join('');

        return `<tr class="word-row">
            <td class="col-row">${index + 1}</td>
            <td class="col-lemma">
                <div class="lemma-pos-grid">
                    <span class="lemma-side">${showActions && surfaceForm.toLowerCase() !== w.lemma.toLowerCase() ? escapeHtml(surfaceForm) + ' → ' : ''}${escapeHtml(w.lemma)}${grammarBadge}</span>
                    <span class="pos-side">${posPill}</span>
                </div>
                ${exampleToggle}
                ${ambChips}
                ${exampleBlock}
            </td>
            <td class="col-def">${glossHtml}</td>
            <td class="col-count">${w.count}</td>
            ${actionCell}
        </tr>${ambPanels}`;
    };

    let added = 0;
    const addRows = (count: number): void => {
        const part = document.createElement('template');
        part.innerHTML = sortedWords.slice(added, added + count).map((w, i) => rowHtml(w, added + i)).join('');
        added = Math.min(added + count, sortedWords.length);
        wireRows(part.content, data);
        tbody.append(part.content);
    };

    // Someone who has scrolled down keeps their place: the first rows reach at
    // least as far as the old ones on and above the screen.
    const seen = Array.from(tbody.children).filter(row => {
        const { top, height } = row.getBoundingClientRect();
        return height > 0 && top < window.innerHeight;
    }).length;
    tbody.innerHTML = '';
    addRows(seen + FIRST_ROWS);

    // Empty space stands in for the missing rows, so the scrollbar is about as
    // long as it will be with all of them.
    const fullHeight = tbody.offsetHeight / added * sortedWords.length;
    const leaveSpace = (): void => {
        const missing = added < sortedWords.length ? Math.max(0, fullHeight - tbody.offsetHeight) : 0;
        table.style.marginBottom = `${missing}px`;
    };
    leaveSpace();

    const firstRow = tbody.firstElementChild;
    let lastTop = NaN;
    const fill = (count: number): void => {
        if (!tbody.firstChild) table.style.marginBottom = '';
        // Done, or these rows were cleared or redrawn meanwhile.
        if (added === sortedWords.length || !firstRow?.isConnected) return;
        const { top, bottom } = tbody.getBoundingClientRect();
        // Scrolling came to rest on the empty space: add all rows now.
        const rowsAwaited = fullHeight > 0 && bottom < window.innerHeight && top === lastTop;
        lastTop = top;
        // The table's box scrolls, or on a phone the whole page. Whoever went
        // to the end stays there, although the height was a guess.
        const atEnd = [table.parentElement!, document.documentElement].filter(box =>
            box.scrollTop > 0 && box.scrollTop + box.clientHeight >= box.scrollHeight - 1);
        addRows(rowsAwaited ? Infinity : count);
        leaveSpace();
        atEnd.forEach(box => { box.scrollTop = box.scrollHeight; });
        fillAfterPaint();
    };
    const fillAfterPaint = (): void => {
        requestAnimationFrame(() => setTimeout(fill, 0, ROWS_PER_SLICE));
    };
    finishTable = () => fill(Infinity);
    fillAfterPaint();

    updateSortButtons();
    updatePOSFilterButtons();
}

// wireRows attaches the click handlers to newly built rows.
function wireRows(rows: DocumentFragment, data: ParseResponse): void {
    rows.querySelectorAll<HTMLButtonElement>('.word-pill, .word-icon-btn').forEach(btn => {
        btn.addEventListener('click', () => {
            const status = btn.dataset.lemmaStatus as LemmaStateUpdate | undefined;
            const lemma = btn.dataset.lemma || '';
            const pos = btn.dataset.pos || '';
            if (status && lemma && pos) {
                void markResultLemma(status, lemma, pos, btn.dataset.surface || lemma, btn);
            }
        });
    });

    rows.querySelectorAll<HTMLButtonElement>('.example-toggle').forEach(btn => {
        btn.addEventListener('click', () => {
            const example = btn.closest('td')?.querySelector<HTMLElement>('.example-text');
            if (!example) return;
            const willOpen = example.classList.contains('hidden');
            if (willOpen) {
                if (!example.innerHTML) {
                    example.innerHTML = btn.dataset.exampleHtml || '';
                }
                example.classList.remove('hidden');
                example.removeAttribute('hidden');
            } else {
                example.classList.add('hidden');
                example.setAttribute('hidden', '');
                // Wipe the rendered HTML so Ctrl+F can't match it while
                // collapsed (defense in depth alongside display:none).
                example.innerHTML = '';
            }
            btn.setAttribute('aria-expanded', willOpen ? 'true' : 'false');
            btn.textContent = willOpen ? '▾ example' : '▸ example';
        });
    });

    // Wire up newly-rendered correction buttons
    rows.querySelectorAll<HTMLButtonElement>('.correction-btn').forEach(btn => {
        btn.addEventListener('click', () => openCorrectionModal({
            lemma:                  btn.dataset.lemma   || '',
            pos:                    btn.dataset.pos     || '',
            surface:                btn.dataset.surface || btn.dataset.lemma || '',
            occurrence:             0,
            original_grammar_label: btn.dataset.grammar || '',
        }));
    });

    wireAmbiguityControls(rows, data);
}

// refreshWordInTable shows one word's new state by updating its own buttons.
// Rebuilding the table for one word takes about a second on a big deck. No
// filter, sort or row number depends on the state, so the other rows stand.
function refreshWordInTable(data: ParseResponse, lemma: string, pos: string): void {
    // An open meanings panel shows the state of several words, and signing out
    // removes the buttons from every row.
    if (state.ambiguityExpanded.size > 0 || state.role === 'anon') {
        renderResultsTable(data);
        return;
    }
    hidePortalTooltip();
    const fresh = document.createElement('template');
    document.querySelectorAll<HTMLButtonElement>('#word-table-body [data-lemma-status]').forEach(btn => {
        if (btn.dataset.lemma !== lemma || btn.dataset.pos !== pos) return;
        const target = btn.classList.contains('word-pill-known') ? 'known' : 'ignored';
        fresh.innerHTML = wordStateButton(data.lang, lemma, pos, btn.dataset.surface || lemma, target);
        const next = fresh.content.firstElementChild as HTMLButtonElement;
        btn.disabled = next.disabled;
        // Same state (the click itself, a failed save): nothing else to redraw.
        if (btn.dataset.lemmaStatus === next.dataset.lemmaStatus) return;
        Array.from(next.attributes).forEach(attr => btn.setAttribute(attr.name, attr.value));
        btn.innerHTML = next.innerHTML;
        // Show the new color at once: a fade would repaint the page every frame.
        btn.getAnimations().forEach(fade => fade.finish());
    });
}

// wireAmbiguityControls attaches the chip-toggle and per-candidate action
// handlers for the Multiple-possible-meanings flow. Re-run on every table
// render because innerHTML replacement drops listeners.
function wireAmbiguityControls(root: ParentNode, data: ParseResponse): void {
    root.querySelectorAll<HTMLButtonElement>('.ambiguity-chip').forEach(btn => {
        btn.addEventListener('click', () => {
            const surface = btn.dataset.ambiguityChip || '';
            if (!surface) return;
            if (state.ambiguityExpanded.has(surface)) {
                state.ambiguityExpanded.delete(surface);
            } else {
                state.ambiguityExpanded.add(surface);
            }
            renderResultsTable(data);
        });
    });

    root.querySelectorAll<HTMLButtonElement>('[data-ambiguity-action]').forEach(btn => {
        btn.addEventListener('click', () => {
            const action = btn.dataset.ambiguityAction;
            if (action === 'flag') {
                const surface = btn.dataset.surface || '';
                // "None of these looks right" is parser feedback, never a
                // study/known action. Open the flag-only correction path with
                // the surface + first-occurrence context prefilled.
                const amb = state.ambiguityBySurface.get(surface);
                openCorrectionModal({
                    lemma:                  amb?.candidates[0]?.lemma || surface,
                    pos:                    amb?.candidates[0]?.pos || 'X',
                    surface,
                    occurrence:             0,
                    original_grammar_label: '',
                }, { forceFlagOnly: true });
                return;
            }
            const holder = btn.closest<HTMLElement>('.ambiguity-candidate');
            if (!holder) return;
            const surface = holder.dataset.surface || '';
            const lemma   = holder.dataset.lemma || '';
            const pos     = holder.dataset.pos || '';
            if (action === 'know') {
                void ambiguityMarkKnown(data.lang, surface, lemma, pos);
            } else if (action === 'study' || action === 'notsure') {
                // "Not sure" behaves conservatively like study: keep selected.
                state.selectedSenses.add(senseKey(surface, lemma, pos));
                refreshResultsViews({ lemma, pos });
                // Keep an open reading popover (which reuses this panel) in step.
                if (state.readPopoverSurface === surface) {
                    const body = document.getElementById('read-popover-body');
                    if (body) {
                        body.innerHTML = renderReadPopoverBody(surface, data);
                        wireReadPopoverControls(body, data);
                    }
                }
            }
        });
    });
}

// ambiguityMarkKnown records a resolved (lemma, pos) as known via the existing
// lemma-state endpoint (current known model is (lemma, pos)-backed), updates
// coverage in place, and excludes that sense from the pending deck selection.
async function ambiguityMarkKnown(lang: string, surface: string, lemma: string, pos: string): Promise<void> {
    const session = learnerSession;
    const key = senseKey(surface, lemma, pos);
    if (state.ambiguityKnownPending.has(key)) return;
    state.ambiguityKnownPending.add(key);
    if (state.currentResults) refreshWordInTable(state.currentResults, lemma, pos);
    try {
        const resp = await fetchWithDeadline('/api/lemma-state', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            body: JSON.stringify({ lang, surface, lemma, pos, status: 'known' }),
        });
        if (!sameLearner(session)) return;
        if (!resp.ok) throw new Error(await resp.text() || 'Failed to update word');
        recordWordState(lang, lemma, pos, surface, 'known');
        // A known sense is no longer a study candidate.
        state.selectedSenses.delete(key);
        countsChanged();
        showToast('Meaning marked known.', 'success');
    } catch (err: any) {
        if (!sameLearner(session)) return;
        showToast(err.message || 'Failed to update word.', 'error');
    } finally {
        if (!sameLearner(session)) return;
        state.ambiguityKnownPending.delete(key);
        refreshResultsViews({ lemma, pos });
        // If the reading popover is open on this surface, re-render its body so
        // the just-marked sense reflects known state.
        if (state.readPopoverSurface === surface && state.currentResults) {
            const body = document.getElementById('read-popover-body');
            if (body) {
                body.innerHTML = renderReadPopoverBody(surface, state.currentResults);
                wireReadPopoverControls(body, state.currentResults);
            }
        }
    }
}

// ── Reading surface (Read / Words tabs, the living text) ───────────────────
//
// The Read view is the text-first inversion of results: it renders the source
// text (state.currentReadText) with paragraph structure preserved, and colors
// every parsed token by its live learner state. Words is the existing lemma
// table, untouched. The two tabs share one parse; the Read view derives its
// per-token state from the same currentLemmaStates / selectedSenses model the
// table uses, so a known/ignore/study action from either tab (or the popover)
// updates both through refreshResultsViews().
//
// No new server data: WordEntry.forms carries the exact (case-preserved) surface
// strings each (lemma, pos) resolved from, so we tokenize the source text on the
// client and match each surface back to its WordEntry(ies). A surface that maps
// to more than one row is a homograph - routed to the ambiguity popover, which
// reuses the Multiple-possible-meanings rendering.

const RESULTS_TAB_KEY = 'finnestdb:resultsTab:v1';

function loadResultsTab(): ResultsTab {
    try {
        return localStorage.getItem(RESULTS_TAB_KEY) === 'words' ? 'words' : 'read';
    } catch {
        return 'read';
    }
}

function saveResultsTab(tab: ResultsTab): void {
    try { localStorage.setItem(RESULTS_TAB_KEY, tab); } catch { /* storage unavailable */ }
}

// buildFormIndex maps each surface form to the WordEntry rows that list it. A
// homograph surface (e.g. "kuusi" → NUM + NOUN) maps to more than one entry.
function buildFormIndex(data: ParseResponse): Map<string, WordEntry[]> {
    const index = new Map<string, WordEntry[]>();
    for (const word of data.words) {
        for (const form of word.forms) {
            const rows = index.get(form);
            if (rows) rows.push(word);
            else index.set(form, [word]);
        }
    }
    return index;
}

// Token-status classification for the Read view. Returns the CSS state class for
// a resolved surface. Ignored words render neutral (uncolored) - the least noisy
// treatment, since an ignored word is a deliberate "don't show me this" signal
// and coloring it would add visual weight to something the learner suppressed.
type ReadTokenStatus = 'known' | 'learning' | 'new' | 'neutral' | 'unresolved';

function readTokenStatus(rows: WordEntry[]): ReadTokenStatus {
    // Aggregate over every row a surface resolves to. Priority for the single
    // shown color, most-settled first: known > ignored(neutral) > learning >
    // new. "learning" = the sense is a pending study selection (selectedSenses)
    // OR already has a study card (currentLemmaState has no 'learning' value in
    // the (lemma,pos) model, so study intent is carried only by selectedSenses).
    let sawLearning = false;
    let sawNew = false;
    for (const w of rows) {
        const st = currentLemmaState(w.lemma, w.pos, wordSurface(w));
        if (st === 'known') return 'known';
        if (st === 'ignored') return 'neutral';
        // Study selection: any selected sense whose (lemma,pos) matches this row.
        const studied = [...state.selectedSenses].some(k => {
            const [form, lemma, pos] = k.split(SENSE_KEY_SEP);
            return form.toLowerCase() === wordSurface(w).toLowerCase() && lemma === w.lemma && pos === w.pos;
        });
        if (studied) sawLearning = true;
        else sawNew = true;
    }
    if (sawLearning) return 'learning';
    if (sawNew) return 'new';
    return 'neutral';
}

// TEXT_TOKEN_RE splits source text into word tokens vs. non-word runs while
// keeping every character (so the rendered text is byte-faithful to the source
// minus HTML escaping). \p{L}\p{N} word chars plus intra-word marks the parser
// treats as part of a token (apostrophe, hyphen). Everything else - whitespace,
// punctuation - is passed through as plain text.
const TEXT_TOKEN_RE = /[\p{L}\p{N}][\p{L}\p{N}'’\-]*/gu;

// A button for every word of a book takes seconds and gigabytes to build. So the
// whole text goes in as plain text, cut into pieces, and only the pieces on the
// screen and READ_AHEAD characters on either side get tappable, colored words.
// With words always ready ahead, Tab moves from word to word through the book.
const READ_PIECE = 1200;
const READ_AHEAD = 3000;

let readObserver: IntersectionObserver | null = null;
let colorReadTextOnScreen = (): void => {};
let colorAllReadText = (): void => {};
let colorReadTextAround = (_word: Element): void => {};
// What tells that the reader is back in the text, see colorReadTextOnScreen.
for (const event of ['focus', 'wheel', 'touchmove']) {
    window.addEventListener(event, () => colorReadTextOnScreen(), { passive: true });
}
window.addEventListener('focusin', event => colorReadTextAround(event.target as Element));
window.addEventListener('beforeprint', () => colorAllReadText());

// cutReadText cuts a paragraph into pieces, always before white space, so that no
// word is split.
function cutReadText(para: string): string[] {
    const pieces: string[] = [];
    for (let start = 0; start < para.length;) {
        let end = start + READ_PIECE;
        while (end < para.length && !/\s/.test(para[end])) end++;
        pieces.push(para.slice(start, end));
        start = end;
    }
    return pieces;
}

// Renders each line on its own, joining with <br> so poem/line structure survives.
function renderReadLines(text: string, renderLine: (line: string) => string): string {
    return text.split('\n').map(renderLine).join('<br>');
}

// renderReadView renders state.currentReadText into #read-text with paragraph
// structure preserved and each parsed surface as a tappable, state-colored span.
// Anonymous parses get neutral coloring (no learner state exists).
function renderReadView(data: ParseResponse): void {
    const host = document.getElementById('read-text');
    if (!host) return;
    readObserver?.disconnect();
    colorReadTextOnScreen = colorReadTextAround = colorAllReadText = () => {};
    const source = state.currentReadText;
    if (!source.trim()) {
        host.innerHTML = '<p class="read-empty">The source text isn\'t available for this view.</p>';
        return;
    }
    colorReadText(host, drawReadText(host, source), data);
}

// drawReadText puts the text in as plain text and returns its pieces.
function drawReadText(host: HTMLElement, source: string): string[] {
    // Split on blank lines into paragraphs; preserve single newlines as breaks.
    const texts: string[] = [];
    const html = source.replace(/\r\n/g, '\n').split(/\n{2,}/).map(para => {
        if (!para.trim()) return '';
        const pieces = cutReadText(para);
        texts.push(...pieces);
        return `<p class="read-para">${pieces.map(text =>
            `<span class="read-piece">${renderReadLines(text, escapeHtml)}</span>`).join('')}</p>`;
    }).join('');
    host.innerHTML = html || '<p class="read-empty">Nothing to show.</p>';
    return texts;
}

// replaceReadPiece gives a piece its words and keeps a selection that starts or ends
// in it. That may be a word just found: the browser would have focused it had it been
// tappable, so that Tab goes on from there.
function replaceReadPiece(piece: HTMLElement, html: string): void {
    const selection = getSelection();
    const ends: [Node | null, number][] = selection
        ? [[selection.anchorNode, selection.anchorOffset], [selection.focusNode, selection.focusOffset]] : [];
    const chars = ends.map(([node, offset]) => {
        if (!piece.contains(node)) return -1;
        const before = document.createRange();
        before.setStart(piece, 0);
        before.setEnd(node!, offset);
        return before.toString().length;
    });
    piece.innerHTML = html;
    if (chars.every(n => n < 0)) return;
    const [[anchor, anchorOffset], [focus, focusOffset]] = ends.map((end, i): [Node | null, number] => {
        if (chars[i] < 0) return end;
        const texts = document.createTreeWalker(piece, NodeFilter.SHOW_TEXT);
        let left = chars[i];
        while (texts.nextNode()) {
            const length = texts.currentNode.nodeValue!.length;
            if (left < length) return [texts.currentNode, left];
            left -= length;
        }
        return [piece, piece.childNodes.length];
    });
    selection!.setBaseAndExtent(anchor!, anchorOffset, focus!, focusOffset);
    if (chars[0] >= 0 && !selection!.isCollapsed && document.activeElement === document.body) {
        anchor!.parentElement!.closest<HTMLElement>('.read-token')?.focus({ preventScroll: true });
    }
}

function colorReadText(host: HTMLElement, texts: string[], data: ParseResponse): void {
    const pieces = Array.from(host.querySelectorAll<HTMLElement>('.read-piece'));
    const color = (i: number): void => {
        const piece = pieces[i];
        if (!piece.classList.contains('read-piece')) return; // done before
        piece.classList.remove('read-piece');
        const anonymous = state.role === 'anon';
        replaceReadPiece(piece, renderReadLines(texts[i], line => renderReadLine(line, anonymous)));
        wireReadTokens(piece, data);
    };
    const colorAround = (i: number): void => {
        for (const step of [1, -1]) {
            for (let at = i, chars = 0; at in pieces && chars < READ_AHEAD; at += step) {
                color(at);
                chars += texts[at].length;
            }
        }
    };

    const index = new Map(pieces.map((piece, i) => [piece as Element, i]));
    const onScreen = new Set<number>();
    colorReadTextOnScreen = () => keepReadPopoverAtWord(() => onScreen.forEach(colorAround));
    // Tab can be faster than the observer.
    colorReadTextAround = word => {
        const i = index.get(word.parentElement!);
        if (i !== undefined) colorAround(i);
    };
    colorAllReadText = () => pieces.forEach((_, i) => color(i));
    readObserver = new IntersectionObserver(entries => {
        for (const entry of entries) {
            const i = index.get(entry.target)!;
            if (entry.isIntersecting) onScreen.add(i);
            else onScreen.delete(i);
        }
        // The page has no focus while the browser's find bar is open. New nodes
        // would take the mark off the word it found, so wait for the reader.
        if (document.hasFocus()) colorReadTextOnScreen();
    });
    pieces.forEach(piece => readObserver!.observe(piece));
    if (pieces.length > 0) {
        colorAround(0); // no plain first frame
        colorAround(pieces.length - 1); // Shift+Tab enters the text at its end
    }
}

function readTokenClass(surface: string, rows: WordEntry[], anonymous: boolean): string {
    const status = anonymous ? 'neutral' : readTokenStatus(rows);
    return `read-token is-${status}${state.ambiguityBySurface.has(surface) ? ' is-ambiguous' : ''}`;
}

// refreshReadView recolors the tokens in place, only those of one word if given.
function refreshReadView(word?: { lemma: string; pos: string }): void {
    const anonymous = state.role === 'anon'; // signed out: every token loses its color
    document.querySelectorAll<HTMLElement>('#read-text .read-token').forEach(span => {
        const surface = span.dataset.readSurface || '';
        const rows = state.formIndex.get(surface) || [];
        if (!word || anonymous || rows.some(w => w.lemma === word.lemma && w.pos === word.pos)) {
            span.className = readTokenClass(surface, rows, anonymous);
        }
    });
}

// renderReadLine tokenizes one line, wrapping each recognized surface in a
// tappable span and passing through everything else as escaped plain text.
function renderReadLine(line: string, anonymous: boolean): string {
    let out = '';
    let last = 0;
    TEXT_TOKEN_RE.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = TEXT_TOKEN_RE.exec(line)) !== null) {
        const surface = m[0];
        const start = m.index;
        if (start > last) out += escapeHtml(line.slice(last, start));
        last = start + surface.length;
        const rows = state.formIndex.get(surface);
        if (!rows || rows.length === 0) {
            // Unresolved token (number, unknown word the parser didn't attach):
            // plain text, not tappable.
            out += escapeHtml(surface);
            continue;
        }
        out += `<span class="${readTokenClass(surface, rows, anonymous)}" role="button" tabindex="0"`
            + ` data-read-surface="${escapeAttr(surface)}">${escapeHtml(surface)}</span>`;
    }
    if (last < line.length) out += escapeHtml(line.slice(last));
    return out;
}

// wireReadTokens attaches tap/keyboard handlers to open the word popover.
function wireReadTokens(host: HTMLElement, data: ParseResponse): void {
    host.querySelectorAll<HTMLElement>('.read-token').forEach(span => {
        const open = (): void => {
            const surface = span.dataset.readSurface || '';
            if (surface) openReadPopover(surface, span, data);
        };
        span.addEventListener('click', open);
        span.addEventListener('keydown', (e) => {
            if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); open(); }
        });
    });
}

// ── Reading popover ────────────────────────────────────────────────────────

let readPopoverAnchor: HTMLElement | null = null;

// renderReadPopoverBody builds the popover content for a surface. For an
// ambiguous surface it reuses renderAmbiguityPanel (the Multiple-possible-
// meanings rendering); otherwise a compact gloss card with Known / Study /
// Ignore actions. Anonymous parses get gloss only plus a sign-in nudge.
function renderReadPopoverBody(surface: string, data: ParseResponse): string {
    const anonymous = state.role === 'anon';
    const amb = state.ambiguityBySurface.get(surface);
    if (amb && !anonymous) {
        // Reuse the exact ambiguity panel (candidates + per-candidate actions +
        // "None of these looks right"). Its controls are wired by the shared
        // wireAmbiguityControls below.
        return renderAmbiguityPanel(data.lang, amb);
    }
    const rows = state.formIndex.get(surface) || [];
    if (rows.length === 0) {
        return `<p class="read-pop-lemma">${escapeHtml(surface)}</p>`
            + `<p class="read-pop-empty">No dictionary entry attached.</p>`;
    }
    // Non-ambiguous (or anonymous, where ambiguity actions aren't offered): show
    // each resolved sense. Almost always one row.
    const cards = rows.map(w => {
        const glossHtml = w.gloss ? escapeHtml(w.gloss) : '<span class="no-gloss">Missing</span>';
        const posPill = `<span class="pos-pill" data-pos="${escapeHtml(w.pos)}" data-tooltip="${escapeHtml(posLabel(w.pos))}">${escapeHtml(posAbbrev(w.pos))}</span>`;
        const grammar = w.grammar_label ? `<span class="grammar-badge">${escapeHtml(w.grammar_label)}</span>` : '';
        const head = `<div class="read-pop-head">
                <span class="read-pop-surface">${escapeHtml(surface)}</span>
                <span class="read-pop-lemma-line">${escapeHtml(w.lemma)}${grammar} ${posPill}</span>
            </div>
            <p class="read-pop-gloss">${glossHtml}</p>`;
        if (anonymous) return `<div class="read-pop-sense">${head}</div>`;

        const st = currentLemmaState(w.lemma, w.pos, wordSurface(w));
        const key = senseKey(surface, w.lemma, w.pos);
        const isKnown = st === 'known';
        const isIgnored = st === 'ignored';
        const isStudy = state.selectedSenses.has(key);
        const pending = state.pendingLemmaStates.has(lemmaStateKey(data.lang, w.lemma, w.pos));
        // Actions mirror the table's known/ignore + the chip's study semantics.
        const actions = `<div class="read-pop-actions"
                data-surface="${escapeAttr(surface)}"
                data-lemma="${escapeAttr(w.lemma)}"
                data-pos="${escapeAttr(w.pos)}">
            <button type="button" class="read-pop-btn read-pop-known${isKnown ? ' is-active' : ''}"
                data-read-action="known" ${pending ? 'disabled' : ''}>
                ${isKnown ? 'Known' : 'Mark known'}
            </button>
            <button type="button" class="read-pop-btn read-pop-study${isStudy ? ' is-active' : ''}"
                data-read-action="study" ${isKnown ? 'disabled' : ''}
                data-tooltip="Creates a review card when you save.">
                ${isStudy ? 'Studying' : 'Study'}
            </button>
            <button type="button" class="read-pop-btn read-pop-ignore${isIgnored ? ' is-active' : ''}"
                data-read-action="ignore" ${pending ? 'disabled' : ''}>
                ${isIgnored ? 'Ignored' : 'Ignore'}
            </button>
        </div>
        <p class="read-pop-hint">Creates a review card when you save.</p>`;
        return `<div class="read-pop-sense">${head}${actions}</div>`;
    }).join('');
    const nudge = anonymous
        ? `<p class="read-pop-nudge"><a href="#/signin">Create an account</a> to mark words known or add them to study.</p>`
        : '';
    return cards + nudge;
}

// openReadPopover positions the popover under the tapped token (anchored on
// desktop; CSS turns it into a bottom sheet on narrow screens) and wires its
// controls. One popover at a time.
function openReadPopover(surface: string, anchor: HTMLElement, data: ParseResponse): void {
    const pop = document.getElementById('read-popover');
    const backdrop = document.getElementById('read-popover-backdrop');
    const body = document.getElementById('read-popover-body');
    if (!pop || !backdrop || !body) return;

    state.readPopoverSurface = surface;
    readPopoverAnchor = anchor;
    body.innerHTML = renderReadPopoverBody(surface, data);
    wireReadPopoverControls(body, data);

    backdrop.classList.remove('hidden');
    pop.classList.remove('hidden');
    positionReadPopover(pop, anchor);
    // Focus the popover for keyboard users; ESC closes.
    pop.focus();
}

function positionReadPopover(pop: HTMLElement, anchor: HTMLElement): void {
    // Bottom-sheet mode is driven by CSS (max-width media query); skip absolute
    // positioning there so the sheet pins to the viewport bottom.
    const isSheet = window.matchMedia?.('(max-width: 440px)').matches;
    if (isSheet) {
        pop.style.top = '';
        pop.style.left = '';
        return;
    }
    const rect = anchor.getBoundingClientRect();
    const popRect = pop.getBoundingClientRect();
    const margin = 8;
    let top = rect.bottom + window.scrollY + 6;
    let left = rect.left + window.scrollX;
    // Keep within the viewport horizontally.
    const maxLeft = window.scrollX + document.documentElement.clientWidth - popRect.width - margin;
    if (left > maxLeft) left = Math.max(window.scrollX + margin, maxLeft);
    // Flip above the token if it would overflow the bottom.
    const overflowBottom = rect.bottom + popRect.height + 12 > document.documentElement.clientHeight;
    if (overflowBottom && rect.top - popRect.height - 6 > 0) {
        top = rect.top + window.scrollY - popRect.height - 6;
    }
    pop.style.top = `${Math.round(top)}px`;
    pop.style.left = `${Math.round(left)}px`;
}

// keepReadPopoverAtWord moves an open popover along if change moves its word up or
// down. The bottom sheet has no style.top and stays where it is.
function keepReadPopoverAtWord(change: () => void): void {
    const pop = document.getElementById('read-popover');
    const top = (): number => readPopoverAnchor!.getBoundingClientRect().top + window.scrollY;
    if (!pop?.style.top || !readPopoverAnchor) {
        change();
        return;
    }
    const before = top();
    change();
    pop.style.top = `${parseFloat(pop.style.top) + top() - before}px`;
}

function closeReadPopover(): void {
    const pop = document.getElementById('read-popover');
    const backdrop = document.getElementById('read-popover-backdrop');
    if (pop) pop.classList.add('hidden');
    if (backdrop) backdrop.classList.add('hidden');
    state.readPopoverSurface = '';
    const anchor = readPopoverAnchor;
    readPopoverAnchor = null;
    // Return focus to the token the popover came from (keyboard flow).
    if (anchor && document.contains(anchor)) anchor.focus();
}

// wireReadPopoverControls attaches the popover's action handlers. Ambiguous
// surfaces route through the shared ambiguity controls (same code as the table
// chip); non-ambiguous senses use the compact known/study/ignore buttons.
function wireReadPopoverControls(body: HTMLElement, data: ParseResponse): void {
    if (body.querySelector('.ambiguity-panel')) {
        wireAmbiguityControls(body, data);
        return;
    }
    body.querySelectorAll<HTMLButtonElement>('[data-read-action]').forEach(btn => {
        btn.addEventListener('click', () => {
            const holder = btn.closest<HTMLElement>('.read-pop-actions');
            if (!holder) return;
            const action = btn.dataset.readAction;
            const surface = holder.dataset.surface || '';
            const lemma = holder.dataset.lemma || '';
            const pos = holder.dataset.pos || '';
            if (action === 'study') {
                // Same pending-deck semantics as the chip's "Study this meaning":
                // select the sense; it becomes a review card on save.
                const key = senseKey(surface, lemma, pos);
                if (state.selectedSenses.has(key)) state.selectedSenses.delete(key);
                else state.selectedSenses.add(key);
                refreshResultsViews({ lemma, pos });
                // Re-render the popover body in place to reflect the toggle.
                body.innerHTML = renderReadPopoverBody(surface, data);
                wireReadPopoverControls(body, data);
            } else if (action === 'known') {
                const next: LemmaStateUpdate = currentLemmaState(lemma, pos, surface) === 'known' ? 'neutral' : 'known';
                void markReadLemma(next, surface, lemma, pos, data);
            } else if (action === 'ignore') {
                const next: LemmaStateUpdate = currentLemmaState(lemma, pos, surface) === 'ignored' ? 'neutral' : 'ignored';
                void markReadLemma(next, surface, lemma, pos, data);
            }
        });
    });
    // data-tooltip triggers are handled by the global delegated tooltip
    // listener (initPortalTooltips), so no per-body wiring is needed here.
}

// markReadLemma is the popover's known/ignore action. It reuses markResultLemma
// (the table's endpoint call + toast + view refresh), then re-renders the open
// popover body so its buttons reflect the new state.
async function markReadLemma(status: LemmaStateUpdate, surface: string, lemma: string, pos: string, data: ParseResponse): Promise<void> {
    // A dummy trigger button satisfies markResultLemma's disable/enable contract
    // without coupling to a specific DOM node (the popover re-renders anyway).
    const trigger = document.createElement('button');
    await markResultLemma(status, lemma, pos, surface, trigger);
    // If the popover is still open on this surface, re-render its body.
    if (state.readPopoverSurface === surface) redrawReadPopover(data);
}

function redrawReadPopover(data: ParseResponse): void {
    const body = document.getElementById('read-popover-body');
    if (!body || !state.readPopoverSurface) return;
    body.innerHTML = renderReadPopoverBody(state.readPopoverSurface, data);
    wireReadPopoverControls(body, data);
}

// ── Tab switching + shared refresh ─────────────────────────────────────────

// refreshResultsViews re-renders every results surface that depends on live
// learner state (table, Read view, coverage reveal) without replaying the
// coverage entrance animation. Both tabs stay in sync from any action. Pass the
// word when only one changed, so that only its row and tokens are redrawn.
function refreshResultsViews(word?: { lemma: string; pos: string }): void {
    const data = state.currentResults;
    if (!data) return;
    if (word) refreshWordInTable(data, word.lemma, word.pos);
    else renderResultsTable(data);
    if (state.currentContext !== 'deck') {
        refreshReadView(word);
        renderCoverageReveal(data, false);
    }
}

// renderResultsTabs shows/hides the tab bar and the two views. The Read view is
// available only when there's source text to read (never in deck context); when
// it isn't, the Words table shows alone and the tab bar is hidden.
function renderResultsTabs(): void {
    const tabs = document.getElementById('results-tabs');
    const readView = document.getElementById('read-view');
    const wordsView = document.getElementById('words-view');
    const tabRead = document.getElementById('results-tab-read');
    const tabWords = document.getElementById('results-tab-words');
    if (!tabs || !readView || !wordsView || !tabRead || !tabWords) return;

    const canRead = state.currentContext !== 'deck' && state.currentSourceText.trim().length > 0;
    document.getElementById('results-page')!.classList.toggle('reading', canRead && state.resultsTab === 'read');
    if (!canRead) {
        // No text to read: Words only, tab bar hidden. Coverage reveal is already
        // hidden for decks by renderCoverageReveal.
        tabs.classList.add('hidden');
        readView.classList.add('hidden');
        wordsView.classList.remove('hidden');
        return;
    }
    tabs.classList.remove('hidden');
    const active = state.resultsTab;
    tabRead.setAttribute('aria-selected', active === 'read' ? 'true' : 'false');
    tabWords.setAttribute('aria-selected', active === 'words' ? 'true' : 'false');
    tabRead.classList.toggle('active', active === 'read');
    tabWords.classList.toggle('active', active === 'words');
    readView.classList.toggle('hidden', active !== 'read');
    wordsView.classList.toggle('hidden', active !== 'words');
}

function switchResultsTab(tab: ResultsTab): void {
    state.resultsTab = tab;
    saveResultsTab(tab);
    renderResultsTabs();
    // Reposition/close popover if it hung around while hidden.
    if (tab !== 'read') closeReadPopover();
}

function initResultsTabs(): void {
    document.querySelectorAll<HTMLButtonElement>('.results-tab').forEach(btn => {
        btn.addEventListener('click', () => {
            const tab = btn.dataset.resultsTab as ResultsTab | undefined;
            if (tab) switchResultsTab(tab);
        });
    });
    // Popover dismissal: backdrop tap, close button, ESC.
    document.getElementById('read-popover-backdrop')?.addEventListener('click', closeReadPopover);
    document.getElementById('read-popover-close')?.addEventListener('click', closeReadPopover);
    document.addEventListener('keydown', (e) => {
        if (e.key === 'Escape' && state.readPopoverSurface) closeReadPopover();
    });
}

function quotedTitle(textPreview: string, lang: string): string {
    const preview  = textPreview.replace(/\s+/g, ' ').trim();
    const ellipsis = preview.length >= 60 ? '…' : '';
    return `"${preview}${ellipsis}" (${lang === 'FI' ? 'Finnish' : 'Estonian'})`;
}

// readText is what the Read view shows when that is only a part of the text.
// Saving and feedback always use the whole of state.currentSourceText.
function showResults(
    data: ParseResponse,
    textPreview: string,
    parserMode: ParserMode,
    context: ResultsContext,
    readText: string = state.currentSourceText,
    keepBookState = false,
): void {
    const langName = data.lang === 'FI' ? 'Finnish' : 'Estonian';
    const preview  = textPreview.replace(/\s+/g, ' ').trim();
    const uniqueLemmas = uniqueLemmaCount(data.words);
    const coverage = computeCoverageScore(data);

    document.body.dataset.resultsContext = context;
    const credit = document.getElementById('reading-credit')!;
    credit.classList.toggle('hidden', !data.reading);
    credit.innerHTML = data.reading ? readingCredit(data.reading) : '';

    document.getElementById('results-title')!.textContent = context === 'deck'
        ? `${preview} (${langName})`
        : quotedTitle(preview, data.lang);

    // Parser pill: deck shows "Saved deck", inspect shows a softer label,
    // workbench/admin shows the parser mode.
    const parserPill = document.getElementById('results-parser')!;
    if (context === 'deck') {
        parserPill.textContent = 'Saved deck';
    } else if ((context === 'inspect' || context === 'landing') && state.role !== 'admin') {
        parserPill.textContent = 'Your text';
    } else {
        parserPill.textContent = formatParserMode(parserMode);
    }

    document.getElementById('results-duration')!.textContent =
        `Parse time ${formatParseDuration(data.parse_duration_ms)}`;

    const createdPill = document.getElementById('results-created');
    if (createdPill) {
        if (context === 'deck' && state.currentDeckCreatedAt) {
            createdPill.textContent = `Saved ${state.currentDeckCreatedAt}`;
            createdPill.classList.remove('hidden');
        } else {
            createdPill.textContent = '';
            createdPill.classList.add('hidden');
        }
    }

    // Deck comprehension is fetched separately by loadDeckDetail; hide the
    // stale panel whenever new results render (parse results, other decks).
    const comprehensionPanel = document.getElementById('deck-comprehension');
    if (comprehensionPanel) {
        comprehensionPanel.classList.add('hidden');
        comprehensionPanel.innerHTML = '';
    }

    const coverageFill  = document.getElementById('coverage-fill')!;
    const coverageValue = document.getElementById('coverage-value')!;
    coverageFill.style.width = `${coverage.score}%`;
    coverageFill.classList.remove('low', 'medium', 'high');
    coverageFill.classList.add(coverage.score >= 80 ? 'high' : coverage.score >= 50 ? 'medium' : 'low');
    coverageValue.textContent = `${coverage.score}%`;

    document.getElementById('results-stats')!.textContent =
        `${uniqueLemmas} unique lemmas · ${data.total_tokens} tokens · `
        + `${uniqueLemmaCount(data.words.filter(word => Boolean(word.gloss)))}/${uniqueLemmas} with definitions`;

    state.currentResults = data;
    state.currentContext = context;
    state.currentParserMode = parserMode;
    state.currentTextPreview = preview;
    state.currentReadText = readText;
    state.currentSort = { key: 'tokens', dir: 'desc' };
    state.currentPOSFilter = 'all';
    // Chapters share the book's live state. Cached parser evidence must not
    // overwrite a learner's later known/unknown or study-meaning choice.
    if (!keepBookState) {
        state.currentLemmaStates.clear();
        state.pendingLemmaStates.clear();
        state.selectedSenses.clear();
        state.ambiguityKnownPending.clear();
        const learningData = state.resultsEpub ? state.epubChapterCache.get(-1) || data : data;
        for (const word of learningData.words) {
            if (word.learning_state) {
                recordWordState(data.lang, word.lemma, word.pos, wordSurface(word), word.learning_state);
            }
        }
        for (const amb of learningData.ambiguous_surfaces || []) {
            for (const item of amb.known || []) {
                recordWordState(data.lang, item.lemma, item.pos, amb.surface, item.status);
            }
        }
    }
    // Only the displayed chapter's ambiguity metadata belongs in this view.
    state.ambiguityBySurface.clear();
    state.ambiguityExpanded.clear();
    for (const amb of data.ambiguous_surfaces || []) {
        state.ambiguityBySurface.set(amb.surface, amb);
    }
    // Surface → WordEntry index for the Read view's token coloring + popover.
    state.formIndex = buildFormIndex(data);
    // Any open reading popover belongs to the previous parse.
    closeReadPopover();
    state.resultsTab = loadResultsTab();
    renderResultsTable(data);
    // Coverage reveal (aha #1): runs after currentLemmaStates + currentContext
    // are hydrated above so the numbers match the table's live known-state.
    renderCoverageReveal(data);
    // Read view (the living text) + tab bar. Read is the default landing view;
    // the tab bar hides entirely in deck context (no source text to read).
    renderReadView(data);
    renderResultsTabs();
    renderResultsSaveState();
    renderChapterNav();
    renderAnonResultsChrome();
    renderResultsExport(data, context);

    // Re-apply role visibility so admin-only pills/cells show correctly.
    applyRoleVisibility();

    if (context !== 'deck') {
        // Moving through the book must not serialize all its words on each click.
        if (state.resultsEpub) {
            try { sessionStorage.setItem(LAST_CHAPTER_KEY, String(state.activeChapterIdx)); } catch {}
        }
        navigate('/results');
    }
}

// Show/hide the anonymous-only sign-up ribbon and privacy footer on the results
// page. The ribbon is dismissible per session but reappears on the next parse
// (USER_FLOWS §2) - startLandingParse resets state.anonRibbonDismissed. The
// footer always shows for anonymous visitors. Both are additionally gated by
// data-role-show="anon", so a signed-in user never sees them.
function renderAnonResultsChrome(): void {
    const isAnon = state.role === 'anon';
    const ribbon = document.getElementById('anon-signup-ribbon');
    const footer = document.getElementById('anon-privacy-footer');
    if (ribbon) ribbon.classList.toggle('hidden', !isAnon || state.anonRibbonDismissed);
    if (footer) footer.classList.toggle('hidden', !isAnon);
}

function initAnonResultsChrome(): void {
    document.getElementById('anon-ribbon-dismiss')?.addEventListener('click', () => {
        state.anonRibbonDismissed = true;
        document.getElementById('anon-signup-ribbon')?.classList.add('hidden');
    });
}

// ── Word-list export (copy + CSV) ──────────────────────────────────────────
//
// Available to every role, anonymous included (landing freemium cell ii: "Copy
// or download - word list as plain text or CSV"). Both formats are generated
// entirely client-side from the parse response already in memory: no server
// call, nothing stored, so it works within the anonymous ephemeral guarantee.
// The export controls hide in deck context (a saved deck has no ephemeral
// word-list to export) and when there are no words.

// csvCell RFC-4180-quotes one field: wrap in double quotes and double any
// embedded quotes, so commas, quotes, and newlines survive a spreadsheet import.
function csvCell(value: string | number): string {
    return `"${String(value).replace(/"/g, '""')}"`;
}

function exportRows(data: ParseResponse): WordEntry[] {
    // Occurrence-desc, mirroring the table's default sort, so the exported list
    // reads in the same order the learner sees.
    return [...data.words].sort((a, b) => b.count - a.count);
}

function wordListAsText(data: ParseResponse): string {
    // Tab-separated lemma / POS / definition - the shape that drops straight
    // into Anki or a spreadsheet paste.
    return exportRows(data)
        .map(w => [w.lemma, posLabel(w.pos), w.gloss || ''].join('\t'))
        .join('\n');
}

function wordListAsCSV(data: ParseResponse): string {
    const rows: string[] = ['lemma,pos,forms,definition,grammar,count'];
    for (const w of exportRows(data)) {
        rows.push([
            csvCell(w.lemma),
            csvCell(posLabel(w.pos)),
            csvCell((w.forms || []).join('|')),
            csvCell(w.gloss || ''),
            csvCell(w.grammar_label || ''),
            csvCell(w.count),
        ].join(','));
    }
    return rows.join('\r\n');
}

// renderResultsExport shows the export controls whenever there's an ephemeral
// word list (any non-deck parse with words) and hides them otherwise.
function renderResultsExport(data: ParseResponse | null, context: ResultsContext): void {
    const wrap = document.getElementById('results-export');
    if (!wrap) return;
    const show = !!data && context !== 'deck' && data.words.length > 0;
    wrap.classList.toggle('hidden', !show);
}

async function copyWordList(): Promise<void> {
    const data = state.currentResults;
    if (!data || data.words.length === 0) return;
    const text = wordListAsText(data);
    try {
        await navigator.clipboard.writeText(text);
        showToast(`Copied ${data.words.length} words to the clipboard.`, 'success');
    } catch {
        showToast('Could not copy to the clipboard.', 'error');
    }
}

function downloadWordListCSV(): void {
    const data = state.currentResults;
    if (!data || data.words.length === 0) return;
    const csv = wordListAsCSV(data);
    const blob = new Blob([csv], { type: 'text/csv;charset=utf-8;' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `finnest-${(data.lang || 'xx').toLowerCase()}-wordlist.csv`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
    showToast(`Downloaded ${data.words.length} words as CSV.`, 'success');
}

function initResultsExport(): void {
    document.getElementById('results-copy-list')?.addEventListener('click', () => void copyWordList());
    document.getElementById('results-download-csv')?.addEventListener('click', downloadWordListCSV);
}

function setResultsBook(data: ParseResponse, epub: LoadedEpub | null): void {
    state.resultsEpub = epub;
    state.epubChapterCache.clear();
    state.activeChapterIdx = epub ? -1 : null;
    if (!epub) return;
    state.epubChapterCache.set(-1, data);
    data.chapters?.forEach((ch, idx) => {
        state.epubChapterCache.set(idx, synthesizeChapterResponse(data, ch));
    });
}

interface PersistedParse {
    owner:          number | null;
    login:          string;
    data?:          ParseResponse;
    lang?:          string;
    reading?:       ReadingCredit;
    textPreview:    string;
    parserMode:     ParserMode;
    context:        ResultsContext;
    sourceText:     string;
    readText?:      string; // older tabs saved just the selected chapter
    epub?:          LoadedEpub;
}

const LAST_PARSE_KEY = 'finnestdb:lastParse:v1';
const LAST_CHAPTER_KEY = 'finnestdb:lastChapter';

function clearLastParse(): void {
    try {
        sessionStorage.removeItem(LAST_PARSE_KEY);
        sessionStorage.removeItem(LAST_CHAPTER_KEY);
    } catch {}
}

function persistLastParse(data: ParseResponse, textPreview: string, parserMode: ParserMode, context: ResultsContext): void {
    // setItem preserves the old value on a quota error. Never bring back
    // someone else's book (or the learner's previous text) on refresh.
    clearLastParse();
    const payload: PersistedParse = {
        owner: state.user?.id || null,
        login: historyView(),
        data,
        textPreview,
        parserMode,
        context,
        sourceText: state.resultsEpub ? '' : state.currentSourceText,
        epub: state.resultsEpub || undefined,
    };
    try {
        sessionStorage.setItem(LAST_PARSE_KEY, JSON.stringify(payload));
        return;
    } catch {
        // Large dictionary replies can exceed the tab's quota. For a signed-in
        // reader keep the input and its credit and rebuild on refresh, never on a click.
        if (payload.owner) {
            delete payload.data;
            payload.lang = data.lang;
            payload.reading = data.reading;
            try {
                sessionStorage.setItem(LAST_PARSE_KEY, JSON.stringify(payload));
                return;
            } catch {}
        }
        showToast('This tab cannot remember these results. Reloading will lose them.', 'info');
    }
}

async function hydrateLearningStates(data: ParseResponse): Promise<ParseResponse> {
    const seen = new Set<string>();
    const lemmas: Array<{ lemma: string; pos: string; surface: string }> = [];
    function add(lemma: string, pos: string, surface: string): void {
        const key = lemmaStateKey(data.lang, lemma, pos, surface);
        if (!lemma || !pos || seen.has(key)) return;
        seen.add(key);
        lemmas.push({ lemma, pos, surface });
    }
    for (const word of data.words) add(word.lemma, word.pos, wordSurface(word));
    for (const amb of data.ambiguous_surfaces || []) {
        for (const c of amb.candidates) add(c.lemma, c.pos, amb.surface);
    }
    if (lemmas.length === 0) return data;

    try {
        const resp = await fetchWithDeadline('/api/lemma-states', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            body: JSON.stringify({ lang: data.lang, lemmas }),
        });
        if (!resp.ok) return data;
        const payload: LemmaStateLookupResponse = await resp.json();
        const states = new Map<string, LemmaStateStatus>();
        for (const item of payload.states || []) {
            if (item.status) {
                states.set(lemmaStateKey(data.lang, item.lemma, item.pos, item.surface || item.lemma), item.status);
            }
        }
        const refresh = (word: WordEntry): WordEntry => ({
            ...word, learning_state: states.get(lemmaStateKey(data.lang, word.lemma, word.pos, wordSurface(word))),
        });
        return {
            ...data,
            words: data.words.map(refresh),
            ambiguous_surfaces: data.ambiguous_surfaces?.map(amb => ({
                ...amb, known: amb.candidates.filter(c =>
                    states.get(lemmaStateKey(data.lang, c.lemma, c.pos, amb.surface)) === 'known'
                ).map(c => ({ lemma: c.lemma, pos: c.pos, status: 'known' as const })),
            })),
            chapters: data.chapters?.map(ch => ({ ...ch, words: ch.words.map(refresh) })),
        };
    } catch {
        return data;
    }
}

// Restores only anonymous demo text or results owned by the current login.
function readLastParse(): PersistedParse | null {
    try {
        const raw = sessionStorage.getItem(LAST_PARSE_KEY);
        if (!raw) return null;
        const parsed = JSON.parse(raw) as PersistedParse;
        if (!parsed?.context || (!parsed.data && !(parsed.owner && parsed.lang))) return null;
        // Anonymous demo text may enter its first login. Signed-in source
        // text may only return to the login that saved it, including on reload.
        if ((parsed.owner === null && parsed.context === 'landing')
            || (parsed.owner === state.user?.id && parsed.login === historyView())) return parsed;
        clearLastParse();
        return null;
    } catch {
        return null;
    }
}

// landAfterAuth decides where a freshly-authenticated user lands. Carry-forward
// (USER_FLOWS "Carry-forward of anonymous parses"): if a parse was open before
// sign-in / account creation / session re-auth, restore it - re-rendered against
// the now-authenticated state so the reveal's known % becomes real and learner
// controls appear - instead of dropping the user on the dashboard and losing
// their place. With no carried context, land on the dashboard as before.
async function landAfterAuth(): Promise<void> {
    const session = learnerSession;
    if (await restoreLastParse()) return;
    if (sameLearner(session)) navigate('/dashboard');
}

async function restoreLastParse(): Promise<boolean> {
    const session = learnerSession;
    const payload = readLastParse();
    if (!payload) return false;

    const route = currentRoute();
    const previous = state.currentResults;
    const epub = payload.epub || null;
    const source = epub ? epub.fullText.trim() : payload.sourceText;
    let fresh: ParseResponse;
    // Reparse grouped anonymous or pre-upgrade rows before offering per-form actions.
    const grouped = payload.data?.words.some(w =>
        w.forms?.some(form => form.toLowerCase() !== wordSurface(w).toLowerCase()));
    if (payload.data && !grouped) {
        fresh = await hydrateLearningStates(payload.data);
    } else {
        // Inspect is stateless. Only a save or feedback creates a History entry.
        if (!sameLearner(session) || !state.user || !source || source.length > MAX_CHARS) return false;
        const body = { lang: payload.lang || payload.data?.lang, parser: payload.parserMode };
        try {
            const resp = await fetchWithDeadline('/api/parse', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                credentials: 'same-origin',
                body: JSON.stringify(epub
                    ? { ...body, chapters: epub.chapters.map(({ title, text }) => ({ title, text })) }
                    : { ...body, text: source }),
            });
            if (!resp.ok) throw new Error();
            fresh = await resp.json();
            if (payload.reading) fresh.reading = payload.reading;
        } catch {
            if (sameLearner(session)) showToast('Could not reload this text. Please reopen it in Inspect.', 'error');
            return false;
        }
    }
    if (!sameLearner(session) || currentRoute() !== route || previous !== state.currentResults) return false;
    state.currentSourceText = source;
    setResultsBook(fresh, epub);
    // An anonymous demo carried through sign-in now belongs to this login.
    if (payload.owner === null && state.user) persistLastParse(fresh, payload.textPreview, payload.parserMode, payload.context);
    if (epub) {
        let idx = -1;
        try { idx = Number(sessionStorage.getItem(LAST_CHAPTER_KEY) ?? -1); } catch {}
        const chapter = state.epubChapterCache.get(idx);
        if (epub.chapters[idx] && chapter) {
            state.activeChapterIdx = idx;
            showResults(chapter, epub.chapters[idx].title, payload.parserMode, payload.context, epub.chapters[idx].text);
            return true;
        }
    }
    showResults(fresh, payload.textPreview, payload.parserMode, payload.context, payload.readText);
    return true;
}

// The deck opened last, as the server sent it: opened again, the server only has
// to say that it is unchanged. In memory only, so nothing of it stays on the
// disk, and as text, because the page changes the parsed words.
let lastDeck: { user: number; id: number; tag: string; body: string } | null = null;

async function loadDeckDetail(deckID: number): Promise<void> {
    const session = learnerSession;
    document.body.dataset.resultsContext = 'deck';
    const titleEl = document.getElementById('results-title');
    if (titleEl) titleEl.textContent = 'Loading deck…';
    const tbody = document.getElementById('word-table-body');
    if (tbody) tbody.innerHTML = '';

    try {
        const user = state.user?.id;
        const kept = lastDeck?.id === deckID ? lastDeck : null;
        const resp = await fetchWithDeadline(`/api/decks/${deckID}`, {
            credentials: 'same-origin',
            headers: kept ? { 'If-None-Match': kept.tag } : {},
        });
        if (!sameLearner(session)) return;
        if (resp.status === 404) {
            showToast('Deck not found.', 'error');
            navigate('/decks');
            return;
        }
        let body = await resp.text();
        if (!sameLearner(session)) return;
        if (kept && resp.status === 304) {
            body = kept.body;
        } else {
            if (!resp.ok) throw new Error(body || 'Failed to load deck');
            const tag = resp.headers.get('ETag');
            lastDeck = tag && user && user === state.user?.id ? { user, id: deckID, tag, body } : null;
        }
        const data: DeckDetailResponse = JSON.parse(body);
        state.currentDeckID = data.id;
        state.currentDeckCreatedAt = formatDeckCreatedAt(data.created_at);
        state.currentSourceText = '';
        const parseResponse: ParseResponse = {
            lang:              data.lang,
            parse_id:          data.parse_id,
            total_tokens:      data.total_tokens,
            parse_duration_ms: 0,
            words:             data.words,
        };
        setResultsBook(parseResponse, null);
        showResults(parseResponse, data.title, (data.parser as ParserMode) || 'custom', 'deck');
        void loadDeckComprehension(deckID);
    } catch (err: any) {
        if (!sameLearner(session)) return;
        showToast(err.message || 'Failed to load deck.', 'error');
        navigate('/decks');
    }
}

// Fetches and renders the token-weighted comprehension projection on the deck
// detail view: headline percentage plus a "learn these next" list showing the
// before → after coverage if the user learns the top unlock candidates.
// Non-fatal on any failure - the deck page works without the projection.
async function loadDeckComprehension(deckID: number): Promise<void> {
    const session = learnerSession;
    const panel = document.getElementById('deck-comprehension');
    if (!panel) return;
    try {
        const resp = await fetchWithDeadline(`/api/decks/${deckID}/comprehension`, { credentials: 'same-origin' });
        if (!resp.ok) return;
        const data: DeckComprehension = await resp.json();
        if (!sameLearner(session) || state.currentDeckID !== deckID || !data.total_tokens) return;

        const unlocks = data.top_unlocks || [];
        const projected = Math.min(100,
            Math.round((data.coverage_pct + unlocks.reduce((sum, u) => sum + u.gain_pct, 0)) * 10) / 10);
        const unlockItems = unlocks.map(u => `
            <li class="deck-unlock-item">
                <span class="deck-unlock-lemma">${escapeHtml(u.lemma)}</span>
                <span class="deck-unlock-pos">${escapeHtml(u.pos)}</span>
                <span class="deck-unlock-gain">+${u.gain_pct}%</span>
            </li>`).join('');
        const projection = unlocks.length > 0
            ? `<details class="deck-unlocks">
                <summary>Learn these ${unlocks.length} words to reach ~${projected}% comprehension</summary>
                <ul class="deck-unlock-list">${unlockItems}</ul>
            </details>`
            : '';
        panel.innerHTML = `
            <p class="deck-comprehension-headline">
                Predicted comprehension <strong>${data.coverage_pct}%</strong>
                <span class="deck-comprehension-detail">${data.known_tokens.toLocaleString()} of ${data.total_tokens.toLocaleString()} words in running text</span>
            </p>
            ${projection}`;
        panel.classList.remove('hidden');
    } catch {
        // Non-fatal: leave the panel hidden.
    }
}

function formatDeckCreatedAt(iso: string): string {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return '';
    return d.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });
}

const MAX_DERIVED_TITLE_LEN = 60;

// deriveTitle mirrors internal/store/titles.go's DeriveTitle: the first
// clause/sentence of pasted text, cleaned and cut at a sentence/clause
// boundary under MAX_DERIVED_TITLE_LEN chars. It exists so the save modal can
// prefill a good title BEFORE the round trip to the server (better UX: the
// learner sees and can edit the suggestion immediately). The server re-derives
// the same way as the blank-title fallback (CreateDeckRequest.Title), so a
// title is never required client-side and the API contract stays honest for
// non-browser callers. Keep this in sync with DeriveTitle if the rules change.
function deriveTitle(sourceText: string, lang: string): string {
    const cleaned = cleanTitleSource(sourceText);
    if (!cleaned) {
        return lang === 'ET' ? 'Untitled Estonian text' : 'Untitled Finnish text';
    }
    if (isDegenerateTitleSource(cleaned)) {
        return truncateToWordsForTitle(cleaned, 4);
    }
    return truncateAtClause(cleaned);
}

function cleanTitleSource(text: string): string {
    let s = text.trim();
    if (!s) return '';
    const newlineIx = s.search(/[\n\r]/);
    if (newlineIx >= 0) s = s.slice(0, newlineIx);
    s = s.trim().replace(/^(#{1,6}\s+|[-*+]\s+|>\s+)/, '');
    s = s.replace(/\s+/g, ' ').trim();
    s = s.replace(/^["'“”«»*_]+|["'“”«»*_]+$/g, '');
    return s.trim();
}

function isDegenerateTitleSource(text: string): boolean {
    if (/^https?:\/\/\S+$/.test(text)) return true;
    if (isDigitsOnlyTitleSource(text)) return true;
    return text.split(/\s+/).filter(Boolean).length <= 1;
}

function isDigitsOnlyTitleSource(text: string): boolean {
    let seenDigit = false;
    for (const ch of text) {
        if (/\d/.test(ch)) { seenDigit = true; continue; }
        if (/[\s.,:-]/.test(ch)) continue;
        return false;
    }
    return seenDigit;
}

function truncateToWordsForTitle(text: string, n: number): string {
    const fields = text.split(/\s+/).filter(Boolean).slice(0, n);
    return hardTruncateTitle(fields.join(' '));
}

// Matches a real sentence end (. ! ?), optionally followed by a closing
// quote, followed by whitespace or end-of-string - mirrors reSentenceEnd in
// titles.go so "example.com" isn't mistaken for a sentence boundary.
const SENTENCE_END_RE = /[.!?]["'”’]?(\s|$)/;

function truncateAtClause(text: string): string {
    if ([...text].length <= MAX_DERIVED_TITLE_LEN) {
        const m = SENTENCE_END_RE.exec(text);
        if (m) return text.slice(0, m.index + 1).trim();
        return text;
    }

    const chars = [...text];
    const window = chars.slice(0, MAX_DERIVED_TITLE_LEN).join('');

    const m = SENTENCE_END_RE.exec(window);
    if (m) return window.slice(0, m.index + 1).trim();

    const ellipsisWindow = chars.slice(0, MAX_DERIVED_TITLE_LEN - 1).join('');
    const clauseIx = lastIndexOfAny(ellipsisWindow, ',;:');
    if (clauseIx >= 0) return ellipsisWindow.slice(0, clauseIx).trim() + '…';

    const spaceIx = ellipsisWindow.lastIndexOf(' ');
    if (spaceIx > 0) return ellipsisWindow.slice(0, spaceIx).trim() + '…';

    return ellipsisWindow.trim() + '…';
}

function lastIndexOfAny(text: string, chars: string): number {
    let best = -1;
    for (const ch of chars) {
        const ix = text.lastIndexOf(ch);
        if (ix > best) best = ix;
    }
    return best;
}

function hardTruncateTitle(text: string): string {
    const chars = [...text];
    if (chars.length <= MAX_DERIVED_TITLE_LEN) return text;
    return chars.slice(0, MAX_DERIVED_TITLE_LEN - 1).join('').trim() + '…';
}

function renderResultsSaveState(): void {
    const cta = document.querySelector<HTMLElement>('.results-deck-cta');
    const form = document.getElementById('results-save-form');
    const input = document.getElementById('results-deck-title') as HTMLInputElement | null;
    if (cta) cta.classList.toggle('hidden', state.currentContext === 'deck');
    if (!form || !input) return;
    form.classList.add('hidden');
    // For an EPUB import, the book title is a much better deck-name default
    // than a derived first-clause title. Use the results-context EPUB so
    // a still-loaded book in another form doesn't leak into this default.
    const epub = state.resultsEpub;
    if (epub) {
        input.value = epub.bookTitle;
        return;
    }
    const lang = state.currentResults?.lang === 'ET' ? 'ET' : 'FI';
    input.value = state.currentSourceText
        ? deriveTitle(state.currentSourceText, lang)
        : '';
}

// Keep only a fingerprint and a random action ID across a reload. A lost
// response must not make an unchanged retry a second deck. An acknowledged
// save, a different payload, or another learner starts a separate action.
const PENDING_DECK_KEY = 'finnestdb:pendingDeck:v1';
let pendingDeck: { fingerprint: string; key: string } | null = null;

function clearPendingDeck(): void {
    pendingDeck = null;
    try { sessionStorage.removeItem(PENDING_DECK_KEY); } catch {}
}

async function deckSaveKey(owner: number, body: string, session: number): Promise<string> {
    const bytes = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(body));
    if (!sameLearner(session)) return '';
    const fingerprint = owner + ':' + Array.from(new Uint8Array(bytes)).join('.');
    if (!pendingDeck) {
        try { pendingDeck = JSON.parse(sessionStorage.getItem(PENDING_DECK_KEY) || 'null'); } catch {}
    }
    if (pendingDeck?.fingerprint !== fingerprint || !pendingDeck.key) {
        pendingDeck = { fingerprint, key: crypto.randomUUID() };
        try { sessionStorage.setItem(PENDING_DECK_KEY, JSON.stringify(pendingDeck)); } catch {}
    }
    return pendingDeck.key;
}

async function saveCurrentResultsAsDeck(): Promise<void> {
    const session = learnerSession;
    const titleInput = document.getElementById('results-deck-title') as HTMLInputElement | null;
    const submitBtn = document.getElementById('results-save-submit') as HTMLButtonElement | null;
    const publicCheckbox = document.getElementById('results-deck-public') as HTMLInputElement | null;
    const owner = state.user?.id;
    if (!owner || !titleInput || !submitBtn || submitBtn.disabled || !state.currentResults || !state.currentSourceText.trim()) return;

    const title = titleInput.value.trim();
    if (!title) {
        showToast('Please enter a deck title.', 'error');
        return;
    }

    const isPublic = state.role === 'admin' && !!publicCheckbox?.checked;

    submitBtn.disabled = true;
    const originalLabel = submitBtn.textContent || '';
    submitBtn.textContent = 'Saving…';
    try {
        // Explicit "Study this meaning" / "Not sure" selections from Multiple
        // possible meanings. The server injects the FST-only senses that the
        // dict-only deck expansion would otherwise drop, so an explicitly chosen
        // homograph sense still gets its review card.
        const selectedSenses = [...state.selectedSenses].map(k => {
            const [surface, lemma, pos] = k.split(SENSE_KEY_SEP);
            return { surface, lemma, pos };
        });

        const body = JSON.stringify({
            title,
            lang: state.currentResults.lang,
            text: state.currentSourceText,
            is_public: isPublic,
            selected_senses: selectedSenses,
        });
        const key = await deckSaveKey(owner, body, session);
        if (!sameLearner(session) || state.user?.id !== owner) return;
        const resp = await fetchWithDeadline('/api/decks', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'Idempotency-Key': key, 'X-Learner-ID': String(owner) },
            credentials: 'same-origin',
            body,
        });
        if (!resp.ok) {
            if (resp.status === 409 && pendingDeck?.key === key) clearPendingDeck();
            throw new Error(await resp.text() || 'Failed to create deck');
        }
        const created: CreateDeckResponse = await resp.json();
        if (!sameLearner(session)) return;
        if (pendingDeck?.key === key) clearPendingDeck();
        if (state.user?.id !== owner) return;
        // Invalidate the official-deck cache so the new entry shows up
        // when the admin switches to the "Official decks" tab.
        if (isPublic) state.officialDecksLoaded = false;
        deckAdded();
        showToast(isPublic ? `Official deck saved (#${created.deck_id}).` : `Deck saved (#${created.deck_id}).`, 'success');
        navigate('/decks');
    } catch (err: any) {
        if (!sameLearner(session)) return;
        showToast(err.message || 'Failed to save deck.', 'error');
    } finally {
        if (sameLearner(session)) {
            submitBtn.disabled = false;
            submitBtn.textContent = originalLabel;
        }
    }
}

function renderReviewPage(): void {
    renderReviewDeckFilter();
    renderCurrentReviewCard();
}

function renderReviewDeckFilter(): void {
    const filter = document.getElementById('review-deck-filter') as HTMLSelectElement | null;
    if (filter) {
        const current = state.reviewDeckFilter;
        const decks = state.decks.filter(d => d.lang === state.activeLanguage);
        filter.innerHTML = `<option value="">All decks</option>` + decks.map(deck =>
            `<option value="${deck.id}">${escapeHtml(deck.title)}</option>`
        ).join('');
        // If the previous filter pointed at a deck in the other language, reset
        // it so the dropdown's visible value matches state.
        const stillValid = current === '' || decks.some(d => String(d.id) === current);
        if (!stillValid) {
            state.reviewDeckFilter = '';
            filter.value = '';
        } else {
            filter.value = current;
        }
    }
}

function renderCurrentReviewCard(): void {
    const cardEl = document.getElementById('review-card');
    const emptyEl = document.getElementById('review-empty');
    const deckCountsEl = document.getElementById('review-card-decks');
    const exampleEl = document.getElementById('review-card-example');
    const frontEl = document.getElementById('review-card-front');
    const frontTextEl = document.getElementById('review-card-front-text');
    const surfaceEl = document.getElementById('review-card-surface');
    const lemmaEl = document.getElementById('review-card-lemma');
    const posEl = document.getElementById('review-card-pos');
    const homographEl = document.getElementById('review-card-homograph');
    const meaningEl = document.getElementById('review-card-meaning');
    const modeEl = document.getElementById('review-card-mode');
    if (!cardEl || !emptyEl || !deckCountsEl || !exampleEl || !frontEl || !frontTextEl || !surfaceEl || !lemmaEl || !posEl || !homographEl || !meaningEl || !modeEl) return;

    const card = state.currentReviewCard;
    const hasCard = Boolean(card);
    cardEl.classList.toggle('hidden', !hasCard);
    emptyEl.classList.toggle('hidden', hasCard);
    renderAnswerSaving();
    if (!card) {
        for (const el of [deckCountsEl, exampleEl, frontTextEl, surfaceEl, lemmaEl, posEl, homographEl, meaningEl, modeEl]) {
            el.replaceChildren();
        }
        return;
    }

    // Starter decks (e.g. Top-1000) have no source sentence, so the API sends
    // mode "word" with no front text. Hide the "Sentence card" chip and the
    // front-text line entirely rather than showing a chip over text that just
    // repeats the surface heading below with nothing in between.
    const isSentenceCard = card.mode === 'sentence' && Boolean(card.front.text);
    frontEl.classList.toggle('hidden', !isSentenceCard);
    if (isSentenceCard) {
        modeEl.textContent = 'Sentence card';
        frontTextEl.textContent = card.front.text || card.back.surface || card.back.lemma;
    } else {
        modeEl.textContent = '';
        frontTextEl.textContent = '';
    }
    // Surface form is the card's primary identity; lemma/POS are supporting
    // metadata shown beneath it.
    const surface = card.back.surface || card.back.lemma;
    surfaceEl.textContent = surface;
    if (card.back.lemma && card.back.lemma.toLowerCase() !== surface.toLowerCase()) {
        lemmaEl.textContent = `lemma: ${card.back.lemma}`;
        lemmaEl.classList.remove('hidden');
    } else {
        lemmaEl.textContent = '';
        lemmaEl.classList.add('hidden');
    }
    if (card.back.homograph_note) {
        homographEl.textContent = card.back.homograph_note;
        homographEl.classList.remove('hidden');
    } else {
        homographEl.textContent = '';
        homographEl.classList.add('hidden');
    }
    meaningEl.textContent = card.back.meaning || 'No gloss yet';
    if (card.back.pos) {
        posEl.textContent = posLabel(card.back.pos);
        posEl.classList.remove('hidden');
    } else {
        posEl.textContent = '';
        posEl.classList.add('hidden');
    }
    deckCountsEl.innerHTML = card.deck_counts.map(pair =>
        `<span class="review-deck-pill">${escapeHtml(pair[0])} · ${escapeHtml(pair[1])}</span>`
    ).join('');

    const example = card.back.examples?.[0];
    if (example) {
        exampleEl.classList.remove('hidden');
        const highlightForm = surface || card.front.highlight || '';
        const sentenceHtml = highlightForm
            ? highlightFormsInSentence(example.text, [highlightForm])
            : escapeHtml(example.text);
        exampleEl.innerHTML = sentenceHtml +
            (example.source_deck ? `<span class="review-example-source">${escapeHtml(example.source_deck)}</span>` : '');
    } else {
        exampleEl.classList.add('hidden');
        exampleEl.innerHTML = '';
    }
}

// The next card shows at once, while the answer before it is still being saved.
// It cannot be used until the server has confirmed both.
let cardAhead: ReviewCardResponse | null = null;
function isAnswerSaving(): boolean {
    return cardAhead !== null && state.currentReviewCard === cardAhead;
}

function renderAnswerSaving(): void {
    const cardEl = document.getElementById('review-card');
    cardEl?.classList.toggle('review-card-saving', isAnswerSaving());
    // Not "disabled": that would take the keyboard focus off the button.
    cardEl?.querySelectorAll('.btn').forEach(btn => btn.setAttribute('aria-disabled', String(isAnswerSaving())));
}

// Only the newest request may show its card. A slow reply for the old language or
// deck must not replace the card that was asked for after it.
let newestCardRequest = 0;

async function loadNextReviewCard(showEmptyToast: boolean): Promise<void> {
    if (state.role === 'anon') return;
    const session = learnerSession;

    // This request may be for another deck or language, where another card follows.
    if (state.currentReviewCard) delete state.currentReviewCard.after;
    const params = new URLSearchParams({ lang: state.activeLanguage });
    if (state.reviewDeckFilter) params.set('deck_id', state.reviewDeckFilter);
    const request = ++newestCardRequest;
    try {
        const resp = await fetchWithDeadline(`/api/review/next?${params.toString()}`, { credentials: 'same-origin' });
        if (!sameLearner(session) || request !== newestCardRequest) return;
        if (resp.status === 204) {
            state.currentReviewCard = null;
            renderCurrentReviewCard();
            if (showEmptyToast) showToast('Nothing due right now.', 'info');
            return;
        }
        if (!resp.ok) {
            if (resp.status === 401) void refreshDashboardSoon(); // leads to sign-in
            throw new Error(await resp.text() || 'Failed to load review card');
        }
        const card = await resp.json() as ReviewCardResponse;
        if (!sameLearner(session) || request !== newestCardRequest) return;
        if (cardAhead && isAnswerSaving() && JSON.stringify({ ...card, after: undefined }) === JSON.stringify(cardAhead)) {
            // Already on the screen, and the learner may be reading it.
            cardAhead.after = card.after;
            cardAhead = null;
            renderAnswerSaving();
            return;
        }
        state.currentReviewCard = card;
        renderCurrentReviewCard();
    } catch (err: any) {
        if (!sameLearner(session) || request !== newestCardRequest) return;
        state.currentReviewCard = null;
        renderCurrentReviewCard();
        showToast(err.message || 'Failed to load review card.', 'error');
    }
}

// Each card is answered once, and a double click must not reach the next one.
let answeredCard: ReviewCardResponse | null = null;
let nextCardAt = -Infinity;
function isStrayReviewClick(): boolean {
    return state.currentReviewCard === answeredCard || isAnswerSaving() || performance.now() - nextCardAt < STRAY_CLICK_MS;
}

async function showNextReviewCard(): Promise<void> {
    countsChanged();
    const shown = state.currentReviewCard;
    await loadNextReviewCard(false);
    if (state.currentReviewCard !== shown) startReviewCard();
}

function startReviewCard(): void {
    if (currentRoute() === '/review') window.scrollTo({ top: 0, behavior: 'instant' as ScrollBehavior });
    nextCardAt = performance.now();
}

// On a lost reply we restore the same card object, including its action
// identity. A later review of the same word gets a fresh card and key.
const answerKeys = new WeakMap<ReviewCardResponse, string>();

async function submitReviewAnswer(rating: 'again' | 'hard' | 'good' | 'easy'): Promise<void> {
    const session = learnerSession;
    const card = state.currentReviewCard;
    const cardID = Number(card?.card_id || 0);
    const owner = state.user?.id;
    if (!owner || !card || !cardID || isStrayReviewClick()) return;
    const key = answerKeys.get(card) || crypto.randomUUID();
    answerKeys.set(card, key);
    answeredCard = card;
    const after = card.after;
    if (after) {
        state.currentReviewCard = cardAhead = after;
        renderCurrentReviewCard();
        startReviewCard();
    }
    try {
        const resp = await fetchWithDeadline('/api/review/answer', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'Idempotency-Key': key, 'X-Learner-ID': String(owner) },
            credentials: 'same-origin',
            keepalive: true, // the learner may close the page, seeing the next card
            body: JSON.stringify({ card_id: cardID, rating }),
        });
        if (!sameLearner(session) || state.user?.id !== owner) return;
        if (resp.status === 409) {
            showToast(await resp.text(), 'error');
            await showNextReviewCard();
            return;
        }
        if (!resp.ok) {
            throw new Error(await resp.text() || 'Failed to record review answer');
        }
        await showNextReviewCard();
    } catch (err: any) {
        if (!sameLearner(session) || state.user?.id !== owner) return;
        answeredCard = null;
        if (after && state.currentReviewCard === after) {
            state.currentReviewCard = card;
            renderCurrentReviewCard();
            startReviewCard();
        }
        showToast(err.message || 'Failed to record review answer.', 'error');
    }
}

async function mutateReviewCard(endpoint: '/api/card/known' | '/api/card/ignore', successMessage: string): Promise<void> {
    const session = learnerSession;
    const cardID = Number(state.currentReviewCard?.card_id || 0);
    if (!cardID || isStrayReviewClick()) return;
    answeredCard = state.currentReviewCard;
    try {
        const resp = await fetchWithDeadline(endpoint, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            body: JSON.stringify({ card_id: cardID }),
        });
        if (!sameLearner(session)) return;
        if (!resp.ok) {
            throw new Error(await resp.text() || 'Failed to update card');
        }
        showToast(successMessage, 'success');
        await showNextReviewCard();
    } catch (err: any) {
        if (!sameLearner(session)) return;
        answeredCard = null;
        showToast(err.message || 'Failed to update card.', 'error');
    }
}

// ── Admin user management ──────────────────────────────────────────────────

interface AdminUser {
    id: number;
    email: string;
    is_admin: boolean;
}

async function loadAdminUsers(): Promise<void> {
    const tbody = document.getElementById('admin-users-tbody');
    const empty = document.getElementById('admin-users-empty');
    if (!tbody) return;

    tbody.innerHTML = '<tr><td colspan="3">Loading users…</td></tr>';
    if (empty) empty.classList.add('hidden');

    try {
        const resp = await fetchWithDeadline('/api/admin/users', { credentials: 'same-origin' });
        if (!resp.ok) {
            tbody.innerHTML = `<tr><td colspan="3">Failed to load users (${resp.status}).</td></tr>`;
            return;
        }
        const data: { users: AdminUser[] } = await resp.json();
        renderAdminUsers(data.users || []);
    } catch (err) {
        tbody.innerHTML = '<tr><td colspan="3">Failed to load users.</td></tr>';
    }
}

function renderAdminUsers(users: AdminUser[]): void {
    const tbody = document.getElementById('admin-users-tbody');
    const empty = document.getElementById('admin-users-empty');
    if (!tbody) return;

    if (users.length === 0) {
        tbody.innerHTML = '';
        if (empty) empty.classList.remove('hidden');
        return;
    }
    if (empty) empty.classList.add('hidden');

    const currentUserId = state.user?.id;
    tbody.innerHTML = users.map(u => {
        const isSelf = u.id === currentUserId;
        const checked = u.is_admin ? 'checked' : '';
        const disabled = isSelf && u.is_admin ? 'disabled' : '';
        const title = isSelf && u.is_admin ? 'You cannot remove your own admin access' : '';
        return `<tr data-user-id="${u.id}">
            <td>${u.id}</td>
            <td>${escapeHtml(u.email)}</td>
            <td>
                <label class="admin-users-toggle">
                    <input type="checkbox" class="admin-user-admin-toggle" data-user-id="${u.id}" ${checked} ${disabled} ${title ? `title="${title}"` : ''}>
                    <span>Admin</span>
                </label>
            </td>
        </tr>`;
    }).join('');

    tbody.querySelectorAll<HTMLInputElement>('.admin-user-admin-toggle').forEach(input => {
        input.addEventListener('change', async () => {
            const userIdStr = input.dataset.userId;
            if (!userIdStr) return;
            const userId = parseInt(userIdStr, 10);
            const want = input.checked;
            input.disabled = true;
            try {
                const resp = await fetchWithDeadline(`/api/admin/users?id=${userId}`, {
                    method: 'PATCH',
                    headers: { 'Content-Type': 'application/json' },
                    credentials: 'same-origin',
                    body: JSON.stringify({ is_admin: want }),
                });
                if (!resp.ok) {
                    const msg = (await resp.text()).trim() || 'Update failed';
                    showToast(msg, 'error');
                    input.checked = !want;
                    return;
                }
                showToast(want ? 'Granted admin' : 'Removed admin', 'success');
            } catch {
                input.checked = !want;
                showToast('Update failed', 'error');
            } finally {
                input.disabled = false;
            }
        });
    });
}

// ── Admin feedback queue ───────────────────────────────────────────────────

function feedbackStatusLabel(status: string): string {
    switch (status) {
        case 'submitted': return 'Submitted';
        case 'accepted': return 'Accepted';
        case 'rejected': return 'Rejected';
        case 'needs_follow_up': return 'Needs follow-up';
        default: return status || 'All';
    }
}

function formatFeedbackDate(value: string): string {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return value;
    return date.toLocaleString(undefined, {
        year: 'numeric',
        month: 'short',
        day: 'numeric',
        hour: '2-digit',
        minute: '2-digit',
    });
}

function renderAdminFeedbackPage(): void {
    const filter = document.getElementById('admin-feedback-status') as HTMLSelectElement | null;
    if (filter) filter.value = state.adminFeedbackStatus;
    const flagFilter = document.getElementById('admin-feedback-flag-only') as HTMLSelectElement | null;
    if (flagFilter) flagFilter.value = state.adminFeedbackFlagOnly;
    renderAdminFeedbackList();
}

function renderAdminFeedbackList(): void {
    const list = document.getElementById('admin-feedback-list');
    const empty = document.getElementById('admin-feedback-empty');
    if (!list || !empty) return;

    const feedback = state.adminFeedback;
    empty.classList.toggle('hidden', feedback.length > 0);
    list.classList.toggle('hidden', feedback.length === 0);

    if (feedback.length === 0) {
        list.innerHTML = '';
        return;
    }

    list.innerHTML = feedback.map(item => {
        const original = [item.original_lemma, item.original_pos].filter(Boolean).join(' / ') || 'Not captured';
        const proposed = [item.proposed_lemma, item.proposed_pos].filter(Boolean).join(' / ');
        const originalGrammar = item.original_grammar_label ? ` · ${escapeHtml(item.original_grammar_label)}` : '';
        const proposedGrammar = item.proposed_grammar_label ? ` · ${escapeHtml(item.proposed_grammar_label)}` : '';
        const note = item.note ? `<p class="admin-feedback-note">${escapeHtml(item.note)}</p>` : '';
        const reviewNote = item.review_note ? `<p class="admin-feedback-review-note">${escapeHtml(item.review_note)}</p>` : '';
        const flagBadge = item.flag_only
            ? '<span class="admin-feedback-flag-badge">Flag-only</span>'
            : '';
        // For a flag-only report the learner didn't propose an analysis. Give
        // the admin lemma/POS inputs so they can convert it into a concrete
        // parser-identity correction (path b) before accepting. Leaving them
        // blank accepts the report without any lexical writeback.
        const proposedBlock = item.flag_only
            ? `<div>
                    <span class="admin-feedback-label">Supply correction (optional)</span>
                    <div class="admin-feedback-correction-inputs">
                        <input type="text" class="admin-feedback-correction-lemma" data-correction-lemma="${item.id}" placeholder="Base form" autocomplete="off">
                        <select class="admin-feedback-correction-pos" data-correction-pos="${item.id}">
                            <option value="">POS…</option>
                            ${adminPosOptions()}
                        </select>
                    </div>
                    <p class="admin-feedback-correction-hint">Leave blank to accept the flag without changing the parser.</p>
                </div>`
            : `<div>
                    <span class="admin-feedback-label">Proposed</span>
                    <p>${escapeHtml(proposed)}${proposedGrammar}</p>
                </div>`;
        return `<article class="admin-feedback-item" data-feedback-id="${item.id}">
            <header class="admin-feedback-item-header">
                <div>
                    <h2>${escapeHtml(item.surface)}${flagBadge}</h2>
                    <p class="admin-feedback-meta">${escapeHtml(item.lang)} · ${escapeHtml(item.parser)} · session #${item.parse_session_id} · user #${item.user_id} · ${formatFeedbackDate(item.created_at)}</p>
                </div>
                <span class="admin-feedback-status">${feedbackStatusLabel(item.status)}</span>
            </header>
            <div class="admin-feedback-comparison">
                <div>
                    <span class="admin-feedback-label">Original</span>
                    <p>${escapeHtml(original)}${originalGrammar}</p>
                </div>
                ${proposedBlock}
            </div>
            ${note}
            ${reviewNote}
            <div class="admin-feedback-actions">
                <input type="text" class="admin-feedback-review-input" data-review-note="${item.id}" placeholder="Review note (optional)" value="${escapeAttr(item.review_note || '')}">
                ${item.status === 'accepted' ? `
                <button type="button" class="btn btn-outline btn-sm" data-feedback-action="retract" data-feedback-id="${item.id}">Retract</button>
                ` : `
                <button type="button" class="btn btn-primary btn-sm" data-feedback-action="accepted" data-feedback-id="${item.id}">Accept</button>
                <button type="button" class="btn btn-outline btn-sm" data-feedback-action="rejected" data-feedback-id="${item.id}">Reject</button>
                <button type="button" class="btn btn-outline btn-sm" data-feedback-action="needs_follow_up" data-feedback-id="${item.id}">Follow up</button>
                `}
            </div>
        </article>`;
    }).join('');
}

// adminPosOptions returns the POS <option> list shared by the admin
// flag-only correction inputs. Mirrors the correction modal's POS choices.
function adminPosOptions(): string {
    const opts: Array<[string, string]> = [
        ['NOUN', 'Noun'], ['VERB', 'Verb'], ['ADJ', 'Adjective'], ['ADV', 'Adverb'],
        ['PROPN', 'Proper noun'], ['PRON', 'Pronoun'], ['DET', 'Determiner'],
        ['ADP', 'Adposition'], ['NUM', 'Number'], ['CCONJ', 'Conjunction (coordinating)'],
        ['SCONJ', 'Conjunction (subordinating)'], ['PART', 'Particle'],
        ['INTJ', 'Interjection'], ['AUX', 'Auxiliary'], ['X', 'Other'],
    ];
    return opts.map(([v, l]) => `<option value="${v}">${l}</option>`).join('');
}

async function loadAdminFeedback(): Promise<void> {
    if (state.role !== 'admin') return;
    const params = new URLSearchParams();
    if (state.adminFeedbackStatus) params.set('status', state.adminFeedbackStatus);
    if (state.adminFeedbackFlagOnly) params.set('flag_only', state.adminFeedbackFlagOnly);
    const query = params.toString() ? `?${params.toString()}` : '';
    try {
        const resp = await fetchWithDeadline(`/api/admin/parse-feedback${query}`, { credentials: 'same-origin' });
        if (!resp.ok) {
            throw new Error(await resp.text() || 'Failed to load parser feedback');
        }
        const data = await resp.json() as ParseFeedbackListResponse;
        state.adminFeedback = data.feedback || [];
        renderAdminFeedbackList();
    } catch (err: any) {
        state.adminFeedback = [];
        renderAdminFeedbackList();
        showToast(err.message || 'Failed to load parser feedback.', 'error');
    }
}

// Accepting a correction writes a custom_overrides dictionary row above every
// imported source, so acceptance is one-way: the server refuses a plain
// accepted -> rejected status change (409) because that would leave the
// override in the dictionary. 'retract' is the explicit undo - it restores
// whatever the acceptance displaced and then sets the new status.
type AdminFeedbackAction = 'accepted' | 'rejected' | 'needs_follow_up' | 'retract';

async function reviewAdminFeedback(feedbackID: number, action: AdminFeedbackAction): Promise<void> {
    const noteInput = document.querySelector<HTMLInputElement>(`[data-review-note="${feedbackID}"]`);
    const reviewNote = noteInput?.value.trim() || '';

    const retract = action === 'retract';
    const status: 'accepted' | 'rejected' | 'needs_follow_up' = retract ? 'rejected' : action;

    if (retract && !await showConfirm({
        title: 'Retract this correction?',
        message: 'The dictionary entry this correction overwrote will be restored, and the report goes back to Rejected. '
            + 'If the correction already reached a gold candidate, that needs a separate look.',
        confirmLabel: 'Retract',
        danger: true,
    })) {
        return;
    }

    // On a flag-only row the admin may supply a concrete correction (path b),
    // converting it to a normal parser-identity fix. Only send it when both
    // lemma and POS are filled and the row is being accepted.
    const lemmaInput = document.querySelector<HTMLInputElement>(`[data-correction-lemma="${feedbackID}"]`);
    const posInput   = document.querySelector<HTMLSelectElement>(`[data-correction-pos="${feedbackID}"]`);
    const body: Record<string, unknown> = { status, review_note: reviewNote };
    if (retract) body.retract = true;
    if (status === 'accepted' && !retract && lemmaInput && posInput) {
        const lemma = lemmaInput.value.trim();
        const pos   = posInput.value.trim();
        if (lemma || pos) {
            if (!lemma || !pos) {
                showToast('Supply both base form and part of speech, or leave both blank.', 'error');
                return;
            }
            body.proposed_lemma = lemma;
            body.proposed_pos   = pos;
        }
    }
    try {
        const resp = await fetchWithDeadline(`/api/admin/parse-feedback?id=${encodeURIComponent(String(feedbackID))}`, {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            body: JSON.stringify(body),
        });
        if (!resp.ok) {
            throw new Error(await resp.text() || 'Failed to review parser feedback');
        }
        if (retract) {
            const payload = await resp.json().catch(() => ({} as any));
            showToast('Correction retracted and the dictionary entry restored.', 'success');
            if (payload?.gold_candidate_needs_review) {
                // Surfaced rather than handled silently: the candidate may
                // already be in the frozen gold sets, where removing it moves
                // eval baselines. That is a maintainer call.
                showToast('A gold candidate rests on this correction - review it before the next eval.', 'error');
            }
        } else {
            showToast(`Feedback marked ${feedbackStatusLabel(status).toLowerCase()}.`, 'success');
        }
        await loadAdminFeedback();
    } catch (err: any) {
        showToast(err.message || 'Failed to review parser feedback.', 'error');
    }
}

// ── Admin correction issues ────────────────────────────────────────────────

const ISSUE_ALPHA_CLASSES: Array<[string, string]> = [
    ['parser_issue', 'Parser issue'],
    ['bad_card_content', 'Bad card content'],
    ['source_extraction_issue', 'Source/extraction issue'],
    ['not_sure', 'Not sure'],
];

function issueStatusLabel(status: string): string {
    switch (status) {
        case 'open': return 'Open';
        case 'quarantined': return 'Quarantined';
        case 'fixed': return 'Fixed';
        case 'reopened': return 'Reopened';
        default: return status || 'All';
    }
}

function issueScopeLabel(issue: CorrectionIssue): string {
    // Card scope shows lemma/pos; surface-only scope shows the normalized
    // surface. This mirrors how suppression matches (see the Go predicates).
    if (issue.lemma && issue.pos) {
        return `${escapeHtml(issue.lemma)} / ${escapeHtml(issue.pos)}`;
    }
    return `surface “${escapeHtml(issue.norm_surface)}”`;
}

function renderAdminIssuesPage(): void {
    const filter = document.getElementById('admin-issues-status') as HTMLSelectElement | null;
    if (filter) filter.value = state.adminIssuesStatus;
    renderAdminIssuesList();
}

function renderAdminIssuesList(): void {
    const list = document.getElementById('admin-issues-list');
    const empty = document.getElementById('admin-issues-empty');
    if (!list || !empty) return;

    const issues = state.adminIssues;
    empty.classList.toggle('hidden', issues.length > 0);
    list.classList.toggle('hidden', issues.length === 0);
    if (issues.length === 0) {
        list.innerHTML = '';
        return;
    }

    list.innerHTML = issues.map(issue => {
        const thresholdBadge = issue.threshold_candidate
            ? '<span class="admin-feedback-flag-badge">Threshold candidate</span>'
            : '';
        const reopenedBadge = issue.reopened_count > 0
            ? `<span class="admin-feedback-flag-badge">Reopened ×${issue.reopened_count}</span>`
            : '';
        const classSelect = `<select class="admin-issue-class" data-issue-class="${issue.id}">
                <option value="">Classify…</option>
                ${ISSUE_ALPHA_CLASSES.map(([v, l]) =>
                    `<option value="${v}"${issue.alpha_class === v ? ' selected' : ''}>${l}</option>`).join('')}
            </select>`;

        // Quarantine and restore are mutually exclusive by status. Triage is
        // always allowed; quarantine requires a class (enforced client- and
        // server-side) and a reason.
        const isQuarantined = issue.status === 'quarantined';
        const actions = isQuarantined
            ? `<button type="button" class="btn btn-primary btn-sm" data-issue-action="restore" data-issue-id="${issue.id}">Restore (mark fixed)</button>`
            : `<input type="text" class="admin-issue-reason" data-issue-reason="${issue.id}" placeholder="Quarantine reason (required)">
               <button type="button" class="btn btn-outline btn-sm" data-issue-action="triage" data-issue-id="${issue.id}">Save class</button>
               <button type="button" class="btn btn-primary btn-sm" data-issue-action="quarantine" data-issue-id="${issue.id}">Quarantine now</button>`;

        const reason = issue.quarantine_reason
            ? `<p class="admin-feedback-review-note">Quarantine reason: ${escapeHtml(issue.quarantine_reason)}</p>` : '';
        const fixNote = issue.fix_note
            ? `<p class="admin-feedback-review-note">Fix note: ${escapeHtml(issue.fix_note)}</p>` : '';

        return `<article class="admin-feedback-item" data-issue-id="${issue.id}">
            <header class="admin-feedback-item-header">
                <div>
                    <h2>${issueScopeLabel(issue)}${thresholdBadge}${reopenedBadge}</h2>
                    <p class="admin-feedback-meta">${escapeHtml(issue.lang)} · ${escapeHtml(issue.parser)} · ${issue.report_count} report${issue.report_count === 1 ? '' : 's'} · ${issue.distinct_reporter_count} distinct reporter${issue.distinct_reporter_count === 1 ? '' : 's'}${issue.last_reported_at ? ' · ' + formatFeedbackDate(issue.last_reported_at) : ''}</p>
                </div>
                <span class="admin-feedback-status">${issueStatusLabel(issue.status)}</span>
            </header>
            ${reason}
            ${fixNote}
            <div class="admin-feedback-actions">
                ${classSelect}
                ${actions}
            </div>
        </article>`;
    }).join('');
}

async function loadAdminIssues(): Promise<void> {
    if (state.role !== 'admin') return;
    const params = new URLSearchParams();
    if (state.adminIssuesStatus) params.set('status', state.adminIssuesStatus);
    const query = params.toString() ? `?${params.toString()}` : '';
    try {
        const resp = await fetchWithDeadline(`/api/admin/correction-issues${query}`, { credentials: 'same-origin' });
        if (!resp.ok) {
            throw new Error(await resp.text() || 'Failed to load correction issues');
        }
        const data = await resp.json() as CorrectionIssueListResponse;
        state.adminIssues = data.issues || [];
        renderAdminIssuesList();
    } catch (err: any) {
        state.adminIssues = [];
        renderAdminIssuesList();
        showToast(err.message || 'Failed to load correction issues.', 'error');
    }
}

async function actOnAdminIssue(issueID: number, action: 'triage' | 'quarantine' | 'restore'): Promise<void> {
    const classSelect = document.querySelector<HTMLSelectElement>(`[data-issue-class="${issueID}"]`);
    const reasonInput = document.querySelector<HTMLInputElement>(`[data-issue-reason="${issueID}"]`);
    const alphaClass = classSelect?.value.trim() || '';

    const body: Record<string, unknown> = { action };
    if (action === 'triage') {
        if (!alphaClass) {
            showToast('Pick a classification first.', 'error');
            return;
        }
        body.alpha_class = alphaClass;
    }
    if (action === 'quarantine') {
        if (!alphaClass) {
            showToast('Classify the issue before quarantining.', 'error');
            return;
        }
        const reason = reasonInput?.value.trim() || '';
        if (!reason) {
            showToast('A quarantine reason is required.', 'error');
            return;
        }
        // Send class + reason so the server triages and quarantines atomically.
        body.alpha_class = alphaClass;
        body.reason = reason;
    }
    try {
        const resp = await fetchWithDeadline(`/api/admin/correction-issues?id=${encodeURIComponent(String(issueID))}`, {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            body: JSON.stringify(body),
        });
        if (!resp.ok) {
            throw new Error(await resp.text() || 'Failed to update correction issue');
        }
        const labels: Record<string, string> = {
            triage: 'Classification saved.',
            quarantine: 'Issue quarantined. Matching content is now hidden from study.',
            restore: 'Issue restored. Matching content is back in circulation.',
        };
        showToast(labels[action], 'success');
        await loadAdminIssues();
    } catch (err: any) {
        showToast(err.message || 'Failed to update correction issue.', 'error');
    }
}

// ── Correction modal ───────────────────────────────────────────────────────

function openCorrectionModal(row: CorrectionRowContext, opts?: { forceFlagOnly?: boolean }): void {
    const modal           = document.getElementById('correction-modal');
    const lemmaEl         = document.getElementById('correction-lemma');
    const proposedLemmaEl = document.getElementById('correction-proposed-lemma')   as HTMLInputElement    | null;
    const proposedPosEl   = document.getElementById('correction-proposed-pos')     as HTMLSelectElement   | null;
    const proposedGramEl  = document.getElementById('correction-proposed-grammar') as HTMLInputElement    | null;
    const noteEl          = document.getElementById('correction-note')             as HTMLTextAreaElement | null;
    const submitBtn       = document.getElementById('correction-submit')           as HTMLButtonElement   | null;
    const authHint        = document.getElementById('correction-auth-hint');
    if (!modal || !lemmaEl || !proposedLemmaEl || !proposedPosEl || !proposedGramEl || !noteEl || !submitBtn) return;

    state.currentRow = row;

    const grammarSuffix = row.original_grammar_label ? ` · ${row.original_grammar_label}` : '';
    lemmaEl.textContent = `${row.lemma} (${posLabel(row.pos)})${grammarSuffix}`;
    proposedLemmaEl.value = row.lemma;
    proposedPosEl.value   = row.pos in POS_LABELS ? row.pos : 'X';
    proposedGramEl.value  = row.original_grammar_label;
    noteEl.value = '';

    // Two-path modal (USER_FLOWS §10): default to flag-only so a learner who
    // just knows something's wrong can report it in one click. The "None of
    // these looks right" entry point from Multiple possible meanings forces the
    // flag-only path - it is parser feedback that the candidate list looks
    // wrong, never a proposed correction.
    const flagRadio    = document.getElementById('correction-mode-flag')    as HTMLInputElement | null;
    const proposeRadio = document.getElementById('correction-mode-propose') as HTMLInputElement | null;
    if (flagRadio) flagRadio.checked = true;
    // When forced (Multiple possible meanings escape hatch), also disable the
    // propose path so this stays parser feedback only.
    if (proposeRadio) proposeRadio.disabled = Boolean(opts?.forceFlagOnly);
    syncCorrectionMode();

    // Backend requires authentication. Anonymous parses can't submit
    // corrections - the feedback endpoint creates the parse_session
    // lazily but it still has to belong to a user. Surface that
    // explicitly via the auth hint.
    const canSubmit = state.role === 'user' || state.role === 'admin';
    submitBtn.disabled = !canSubmit;
    if (authHint) authHint.classList.toggle('hidden', canSubmit);

    modal.classList.remove('hidden');
    proposedLemmaEl.focus();
}

function closeCorrectionModal(): void {
    document.getElementById('correction-modal')?.classList.add('hidden');
    state.currentRow = null;
    document.querySelector<HTMLFormElement>('#correction-form')?.reset();
    document.getElementById('correction-lemma')?.replaceChildren();
    const submit = document.getElementById('correction-submit') as HTMLButtonElement | null;
    if (submit) { submit.disabled = false; submit.textContent = 'Flag as wrong'; }
}

// isFlagOnlyMode reports whether the "I don't know the right answer" radio is
// selected. Flag-only reports omit the proposed lemma/POS.
function isFlagOnlyMode(): boolean {
    const propose = document.getElementById('correction-mode-propose') as HTMLInputElement | null;
    return !(propose && propose.checked);
}

// syncCorrectionMode shows or hides the proposed-analysis fields to match the
// selected path and updates the submit button label.
function syncCorrectionMode(): void {
    const flagOnly   = isFlagOnlyMode();
    const fields     = document.getElementById('correction-proposed-fields');
    const submitBtn  = document.getElementById('correction-submit') as HTMLButtonElement | null;
    fields?.classList.toggle('hidden', flagOnly);
    if (submitBtn && !submitBtn.disabled) {
        submitBtn.textContent = flagOnly ? 'Flag as wrong' : 'Send correction';
    }
}

function initCorrectionModal(): void {
    document.getElementById('correction-modal-close')   ?.addEventListener('click', closeCorrectionModal);
    document.getElementById('correction-modal-backdrop')?.addEventListener('click', closeCorrectionModal);
    document.getElementById('correction-cancel')        ?.addEventListener('click', closeCorrectionModal);
    document.querySelectorAll<HTMLInputElement>('input[name="correction_mode"]').forEach(radio => {
        radio.addEventListener('change', syncCorrectionMode);
    });

    const form = document.getElementById('correction-form') as HTMLFormElement | null;
    form?.addEventListener('submit', async (e) => {
        e.preventDefault();
        const session = learnerSession;
        const row = state.currentRow;
        const submitBtn = document.getElementById('correction-submit') as HTMLButtonElement;
        submitBtn.disabled = true;
        const orig = submitBtn.textContent || '';
        submitBtn.textContent = 'Sending…';
        try {
            const results = state.currentResults;
            if (!row || !results) {
                showToast("Can't send correction - no parse loaded.", 'error');
                return;
            }

            const flagOnly      = isFlagOnlyMode();
            const proposedLemma = (document.getElementById('correction-proposed-lemma')   as HTMLInputElement).value.trim();
            const proposedPos   = (document.getElementById('correction-proposed-pos')     as HTMLSelectElement).value;
            const proposedGram  = (document.getElementById('correction-proposed-grammar') as HTMLInputElement).value.trim();
            const note          = (document.getElementById('correction-note')             as HTMLTextAreaElement).value.trim();
            if (!flagOnly && (!proposedLemma || !proposedPos)) {
                showToast('Please fill in both base form and part of speech.', 'error');
                return;
            }

            // Two attribution paths: deck-detail feedback has a persisted
            // parse_session (results.parse_id); Inspect-view feedback ships
            // the source text inline and the server creates a session lazily.
            // Flag-only reports omit the proposed analysis entirely.
            const body: Record<string, unknown> = {
                lang:                   results.lang,
                parser:                 state.currentParserMode,
                surface:                row.surface,
                occurrence:             row.occurrence,
                original_lemma:         row.lemma,
                original_pos:           row.pos,
                original_grammar_label: row.original_grammar_label,
                flag_only:              flagOnly,
                proposed_lemma:         flagOnly ? '' : proposedLemma,
                proposed_pos:           flagOnly ? '' : proposedPos,
                proposed_grammar_label: flagOnly ? '' : proposedGram,
                note,
            };
            if (typeof results.parse_id === 'number') {
                body.parse_id = results.parse_id;
            } else {
                body.source_text = state.currentSourceText;
                body.total_tokens = results.total_tokens;
                body.unique_lemma_count = uniqueLemmaCount(results.words);
            }

            const resp = await fetchWithDeadline('/api/parse/feedback', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                credentials: 'same-origin',
                body: JSON.stringify(body),
            });
            if (!sameLearner(session) || state.currentRow !== row) return;
            if (resp.ok) {
                showToast(flagOnly ? 'Thanks - flagged for review.' : 'Thanks - correction sent.', 'success');
                closeCorrectionModal();
            } else {
                showToast("Couldn't send correction - please try again later.", 'error');
            }
        } catch {
            if (!sameLearner(session) || state.currentRow !== row) return;
            showToast("Couldn't send correction - check your connection and try again.", 'error');
        } finally {
            if (sameLearner(session) && state.currentRow === row) {
                submitBtn.disabled = false;
                submitBtn.textContent = orig;
            }
        }
    });
}

function initDecksPage(): void {
    document.querySelectorAll<HTMLElement>('[data-decks-tab]').forEach(btn => {
        btn.addEventListener('click', () => {
            const tab = btn.getAttribute('data-decks-tab') as DecksTab | null;
            if (!tab) return;
            // Navigate via the hash router so the URL reflects the active
            // tab and a refresh restores it. The route handler in
            // renderRoute() loads the catalog as needed.
            navigate(routeForDecksTab(tab));
        });
    });

    const handleDeckClick = (e: Event): void => { void handleDeckListClick(e); };
    document.getElementById('decks-list')?.addEventListener('click', handleDeckClick);
    document.getElementById('official-decks-list')?.addEventListener('click', handleDeckClick);
}

async function handleDeckListClick(e: Event): Promise<void> {
    const target = e.target as HTMLElement | null;
    if (!target) return;

    const reviewDeckID = target.getAttribute('data-open-review');
    if (reviewDeckID) {
        state.reviewDeckFilter = reviewDeckID;
        navigate('/review');
        return;
    }

    const renameDeckID = target.getAttribute('data-rename-deck');
    if (renameDeckID) {
        const session = learnerSession;
        const deckID = Number(renameDeckID);
        const deck = getDeckByID(deckID);
        if (!deck) return;
        const title = (await showPrompt({
            title:        'Rename deck',
            message:      `Pick a new title for "${deck.title}".`,
            label:        'New title',
            initialValue: deck.title,
            confirmLabel: 'Rename',
        }))?.trim();
        if (!sameLearner(session) || !title || title === deck.title) return;
        try {
            const resp = await fetchWithDeadline(`/api/decks/${deckID}`, {
                method: 'PATCH',
                headers: { 'Content-Type': 'application/json' },
                credentials: 'same-origin',
                body: JSON.stringify({ title }),
            });
            if (!resp.ok) throw new Error(await resp.text() || 'Rename failed');
            if (!sameLearner(session)) return;
            const renamed = getDeckByID(deckID); // a recount may have replaced the list
            if (renamed) renamed.title = title;
            if (deck.is_public) {
                refreshOfficialDecks();
                try {
                    localStorage.setItem(OFFICIAL_CHANGED, '1');
                    localStorage.removeItem(OFFICIAL_CHANGED);
                } catch { /* other tabs will refresh on reload */ }
            }
            showSavedChange();
            showToast('Deck renamed.', 'success');
        } catch (err: any) {
            if (!sameLearner(session)) return;
            showToast(err.message || 'Rename failed.', 'error');
        }
        return;
    }

    const togglePublicDeckID = target.getAttribute('data-toggle-public');
    if (togglePublicDeckID) {
        const deckID = Number(togglePublicDeckID);
        const deck = getDeckByID(deckID);
        if (!deck) return;
        const nextPublic = target.getAttribute('data-current-public') !== '1';
        const action = nextPublic ? 'Publish' : 'Unpublish';
        const confirmed = await showConfirm({
            title:        nextPublic ? 'Publish as official deck?' : 'Unpublish official deck?',
            message:      nextPublic
                ? `"${deck.title}" will be visible to every user under Official decks.`
                : `"${deck.title}" will be removed from Official decks. Users who already added it keep their progress.`,
            confirmLabel: action,
            danger:       !nextPublic,
        });
        if (!confirmed) return;
        const button = target as HTMLButtonElement;
        button.disabled = true;
        try {
            const resp = await fetchWithDeadline(`/api/decks/${deckID}`, {
                method: 'PATCH',
                headers: { 'Content-Type': 'application/json' },
                credentials: 'same-origin',
                body: JSON.stringify({ is_public: nextPublic }),
            });
            if (!resp.ok) throw new Error(await resp.text() || `${action} failed`);
            // Catalog membership changes - bust the cache so the Official
            // tab reflects the new state on next view.
            state.officialDecksLoaded = false;
            const changed = getDeckByID(deckID);
            if (changed) changed.is_public = nextPublic;
            showSavedChange();
            if (currentRoute() === '/decks/official') renderRoute(); // moved there meanwhile
            showToast(nextPublic ? 'Deck published as official.' : 'Deck unpublished.', 'success');
        } catch (err: any) {
            showToast(err.message || `${action} failed.`, 'error');
            button.disabled = false;
        }
        return;
    }

    const deleteDeckID = target.getAttribute('data-delete-deck');
    if (deleteDeckID) {
        const deckID = Number(deleteDeckID);
        const deck = getDeckByID(deckID);
        if (!deck) return;
        const confirmed = await showConfirm({
            title:        'Delete deck?',
            message:      `Delete "${deck.title}"? This removes the deck text but keeps global learning state.`,
            confirmLabel: 'Delete',
            danger:       true,
        });
        if (!confirmed) return;
        try {
            const resp = await fetchWithDeadline(`/api/decks/${deckID}`, {
                method: 'DELETE',
                credentials: 'same-origin',
            });
            if (!resp.ok) throw new Error(await resp.text() || 'Delete failed');
            dropDeck(deckID);
            showSavedChange();
            showToast('Deck deleted.', 'success');
        } catch (err: any) {
            showToast(err.message || 'Delete failed.', 'error');
        }
        return;
    }

    const subscribeDeckID = target.getAttribute('data-subscribe-deck');
    if (subscribeDeckID) {
        const deckID = Number(subscribeDeckID);
        const button = target as HTMLButtonElement;
        button.disabled = true;
        try {
            const resp = await fetchWithDeadline(`/api/decks/${deckID}/subscribe`, {
                method: 'POST',
                credentials: 'same-origin',
            });
            if (!resp.ok) throw new Error(await resp.text() || 'Failed to add deck');
            deckAdded();
            await loadOfficialDecks();
            renderDecksPage();
            showToast('Added to your studying list.', 'success');
        } catch (err: any) {
            showToast(err.message || 'Failed to add deck.', 'error');
            button.disabled = false;
        }
        return;
    }

    const unsubscribeDeckID = target.getAttribute('data-unsubscribe-deck');
    if (unsubscribeDeckID) {
        if ((e as MouseEvent).detail > 1) return; // second half of a double click on "Add"
        const deckID = Number(unsubscribeDeckID);
        const deck = getDeckByID(deckID);
        if (!deck) return;
        const confirmed = await showConfirm({
            title:        'Remove from studying list?',
            message:      `Remove "${deck.title}" from your studying list? Cards you've already reviewed stay in your history.`,
            confirmLabel: 'Remove',
            danger:       true,
        });
        if (!confirmed) return;
        const button = target as HTMLButtonElement;
        button.disabled = true;
        try {
            const resp = await fetchWithDeadline(`/api/decks/${deckID}/subscribe`, {
                method: 'DELETE',
                credentials: 'same-origin',
            });
            if (!resp.ok) throw new Error(await resp.text() || 'Failed to remove deck');
            dropDeck(deckID);
            showSavedChange();
            await loadOfficialDecks();
            renderDecksPage();
            showToast('Removed from your studying list.', 'success');
        } catch (err: any) {
            showToast(err.message || 'Failed to remove deck.', 'error');
            button.disabled = false;
        }
        return;
    }
}

function initKnownWordsPanel(): void {
    const form = document.getElementById('known-words-form') as HTMLFormElement | null;
    form?.addEventListener('submit', async (e) => {
        e.preventDefault();
        await importKnownWords();
    });

    document.getElementById('known-words-list')?.addEventListener('click', (e) => {
        const target = e.target as HTMLElement | null;
        if (!target) return;
        const lemma = target.getAttribute('data-known-lemma');
        const pos = target.getAttribute('data-known-pos');
        if (lemma && pos) void deleteKnownWord(lemma, pos, target.getAttribute('data-known-surface') || '');
    });

    document.getElementById('vocab-delete-all')?.addEventListener('click', () => {
        void deleteAllKnownWords();
    });
}

function initHistoryPage(): void {
    document.getElementById('history-list')?.addEventListener('click', (e) => {
        const target = e.target as HTMLElement | null;
        if (!target) return;
        const id = Number(target.getAttribute('data-delete-parse-session') || 0);
        if (id > 0) void deleteParseSession(id);
    });
    document.getElementById('history-delete-all')?.addEventListener('click', () => {
        void deleteParseSession();
    });
}

function initVocabFileImport(): void {
    const input = document.getElementById('vocab-file-input') as HTMLInputElement | null;
    const cta = document.getElementById('vocab-file-cta');
    if (!input || !cta) return;

    input.addEventListener('change', async () => {
        const file = input.files?.[0];
        if (!file) return;
        await importKnownWordsFromFile(file);
        // Allow re-selecting the same file later.
        input.value = '';
    });

    // Drag-and-drop directly on the CTA tile.
    cta.addEventListener('dragover', (e) => {
        e.preventDefault();
        cta.classList.add('is-drag');
    });
    cta.addEventListener('dragleave', () => cta.classList.remove('is-drag'));
    cta.addEventListener('drop', async (e) => {
        e.preventDefault();
        cta.classList.remove('is-drag');
        const file = (e as DragEvent).dataTransfer?.files?.[0];
        if (file) await importKnownWordsFromFile(file);
    });
}

function initVocabAnkiImport(): void {
    // Vocab page launcher buttons.
    document.getElementById('vocab-anki-connect')?.addEventListener('click', openAnkiImportModal);
    document.getElementById('vocab-anki-sync')?.addEventListener('click', () => { void openAnkiSyncModal(); });
    document.getElementById('vocab-anki-settings')?.addEventListener('click', (e) => {
        e.preventDefault();
        openAnkiSettingsModal();
    });
    document.getElementById('anki-import-open-settings')?.addEventListener('click', (e) => {
        e.preventDefault();
        openAnkiSettingsModal();
    });
    document.getElementById('vocab-anki-help')?.addEventListener('click', (e) => {
        e.preventDefault();
        openAnkiSetupModal();
    });

    // Settings popup close + toggle handlers.
    document.getElementById('anki-settings-modal-close')?.addEventListener('click', closeAnkiSettingsModal);
    document.getElementById('anki-settings-modal-done')?.addEventListener('click', closeAnkiSettingsModal);
    document.getElementById('anki-settings-modal-backdrop')?.addEventListener('click', closeAnkiSettingsModal);
    document.getElementById('anki-settings-reset')?.addEventListener('click', onSettingsResetDefaults);
    document.getElementById('anki-settings-include-new')?.addEventListener('change', (e) => {
        const t = e.target as HTMLInputElement | null;
        if (t) onSettingsIncludeNewToggle(t.checked);
    });
    document.getElementById('anki-settings-include-suspended')?.addEventListener('change', (e) => {
        const t = e.target as HTMLInputElement | null;
        if (t) onSettingsIncludeSuspendedToggle(t.checked);
    });
    document.getElementById('anki-settings-replace-mode')?.addEventListener('change', (e) => {
        const t = e.target as HTMLInputElement | null;
        if (t) onSettingsReplaceModeToggle(t.checked);
    });
    document.getElementById('anki-settings-preserve-manual')?.addEventListener('change', (e) => {
        const t = e.target as HTMLInputElement | null;
        if (t) onSettingsPreserveManualToggle(t.checked);
    });
    document.getElementById('anki-settings-skip-confirm')?.addEventListener('change', (e) => {
        const t = e.target as HTMLInputElement | null;
        if (t) onSettingsSkipConfirmToggle(t.checked);
    });

    // Setup-instructions modal close + copy.
    document.getElementById('anki-setup-modal-close')?.addEventListener('click', closeAnkiSetupModal);
    document.getElementById('anki-setup-modal-done')?.addEventListener('click', closeAnkiSetupModal);
    document.getElementById('anki-setup-modal-backdrop')?.addEventListener('click', closeAnkiSetupModal);
    document.getElementById('anki-setup-copy-btn')?.addEventListener('click', () => {
        void copyAnkiSetupConfig();
    });

    // Import modal - close handlers.
    document.getElementById('anki-import-modal-close')?.addEventListener('click', closeAnkiImportModal);
    document.getElementById('anki-import-modal-backdrop')?.addEventListener('click', closeAnkiImportModal);
    document.getElementById('anki-import-cancel')?.addEventListener('click', closeAnkiImportModal);
    document.getElementById('anki-import-done')?.addEventListener('click', closeAnkiImportModal);

    // Import modal - filter input + clear.
    const filterInput = document.getElementById('anki-import-filter') as HTMLInputElement | null;
    filterInput?.addEventListener('input', () => onAnkiFilterInput(filterInput.value));
    document.getElementById('anki-import-clear-filter')?.addEventListener('click', () => {
        if (filterInput) filterInput.value = '';
        onAnkiFilterInput('');
    });

    // Import modal - deck tree click delegation.
    document.getElementById('anki-import-tree')?.addEventListener('click', (e) => {
        const target = e.target as HTMLElement | null;
        if (!target) return;
        const toggle = target.closest<HTMLElement>('[data-deck-toggle]');
        if (toggle) {
            const name = toggle.getAttribute('data-deck-toggle');
            if (name) onAnkiDeckToggle(name);
        }
    });
    document.getElementById('anki-import-tree')?.addEventListener('change', (e) => {
        const target = e.target as HTMLInputElement | null;
        if (!target || target.type !== 'checkbox') return;
        const name = target.getAttribute('data-deck-check');
        if (name) onAnkiDeckCheck(name, target.checked);
    });

    // Import modal - step transitions.
    document.getElementById('anki-import-next')?.addEventListener('click', () => {
        if (ankiImport.selected.size === 0) {
            showToast('Pick at least one deck to continue.', 'error');
            return;
        }
        void loadAnkiModelsForSelection();
    });
    document.getElementById('anki-import-back')?.addEventListener('click', () => {
        showAnkiStage('decks');
    });
    document.getElementById('anki-import-run')?.addEventListener('click', () => {
        void runAnkiImport();
    });

    // (The four behavioural toggles - include-new, include-suspended,
    // replace-mode, preserve-manual - now live inside the Anki settings
    // popup. Their handlers are wired above with the settings popup.)

    // Import modal - custom field picker (click to open/close + select).
    const fieldsContainer = document.getElementById('anki-import-fields');
    fieldsContainer?.addEventListener('click', (e) => {
        const target = e.target as HTMLElement | null;
        if (!target) return;
        const toggle = target.closest<HTMLElement>('[data-field-toggle]');
        if (toggle) {
            const model = toggle.getAttribute('data-field-toggle');
            if (model) toggleFieldPicker(model);
            return;
        }
        const option = target.closest<HTMLElement>('[data-field-option]');
        if (option) {
            const model = option.getAttribute('data-field-option');
            const field = option.getAttribute('data-field-value') || '';
            if (model !== null) {
                onAnkiFieldPick(model, field);
                closeAllFieldPickers();
            }
        }
    });
    // Hover on an option → show its examples in a tooltip to the right.
    fieldsContainer?.addEventListener('mouseover', (e) => {
        const target = e.target as HTMLElement | null;
        const option = target?.closest<HTMLElement>('[data-field-option]');
        if (option) showFieldExamplesTip(option);
    });
    fieldsContainer?.addEventListener('mouseout', (e) => {
        const target = e.target as HTMLElement | null;
        const option = target?.closest<HTMLElement>('[data-field-option]');
        const related = (e as MouseEvent).relatedTarget as HTMLElement | null;
        if (option && !related?.closest<HTMLElement>('[data-field-option]')) hideFieldExamplesTip();
    });
    // Click outside any open picker closes them all.
    document.addEventListener('click', (e) => {
        const target = e.target as HTMLElement | null;
        if (target?.closest('.field-picker')) return;
        closeAllFieldPickers();
    });

    // The menu uses position:fixed (so it escapes the modal/fields-container
    // overflow boxes); when the underlying layout moves, close the menu so it
    // doesn't visually detach from its anchor.
    window.addEventListener('resize', () => closeAllFieldPickers());
    document.getElementById('anki-import-fields')?.addEventListener('scroll', () => closeAllFieldPickers());
    document.querySelector('#anki-import-modal .modal-card')?.addEventListener('scroll', () => closeAllFieldPickers());

    // Escape closes whichever Anki modal is open. Order matters: the
    // settings popup can stack on TOP of the import modal (z-index 2100),
    // so close it first if it's open.
    document.addEventListener('keydown', (e) => {
        if (e.key !== 'Escape') return;
        const settings = document.getElementById('anki-settings-modal');
        if (settings && !settings.classList.contains('hidden')) { closeAnkiSettingsModal(); return; }
        const setup = document.getElementById('anki-setup-modal');
        if (setup && !setup.classList.contains('hidden')) { closeAnkiSetupModal(); return; }
        const importModal = document.getElementById('anki-import-modal');
        if (importModal && !importModal.classList.contains('hidden')) closeAnkiImportModal();
    });
}

function initReviewPage(): void {
    const filter = document.getElementById('review-deck-filter') as HTMLSelectElement | null;
    filter?.addEventListener('change', async () => {
        state.reviewDeckFilter = filter.value;
        await loadNextReviewCard(false);
    });

    document.querySelectorAll<HTMLElement>('[data-review-answer]').forEach(btn => {
        btn.addEventListener('click', () => {
            const rating = btn.getAttribute('data-review-answer') as 'again' | 'hard' | 'good' | 'easy' | null;
            if (rating) void submitReviewAnswer(rating);
        });
    });

    document.getElementById('review-mark-known')?.addEventListener('click', () => {
        void mutateReviewCard('/api/card/known', 'Word marked known.');
    });
    document.getElementById('review-mark-ignored')?.addEventListener('click', () => {
        void mutateReviewCard('/api/card/ignore', 'Word ignored.');
    });
    document.getElementById('review-flag')?.addEventListener('click', () => {
        void flagReviewCard();
    });
    document.getElementById('review-skip')?.addEventListener('click', () => {
        if (!isAnswerSaving()) void loadNextReviewCard(true);
    });
}

// flagReviewCard submits flag-only parser feedback from the review card back -
// the "None of these looks right" escape (USER_FLOWS §9.4). It is parser
// feedback ("the analysis looks wrong"), never a study/known action. The
// feedback endpoint creates a lazy parse_session from the inline source_text
// (the card's example or surface) so admin triage keeps context.
async function flagReviewCard(): Promise<void> {
    const card = state.currentReviewCard;
    if (!card || isStrayReviewClick()) return;
    const surface = card.back.surface || card.back.lemma;
    const lang = card.back.lang || state.activeLanguage;
    const context = card.back.examples?.[0]?.text || card.front.text || surface;
    try {
        const resp = await fetchWithDeadline('/api/parse/feedback', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            credentials: 'same-origin',
            body: JSON.stringify({
                lang,
                parser: 'custom',
                surface,
                occurrence: 0,
                original_lemma: card.back.lemma,
                original_pos: card.back.pos || '',
                flag_only: true,
                source_text: context,
                total_tokens: 0,
                unique_lemma_count: 0,
            }),
        });
        if (resp.ok) {
            showToast('Thanks - flagged for review.', 'success');
        } else {
            showToast("Couldn't flag this card - please try again later.", 'error');
        }
    } catch {
        showToast("Couldn't flag this card - check your connection and try again.", 'error');
    }
}

function initResultsSaveForm(): void {
    const toggleBtn = document.getElementById('results-save-toggle');
    const form = document.getElementById('results-save-form');
    const cancelBtn = document.getElementById('results-save-cancel');
    const htmlForm = form as HTMLFormElement | null;
    const submit = document.getElementById('results-save-submit') as HTMLButtonElement | null;
    const label = submit?.textContent || '';
    htmlForm?.addEventListener('reset', () => {
        if (submit) { submit.disabled = false; submit.textContent = label; }
    });
    toggleBtn?.addEventListener('click', () => {
        form?.classList.toggle('hidden');
        const input = document.getElementById('results-deck-title') as HTMLInputElement | null;
        const publicCheckbox = document.getElementById('results-deck-public') as HTMLInputElement | null;
        if (form && !form.classList.contains('hidden')) {
            input?.focus();
            if (publicCheckbox) publicCheckbox.checked = false;
        }
    });
    cancelBtn?.addEventListener('click', () => {
        form?.classList.add('hidden');
    });
    htmlForm?.addEventListener('submit', async (e) => {
        e.preventDefault();
        await saveCurrentResultsAsDeck();
    });
}

function initAdminFeedbackPage(): void {
    const filter = document.getElementById('admin-feedback-status') as HTMLSelectElement | null;
    filter?.addEventListener('change', async () => {
        state.adminFeedbackStatus = filter.value;
        await loadAdminFeedback();
    });

    const flagFilter = document.getElementById('admin-feedback-flag-only') as HTMLSelectElement | null;
    flagFilter?.addEventListener('change', async () => {
        state.adminFeedbackFlagOnly = flagFilter.value as '' | 'true' | 'false';
        await loadAdminFeedback();
    });

    document.getElementById('admin-feedback-list')?.addEventListener('click', (e) => {
        const target = e.target as HTMLElement | null;
        if (!target) return;
        const action = target.getAttribute('data-feedback-action') as AdminFeedbackAction | null;
        const id = Number(target.getAttribute('data-feedback-id') || 0);
        if (action && id > 0) void reviewAdminFeedback(id, action);
    });

    const issuesFilter = document.getElementById('admin-issues-status') as HTMLSelectElement | null;
    issuesFilter?.addEventListener('change', async () => {
        state.adminIssuesStatus = issuesFilter.value;
        await loadAdminIssues();
    });

    document.getElementById('admin-issues-list')?.addEventListener('click', (e) => {
        const target = e.target as HTMLElement | null;
        if (!target) return;
        const action = target.getAttribute('data-issue-action') as 'triage' | 'quarantine' | 'restore' | null;
        const id = Number(target.getAttribute('data-issue-id') || 0);
        if (action && id > 0) void actOnAdminIssue(id, action);
    });
}

// Portal-style tooltip - pseudo-element ::after tooltips get clipped by
// ancestor overflow (e.g. .word-table { overflow: hidden }), so we render a
// single body-level element that's positioned via getBoundingClientRect and
// can escape any ancestor stacking/clipping context.

let portalTip: HTMLElement | null = null;

function ensurePortalTip(): HTMLElement {
    if (portalTip) return portalTip;
    portalTip = document.createElement('div');
    portalTip.className = 'portal-tooltip';
    portalTip.setAttribute('role', 'tooltip');
    document.body.appendChild(portalTip);
    return portalTip;
}

// Single-line plain `data-tooltip` and multi-line `data-tooltip-snippet` both
// route through this. Snippet wins when both are present.
const TOOLTIP_SELECTOR = '[data-tooltip],[data-tooltip-snippet]';

function showPortalTooltip(target: HTMLElement): void {
    const snippet = target.getAttribute('data-tooltip-snippet');
    const el = ensurePortalTip();
    const rect = target.getBoundingClientRect();
    if (snippet) {
        el.classList.add('rich');
        // textContent + CSS white-space: pre-line preserves the \n separator
        // without us hand-rolling HTML sanitization.
        el.textContent = snippet;
        // Left-aligned: tooltip's left edge sits at the trigger's left edge.
        el.style.left = `${rect.left}px`;
    } else {
        const text = target.getAttribute('data-tooltip');
        if (!text) return;
        el.classList.remove('rich');
        el.textContent = text;
        // Plain variant: horizontally centered over the trigger.
        el.style.left = `${rect.left + rect.width / 2}px`;
    }
    el.style.top = `${rect.top - 6}px`;
    el.classList.add('visible');
}

function hidePortalTooltip(): void {
    if (portalTip) portalTip.classList.remove('visible');
}

function initPortalTooltips(): void {
    // mouseover: show on trigger, hide on anything else. The "hide on
    // non-trigger" branch matters when the table re-renders (sort change or
    // lemma-state click): the trigger element is removed from the DOM
    // without firing mouseout, so without this hide() the tooltip stays
    // stuck. Combined with the explicit hidePortalTooltip() call from
    // renderResultsTable for the no-mouse-move case.
    document.addEventListener('mouseover', (e) => {
        const t = (e.target as HTMLElement | null)?.closest<HTMLElement>(TOOLTIP_SELECTOR);
        if (t) showPortalTooltip(t);
        else hidePortalTooltip();
    });
    document.addEventListener('mouseout', (e) => {
        const t = (e.target as HTMLElement | null)?.closest<HTMLElement>(TOOLTIP_SELECTOR);
        if (t) hidePortalTooltip();
    });
    document.addEventListener('focusin', (e) => {
        const t = (e.target as HTMLElement | null)?.closest<HTMLElement>(TOOLTIP_SELECTOR);
        if (t) showPortalTooltip(t);
    });
    document.addEventListener('focusout', (e) => {
        const t = (e.target as HTMLElement | null)?.closest<HTMLElement>(TOOLTIP_SELECTOR);
        if (t) hidePortalTooltip();
    });
    window.addEventListener('scroll', hidePortalTooltip, true);
}

// ── Test surface ───────────────────────────────────────────────────────────
//
// Pure helpers exposed on `window.__finestTest` so the Playwright spec can
// exercise them via `page.evaluate()` without standing up a full e2e flow.
// Adds a tiny constant to the bundle; not used by the app itself.
(window as unknown as { __finestTest: Record<string, unknown> }).__finestTest = {
    buildAnkiDeckTree,
    deckMatchesFilter,
    pickBestField,
    defaultAnkiFilter,
    parseFileWords,
    loadAnkiPrefs,
    saveAnkiPrefs,
    ankiPrefsKey,
    cleanAnkiSurfaceForm,
};

// ── Init ───────────────────────────────────────────────────────────────────

document.addEventListener('DOMContentLoaded', async () => {
    initTheme();
    initWebFonts();
    initMobileNav();
    initSigninForm();
    initLandingForm();
    initInspectForm();
    initWorkbenchForm();
    initAnonResultsChrome();
    initResultsExport();
    preventStrayFileDrops();
    initCorrectionModal();
    initDecksPage();
    initKnownWordsPanel();
    initHistoryPage();
    initLanguagesPage();
    initNavLanguageSelector();
    initVocabFileImport();
    initVocabAnkiImport();
    initReviewPage();
    initResultsSaveForm();
    initResultsTabs();
    initAdminFeedbackPage();
    initPortalTooltips();

    initThemePicker();

    document.getElementById('nav-signout')       ?.addEventListener('click', handleSignout);
    document.getElementById('nav-mobile-signout')?.addEventListener('click', handleSignout);
    document.getElementById('account-delete')    ?.addEventListener('click', handleDeleteAccount);

    // The route is still the form's while a text is shown on the reading page.
    document.getElementById('reading-back')?.addEventListener('click', renderRoute);

    document.getElementById('results-back')?.addEventListener('click', () => {
        if (state.currentContext === 'deck') {
            navigate('/decks');
            return;
        }
        if (state.currentContext === 'landing') {
            navigate('/');
            return;
        }
        navigate(state.currentContext === 'workbench' ? '/admin/workbench' : '/inspect');
    });

    document.querySelectorAll<HTMLButtonElement>('.sort-btn').forEach(btn => {
        btn.addEventListener('click', () => {
            if (!state.currentResults) return;
            const key = btn.dataset.sort as SortKey | undefined;
            if (!key) return;
            state.currentSort = state.currentSort.key === key
                ? { key, dir: state.currentSort.dir === 'asc' ? 'desc' : 'asc' }
                : { key, dir: key === 'tokens' ? 'desc' : 'asc' };
            renderResultsTable(state.currentResults);
        });
    });

    document.querySelectorAll<HTMLButtonElement>('.pos-filter-chip').forEach(btn => {
        btn.addEventListener('click', () => {
            if (!state.currentResults) return;
            const filter = btn.dataset.filter as POSFilter | undefined;
            if (!filter) return;
            state.currentPOSFilter = filter;
            renderResultsTable(state.currentResults);
        });
    });

    updateSortButtons();
    updatePOSFilterButtons();

    // Route once we know who the user is. The counts are asked for at the same
    // moment, so they come no later than if the page had waited for them.
    const session = fetchMe(false, true);
    void refreshDashboardSoon();
    await session;
    startRouting();
});
