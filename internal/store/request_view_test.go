package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	lemmatizer "finnestdb/pkg/lemmatizer-fi-et"
)

// endsAfter is a request context that ends at its n-th check, so a test can
// stop a lookup at an exact word instead of racing a timer.
type endsAfter struct {
	context.Context
	left int
}

func (c *endsAfter) Err() error {
	if c.left <= 0 {
		return context.Canceled
	}
	c.left--
	return nil
}

// An ended request must stop the lookups at the word they had reached. The
// number of words answered is the work done, so this does not depend on speed.
func TestForRequestStopsLookupsWhereTheRequestEnded(t *testing.T) {
	db := newTestDB(t)
	var forms []string
	var keys []LemmaKey
	for i := 0; i < 20; i++ {
		w := fmt.Sprintf("zorb%c", 'a'+i)
		forms = append(forms, w)
		keys = append(keys, LemmaKey{Lemma: w, POS: "NOUN"})
		seedForms(t, db, [][4]string{{w, w, "NOUN", "FI"}})
		if err := db.InsertLemmaForTest(w, "NOUN", "gloss "+w, "FI"); err != nil {
			t.Fatal(err)
		}
	}
	lookups := map[string]func(*DB) int{
		"BatchLookupForms":    func(d *DB) int { return len(d.BatchLookupForms(forms, "FI", "custom")) },
		"BatchLookupAllForms": func(d *DB) int { return len(d.BatchLookupAllForms(forms, "FI", "custom")) },
		"BatchLookupGlosses":  func(d *DB) int { return len(d.BatchLookupGlosses(keys, "FI")) },
	}
	for name, lookup := range lookups {
		for _, words := range []int{0, 7} {
			if got := lookup(db.ForRequest(&endsAfter{context.Background(), words})); got != words {
				t.Errorf("%s: request ended after %d words, but %d were looked up", name, words, got)
			}
		}
		if got := lookup(db.ForRequest(context.Background())); got != len(forms) {
			t.Errorf("%s: live request got %d of %d words", name, got, len(forms))
		}
		if got := lookup(db); got != len(forms) {
			t.Errorf("%s: plain DB got %d of %d words", name, got, len(forms))
		}
	}
}

// The word tables load once and are shared by everyone, so a view must use the
// root's copy; and a write must go through even when the request has ended.
func TestForRequestSharesTablesAndNeverStopsWrites(t *testing.T) {
	installTestLemmatizerTable(t, "FI", map[string][]lemmatizer.Analysis{
		"zorba": {{Lemma: "zorba", UPOS: "NOUN"}},
	})
	db := newTestDB(t)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	view := db.ForRequest(ended).ForRequest(ended)

	if l := view.fstLemmatizer(); l == nil || l != db.fstLemmatizer() {
		t.Error("view did not load the word tables on the root DB")
	}
	if _, err := view.CreateUser("view@example.test", "x"); err != nil {
		t.Errorf("write through an ended view failed: %v", err)
	}
	if db.RequestErr() != nil {
		t.Error("ending a request must not mark the root DB as ended")
	}
}

// ForRequest builds a DB by hand, so a field added to DB later would silently
// be empty in every parse. Whoever adds one has to decide whether the view
// carries it (like db) or asks the root for it (like lem), then list it here.
func TestForRequestKnowsEveryDBField(t *testing.T) {
	known := map[string]bool{"db": true, "lemOnce": true, "lem": true, "root": true, "ctx": true}
	typ := reflect.TypeOf(DB{})
	for i := 0; i < typ.NumField(); i++ {
		if name := typ.Field(i).Name; !known[name] {
			t.Errorf("DB has a new field %q: make ForRequest handle it, then add it here", name)
		}
	}
}
