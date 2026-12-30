package store

import (
	"reflect"
	"testing"
)

// A dictionary correction is not a request to delete the learner's submitted
// spelling or to change its manual/imported provenance or pending meaning.
func TestKnownSurfaceSyncRetainsUnresolvedSubmittedEvidence(t *testing.T) {
	for _, scope := range []string{SourceAnki, "all"} {
		for _, source := range []string{SourceAnki, SourceManual} {
			for _, pending := range []bool{false, true} {
				name := scope + "/" + source + "/confirmed"
				if pending {
					name = scope + "/" + source + "/pending"
				}
				t.Run(name, func(t *testing.T) {
					db := newTestDB(t)
					user := createTestUser(t, db, "sync@example.com").ID
					forms := [][4]string{{"õun", "õun", "NOUN", "ET"}, {"joon", "joon", "NOUN", "ET"}}
					if pending {
						forms = append(forms, [4]string{"joon", "jooma", "VERB", "ET"})
					}
					seedForms(t, db, forms)
					before, _, err := db.ImportKnownWords(user, "ET", []string{"Joon", "Õun"}, source)
					if err != nil || len(before) != 2 || before[0].Pending != pending {
						t.Fatalf("fixture: %+v %v", before, err)
					}
					mustExec(t, db, "DELETE FROM forms WHERE form = 'joon'")
					added, removed, unresolved, err := db.ReplaceKnownWords(user, "ET", []string{" jOoN ", "õun"}, scope)
					if err != nil || len(added) != 0 || len(removed) != 0 || !reflect.DeepEqual(unresolved, []string{"jOoN"}) {
						t.Fatalf("unchanged submitted spelling lost evidence: added=%+v removed=%+v unresolved=%v err=%v", added, removed, unresolved, err)
					}
					if after, err := db.ListKnownWords(user, "ET"); err != nil || !reflect.DeepEqual(after, before) {
						t.Fatalf("original spelling, meaning or pending state changed: before=%+v after=%+v err=%v", before, after, err)
					}
					if n := countRows(t, db, `SELECT COUNT(*) FROM user_known_lemmas WHERE user_id=? AND source=?`, user, source); n != 2 {
						t.Fatalf("sync changed provenance of %d retained forms", 2-n)
					}
					if _, _, _, err := db.ReplaceKnownWords(user, "ET", []string{"Joon"}, scope); err != ErrKnownWordsReplaceNoResolvedWords {
						t.Fatalf("all-unresolved sync must still guard against deletions: %v", err)
					}
				})
			}
		}
	}
}

func TestKnownSurfaceImportDoesNotConfirmQuarantinedResolution(t *testing.T) {
	for _, lang := range []string{"FI", "ET"} {
		for _, surfaceScope := range []bool{false, true} {
			name := lang + "/sense"
			if surfaceScope {
				name = lang + "/surface"
			}
			t.Run(name, func(t *testing.T) {
				db := newTestDB(t)
				user := createTestUser(t, db, "quarantine@example.com").ID
				seedForms(t, db, [][4]string{{"joon", "joon", "NOUN", lang}, {"joon", "jooma", "VERB", lang}})
				first := db.BatchLookupForms([]string{"joon"}, lang, ParserCustom)["joon"]
				lemma, pos := first.Lemma, first.POS
				if surfaceScope {
					lemma, pos = "", ""
				}
				mustExec(t, db, `INSERT INTO correction_issues(lang,parser,norm_surface,lemma,pos,status) VALUES(?,'custom','joon',?,?,'quarantined')`, lang, lemma, pos)
				imported, unresolved, err := db.ImportKnownWords(user, lang, []string{"Joon"}, SourceAnki)
				if err != nil || len(imported) != 0 || !reflect.DeepEqual(unresolved, []string{"Joon"}) {
					t.Fatalf("a suppressed resolution must remain unresolved: imported=%+v unresolved=%v err=%v", imported, unresolved, err)
				}
				if known, err := db.CountKnownLemmas(user); err != nil || known != 0 {
					t.Fatalf("quarantine became known evidence: %d %v", known, err)
				}
			})
		}
	}
}

// A deck is also a language boundary when the caller leaves lang unspecified.
func TestDeckReviewWithoutLanguageDoesNotBorrowOtherLanguage(t *testing.T) {
	for _, lang := range []string{"FI", "ET"} {
		t.Run(lang, func(t *testing.T) {
			db := newTestDB(t)
			user := createTestUser(t, db, "review@example.com").ID
			words := []DeckSentenceInput{{Text: "Kala.", Tokens: []DeckTokenInput{{TokenIx: 0, Form: "Kala", Lemma: "kala", POS: "NOUN"}}}}
			otherLang := "FI"
			if lang == "FI" {
				otherLang = "ET"
			}
			if _, err := db.CreateDeckWithSentences(user, "Other language", otherLang, words); err != nil {
				t.Fatal(err)
			}
			if err := db.MarkSurfaceKnown(user, lang, "kala", "kala", "NOUN"); err != nil {
				t.Fatal(err)
			}
			deck, err := db.CreateDeckWithSentences(user, "Chosen language", lang, words)
			if err != nil {
				t.Fatal(err)
			}
			if card, err := db.GetNextReviewCard(user, &deck, ""); err != nil || card != nil {
				t.Fatalf("other language leaked into a fully known deck: %+v %v", card, err)
			}
			if err := db.ClearSurfaceState(user, lang, "kala", "kala", "NOUN"); err != nil {
				t.Fatal(err)
			}
			if card, err := db.GetNextReviewCard(user, &deck, ""); err != nil || card == nil || card.Lang != lang || card.SentenceText != "Kala." {
				t.Fatalf("chosen deck's own unknown form must still be reviewable: %+v %v", card, err)
			}
		})
	}
}
