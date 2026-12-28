package main

import (
	"database/sql"
	"testing"
)

func TestWordlistNormalizesFinnishCapitals(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE forms (form, lemma, pos, lang);
		INSERT INTO forms VALUES ('ÄÄNTÄMÄÄN', 'ÄÄNTÄÄ', 'VERB', 'FI'), ('Öisin', 'Öisin', 'ADV', 'FI'), ('öisin', 'öisin', 'ADV', 'FI')`); err != nil {
		t.Fatal(err)
	}
	got := map[string]struct{}{}
	if _, err := collectDictLemmas(db, "FI", got); err != nil {
		t.Fatal(err)
	}
	if _, err := collectNonFiniteSurfaces(db, "FI", got); err != nil {
		t.Fatal(err)
	}
	if _, err := synthesizeAInfLong(db, "FI", got); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ääntää", "öisin", "ääntämään", "ääntääkseen"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	if len(got) != 3+len(aInfLongSuffixes) {
		t.Errorf("duplicated word forms: %v", got)
	}
}
