package store

import (
	"bytes"
	"database/sql"
	"errors"
)

// WriteKey identifies a single button press, including retries. The digest
// binds it to the request without keeping a second copy of the source text.
// Legacy callers that supply no key retain their original semantics.
type WriteKey struct {
	Key    string
	Digest [32]byte
}

var ErrWriteConflict = errors.New("request already used for a different or deleted item")

// A quick check before parsing a large book. The transaction always checks
// again, since another request may be committing during the parse.
func (d *DB) PreviousDeckSave(userID int64, key WriteKey) (int64, error) {
	return key.lookup(d.db, userID, "deck")
}

func (key WriteKey) lookup(q sqlQueryRower, userID int64, action string) (int64, error) {
	if key.Key == "" {
		return 0, nil
	}
	var digest []byte
	var id int64
	err := q.QueryRow(`SELECT digest, result_id FROM write_receipts
 WHERE user_id = ? AND action = ? AND request_key = ?`, userID, action, key.Key).Scan(&digest, &id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(digest, key.Digest[:]) {
		return 0, ErrWriteConflict
	}
	if action == "deck" {
		// A stale request must not recreate a deck the learner later removed.
		err = q.QueryRow(`SELECT id FROM decks WHERE user_id = ? AND id = ?`, userID, id).Scan(&id)
		if err == sql.ErrNoRows {
			return 0, ErrWriteConflict
		}
		if err != nil {
			return 0, err
		}
	}
	return id, nil
}

func (key WriteKey) remember(tx *sql.Tx, userID int64, action string, id int64) error {
	if key.Key == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO write_receipts (user_id,action,request_key,digest,result_id)
 VALUES (?,?,?,?,?)`, userID, action, key.Key, key.Digest[:], id)
	return err
}
