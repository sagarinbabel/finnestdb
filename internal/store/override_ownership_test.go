package store

import (
	"errors"
	"fmt"
	"testing"
)

// The two rows a report writes can have different owners. For example,
// two inflections share the lemma, but each owns its own form. The last
// retraction must put back exactly what the importer supplied.
func TestUndoOverlappingCorrections(t *testing.T) {
	for _, pair := range [][3]string{
		{"talossa", "talossa", "talo"},
		{"talo", "talossa", "talo"},
		{"koirat", "koirat", "koira"},
		{"koirat", "koiran", "koira"},
	} {
		for _, olderFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-%s/olderFirst=%t", pair[0], pair[1], olderFirst), func(t *testing.T) {
				db := invariantTestDB(t)
				userID := seedRetractDictionary(t, db)
				original := dictionaryRows(t, db, 0)
				first := acceptForRetract(t, db, userID, retractCase{lang: "FI", surface: pair[0], lemma: pair[2]}, true)
				afterFirst := dictionaryRows(t, db, 0)
				second := acceptForRetract(t, db, userID, retractCase{lang: "FI", surface: pair[1], lemma: pair[2]}, true)
				afterSecond := dictionaryRows(t, db, 0)
				if err := db.ReviewParseFeedback(first, userID, FeedbackStatusAccepted, "revised note", nil); err != nil {
					t.Fatal(err)
				}
				if got := dictionaryRows(t, db, 0); got != afterSecond {
					t.Fatal("editing an older review stole the newer correction")
				}
				undo := func(id int64) {
					t.Helper()
					if _, err := db.RetractParseFeedbackOverride(id, userID, FeedbackStatusRejected, "undo"); err != nil {
						t.Fatal(err)
					}
				}
				if olderFirst {
					undo(first)
					if pair[0] == pair[1] && dictionaryRows(t, db, 0) != afterSecond {
						t.Error("older undo changed the newer report's dictionary rows")
					}
					for _, table := range []string{"forms", "lemmas"} {
						if n := countRows(t, db, "SELECT COUNT(*) FROM "+table+" WHERE parse_feedback_id=?", second); n != 1 {
							t.Errorf("%s lost newer ownership", table)
						}
					}
					undo(second)
				} else {
					undo(second)
					if dictionaryRows(t, db, 0) != afterFirst {
						t.Error("newer undo did not reveal the older correction")
					}
					undo(first)
				}
				if got := dictionaryRows(t, db, 0); got != original {
					t.Errorf("final undo resurrected an override or lost dictionary data:\n%s\nwant:\n%s", got, original)
				}
			})
		}
	}
}

// When a learner erases either end of a shared correction, the other
// report can still be retracted. Its undo must never point to a deleted
// report or implicitly reverse the admin decision on that report.
func TestDeleteAcceptedFeedbackKeepsSharedDictionary(t *testing.T) {
	for _, which := range []string{"one", "all", "account"} {
		for _, older := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/older=%t", which, older), func(t *testing.T) {
				db := invariantTestDB(t)
				a := seedRetractDictionary(t, db)
				b := createTestUser(t, db, "second@example.test").ID
				word := retractCase{lang: "ET", surface: "ÕUNAD", lemma: "õun"}
				first := acceptForRetract(t, db, a, word, true)
				second := acceptForRetract(t, db, b, word, true)
				deleting, staying, removed, kept := a, b, first, second
				if !older {
					deleting, staying, removed, kept = b, a, second, first
				}
				unrelated := acceptForRetract(t, db, staying, retractCase{lang: "FI", surface: "talossa", lemma: "talo"}, true)
				var sessionID int64
				if err := db.db.QueryRow("SELECT parse_session_id FROM parse_feedback WHERE id = ?", removed).Scan(&sessionID); err != nil {
					t.Fatal(err)
				}
				issueID, ok, err := db.CorrectionIssueIDForFeedback(removed)
				if err != nil || !ok {
					t.Fatalf("missing shared correction issue: %v", err)
				}
				switch which {
				case "one":
					err = db.DeleteUserParseSession(deleting, sessionID)
				case "all":
					_, err = db.DeleteUserParseSessions(deleting)
				case "account":
					err = db.DeleteUserCascade(deleting)
				}
				if err != nil {
					t.Fatal(err)
				}
				if countRows(t, db, "SELECT COUNT(*) FROM parse_sessions WHERE id = ?", sessionID) != 0 ||
					countRows(t, db, "SELECT COUNT(*) FROM parse_feedback_override_backup WHERE parse_feedback_id = ? OR prior_parse_feedback_id = ?", removed, removed) != 0 ||
					countRows(t, db, "SELECT COUNT(*) FROM pragma_foreign_key_check") != 0 {
					t.Fatal("source text, a snapshot reference or a dangling foreign key survived erasure")
				}
				issue, err := db.GetCorrectionIssue(issueID)
				if err != nil || issue.ReportCount != 1 || issue.DistinctReporterCount != 1 {
					t.Fatalf("stale counts after deleting one of two reports: %+v, %v", issue, err)
				}
				if countRows(t, db, "SELECT COUNT(*) FROM parse_feedback WHERE user_id = ? AND id IN (?, ?)", staying, kept, unrelated) != 2 ||
					countRows(t, db, "SELECT COUNT(*) FROM parse_feedback_override_backup WHERE parse_feedback_id IN (?, ?)", kept, unrelated) != 4 ||
					countRows(t, db, "SELECT COUNT(*) FROM forms WHERE parse_feedback_id = ?", unrelated) != 1 {
					t.Fatal("deletion changed another learner's reports or an unrelated correction")
				}
				if _, err := db.RetractParseFeedbackOverride(kept, staying, FeedbackStatusRejected, "undo"); err != nil {
					t.Fatal(err)
				}
				if countRows(t, db, "SELECT COUNT(*) FROM forms WHERE form = 'õunad' AND lemma = 'õun' AND lang = 'ET' AND source = ? AND parse_feedback_id IS NULL", SourceCustomOverrides) != 1 ||
					countRows(t, db, "SELECT COUNT(*) FROM lemmas WHERE lemma = 'õun' AND lang = 'ET' AND source = ? AND parse_feedback_id IS NULL", SourceCustomOverrides) != 1 {
					t.Fatal("undo lost the other accepted correction or restored a deleted identifier")
				}
			})
		}
	}
}

func TestUndoDamagedSnapshotRefusesToGuess(t *testing.T) {
	db := invariantTestDB(t)
	user := seedRetractDictionary(t, db)
	id := acceptForRetract(t, db, user, retractCase{lang: "FI", surface: "talossa", lemma: "talo"}, true)
	before := dictionaryRows(t, db, 0)
	checkConflict := func(remaining int) {
		t.Helper()
		if _, err := db.RetractParseFeedbackOverride(id, user, FeedbackStatusRejected, "undo"); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("expected a conflict when the original cannot be recovered, got %v", err)
		}
		if dictionaryRows(t, db, 0) != before ||
			countRows(t, db, "SELECT COUNT(*) FROM parse_feedback WHERE id = ? AND status = 'accepted'", id) != 1 ||
			countRows(t, db, "SELECT COUNT(*) FROM parse_feedback_override_backup WHERE parse_feedback_id = ?", id) != remaining {
			t.Fatal("failed undo changed the dictionary or audit trail")
		}
	}
	// A repeated acceptance on an older build could overwrite its own
	// before-image. Deleting that damaged entry cannot restore the pair.
	if _, err := db.db.Exec("UPDATE parse_feedback_override_backup SET prior_parse_feedback_id = ? WHERE parse_feedback_id = ? AND kind = 'form'", id, id); err != nil {
		t.Fatal(err)
	}
	checkConflict(2)
	if _, err := db.db.Exec("DELETE FROM parse_feedback_override_backup WHERE parse_feedback_id = ? AND kind = 'form'", id); err != nil {
		t.Fatal(err)
	}
	checkConflict(1)
}

func TestUndoLegacyOwnerDoesNotResurface(t *testing.T) {
	db := invariantTestDB(t)
	user := seedRetractDictionary(t, db)
	before := dictionaryRows(t, db, 0)
	word := retractCase{lang: "FI", surface: "koirat", lemma: "koira"}
	legacy := acceptForRetract(t, db, user, word, false)
	newer := acceptForRetract(t, db, user, word, true)
	for _, id := range []int64{legacy, newer} {
		if _, err := db.RetractParseFeedbackOverride(id, user, FeedbackStatusRejected, "undo"); err != nil {
			t.Fatal(err)
		}
	}
	if dictionaryRows(t, db, 0) != before {
		t.Fatal("a later undo restored a previously retracted legacy correction")
	}
}

func TestConcurrentUndoOfSharedCorrection(t *testing.T) {
	db := invariantTestDB(t)
	user := seedRetractDictionary(t, db)
	before := dictionaryRows(t, db, 0)
	word := retractCase{lang: "FI", surface: "talossa", lemma: "talo"}
	var ids [3]int64
	for i := range ids {
		ids[i] = acceptForRetract(t, db, user, word, true)
	}
	start, done := make(chan struct{}), make(chan error, len(ids))
	for _, id := range ids {
		go func(id int64) {
			<-start
			_, err := db.RetractParseFeedbackOverride(id, user, FeedbackStatusRejected, "undo")
			done <- err
		}(id)
	}
	close(start)
	for range ids {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if dictionaryRows(t, db, 0) != before || countRows(t, db, "SELECT COUNT(*) FROM parse_feedback_override_backup") != 0 {
		t.Fatal("concurrent undo did not restore the imported form and lemma")
	}
}
