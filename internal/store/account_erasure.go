package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrDeletionPending means revocation committed but physical cleanup needs
// another attempt. The caller must sign out, not claim all the data is gone.
var ErrDeletionPending = errors.New("account deletion pending")

const eraseBatchSize = 24000

// Seek only as far as the first batch. Keep ordinary accounts on the original
// single-transaction path, including full rollback on any error.
func largeAccount(tx *sql.Tx, id int64) (bool, error) {
	var large bool
	err := tx.QueryRow(`SELECT
		  EXISTS(SELECT 1 FROM occurrence WHERE deck_id IN (SELECT id FROM decks WHERE user_id = ?1) LIMIT 1 OFFSET ?2)
		  OR EXISTS(SELECT 1 FROM sentences WHERE deck_id IN (SELECT id FROM decks WHERE user_id = ?1) LIMIT 1 OFFSET ?2)
		  OR EXISTS(SELECT 1 FROM cards WHERE user_id = ?1 LIMIT 1 OFFSET ?2)
		  OR EXISTS(SELECT 1 FROM review_log WHERE user_id = ?1 LIMIT 1 OFFSET ?2)`, id, eraseBatchSize).Scan(&large)
	return large, err
}

// Make the original account inaccessible before yielding the writer lock.
// Keep the row for foreign keys. A fresh registration gets an unrelated id.
func revokeForDeletion(tx *sql.Tx, id int64) error {
	for _, stmt := range []string{
		`INSERT INTO pending_account_deletions(user_id) VALUES (?)`,
		`UPDATE users SET email = NULL, password_hash = '', is_admin = 0, settings_json = '{}' WHERE id = ?`,
		`UPDATE decks SET is_public = 0, title = '', parse_session_id = NULL WHERE user_id = ?`,
	} {
		if _, err := tx.Exec(stmt, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// A book can contain more than a million occurrences. Each statement group
// commits independently. Keep child-before-parent order and erase a card's
// dependent rows and the card itself together.
func (d *DB) finishAccountDeletion(id int64) error {
	const books = `(SELECT id FROM decks WHERE user_id = ?)`
	const cards = `(SELECT id FROM cards WHERE user_id = ? ORDER BY id LIMIT ?)`
	for _, group := range [][]string{
		{`DELETE FROM occurrence WHERE rowid IN (SELECT rowid FROM occurrence WHERE deck_id IN ` + books + `
			ORDER BY deck_id, sentence_id, token_ix, lemma, pos LIMIT ?)`},
		{`DELETE FROM sentences WHERE id IN (SELECT id FROM sentences WHERE deck_id IN ` + books + ` LIMIT ?)`},
		{`DELETE FROM review_log WHERE id IN (SELECT id FROM review_log WHERE user_id = ? LIMIT ?)`},
		{
			`DELETE FROM review_log WHERE card_id IN ` + cards,
			`DELETE FROM card_state WHERE card_id IN ` + cards,
			`DELETE FROM cards WHERE id IN ` + cards,
		},
	} {
		for {
			n, err := d.eraseBatch(id, group)
			if err != nil {
				return err
			}
			// SQLite's busy handler polls up to 100 ms apart. Yield to competing
			// requests between batches so a writer cannot miss every handoff.
			until := time.Now().Add(105 * time.Millisecond)
			for d.db.Stats().InUse > 0 && time.Now().Before(until) {
				time.Sleep(5 * time.Millisecond)
			}
			if n < eraseBatchSize {
				break
			}
		}
	}
	// Recheck all dependencies, including writes already in flight at revocation.
	// The users delete cascades to the recovery marker in this same commit.
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteAccountLinks(tx, id); err != nil {
		return err
	}
	return deleteAccountRows(tx, id)
}

func (d *DB) eraseBatch(id int64, group []string) (int64, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int64
	for _, stmt := range group {
		result, err := tx.Exec(stmt, id, eraseBatchSize)
		if err != nil {
			return 0, err
		}
		n, err = result.RowsAffected()
		if err != nil {
			return 0, err
		}
	}
	return n, tx.Commit()
}

// A process can stop between any two batches. Resume only accounts with a
// committed revocation, never infer deletion intent from missing profile data.
func (d *DB) resumeAccountDeletions() error {
	for {
		var id int64
		var revoked bool
		err := d.db.QueryRow(`SELECT p.user_id, u.id IS NOT NULL AND u.email IS NULL
   FROM pending_account_deletions p LEFT JOIN users u ON u.id = p.user_id LIMIT 1`).Scan(&id, &revoked)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if !revoked {
			return errors.New("inconsistent pending account deletion")
		}
		if err := d.finishAccountDeletion(id); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("resume account deletion: %w", err)
		}
	}
}
