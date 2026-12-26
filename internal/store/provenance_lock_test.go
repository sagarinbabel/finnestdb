package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// openProvenanceDB opens dbPath with a short busy timeout, so a test that hits
// a lock fails quickly instead of waiting out NewDB's five seconds.
func openProvenanceDB(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", dbPath+"?_busy_timeout=100")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// newLabelledDB returns the path of an up-to-date database in WAL mode (as the
// importers leave it) whose dictionary rows all carry a source.
func newLabelledDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "labelled.db")
	d, err := NewDB(dbPath)
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer d.Close()
	if _, err := d.db.Exec(`
		PRAGMA journal_mode=WAL;
		INSERT INTO lemmas (lemma, pos, lang, source, source_priority) VALUES ('pankki', 'NOUN', 'FI', 'kaikki', 10);
		INSERT INTO forms (form, lemma, pos, lang, source, source_priority) VALUES ('pankissa', 'pankki', 'NOUN', 'FI', 'kaikki', 10);
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return dbPath
}

// Every command that opens the database runs the backfill, next to a live
// server. On a labelled dictionary it must not ask for the write lock at all:
// the UPDATE scans all of forms (33 million rows at full size) while holding
// it, and every save in the app waits or fails for that long. Holding the lock
// elsewhere proves it, because any attempt to write then errors.
func TestProvenanceBackfillTakesNoWriteLockWhenLabelled(t *testing.T) {
	dbPath := newLabelledDB(t)
	ctx := context.Background()

	holder, err := openProvenanceDB(t, dbPath).Conn(ctx)
	if err != nil {
		t.Fatalf("holder conn: %v", err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("take write lock: %v", err)
	}
	defer holder.ExecContext(ctx, `ROLLBACK`)

	db := openProvenanceDB(t, dbPath)
	// The lock really is held: a write that matches nothing is refused.
	if _, err := db.Exec(`UPDATE forms SET source = 'x' WHERE 0`); err == nil {
		t.Fatal("write succeeded although another connection holds the write lock")
	}
	// EnsureDictionarySourceColumns is what NewDB and the importers call.
	if err := EnsureDictionarySourceColumns(db); err != nil {
		t.Fatalf("backfill with nothing to label needed the write lock: %v", err)
	}
}

// legacyBackfill is the unconditional UPDATE the backfill used to run, kept as
// the reference for which rows get labelled and with what.
func legacyBackfill(db *sql.DB) error {
	for _, table := range []string{"lemmas", "forms"} {
		if _, err := db.Exec(`UPDATE ` + table + ` SET source = 'kaikki', source_priority = 10
			WHERE lang IN ('FI','ET') AND (source IS NULL OR source = '') AND source_priority = 0`); err != nil {
			return err
		}
	}
	return nil
}

// dumpDictionary renders every column of every row, with storage types.
func dumpDictionary(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, table := range []string{"lemmas", "forms"} {
		rows, err := db.Query(`SELECT rowid || '|' || word || '|' || quote(lang) || '|' || quote(source) || '|' ||
			typeof(source_priority) || '|' || quote(source_priority) || '|' || quote(note) FROM ` + table + ` ORDER BY rowid`)
		if err != nil {
			t.Fatalf("dump %s: %v", table, err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("scan %s: %v", table, err)
			}
			fmt.Fprintf(&out, "%s|%s\n", table, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		rows.Close()
	}
	return out.String()
}

// Looking first must not change which rows get labelled. Old databases can hold
// NULLs that today's NOT NULL columns forbid, so the tables here are nullable.
func TestProvenanceBackfillLabelsTheSameRowsAsBefore(t *testing.T) {
	const (
		unlabelled = `('a','FI','',0,'n'), ('b','ET',NULL,0,NULL), ('c','FI','','0','text zero')`
		untouched  = `('d','SV','',0,'other language'), ('e','fi','',0,'lower case'), ('f',NULL,'',0,'no language'),
			('g','FI','',5,'has a priority'), ('h','ET',NULL,NULL,'null priority'), ('i','FI',' ',0,'space'),
			('j','ET','ekilex',20,'labelled'), ('k','FI','kotus',0,'labelled, priority 0')`
	)
	for _, tc := range []struct {
		name          string
		lemmas, forms string
		labelled      int
	}{
		{"empty tables", "", "", 0},
		{"nothing to label", untouched, untouched, 0},
		{"only lemmas", untouched + "," + unlabelled, untouched, 3},
		{"only forms", untouched, untouched + "," + unlabelled, 3},
		{"both", unlabelled + "," + untouched, untouched + "," + unlabelled, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed := func(file string) *sql.DB {
				db := openProvenanceDB(t, filepath.Join(t.TempDir(), file))
				for table, values := range map[string]string{"lemmas": tc.lemmas, "forms": tc.forms} {
					stmt := `CREATE TABLE ` + table + ` (word TEXT, lang TEXT, source TEXT, source_priority INTEGER, note TEXT);`
					if values != "" {
						stmt += `INSERT INTO ` + table + ` VALUES ` + values
					}
					if _, err := db.Exec(stmt); err != nil {
						t.Fatalf("seed %s: %v", table, err)
					}
				}
				return db
			}
			want, got := seed("old.db"), seed("new.db")
			if err := legacyBackfill(want); err != nil {
				t.Fatalf("reference backfill: %v", err)
			}
			if err := BackfillLegacyKaikkiProvenance(got); err != nil {
				t.Fatalf("backfill: %v", err)
			}
			w, g := dumpDictionary(t, want), dumpDictionary(t, got)
			if g != w {
				t.Errorf("rows differ from the unconditional update\ngot:\n%s\nwant:\n%s", g, w)
			}
			if n := strings.Count(g, "'kaikki'|integer|10"); n != tc.labelled {
				t.Errorf("labelled %d rows, want %d:\n%s", n, tc.labelled, g)
			}
		})
	}
}

// Unlabelled rows an older importer adds after the look are picked up by the
// next open, also when two processes open the database at the same moment.
func TestProvenanceBackfillRepairsOnNextOpen(t *testing.T) {
	dbPath := newLabelledDB(t)
	raw := openProvenanceDB(t, dbPath)
	if _, err := raw.Exec(`
		INSERT INTO lemmas (lemma, pos, lang) VALUES ('koer', 'NOUN', 'ET');
		INSERT INTO forms (form, lemma, pos, lang) VALUES ('koera', 'koer', 'NOUN', 'ET');
	`); err != nil {
		t.Fatalf("late import: %v", err)
	}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			d, err := NewDB(dbPath)
			if err == nil {
				err = d.Close()
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("opener %d: %v", i, err)
		}
	}

	var labelled int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM lemmas WHERE source = 'kaikki' AND source_priority = 10)
		+ (SELECT COUNT(*) FROM forms WHERE source = 'kaikki' AND source_priority = 10)`).Scan(&labelled); err != nil {
		t.Fatalf("count: %v", err)
	}
	if labelled != 4 {
		t.Errorf("labelled rows = %d, want all 4", labelled)
	}
}

// A failed look must not pass for "nothing to label": that would leave rows
// unlabelled and hide the fault.
func TestProvenanceBackfillReportsReadErrors(t *testing.T) {
	db := openProvenanceDB(t, filepath.Join(t.TempDir(), "broken.db"))
	if _, err := db.Exec(`CREATE TABLE lemmas (lang TEXT, source TEXT, source_priority INTEGER)`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	err := BackfillLegacyKaikkiProvenance(db)
	if err == nil || !strings.Contains(err.Error(), "check forms provenance") {
		t.Errorf("missing forms table: got error %v, want one naming the forms check", err)
	}

	// A reader can also be refused: outside WAL mode an exclusive lock blocks it.
	ctx := context.Background()
	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("holder conn: %v", err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		t.Fatalf("take exclusive lock: %v", err)
	}
	defer holder.ExecContext(ctx, `ROLLBACK`)
	err = BackfillLegacyKaikkiProvenance(db)
	if err == nil || !strings.Contains(err.Error(), "check lemmas provenance") {
		t.Errorf("locked database: got error %v, want one naming the lemmas check", err)
	}
}
