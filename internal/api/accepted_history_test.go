package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"finnestdb/internal/store"
)

// Exercise the actual admin and learner routes together. Accepting a correction
// must not take away the author's ability to erase the source and report.
func TestHistoryDeleteAfterAdminAcceptance(t *testing.T) {
	for _, which := range []string{"one", "all"} {
		t.Run(which, func(t *testing.T) {
			t.Setenv("FINNESTDB_ADMIN_EMAILS", "admin@example.com")
			api := newTestAPI(t)
			mux := newTestMux(t, api)
			admin := loginAndReturnCookies(t, mux, "admin@example.com")
			learner := loginAndReturnCookies(t, mux, "reader@example.com")
			call := func(cookies []*http.Cookie, method, path, body string, status int, out any) {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, requestWithCookies(req, cookies))
				if rec.Code != status {
					t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, status, rec.Body)
				}
				if out != nil {
					if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
						t.Fatal(err)
					}
				}
			}

			var created ParseFeedbackResponse
			call(learner, http.MethodPost, "/api/parse/feedback",
				`{"lang":"FI","parser":"custom","source_text":"Kissat nukkuvat.","surface":"Kissat","proposed_lemma":"kissa","proposed_pos":"NOUN"}`, http.StatusOK, &created)
			call(admin, http.MethodPatch, fmt.Sprintf("/api/admin/parse-feedback?id=%d", created.FeedbackID),
				`{"status":"accepted"}`, http.StatusOK, nil)
			var n int
			if err := api.store.CountFormsBySourceForTest(store.SourceCustomOverrides, &n); err != nil || n != 1 {
				t.Fatal("acceptance did not reach the dictionary")
			}
			issueID, ok, err := api.store.CorrectionIssueIDForFeedback(created.FeedbackID)
			if err != nil || !ok {
				t.Fatalf("missing linked issue: %v", err)
			}
			const history = "/api/parse/sessions"
			var before ParseSessionsResponse
			call(learner, http.MethodGet, history, "", http.StatusOK, &before)
			if len(before.Sessions) != 1 || before.Sessions[0].FeedbackCount != 1 {
				t.Fatal("expected one retained report")
			}
			single := fmt.Sprintf("%s/%d", history, before.Sessions[0].ID)
			call(admin, http.MethodDelete, single, "", http.StatusNotFound, nil)
			if which == "one" {
				call(learner, http.MethodDelete, single, "", http.StatusOK, nil)
			} else {
				var result DeleteParseSessionsResponse
				call(learner, http.MethodDelete, history, "", http.StatusOK, &result)
				if result.Deleted != 1 {
					t.Fatalf("deleted %d sessions, want 1", result.Deleted)
				}
			}
			var after ParseSessionsResponse
			call(learner, http.MethodGet, history, "", http.StatusOK, &after)
			reports, err := api.store.ListParseFeedback(store.ParseFeedbackFilter{})
			if err != nil || len(reports) != 0 || len(after.Sessions) != 0 {
				t.Fatalf("source or feedback survived: %v", err)
			}
			issue, err := api.store.GetCorrectionIssue(issueID)
			if err != nil || issue.ReportCount != 0 || issue.DistinctReporterCount != 0 {
				t.Fatalf("shared issue must survive without stale counts: %+v, %v", issue, err)
			}
			if err := api.store.CountFormsBySourceForTest(store.SourceCustomOverrides, &n); err != nil || n != 1 {
				t.Fatal("erasing private source undid a global dictionary decision")
			}
			if got := api.store.BatchLookupForms([]string{"kissat"}, "FI", "custom")["kissat"]; got.Lemma != "kissa" || got.POS != "NOUN" {
				t.Fatalf("the accepted reading was lost: %+v", got)
			}
		})
	}
}
