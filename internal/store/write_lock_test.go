package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

// These tests cover what happens when several connections want the database at
// once: a page read must not queue behind a book save, and two writers must
// take turns instead of one of them failing.

const testSessionWindow = 7 * 24 * time.Hour

// lockTestDB opens a fresh database in the given journal mode. The live
// database runs in WAL mode; one that no importer has touched does not.
func lockTestDB(t *testing.T, journalMode string) *DB {
	t.Helper()
	db, err := NewDB(filepath.Join(t.TempDir(), "locks.db"))
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	var got string
	if err := db.db.QueryRow(`PRAGMA journal_mode = ` + journalMode).Scan(&got); err != nil || got != journalMode {
		t.Fatalf("journal_mode = %q, %v; want %q", got, err, journalMode)
	}
	return db
}

func signedInUser(t *testing.T, db *DB, email string, expiresAt time.Time) (userID int64, tokenHash string) {
	t.Helper()
	u, err := db.CreateUser(email, "hash")
	if err != nil {
		t.Fatal(err)
	}
	tokenHash = "token-" + email
	if err := db.CreateSession(u.ID, tokenHash, expiresAt); err != nil {
		t.Fatal(err)
	}
	return u.ID, tokenHash
}

func sessionExpiry(t *testing.T, db *DB, tokenHash string) time.Time {
	t.Helper()
	var at time.Time
	if err := db.db.QueryRow(`SELECT expires_at FROM user_sessions WHERE token_hash = ?`, tokenHash).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// Why it matters: every signed-in page load goes through this lookup. When it
// wrote on each call, one learner saving a book froze everyone else's pages.
func TestSignedInReadDoesNotNeedTheWriteLock(t *testing.T) {
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			db := lockTestDB(t, mode)
			userID, token := signedInUser(t, db, "reader@example.com", time.Now().Add(testSessionWindow))

			ctx := context.Background()
			writer, err := db.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			if _, err := writer.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
				t.Fatal(err)
			}
			defer writer.ExecContext(ctx, `ROLLBACK`)

			// The lock is never released while the lookup runs, so a lookup
			// that needs it fails with "database is locked" however long it waits.
			user, err := db.GetUserBySessionTokenHash(token, testSessionWindow)
			if err != nil {
				t.Fatalf("session lookup while another connection is writing: %v", err)
			}
			if user == nil || user.ID != userID {
				t.Fatalf("session lookup returned %+v, want user %d", user, userID)
			}
		})
	}
}

// Why it matters: a review answer reads the card and then writes it. If another
// learner's write lands between the two, SQLite refuses the second write
// outright, and the learner loses the answer they just gave.
func TestOverlappingTransactionsBothSucceed(t *testing.T) {
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			db := lockTestDB(t, mode)
			userID, _ := signedInUser(t, db, "overlap@example.com", time.Now().Add(testSessionWindow))

			first, err := db.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer first.Rollback()
			var n int
			if err := first.QueryRow(`SELECT COUNT(*) FROM user_known_lemmas`).Scan(&n); err != nil {
				t.Fatal(err)
			}

			second := make(chan error, 1)
			go func() { second <- db.MarkLemmaKnown(userID, "FI", "kissa", "NOUN") }()
			// Give the second writer time to get between the first one's read
			// and write. With turns enforced it is still waiting afterwards.
			var secondErr error
			secondDone := false
			select {
			case secondErr = <-second:
				secondDone = true
			case <-time.After(300 * time.Millisecond):
			}

			if _, err := first.Exec(
				`INSERT INTO user_ignored_lemmas (user_id, lang, lemma, pos) VALUES (?, 'FI', 'koira', 'NOUN')`, userID,
			); err != nil {
				t.Fatalf("first transaction could not write after its read: %v", err)
			}
			if err := first.Commit(); err != nil {
				t.Fatalf("first transaction could not commit: %v", err)
			}
			if !secondDone {
				secondErr = <-second
			}
			if secondErr != nil {
				t.Fatalf("second transaction failed instead of waiting: %v", secondErr)
			}
		})
	}
}

// Why it matters: this is an evening with many learners reviewing at once. No
// answer may be refused and none may go missing.
func TestManyLearnersAnsweringAtOnceLoseNothing(t *testing.T) {
	const learners, answersEach = 12, 20
	db := lockTestDB(t, "wal")

	type learner struct {
		id    int64
		token string
		card  int64
	}
	all := make([]learner, learners)
	for i := range all {
		id, token := signedInUser(t, db, fmt.Sprintf("learner%d@example.com", i), time.Now().Add(testSessionWindow))
		card, err := db.EnsureCard(id, "FI", "kissat", "kissa", "NOUN")
		if err != nil {
			t.Fatal(err)
		}
		all[i] = learner{id, token, card}
	}

	var wg sync.WaitGroup
	errs := make(chan error, learners*answersEach)
	start := make(chan struct{})
	for _, l := range all {
		wg.Add(1)
		go func(l learner) {
			defer wg.Done()
			<-start
			for range [answersEach]struct{}{} {
				if user, err := db.GetUserBySessionTokenHash(l.token, testSessionWindow); err != nil || user == nil {
					errs <- fmt.Errorf("session lookup: user %v, %w", user, err)
					continue
				}
				if err := db.RecordReviewAnswer(l.id, l.card, "good"); err != nil {
					errs <- fmt.Errorf("answer: %w", err)
				}
			}
		}(l)
	}
	close(start)
	wg.Wait()
	close(errs)

	failed := 0
	var sample error
	for err := range errs {
		failed++
		sample = err
	}
	if failed > 0 {
		t.Errorf("%d of %d answers failed, for example: %v", failed, learners*answersEach, sample)
	}
	var logged int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM review_log`).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if logged != learners*answersEach-failed {
		t.Errorf("review_log has %d answers, want %d", logged, learners*answersEach-failed)
	}
}

// Why it matters: skipping renewals must not turn into skipping the check. A
// logged-out or timed-out cookie stays dead, and a request must not revive it.
func TestDeadSessionsStayDead(t *testing.T) {
	db := lockTestDB(t, "wal")
	_, expired := signedInUser(t, db, "expired@example.com", time.Now().Add(-time.Second))
	_, revoked := signedInUser(t, db, "revoked@example.com", time.Now().Add(time.Hour))
	if err := db.RevokeSessionByTokenHash(revoked); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{expired, revoked, "token-nobody"} {
		if user, err := db.GetUserBySessionTokenHash(token, testSessionWindow); err != nil || user != nil {
			t.Errorf("%s: got user %+v, err %v; want nobody", token, user, err)
		}
	}
	for _, token := range []string{expired, revoked} {
		if left := time.Until(sessionExpiry(t, db, token)); left > time.Hour {
			t.Errorf("%s: a refused request extended the session to %v from now", token, left)
		}
	}
}

// Why it matters: a request can find its session live and then have to wait to
// renew it, while the learner logs out in another tab. The renewal arrives after
// the logout and must not touch the session any more.
func TestLogoutWinsOverARenewalAlreadyWaiting(t *testing.T) {
	db := lockTestDB(t, "wal")
	_, token := signedInUser(t, db, "logout@example.com", time.Now().Add(time.Hour)) // renewal is due
	before := sessionExpiry(t, db, token)

	ctx := context.Background()
	logout, err := db.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer logout.Close()
	if _, err := logout.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}

	request := make(chan error, 1)
	go func() {
		_, err := db.GetUserBySessionTokenHash(token, testSessionWindow)
		request <- err
	}()
	select {
	case err := <-request:
		t.Fatalf("the renewal did not wait for the logout (err %v), so this test proves nothing", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := logout.ExecContext(ctx, `UPDATE user_sessions SET revoked_at = CURRENT_TIMESTAMP WHERE token_hash = ?`, token); err != nil {
		t.Fatal(err)
	}
	if _, err := logout.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	if err := <-request; err != nil {
		t.Fatalf("request racing a logout: %v", err)
	}

	if after := sessionExpiry(t, db, token); !after.Equal(before) {
		t.Errorf("a logged-out session was extended from %v to %v", before, after)
	}
	if user, err := db.GetUserBySessionTokenHash(token, testSessionWindow); err != nil || user != nil {
		t.Errorf("after logout: got user %+v, err %v; want nobody", user, err)
	}
}

// Why it matters: the renewal is what keeps an active learner signed in, and
// skipping it is what keeps page reads off the write lock. Both have to hold
// for any window, including one shorter than the hour the skip is based on.
func TestSessionRenewalIsRareButKeepsActiveLearnersSignedIn(t *testing.T) {
	db := lockTestDB(t, "wal")
	const tolerance = 2 * time.Second // time passing while the test runs
	cases := []struct {
		name          string
		window        time.Duration
		remaining     time.Duration // stored expiry, from now
		wantRewritten bool
	}{
		{"week, seen a minute ago", testSessionWindow, testSessionWindow - time.Minute, false},
		{"week, seen 55 minutes ago", testSessionWindow, testSessionWindow - 55*time.Minute, false},
		{"week, seen 65 minutes ago", testSessionWindow, testSessionWindow - 65*time.Minute, true},
		{"week, about to expire", testSessionWindow, time.Minute, true},
		{"half an hour, seen half a minute ago", 30 * time.Minute, 30*time.Minute - 30*time.Second, false},
		{"half an hour, seen two minutes ago", 30 * time.Minute, 28 * time.Minute, true},
		{"half an hour, about to expire", 30 * time.Minute, time.Minute, true},
		{"window shortened from a month to a week", testSessionWindow, 30 * 24 * time.Hour, true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, token := signedInUser(t, db, fmt.Sprintf("renew%d@example.com", i), time.Now().Add(tc.remaining))
			before := sessionExpiry(t, db, token)
			if user, err := db.GetUserBySessionTokenHash(token, tc.window); err != nil || user == nil {
				t.Fatalf("live session refused: user %v, err %v", user, err)
			}
			after := sessionExpiry(t, db, token)
			if rewritten := !after.Equal(before); rewritten != tc.wantRewritten {
				t.Errorf("expiry rewritten = %v, want %v (before %v, after %v)", rewritten, tc.wantRewritten, before, after)
			}

			left := time.Until(after)
			if left > tc.window {
				t.Errorf("session now lasts %v, longer than its %v window", left, tc.window)
			}
			if earliest := tc.window - min(time.Hour, tc.window/24) - tolerance; left < earliest {
				t.Errorf("an active learner has only %v left, want at least %v", left, earliest)
			}
		})
	}

	// Zero means "check only": the lookup must leave the expiry alone.
	_, token := signedInUser(t, db, "checkonly@example.com", time.Now().Add(time.Minute))
	before := sessionExpiry(t, db, token)
	if _, err := db.GetUserBySessionTokenHash(token, 0); err != nil {
		t.Fatal(err)
	}
	if after := sessionExpiry(t, db, token); !after.Equal(before) {
		t.Errorf("a zero window moved the expiry from %v to %v", before, after)
	}
}

// Operators need to distinguish failed writes under contention without
// exposing the SQL, its arguments or any learner-specific identifiers.
func TestWriteLockLoggedWithoutLearnerData(t *testing.T) {
	db := lockTestDB(t, "wal")
	user, _ := signedInUser(t, db, "private@example.test", time.Now().Add(testSessionWindow))
	writer, err := db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	// The second connection stays in the pool and fails fast on contention.
	if _, err := db.db.Exec("PRAGMA busy_timeout = 1"); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&output)
	for _, write := range []func() error{
		func() error { return db.MarkLemmaKnown(user, "FI", "secret", "NOUN") },
		func() error { return db.SetUserPassword(user, "secret") },
	} {
		output.Reset()
		err := write()
		var sqlErr sqlite3.Error
		if !errors.As(err, &sqlErr) || sqlErr.Code != sqlite3.ErrBusy {
			t.Fatalf("expected SQLite busy, got %v", err)
		}
		got := output.String()
		if !strings.Contains(got, "database is locked") || !strings.Contains(got, "SQLITE_BUSY") ||
			strings.Contains(got, "secret") || strings.Contains(got, "private") || strings.Contains(got, "UPDATE") {
			t.Errorf("expected safe SQLite busy log, got %q", got)
		}
	}
}

// A read cursor on the same connection can prevent a schema change. SQLite
// reports LOCKED here, which the busy timeout cannot fix.
func TestTableLockLoggedWithoutSQL(t *testing.T) {
	db := lockTestDB(t, "wal")
	conn, err := db.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "CREATE TABLE private_name AS SELECT 1"); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.QueryContext(ctx, "SELECT * FROM private_name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("expected an open cursor")
	}
	var output bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&output)
	_, err = conn.ExecContext(ctx, "DROP TABLE private_name")
	var sqlErr sqlite3.Error
	if !errors.As(err, &sqlErr) || sqlErr.Code != sqlite3.ErrLocked {
		t.Fatalf("expected SQLite locked, got %v", err)
	}
	if got := output.String(); !strings.Contains(got, "SQLITE_LOCKED") || strings.Contains(got, "private_name") {
		t.Errorf("expected safe SQLite locked log, got %q", got)
	}
}
