#!/usr/bin/env bash
# Online backup of the FinEstDB SQLite database.
#
# Uses sqlite3's .backup (the online backup API), which is safe against a live
# WAL-mode database - never cp/rsync the raw file while the server is running,
# that races the WAL and can produce a corrupt copy.
#
# The database holds BOTH the rebuildable dictionary and the unrebuildable
# user data (accounts, decks, review state, feedback), so the full file is
# backed up. Budget disk accordingly: the DB is 5+ GB; with default rotation
# (7 daily + 4 weekly) plan for roughly 12x the compressed size.
#
# Usage: backup-db.sh [db-path] [backup-dir]
#   db-path     default: ./finnestdb.db
#   backup-dir  default: ./backups
#
# Cron/systemd-timer this nightly; see deploy/finnestdb-backup.service.

set -euo pipefail

DB_PATH="${1:-finnestdb.db}"
BACKUP_DIR="${2:-backups}"
KEEP_DAILY="${KEEP_DAILY:-7}"
KEEP_WEEKLY="${KEEP_WEEKLY:-4}"

if [ ! -f "$DB_PATH" ]; then
    echo "error: database not found at $DB_PATH" >&2
    exit 1
fi
if ! command -v sqlite3 >/dev/null; then
    echo "error: sqlite3 CLI not installed" >&2
    exit 1
fi

umask 077
mkdir -p "$BACKUP_DIR/daily" "$BACKUP_DIR/weekly"

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
OUT="$BACKUP_DIR/daily/finnestdb-$STAMP.db.gz"
TMP="$(mktemp "$BACKUP_DIR/daily/.finnestdb-$STAMP.XXXXXX")"
WEEKLY_TMP=""
cleanup() {
    rm -f "$TMP" "$TMP.gz"
    if [ -n "$WEEKLY_TMP" ]; then
        rm -f "$WEEKLY_TMP"
    fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

echo "backing up $DB_PATH -> $OUT"
# .backup copies in steps and starts over whenever another connection writes in
# between, so on a busy server it may never finish. One read transaction held
# across the copy pins a single snapshot. Writers carry on (WAL mode), but the
# WAL file cannot be reset, so it grows until the copy ends. The SELECT is
# needed because BEGIN alone does not start the read.
sqlite3 "$DB_PATH" "BEGIN; SELECT count(*) FROM sqlite_master;" ".backup '$TMP'" "COMMIT;" >/dev/null

# Integrity-check the copy, not the live DB, so a bad backup never rotates a
# good one out silently.
CHECK="$(sqlite3 "$TMP" "PRAGMA integrity_check;")"
if [ "$CHECK" != "ok" ]; then
    echo "error: integrity_check on backup copy failed: $CHECK" >&2
    exit 1
fi

# Publish in each tier only by a same-directory rename after a successful
# write. Even SIGKILL can leave only hidden staging files, never a partial
# archive that rotation or a restore could mistake for a finished backup.
gzip -c "$TMP" > "$TMP.gz"
mv "$TMP.gz" "$OUT"
rm -f "$TMP"

# Promote one backup per week (Sunday) into weekly retention.
if [ "$(date -u +%u)" = "7" ]; then
    WEEKLY_TMP="$(mktemp "$BACKUP_DIR/weekly/.finnestdb-$STAMP.XXXXXX")"
    cp "$OUT" "$WEEKLY_TMP"
    mv "$WEEKLY_TMP" "$BACKUP_DIR/weekly/$(basename "$OUT")"
fi

# Rotate: keep newest N in each tier.
prune() {
    local dir="$1" keep="$2"
    # An empty tier (no Sunday yet) is not an error.
    { ls -1t "$dir"/finnestdb-*.db.gz 2>/dev/null || true; } | tail -n "+$((keep + 1))" | while read -r old; do
        echo "pruning $old"
        rm -f "$old"
    done
}
prune "$BACKUP_DIR/daily" "$KEEP_DAILY"
prune "$BACKUP_DIR/weekly" "$KEEP_WEEKLY"

echo "backup complete: $(du -h "$OUT" | cut -f1) $(basename "$OUT")"
