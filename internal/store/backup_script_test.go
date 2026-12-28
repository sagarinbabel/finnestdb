package store

import (
	"compress/gzip"
	"database/sql"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scripts/backup-db.sh is the only copy of user data that survives a dead
// disk, so it is tested here, where CI already runs, against a real sqlite3.

func backupScript(t *testing.T, dbPath, backupDir string) *exec.Cmd {
	t.Helper()
	for _, tool := range []string{"bash", "sqlite3", "gzip"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("skipped: scripts/backup-db.sh needs the %s command, which is not installed", tool)
		}
	}
	script, err := filepath.Abs("../../scripts/backup-db.sh")
	if err != nil {
		t.Fatal(err)
	}
	return exec.Command("bash", script, dbPath, backupDir)
}

// A backup must finish on a site that never goes quiet. A bare .backup starts
// over each time another connection commits, so under steady writes it runs
// forever and there is no backup at all. The two counters move in one
// transaction: if they differ in the copy, it is not a single snapshot.
func TestBackupScriptFinishesUnderSteadyWrites(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	backups := filepath.Join(dir, "backups")
	cmd := backupScript(t, dbPath, backups)
	live, err := sql.Open("sqlite3", dbPath+"?_synchronous=NORMAL&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	live.SetMaxOpenConns(1)
	for _, stmt := range []string{
		// Tiny pages make the copy take hundreds of milliseconds, so it cannot
		// slip through a gap between two writes, even on a loaded machine.
		`PRAGMA page_size = 512`,
		`PRAGMA journal_mode = WAL`,
		`CREATE TABLE first_page (n INTEGER)`,
		`INSERT INTO first_page VALUES (0)`,
		`CREATE TABLE filler (b BLOB)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 8000)
		   INSERT INTO filler SELECT randomblob(2000) FROM c`,
		`CREATE TABLE last_page (n INTEGER)`,
		`INSERT INTO last_page VALUES (0)`,
	} {
		if _, err := live.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	stop := make(chan struct{})
	writes := make(chan int)
	go func() {
		n := 0
		defer func() { writes <- n }()
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			if _, err := live.Exec(`BEGIN; UPDATE first_page SET n = n + 1; UPDATE last_page SET n = n + 1; COMMIT`); err != nil {
				t.Errorf("a write failed during the backup: %v", err)
				return
			}
			n++
		}
	}()

	done := make(chan struct{})
	var out []byte
	go func() {
		out, err = cmd.CombinedOutput()
		close(done)
	}()
	finished := true
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		finished = false
	}
	// Stopping the writes is also what lets a restarting copy end.
	close(stop)
	n := <-writes
	<-done
	if !finished {
		t.Fatalf("backup had not finished after 30s and %d writes", n)
	}
	if err != nil {
		t.Fatalf("backup failed: %v\n%s", err, out)
	}
	if n == 0 {
		t.Fatal("nothing was written during the backup, so this proves nothing")
	}

	files, _ := filepath.Glob(filepath.Join(backups, "daily", "finnestdb-*.db.gz"))
	if len(files) != 1 {
		t.Fatalf("want one finished backup, got %v", files)
	}
	restored := filepath.Join(dir, "restored.db")
	gunzip(t, files[0], restored)
	copied, err := sql.Open("sqlite3", restored)
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	var check string
	if err := copied.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check = %q, %v", check, err)
	}
	var first, last, filler int
	if err := copied.QueryRow(`SELECT (SELECT n FROM first_page), (SELECT n FROM last_page), (SELECT count(*) FROM filler)`).Scan(&first, &last, &filler); err != nil {
		t.Fatal(err)
	}
	if first != last || filler != 8000 {
		t.Fatalf("copy is not one snapshot: first_page %d, last_page %d, filler %d", first, last, filler)
	}
}

// If the copy cannot start or finish, the script must stop there: exit non-zero
// and never go on to publish a file under a finished backup's name.
func TestBackupScriptFailsWhenTheCopyFails(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	if err := os.WriteFile(dbPath, []byte("this is not a database, just text"), 0o644); err != nil {
		t.Fatal(err)
	}
	backups := filepath.Join(dir, "backups")
	out, err := backupScript(t, dbPath, backups).CombinedOutput()
	if err == nil {
		t.Errorf("script reported success:\n%s", out)
	}
	if files, _ := filepath.Glob(filepath.Join(backups, "*", "finnestdb-*")); len(files) != 0 {
		t.Errorf("published %v from a failed copy", files)
	}
}

func gunzip(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	zr, err := gzip.NewReader(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, zr); err != nil {
		t.Fatal(err)
	}
}

// An interrupted compressor can have written bytes before it dies. Rotation
// and restores must see only archives whose compressor exited successfully.
func TestBackupDoesNotPublishInterruptedCompression(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	dest := filepath.Join(dir, "backups")
	cmd := backupScript(t, path, dest)
	if err := exec.Command("sqlite3", path, "CREATE TABLE learners(id INTEGER);").Run(); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\necho truncated\necho interrupted >&2\nkill -KILL $$\n"
	if err := os.WriteFile(filepath.Join(dir, "gzip"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "interrupted") {
		t.Fatalf("expected compressor interruption, got %v: %s", err, output)
	}
	for _, tier := range []string{"daily", "weekly"} {
		files, err := os.ReadDir(filepath.Join(dest, tier))
		if err != nil || len(files) != 0 {
			t.Errorf("%s includes unfinished files %v, %v", tier, files, err)
		}
	}
}
