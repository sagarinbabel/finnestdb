package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// surface is display evidence. Legacy imports lost the spelling, so they use an
// empty display and can match only the normalized dictionary spelling.
const knownTableDDL = `CREATE TABLE IF NOT EXISTS user_known_lemmas (
    user_id INTEGER NOT NULL,
    lang TEXT NOT NULL DEFAULT '',
    lemma TEXT NOT NULL,
    pos TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'anki')),
    surface TEXT NOT NULL DEFAULT '',
    surface_norm TEXT NOT NULL,
    pending INTEGER NOT NULL DEFAULT 0 CHECK (pending IN (0, 1)),
    PRIMARY KEY (user_id, lang, surface_norm, lemma, pos),
    FOREIGN KEY(user_id) REFERENCES users(id)
);`

func (d *DB) ensureKnownSurfaces() error {
	current, err := d.tableHasColumn("user_known_lemmas", "surface_norm")
	if err != nil || current {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The old deck writer skipped every inflection of a known lemma. Restore
	// just those now-studyable cards, leaving old IDs and FSRS rows untouched.
	if _, err := tx.Exec(`ALTER TABLE user_known_lemmas RENAME TO legacy_known;
        ` + knownTableDDL + `
        INSERT INTO user_known_lemmas(user_id, lang, lemma, pos, source, surface_norm)
        SELECT user_id, lang, lemma, pos, source, normalize_surface(lemma) FROM legacy_known;
        WITH studied AS (
            SELECT user_id, id AS deck_id, lang FROM decks
            UNION SELECT s.user_id, d.id, d.lang FROM user_deck_subscriptions s JOIN decks d ON d.id = s.deck_id
        )
        INSERT OR IGNORE INTO cards(user_id, lang, surface_norm, lemma, pos)
        SELECT d.user_id, d.lang, ` + occurrenceSurfaceNormExpr("o") + `, o.lemma, o.pos
          FROM studied d
          JOIN legacy_known k ON k.user_id=d.user_id AND k.lang=d.lang
          JOIN occurrence o ON o.deck_id=d.deck_id AND o.lemma=k.lemma AND o.pos=k.pos
         WHERE o.lemma<>'' AND o.pos<>'' AND ` + occurrenceSurfaceNormExpr("o") + ` <> normalize_surface(o.lemma)
           AND NOT EXISTS (SELECT 1 FROM user_ignored_lemmas i WHERE i.user_id=d.user_id AND i.lang=d.lang AND i.lemma=o.lemma AND i.pos=o.pos);
        DROP TABLE legacy_known;`); err != nil {
		return err
	}
	return tx.Commit()
}

// Resolve outside the write transaction. Keep the submitted spelling for
// display, but use the card key for dictionary lookup too. Otherwise all-caps
// imports can hide a common-noun reading and falsely confirm a homograph.
func (d *DB) resolveKnownWords(lang string, words []string) ([]KnownLemma, []string, error) {
	unique := make([]string, 0, len(words))
	spelling := make(map[string]string, len(words))
	for _, word := range words {
		n := NormalizeCardSurface(word)
		if n != "" && spelling[n] == "" {
			spelling[n] = strings.TrimSpace(word)
			unique = append(unique, n)
		}
	}
	resolved := d.BatchLookupForms(unique, lang, ParserCustom)
	candidates, err := d.SurfaceCandidates(unique, lang)
	if err != nil {
		return nil, nil, err
	}
	filter, err := d.LoadQuarantinedSenseFilter(lang)
	if err != nil {
		return nil, nil, err
	}
	if err := d.RequestErr(); err != nil {
		return nil, nil, err
	}
	entries := make([]KnownLemma, 0, len(resolved))
	unresolved := []string{}
	for _, n := range unique {
		r := resolved[n]
		if r.Lemma == "" || r.POS == "" || filter.Suppresses(n, r.Lemma, r.POS) {
			unresolved = append(unresolved, spelling[n])
			continue
		}
		entries = append(entries, KnownLemma{Lang: lang, Surface: spelling[n], Lemma: r.Lemma, POS: r.POS, Pending: len(candidates[n]) > 1})
	}
	return entries, unresolved, nil
}

// Anki cannot take ownership of manual evidence. An explicit confirmation
// supersedes a pending import even when the learner chose another sense.
func confirmKnown(tx *sql.Tx, userID int64, w KnownLemma, source string) error {
	n := NormalizeCardSurface(w.Surface)
	if n == "" {
		n = NormalizeCardSurface(w.Lemma)
	}
	if _, err := tx.Exec(`DELETE FROM user_known_lemmas WHERE user_id=? AND lang=? AND surface_norm=? AND pending=1`, userID, w.Lang, n); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO user_known_lemmas(user_id,lang,surface_norm,lemma,pos,source,surface)
        VALUES(?,?,?,?,?,?,?)
        ON CONFLICT(user_id,lang,surface_norm,lemma,pos) DO UPDATE SET
          source=excluded.source, surface=excluded.surface
        WHERE excluded.source='manual'`, userID, w.Lang, n, w.Lemma, w.POS, source, strings.TrimSpace(w.Surface)); err != nil {
		return err
	}
	result, err := tx.Exec(`DELETE FROM user_ignored_lemmas WHERE user_id=? AND lang=? AND lemma=? AND pos=?`, userID, w.Lang, w.Lemma, w.POS)
	if err != nil {
		return err
	}
	if removed, _ := result.RowsAffected(); removed > 0 {
		return restoreStudyCards(tx, userID, w.Lang, w.Lemma, w.POS, "")
	}
	return nil
}

// An import supplies a spelling, never a choice between meanings. A repeat
// import must not undo the learner's choice or silently resolve a pending row.
func importKnown(tx *sql.Tx, userID int64, w KnownLemma, source string) (KnownLemma, error) {
	n := NormalizeCardSurface(w.Surface)
	var prev KnownLemma
	prev.Lang = w.Lang
	err := tx.QueryRow(`SELECT surface,lemma,pos,pending FROM user_known_lemmas
        WHERE user_id=? AND lang=? AND surface_norm=?
        ORDER BY pending,lemma,pos LIMIT 1`, userID, w.Lang, n).Scan(&prev.Surface, &prev.Lemma, &prev.POS, &prev.Pending)
	if err != nil && err != sql.ErrNoRows {
		return w, err
	}
	if err == nil && (w.Pending || prev.Pending) {
		if source == SourceManual {
			_, err = tx.Exec(`UPDATE user_known_lemmas SET source='manual'
              WHERE user_id=? AND lang=? AND surface_norm=? AND lemma=? AND pos=?`, userID, w.Lang, n, prev.Lemma, prev.POS)
		}
		return prev, err
	}
	if w.Pending {
		_, err = tx.Exec(`INSERT INTO user_known_lemmas(user_id,lang,surface_norm,lemma,pos,source,surface,pending)
            VALUES(?,?,?,?,?,?,?,1)`, userID, w.Lang, n, w.Lemma, w.POS, source, w.Surface)
		return w, err
	}
	return w, confirmKnown(tx, userID, w, source)
}

func (d *DB) ImportKnownWords(userID int64, lang string, words []string, source string) ([]KnownLemma, []string, error) {
	if source == "" {
		source = SourceManual
	}
	if !IsValidKnownWordSource(source) {
		return nil, nil, fmt.Errorf("%w: known-word source %q", ErrInvalidState, source)
	}
	entries, unresolved, err := d.resolveKnownWords(lang, words)
	if err != nil {
		return nil, nil, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	for i, w := range entries {
		entries[i], err = importKnown(tx, userID, w, source)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return entries, unresolved, nil
}

// ReplaceKnownWords diffs submitted spellings. Only an explicit "all" sync
// may delete manual rows. A retained spelling keeps its original sense(s),
// including pending imports, even after dictionary changes.
func (d *DB) ReplaceKnownWords(userID int64, lang string, words []string, scope string) ([]KnownLemma, []KnownLemma, []string, error) {
	if scope == "" {
		scope = SourceAnki
	}
	if scope != "all" && scope != SourceAnki {
		return nil, nil, nil, fmt.Errorf("invalid scope %q", scope)
	}
	entries, unresolved, err := d.resolveKnownWords(lang, words)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(words) > 0 && len(entries) == 0 {
		return nil, nil, unresolved, ErrKnownWordsReplaceNoResolvedWords
	}
	target := make(map[string]bool, len(words))
	for _, word := range words {
		target[NormalizeCardSurface(word)] = true
	}
	tx, err := d.db.Begin()
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT surface_norm,surface,lemma,pos,pending,source FROM user_known_lemmas WHERE user_id=? AND lang=?`, userID, lang)
	if err != nil {
		return nil, nil, nil, err
	}
	existing := map[string]bool{}
	removed := []KnownLemma{}
	for rows.Next() {
		w := KnownLemma{Lang: lang}
		var norm, source string
		if err := rows.Scan(&norm, &w.Surface, &w.Lemma, &w.POS, &w.Pending, &source); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		existing[norm] = true
		if !target[norm] && (scope == "all" || source == SourceAnki) {
			removed = append(removed, w)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	for _, w := range removed {
		if err := deleteKnown(tx, userID, w); err != nil {
			return nil, nil, nil, err
		}
	}
	added := []KnownLemma{}
	for _, w := range entries {
		if existing[NormalizeCardSurface(w.Surface)] {
			continue
		}
		if _, err := importKnown(tx, userID, w, SourceAnki); err != nil {
			return nil, nil, nil, err
		}
		added = append(added, w)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, nil, err
	}
	return added, removed, unresolved, nil
}

func (d *DB) ListKnownWords(userID int64, lang string) ([]KnownLemma, error) {
	rows, err := d.db.Query(`SELECT lemma,pos,lang,surface,pending FROM user_known_lemmas
        WHERE user_id=? AND lang=? ORDER BY surface_norm,lemma,pos`, userID, lang)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var words []KnownLemma
	for rows.Next() {
		var w KnownLemma
		if err := rows.Scan(&w.Lemma, &w.POS, &w.Lang, &w.Surface, &w.Pending); err != nil {
			return nil, err
		}
		words = append(words, w)
	}
	return words, rows.Err()
}

func (d *DB) BatchSurfaceStates(userID int64, lang string, keys []SurfaceKey) (map[SurfaceKey]string, error) {
	result := make(map[SurfaceKey]string, len(keys))
	if len(keys) == 0 {
		return result, nil
	}
	stmt, err := d.db.Prepare(`SELECT
        EXISTS(SELECT 1 FROM user_known_lemmas WHERE user_id=?1 AND lang=?2 AND lemma=?3 AND pos=?4 AND surface_norm=?5 AND pending=0),
        EXISTS(SELECT 1 FROM user_ignored_lemmas WHERE user_id=?1 AND lang=?2 AND lemma=?3 AND pos=?4)`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	seen := make(map[SurfaceKey]bool, len(keys))
	for _, k := range keys {
		if k.Lemma == "" || k.POS == "" || seen[k] {
			continue
		}
		seen[k] = true
		n := NormalizeCardSurface(k.Surface)
		if n == "" {
			n = NormalizeCardSurface(k.Lemma)
		}
		var known, ignored bool
		if err := stmt.QueryRow(userID, lang, k.Lemma, k.POS, n).Scan(&known, &ignored); err != nil {
			return nil, err
		}
		switch {
		case known:
			result[k] = "known"
		case ignored:
			result[k] = "ignored"
		}
	}
	return result, nil
}

// Compatibility callers asking only about a lemma ask about its dictionary
// spelling. They never gain knowledge of any other inflection.
func (d *DB) BatchLemmaStates(userID int64, lang string, lemmas []LemmaKey) (map[LemmaKey]string, error) {
	keys := make([]SurfaceKey, len(lemmas))
	for i, k := range lemmas {
		keys[i] = SurfaceKey{Surface: k.Lemma, Lemma: k.Lemma, POS: k.POS}
	}
	states, err := d.BatchSurfaceStates(userID, lang, keys)
	if err != nil {
		return nil, err
	}
	result := make(map[LemmaKey]string, len(states))
	for k, state := range states {
		result[LemmaKey{Lemma: k.Lemma, POS: k.POS}] = state
	}
	return result, nil
}

func (d *DB) MarkLemmaKnown(userID int64, lang, lemma, pos string) error {
	return d.MarkSurfaceKnown(userID, lang, lemma, lemma, pos)
}

func (d *DB) MarkSurfaceKnown(userID int64, lang, surface, lemma, pos string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := confirmKnown(tx, userID, KnownLemma{Lang: lang, Surface: surface, Lemma: lemma, POS: pos}, SourceManual); err != nil {
		return err
	}
	return tx.Commit()
}

// A card skipped while a form was known (or the sense ignored) becomes
// reachable again only in owned or subscribed decks. Existing schedules stay
// intact. Only an explicit clear may request a card outside those decks.
func restoreStudyCards(tx *sql.Tx, userID int64, lang, lemma, pos, fallback string) error {
	rows, err := tx.Query(clearLemmaStateSurfacesSQL, userID, userID, lang, lemma, pos)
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
	if len(surfaces) == 0 && fallback != "" {
		surfaces = []string{NormalizeCardSurface(fallback)}
	}
	for _, s := range surfaces {
		listed, err := isKnownOrIgnored(tx, userID, lang, s, lemma, pos)
		if err != nil {
			return err
		}
		if listed {
			continue
		}
		if _, err := ensureCard(tx, userID, lang, s, lemma, pos); err != nil {
			return err
		}
	}
	return nil
}

func deleteKnown(tx *sql.Tx, userID int64, w KnownLemma) error {
	n := NormalizeCardSurface(w.Surface)
	if n == "" {
		n = NormalizeCardSurface(w.Lemma)
	}
	result, err := tx.Exec(`DELETE FROM user_known_lemmas WHERE user_id=? AND lang=? AND surface_norm=? AND lemma=? AND pos=?`, userID, w.Lang, n, w.Lemma, w.POS)
	if err != nil {
		return err
	}
	if removed, _ := result.RowsAffected(); removed > 0 {
		return restoreStudyCards(tx, userID, w.Lang, w.Lemma, w.POS, "")
	}
	return nil
}

func (d *DB) DeleteKnownWord(userID int64, lang, lemma, pos string) error {
	return d.DeleteKnownSurface(userID, lang, lemma, lemma, pos)
}

func (d *DB) DeleteKnownSurface(userID int64, lang, surface, lemma, pos string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteKnown(tx, userID, KnownLemma{Lang: lang, Surface: surface, Lemma: lemma, POS: pos}); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) DeleteAllKnownWords(userID int64, lang string) (int64, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`DELETE FROM user_known_lemmas WHERE user_id=? AND lang=? RETURNING lemma,pos`, userID, lang)
	if err != nil {
		return 0, err
	}
	var count int64
	affected := map[LemmaKey]bool{}
	for rows.Next() {
		var k LemmaKey
		if err := rows.Scan(&k.Lemma, &k.POS); err != nil {
			rows.Close()
			return 0, err
		}
		affected[k] = true
		count++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for k := range affected {
		if err := restoreStudyCards(tx, userID, lang, k.Lemma, k.POS, ""); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

func (d *DB) ClearLemmaState(userID int64, lang, lemma, pos string) error {
	return d.ClearSurfaceState(userID, lang, lemma, lemma, pos)
}

func (d *DB) ClearSurfaceState(userID int64, lang, surface, lemma, pos string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n := NormalizeCardSurface(surface)
	if n == "" {
		n = NormalizeCardSurface(lemma)
	}
	if _, err := tx.Exec(`DELETE FROM user_known_lemmas WHERE user_id=? AND lang=? AND surface_norm=? AND lemma=? AND pos=?`, userID, lang, n, lemma, pos); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM user_ignored_lemmas WHERE user_id=? AND lang=? AND lemma=? AND pos=?`, userID, lang, lemma, pos); err != nil {
		return err
	}
	if err := restoreStudyCards(tx, userID, lang, lemma, pos, n); err != nil {
		return err
	}
	return tx.Commit()
}
