package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// QuarantineThreshold is the number of distinct reporters against one issue at
// which the admin queue shows a threshold_candidate badge. It is a display-only
// signal for alpha: reaching it never auto-quarantines (Decision 25, "trusted
// thresholds are traceability-only"). Admin confirmation is always required.
const QuarantineThreshold = 3

// Alpha triage classes. Exactly one must be set before an issue can be
// quarantined or marked fixed (docs/PARSER_FEEDBACK_LOOP.md "Alpha admin
// classification").
const (
	AlphaClassParserIssue    = "parser_issue"
	AlphaClassBadCardContent = "bad_card_content"
	AlphaClassSourceIssue    = "source_extraction_issue"
	AlphaClassNotSure        = "not_sure"
)

// Correction-issue lifecycle statuses.
const (
	IssueStatusOpen        = "open"
	IssueStatusQuarantined = "quarantined"
	IssueStatusFixed       = "fixed"
	IssueStatusReopened    = "reopened"
)

// ErrIssueNeedsClass is returned when an admin tries to quarantine or fix an
// issue that has not been triaged into a simple alpha class yet.
var ErrIssueNeedsClass = errors.New("issue must be triaged with an alpha class before quarantine or fix")

// ErrQuarantineReasonRequired is returned when a "Quarantine now" action omits
// the required reason.
var ErrQuarantineReasonRequired = errors.New("quarantine requires a reason")

// ErrIssueChangedConcurrently is returned when another admin changed the
// issue's status between this request reading it and writing the new one. The
// caller should re-read and decide again rather than retrying blindly.
var ErrIssueChangedConcurrently = errors.New("correction issue was changed by someone else; reload and try again")

// IsValidAlphaClass reports whether c is one of the four alpha triage classes.
func IsValidAlphaClass(c string) bool {
	switch c {
	case AlphaClassParserIssue, AlphaClassBadCardContent, AlphaClassSourceIssue, AlphaClassNotSure:
		return true
	default:
		return false
	}
}

// CorrectionIssue is one row of the global correction-issue ledger.
type CorrectionIssue struct {
	ID                    int64      `json:"id"`
	Lang                  string     `json:"lang"`
	Parser                string     `json:"parser"`
	NormSurface           string     `json:"norm_surface"`
	Lemma                 string     `json:"lemma"`
	POS                   string     `json:"pos"`
	Status                string     `json:"status"`
	AlphaClass            string     `json:"alpha_class,omitempty"`
	ReportCount           int        `json:"report_count"`
	DistinctReporterCount int        `json:"distinct_reporter_count"`
	FirstReportedAt       *time.Time `json:"first_reported_at,omitempty"`
	LastReportedAt        *time.Time `json:"last_reported_at,omitempty"`
	QuarantinedAt         *time.Time `json:"quarantined_at,omitempty"`
	QuarantinedBy         *int64     `json:"quarantined_by,omitempty"`
	QuarantineReason      string     `json:"quarantine_reason,omitempty"`
	FixedAt               *time.Time `json:"fixed_at,omitempty"`
	FixedBy               *int64     `json:"fixed_by,omitempty"`
	FixNote               string     `json:"fix_note,omitempty"`
	ReopenedCount         int        `json:"reopened_count"`
	AdminNote             string     `json:"admin_note,omitempty"`
	// ThresholdCandidate is a derived display flag: true when
	// DistinctReporterCount >= QuarantineThreshold and the issue is not already
	// quarantined/fixed. Never used to auto-quarantine.
	ThresholdCandidate bool `json:"threshold_candidate"`
}

// normalizeIssueSurface produces the surface component of the scope
// fingerprint. Matching is case-insensitive on a trimmed surface, mirroring how
// custom_overrides forms are stored (lower-cased). Keeping this deterministic
// and in one place is what lets the suppression queries below reproduce the
// same key.
func normalizeIssueSurface(surface string) string {
	return NormalizeCardSurface(surface)
}

// groupFeedbackIntoIssue finds or creates the correction_issues row matching a
// report's conservative scope fingerprint, bumps its counts, and returns the
// issue id so the caller can link the parse_feedback row.
//
// Scope fingerprint = (lang, parser, norm_surface, lemma, pos). lemma/pos are
// the report's proposed identity when present (a parser-identity claim), else
// empty (a flag-only or surface-only report). A fixed issue that gets a new
// matching report is reopened and its reopened_count bumped, so admins can tell
// a regression from a fresh case.
//
// reportedAt is passed in (rather than read from the row) so the caller can use
// the same timestamp it stamped on the feedback row. The reporter's user id is
// not needed here - distinct_reporter_count is recomputed from the linked
// parse_feedback rows by recountIssue after the row is linked.
func groupFeedbackIntoIssue(tx *sql.Tx, lang, parser, surface, lemma, pos string, reportedAt time.Time) (int64, error) {
	lang = strings.TrimSpace(lang)
	parser = strings.TrimSpace(parser)
	norm := normalizeIssueSurface(surface)
	lemma = strings.TrimSpace(lemma)
	pos = strings.TrimSpace(pos)

	var (
		issueID int64
		status  string
	)
	err := tx.QueryRow(
		`SELECT id, status FROM correction_issues
		  WHERE lang = ? AND parser = ? AND norm_surface = ? AND lemma = ? AND pos = ?`,
		lang, parser, norm, lemma, pos,
	).Scan(&issueID, &status)
	switch {
	case err == sql.ErrNoRows:
		res, err := tx.Exec(
			`INSERT INTO correction_issues
				(lang, parser, norm_surface, lemma, pos, status,
				 report_count, distinct_reporter_count, first_reported_at, last_reported_at)
			 VALUES (?, ?, ?, ?, ?, 'open', 0, 0, ?, ?)`,
			lang, parser, norm, lemma, pos, reportedAt, reportedAt,
		)
		if err != nil {
			return 0, err
		}
		issueID, err = res.LastInsertId()
		if err != nil {
			return 0, err
		}
	case err != nil:
		return 0, err
	default:
		// A new report against a fixed issue is a possible regression: reopen it
		// and bump reopened_count so the admin can tell it apart from a still-
		// open case.
		if status == IssueStatusFixed {
			if _, err := tx.Exec(
				`UPDATE correction_issues
				    SET status = 'reopened', reopened_count = reopened_count + 1
				  WHERE id = ?`,
				issueID,
			); err != nil {
				return 0, err
			}
		}
	}

	// Recompute counts from the linked feedback rows AFTER this report is
	// linked, so counting is authoritative rather than incremental (survives
	// re-links and avoids double-counting on retries). The caller links the row
	// before calling recountIssue; here we only bump last_reported_at.
	if _, err := tx.Exec(
		`UPDATE correction_issues
		    SET last_reported_at = ?,
		        first_reported_at = COALESCE(first_reported_at, ?)
		  WHERE id = ?`,
		reportedAt, reportedAt, issueID,
	); err != nil {
		return 0, err
	}
	return issueID, nil
}

// recountIssue recomputes report_count and distinct_reporter_count from the
// linked parse_feedback rows. Called after a report is linked so the counts are
// derived (not incrementally maintained), which keeps them correct even if a
// feedback row is re-grouped.
func recountIssue(tx *sql.Tx, issueID int64) error {
	_, err := tx.Exec(
		`UPDATE correction_issues
		    SET report_count = (
		            SELECT COUNT(*) FROM parse_feedback WHERE correction_issue_id = ?1
		        ),
		        distinct_reporter_count = (
		            SELECT COUNT(DISTINCT user_id) FROM parse_feedback WHERE correction_issue_id = ?1
		        )
		  WHERE id = ?1`,
		issueID,
	)
	return err
}

// CorrectionIssueFilter narrows the admin issue listing. Empty Status means
// "any status". Lang narrows by language when set.
type CorrectionIssueFilter struct {
	Status string
	Lang   string
}

// ListCorrectionIssues returns the correction-issue ledger for admin triage,
// newest activity first. threshold_candidate is derived per row.
func (d *DB) ListCorrectionIssues(filter CorrectionIssueFilter) ([]CorrectionIssue, error) {
	query := `SELECT id, lang, parser, norm_surface, lemma, pos, status,
		COALESCE(alpha_class, ''), report_count, distinct_reporter_count,
		first_reported_at, last_reported_at,
		quarantined_at, quarantined_by, COALESCE(quarantine_reason, ''),
		fixed_at, fixed_by, COALESCE(fix_note, ''),
		reopened_count, COALESCE(admin_note, '')
		FROM correction_issues`
	conds := []string{}
	args := []any{}
	if filter.Status != "" {
		conds = append(conds, `status = ?`)
		args = append(args, filter.Status)
	}
	if filter.Lang != "" {
		conds = append(conds, `lang = ?`)
		args = append(args, filter.Lang)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	query += ` ORDER BY COALESCE(last_reported_at, first_reported_at) DESC, id DESC`

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	issues := []CorrectionIssue{}
	for rows.Next() {
		item, err := scanCorrectionIssue(rows)
		if err != nil {
			return nil, err
		}
		issues = append(issues, item)
	}
	return issues, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCorrectionIssue(row rowScanner) (CorrectionIssue, error) {
	var item CorrectionIssue
	var (
		alphaClass                       string
		firstAt, lastAt, quarAt, fixedAt sql.NullTime
		quarBy, fixedBy                  sql.NullInt64
	)
	if err := row.Scan(
		&item.ID, &item.Lang, &item.Parser, &item.NormSurface, &item.Lemma, &item.POS, &item.Status,
		&alphaClass, &item.ReportCount, &item.DistinctReporterCount,
		&firstAt, &lastAt,
		&quarAt, &quarBy, &item.QuarantineReason,
		&fixedAt, &fixedBy, &item.FixNote,
		&item.ReopenedCount, &item.AdminNote,
	); err != nil {
		return item, err
	}
	item.AlphaClass = alphaClass
	if firstAt.Valid {
		item.FirstReportedAt = &firstAt.Time
	}
	if lastAt.Valid {
		item.LastReportedAt = &lastAt.Time
	}
	if quarAt.Valid {
		item.QuarantinedAt = &quarAt.Time
	}
	if quarBy.Valid {
		item.QuarantinedBy = &quarBy.Int64
	}
	if fixedAt.Valid {
		item.FixedAt = &fixedAt.Time
	}
	if fixedBy.Valid {
		item.FixedBy = &fixedBy.Int64
	}
	item.ThresholdCandidate = item.DistinctReporterCount >= QuarantineThreshold &&
		item.Status != IssueStatusQuarantined && item.Status != IssueStatusFixed
	return item, nil
}

// CorrectionIssueIDForFeedback returns the correction issue a feedback row was
// grouped into, or (0, false) if it has none. Used by admin tooling and tests
// to walk from a report to its global issue.
func (d *DB) CorrectionIssueIDForFeedback(feedbackID int64) (int64, bool, error) {
	var id sql.NullInt64
	err := d.db.QueryRow(
		`SELECT correction_issue_id FROM parse_feedback WHERE id = ?`, feedbackID,
	).Scan(&id)
	if err != nil {
		return 0, false, err
	}
	return id.Int64, id.Valid, nil
}

// GetCorrectionIssue returns a single issue by id.
func (d *DB) GetCorrectionIssue(issueID int64) (*CorrectionIssue, error) {
	row := d.db.QueryRow(
		`SELECT id, lang, parser, norm_surface, lemma, pos, status,
			COALESCE(alpha_class, ''), report_count, distinct_reporter_count,
			first_reported_at, last_reported_at,
			quarantined_at, quarantined_by, COALESCE(quarantine_reason, ''),
			fixed_at, fixed_by, COALESCE(fix_note, ''),
			reopened_count, COALESCE(admin_note, '')
		 FROM correction_issues WHERE id = ?`,
		issueID,
	)
	item, err := scanCorrectionIssue(row)
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// TriageCorrectionIssue records the admin's simple alpha class and optional
// note. Triage is a prerequisite for quarantine/fix but does not itself change
// circulation.
func (d *DB) TriageCorrectionIssue(issueID int64, alphaClass, adminNote string) error {
	alphaClass = strings.TrimSpace(alphaClass)
	if !IsValidAlphaClass(alphaClass) {
		return fmt.Errorf("invalid alpha class %q", alphaClass)
	}
	res, err := d.db.Exec(
		`UPDATE correction_issues SET alpha_class = ?, admin_note = ? WHERE id = ?`,
		alphaClass, strings.TrimSpace(adminNote), issueID,
	)
	if err != nil {
		return err
	}
	return errIfNoRows(res)
}

// QuarantineCorrectionIssue is the admin-only "Quarantine now" action: it marks
// the issue quarantined so its scoped content is suppressed globally. It
// requires a prior alpha class (ErrIssueNeedsClass) and a non-empty reason
// (ErrQuarantineReasonRequired). Suppression is applied by the review/new-card
// and stats queries filtering on quarantined issues - see
// suppressedCardPredicate / suppressedOccurrencePredicate.
//
// Legal only from open or reopened (CanTransitionIssueStatus). A fixed issue
// that is still broken comes back as "reopened" via a new learner report, which
// is what bumps reopened_count and lets the admin queue tell a regression from
// a fresh case; allowing fixed -> quarantined directly is what used to leave a
// row carrying both fixed_at and quarantined_at with nothing to say which was
// current.
func (d *DB) QuarantineCorrectionIssue(issueID, adminUserID int64, reason string) error {
	return d.TriageAndQuarantineCorrectionIssue(issueID, adminUserID, "", "", reason)
}

// TriageAndQuarantineCorrectionIssue classifies (when alphaClass is non-empty)
// and quarantines in ONE transaction.
//
// The admin UI offers "classify and quarantine" as a single action, and the
// handler used to implement it as two sequential store calls. That was not
// atomic despite a comment claiming it was: a failure between them left the
// issue classified but still in circulation, which looks identical in the queue
// to an issue an admin triaged and deliberately left live. Passing an empty
// alphaClass quarantines an already-triaged issue.
func (d *DB) TriageAndQuarantineCorrectionIssue(issueID, adminUserID int64, alphaClass, adminNote, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ErrQuarantineReasonRequired
	}
	alphaClass = strings.TrimSpace(alphaClass)
	if alphaClass != "" && !IsValidAlphaClass(alphaClass) {
		return fmt.Errorf("invalid alpha class %q", alphaClass)
	}

	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	status, currentClass, err := lockIssueState(tx, issueID)
	if err != nil {
		return err
	}
	if alphaClass != "" {
		if _, err := tx.Exec(
			`UPDATE correction_issues SET alpha_class = ?, admin_note = ? WHERE id = ?`,
			alphaClass, strings.TrimSpace(adminNote), issueID,
		); err != nil {
			return err
		}
		currentClass = alphaClass
	}
	if currentClass == "" {
		return ErrIssueNeedsClass
	}
	if err := ValidateIssueTransition(status, IssueStatusQuarantined); err != nil {
		return err
	}

	// Compare-and-swap on status: if another admin moved the issue between the
	// read above and this write, the UPDATE matches no row and we report a
	// conflict rather than clobbering their decision.
	//
	// fixed_at / fixed_by / fix_note are cleared because they describe a fix
	// that this quarantine contradicts. Leaving them is what made a row claim
	// it was both fixed and quarantined.
	res, err := tx.Exec(
		`UPDATE correction_issues
		    SET status = 'quarantined',
		        quarantined_at = CURRENT_TIMESTAMP,
		        quarantined_by = ?,
		        quarantine_reason = ?,
		        fixed_at = NULL,
		        fixed_by = NULL,
		        fix_note = NULL
		  WHERE id = ? AND status = ?`,
		adminUserID, reason, issueID, status,
	)
	if err != nil {
		return err
	}
	if err := errIfNoRows(res); err != nil {
		return ErrIssueChangedConcurrently
	}
	return tx.Commit()
}

// RestoreCorrectionIssue marks an issue fixed, returning its scoped content to
// circulation. Because suppression is a live query filter (no card or scheduler
// rows are deleted at quarantine time), restoring is a pure status flip: the
// original card_state scheduler state is untouched throughout, so a restored
// card resumes with its existing due date and history.
//
// Legal from open, quarantined or reopened. open -> fixed is a real case (an
// issue triaged as source_extraction_issue and fixed upstream never needed
// suppression), which is why quarantined_at stays NULL for those rows rather
// than being back-filled: "was this ever suppressed?" has to stay answerable.
func (d *DB) RestoreCorrectionIssue(issueID, adminUserID int64, fixNote string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	status, alphaClass, err := lockIssueState(tx, issueID)
	if err != nil {
		return err
	}
	if alphaClass == "" {
		return ErrIssueNeedsClass
	}
	if err := ValidateIssueTransition(status, IssueStatusFixed); err != nil {
		return err
	}
	res, err := tx.Exec(
		`UPDATE correction_issues
		    SET status = 'fixed',
		        fixed_at = CURRENT_TIMESTAMP,
		        fixed_by = ?,
		        fix_note = ?
		  WHERE id = ? AND status = ?`,
		adminUserID, strings.TrimSpace(fixNote), issueID, status,
	)
	if err != nil {
		return err
	}
	if err := errIfNoRows(res); err != nil {
		return ErrIssueChangedConcurrently
	}
	return tx.Commit()
}

// lockIssueState reads the issue's current status and alpha class inside a
// transaction, returning sql.ErrNoRows when the issue does not exist. Callers
// pair it with a status-guarded UPDATE so the read is advisory, not a lock.
func lockIssueState(tx *sql.Tx, issueID int64) (status, alphaClass string, err error) {
	var class sql.NullString
	err = tx.QueryRow(
		`SELECT status, alpha_class FROM correction_issues WHERE id = ?`,
		issueID,
	).Scan(&status, &class)
	if err != nil {
		return "", "", err
	}
	return status, strings.TrimSpace(class.String), nil
}

func errIfNoRows(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// --- Suppression predicates -------------------------------------------------
//
// Quarantine suppresses matching learner-facing content globally. Two match
// modes, deterministic and documented here because several queries embed them:
//
//   - Card scope: an issue with a concrete (lemma, pos) suppresses the review
//     card and occurrences of that (lang, lemma, pos). This is the parser-
//     identity scope - the analysis said "kissa/NOUN" and that identity is bad.
//     Because review cards are now surface-form-in-context, one (lemma, pos)
//     issue suppresses every surface card sharing that sense.
//   - Surface scope: an issue with empty lemma/pos (flag-only / surface-only)
//     suppresses occurrences of that (lang, normalized surface). Review cards
//     now carry surface_norm, so a surface-only issue also suppresses cards
//     whose surface matches - regardless of their sense - matching the
//     occurrence-scope semantics.
//
// Only status = 'quarantined' issues suppress. open/fixed/reopened do not.

// A surface quarantine can check every token in a book. For printable ASCII
// with no whitespace SQLite lower() is equivalent and avoids a Go callback per
// token. Route all spaces, control characters and non-ASCII through Go.
func issueSurfaceExpr(column string) string {
	return `CASE WHEN ` + column + ` GLOB '*[^!-~]*' THEN normalize_surface(` + column + `) ELSE lower(` + column + `) END`
}

// suppressedCardPredicate returns a SQL boolean expression (for a WHERE/CASE
// clause) that is TRUE when the card aliased as cardAlias is suppressed by a
// quarantined issue. It matches either the (lang, lemma, pos) sense scope for
// issues carrying a concrete lemma/pos, or the (lang, normalized surface) scope
// for surface-only issues. Normalize at lookup too: pre-upgrade cards whose
// canonical key was already occupied retain their old keys and history.
//
// The quarantined issues are read once per statement, not once per card: callers
// test every card a learner has. CASE keeps each test an indexed lookup in that
// list (in a bare NOT/OR SQLite scans the whole list to tell false from NULL),
// and its first branch skips the lookups while nothing is quarantined.
func suppressedCardPredicate(cardAlias string) string {
	return `(CASE
		WHEN NOT EXISTS (SELECT 1 FROM correction_issues WHERE status = 'quarantined') THEN 0
		WHEN (` + cardAlias + `.lang, ` + cardAlias + `.lemma, ` + cardAlias + `.pos) IN (
			SELECT lang, lemma, pos FROM correction_issues
			 WHERE status = 'quarantined' AND lemma <> '' AND pos <> '') THEN 1
		WHEN (` + cardAlias + `.lang, ` + issueSurfaceExpr(cardAlias+".surface_norm") + `) IN (
			SELECT lang, norm_surface FROM correction_issues
			 WHERE status = 'quarantined' AND lemma = '' AND pos = '') THEN 1
		ELSE 0
	END)`
}

// suppressedOccurrencePredicate returns a SQL boolean expression that is TRUE
// when the occurrence aliased as occAlias is suppressed by a quarantined issue.
// It matches either the (lang, lemma, pos) card scope or the (lang, normalized
// surface) surface scope. deckLang is a SQL expression yielding the occurrence's
// language (occurrence has no lang column; callers pass the deck's lang).
//
// The quarantined issues are read once per statement, not once per occurrence:
// callers test every row of a deck. CASE keeps SQLite on the indexed lookup
// (inside a bare NOT/OR it scans the whole list to tell false from NULL).
func suppressedOccurrencePredicate(occAlias, deckLang string) string {
	return `(CASE
		WHEN NOT EXISTS (SELECT 1 FROM correction_issues WHERE status = 'quarantined') THEN 0
		WHEN (` + deckLang + `, ` + occAlias + `.lemma, ` + occAlias + `.pos) IN (
			SELECT lang, lemma, pos FROM correction_issues
			 WHERE status = 'quarantined' AND lemma <> '' AND pos <> '') THEN 1
		WHEN (` + deckLang + `, ` + issueSurfaceExpr(occAlias+".surface") + `) IN (
			SELECT lang, norm_surface FROM correction_issues
			 WHERE status = 'quarantined' AND lemma = '' AND pos = '') THEN 1
		ELSE 0
	END)`
}

// QuarantinedSenseFilter is a deterministic predicate loaded once from all
// quarantined correction_issues in a language, then reused to drop suppressed
// candidates from an in-memory list (e.g. the ambiguity candidate set). It is
// the Go-side analogue of suppressedCardPredicate / suppressedOccurrencePredicate:
// a quarantined issue with a concrete (lemma, pos) suppresses that sense; a
// surface-only (flag-only) quarantined issue suppresses every sense of that
// normalized surface.
//
// Reason it is a loaded snapshot rather than per-candidate SQL: the ambiguity
// path resolves candidates for a batch of surfaces at once and only needs the
// (usually tiny) set of quarantined issues for the language. One query keeps it
// off the hot per-surface path.
type QuarantinedSenseFilter struct {
	// senseScoped is the set of quarantined (lemma, pos) senses.
	senseScoped map[LemmaKey]struct{}
	// surfaceScoped is the set of quarantined normalized surfaces (issues with
	// empty lemma/pos), which suppress every sense of that surface.
	surfaceScoped map[string]struct{}
}

// LoadQuarantinedSenseFilter reads the quarantined correction issues for a
// language into a reusable filter. The returned filter is always non-nil (an
// empty filter suppresses nothing), so callers never need a nil check.
func (d *DB) LoadQuarantinedSenseFilter(lang string) (*QuarantinedSenseFilter, error) {
	f := &QuarantinedSenseFilter{
		senseScoped:   map[LemmaKey]struct{}{},
		surfaceScoped: map[string]struct{}{},
	}
	rows, err := d.db.Query(
		`SELECT norm_surface, lemma, pos FROM correction_issues
		  WHERE status = ? AND lang = ?`,
		IssueStatusQuarantined, lang,
	)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	for rows.Next() {
		var normSurface, lemma, pos string
		if err := rows.Scan(&normSurface, &lemma, &pos); err != nil {
			return f, err
		}
		if lemma != "" && pos != "" {
			f.senseScoped[LemmaKey{Lemma: lemma, POS: pos}] = struct{}{}
		} else {
			f.surfaceScoped[normSurface] = struct{}{}
		}
	}
	return f, rows.Err()
}

// Suppresses reports whether the (surface, lemma, pos) candidate is quarantined
// under either the sense scope or the surface scope. surface is normalized here
// with the same rule the issue table stores.
func (f *QuarantinedSenseFilter) Suppresses(surface, lemma, pos string) bool {
	if f == nil {
		return false
	}
	if _, ok := f.senseScoped[LemmaKey{Lemma: lemma, POS: pos}]; ok {
		return true
	}
	if _, ok := f.surfaceScoped[normalizeIssueSurface(surface)]; ok {
		return true
	}
	return false
}
