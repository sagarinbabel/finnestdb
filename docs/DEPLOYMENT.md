# Deployment Runbook

_Current as of 2026-07-02 - see [CHANGELOG.md](CHANGELOG.md) for revisions._

How to run FinEstDB in production. This is the operational companion to
[`GO_LIVE_CHECKLIST.md`](GO_LIVE_CHECKLIST.md): the checklist says what must
be true before launch; this document says how to stand it up and keep it up.

## Topology

One Linux host runs everything for the public alpha:

```
internet ── Caddy (TLS, edge body cap, security headers)
                │ 127.0.0.1:8080
            FinEstDB Go server (cmd/server, APP_ENV=production)
                │
            finnestdb.db (SQLite, WAL mode - dictionary + ALL user data)
```

- The app binds loopback only (`FINNESTDB_LISTEN_ADDR=127.0.0.1:8080`), so
  the proxy is the sole public entry point.
- The SQLite file contains both the rebuildable dictionary and the
  **unrebuildable user data** (accounts, decks, review state, feedback).
  Losing it loses every user. Backups are not optional.

### Adding capacity

Measure queue time, rejection rates, memory and read latency first. Tune
`FINNESTDB_PARSER_MAX_CONCURRENCY` on the single host and repeat the mixed
load test with room for Caddy and backups. If parsing remains the bottleneck,
the next architectural step is a bounded parser worker pool. Give every
worker the same versioned parser, read-only dictionary, correction snapshot
and language tables. Keep session checks, rate limits and learner writes on
the authoritative app. Do not copy the writable SQLite file to app replicas.

Before running multiple app instances, provide shared session and learner
storage, coordinate request limits and retries, and test cross-instance
logout, deletion, quarantine and review consistency. These are future
deployment changes. The current service runs on one host.

## Host requirements

- Linux x86_64 with systemd; 2+ cores, 4+ GB RAM.
- Disk: 5+ GB for `finnestdb.db`, plus backup space - with default rotation
  (7 daily + 4 weekly) budget roughly 12× the compressed backup size. Check
  with `du -sh finnestdb.db` and one trial run of `scripts/backup-db.sh`.
- `sqlite3` CLI (used by the backup script's online `.backup`).
- Caddy 2.8 or newer for strict proxy-chain handling.
- Build with a supported patched Go toolchain and Rust stable on the host
  or a matching platform. Go 1.25.12 failed the [December dependency
  check](launch-readiness/2026-12-31-local-alpha.md#dependency-gate).
  Recheck both the server and the locked parser dependencies before launch.

## Build and install layout

```bash
make parser                          # Rust tokenizer (parser/target/release/libparser.so)
make gen-lemmatizer-bin              # with both JSON inputs, or install both prebuilt tables below
go build -o bin/server ./cmd/server
go build -o bin/purgeparsecontext ./cmd/purgeparsecontext
go build -o bin/resetpassword ./cmd/resetpassword
cd web && npm ci && npm run build    # app.js is checked in; this verifies it
```

Install under `/opt/finnestdb` (the systemd units assume this layout):

```
/opt/finnestdb/
  bin/server  bin/purgeparsecontext  bin/resetpassword
  parser/target/release/libparser.so     # cgo runtime dependency of bin/server
  web/                                   # static assets, served by the app
  scripts/backup-db.sh
  finnestdb.db                           # restored production artifact
  localdata/lemmatizer-fi-et/tables/     # fi_min.bin and et_min.bin, word tables
  backups/
```

Make the word tables' `.bin` files with `make gen-lemmatizer-bin` where the
JSON tables are, then copy them over. They work without the JSON, on any
platform. Copy the JSON too (about 335 MB) if you want a fallback: the server
uses it when a `.bin` is missing, damaged or outdated, at the cost of a slow
first parse and far more memory. To turn the `.bin` files off, delete them and
restart; that needs the JSON on the server. Set `LEMMATIZER_TABLES_DIR` to keep
the tables elsewhere.

Create a dedicated non-login user: `useradd --system --home /opt/finnestdb finnestdb`.

## Database artifact

Use a clean launch artifact. Exclude developer accounts, credentials,
sessions and private study records. Restore the production dictionary DB
before first start. Confirm that
`sqlite3 -readonly finnestdb.db 'PRAGMA journal_mode;'` returns `wal`.
Stop if it does not. Backups and retention purges can otherwise block saves.
Budget space for WAL growth while the backup holds a read snapshot.
Then verify the restored database:

```bash
make doctor          # tooling + artifact presence
make db-invariants   # SQLite integrity, orphans, overlap, source breakdown
```

With `APP_ENV=production` the server refuses to start on a missing, stub, or
undersized DB (defaults: 20M FI / 6M ET forms; see
[`GO_LIVE_CHECKLIST.md`](GO_LIVE_CHECKLIST.md) "Runtime Reproducibility").
`FINNESTDB_ALLOW_DEGRADED_DB=1` disables that guard - emergency use only,
never in a normal deployment.

Also load the correction-loop safety data (and re-run whenever the committed
gold sets change - add it to the update procedure):

```bash
make import-gold-surfaces   # gold_surfaces table backs the Phase-4 accept guard
```

## Environment variables

| Variable | Production value | Why |
|---|---|---|
| `APP_ENV` | `production` | Secure cookies + DB readiness guard |
| `FINNESTDB_LISTEN_ADDR` | `127.0.0.1:8080` | Loopback bind behind the proxy |
| `FINNESTDB_TRUST_FORWARD_HEADERS` | `1` | See "Rate limiting behind a proxy" |
| `FINNESTDB_ADMIN_EMAILS` | comma-separated | Admin bootstrap - **pre-register every address** |
| `FINNESTDB_ANON_MAX_CHARS` | `300000` (default) | Text-size cap for unauthenticated `/api/parse`; enforced before parser work. Signed-in cap stays 1,500,000. Local load test (2026-07-04) found no reason to lower this - see [`launch-readiness/2026-07-04-load-test.md`](launch-readiness/2026-07-04-load-test.md). |
| `FINNESTDB_PARSER_MAX_CONCURRENCY` | `max(2, NumCPU-1)` (default) | Caps concurrent calls into the parser (`/api/parse` and deck-save), separately for requests up to 10,000 bytes and for longer ones, so up to twice this many can run at once. Leave unset unless the production host's core count and co-located services justify a different number - see the load-test report. |
| `FINNESTDB_PARSER_QUEUE_TIMEOUT_MS` | `2000` (default) | How long a parse request waits for a free parser slot of its size before returning 503 + `Retry-After`. `0` waits until the client leaves. |
| `FINNESTDB_PRODUCTION_MIN_FORMS_FI/ET` | unset | Only when the artifact policy changes |
| `FINNESTDB_ALLOW_DEGRADED_DB` | unset | Emergency-only guard override |
| `FINNESTDB_FSRS_ENABLED` | unset (**ON**) | Review scheduler selection (**opt-OUT** since 2026-07-04). Unset/empty runs the **FSRS scheduler** - the shipped default - for `POST /api/study/answer`. Set `0`/`false`/`no`/`off` to fall back to the deterministic step scheduler; that is the **rollback lever**. See "FSRS scheduler rollout". |

## FSRS scheduler rollout

`FINNESTDB_FSRS_ENABLED` selects the review scheduler at request time. **FSRS is
the default** (opt-OUT flag): with the variable unset, ratings route through
`go-fsrs/v3` with default parameters. This was enabled after the 2026-07-04
staging validation ([`launch-readiness/2026-07-04-fsrs-validation.md`](launch-readiness/2026-07-04-fsrs-validation.md))
came back green on seeded histories, migration-at-scale, rollback, and a
real-DB smoke.

State from both schedulers coexists in `card_state.fsrs_json` via a version
discriminator (legacy `{"step","streak"}` vs. `{"v":2,"fsrs":{…}}`), and
`next_due` / `last_answer_at` / `introduced_at` keep working regardless, so the
scheduler choice is reversible per card. Migration is lazy on first rating - no
bulk `card_state` rewrite - deriving a conservative FSRS seed from the card's
existing interval (see [srs-deck-spec.md](srs-deck-spec.md) "Implemented FSRS
state model").

### Rollback

Rollback is a single flag flip, no data migration:

1. Set `FINNESTDB_FSRS_ENABLED=0` (or `false`/`no`/`off`) and restart the
   service.
2. Ratings now route through the deterministic step scheduler. FSRS-touched
   cards keep answering without error: the step path approximates a step from
   the card's current interval, so a card does **not** snap back to step 0 and
   lose earned progress. This byte-identical-to-the-step-scheduler guarantee is
   pinned by `TestRecordReviewAnswerFlagOffByteIdenticalToStepScheduler`.
3. Flipping the flag back to unset resumes FSRS from the current interval - the
   round trip is validated end to end by `TestFSRSValidationRollbackDrill`.

### Re-validating before a scheduler change

The staging gate is a suite, not a manual checklist. To re-run it (e.g. after a
`go-fsrs` bump), on a host with the shared `finnestdb.db` present:

```
go test ./internal/store/ -run TestFSRSValidation -count=1 -v
```

It exercises seeded histories across new/learning/mature/legacy/NULL shapes, a
1k-card lazy-migration scale check, the rollback round trip, and a read-only
real-DB smoke - all on temp DBs; the shared DB is never written.

## Rate limiting behind a proxy

The app trusts `X-Forwarded-For` only when the TCP peer is loopback/private
**or** `FINNESTDB_TRUST_FORWARD_HEADERS=1`. Two failure modes to avoid:

- **Proxy on a public IP, flag unset** → forwarded headers are ignored, every
  client keys to the proxy's IP, and real users mass-429 the moment anyone
  hits a limit.
- **App exposed directly with the flag set** → clients can spoof
  `X-Forwarded-For` and rotate rate-limit keys.

Keep the loopback bind and same-host Caddy. If the proxy moves to another
host, firewall the app port to that proxy host only.

With the shipped Caddyfile, leave `FINNEST_TRUSTED_PROXIES` unset for direct
clients. Caddy uses the connecting address and ignores supplied client IPs.
For an upstream edge, set this variable **on the Caddy service** to the
provider's current space-separated IPv4 and IPv6 CIDRs. Use only the ranges
that can forward traffic to this host. Never trust all addresses. Require
the edge to overwrite `X-Forwarded-For` or append the real connecting IP.
Keep the firewall and CIDR list in sync.

[Caddy's strict mode](https://caddyserver.com/docs/caddyfile/options#trusted-proxies-strict)
checks the chain from the right. Caddy passes just the selected client IP
to Go and drops `X-Real-IP`. Validate with the same environment as the
service. Restart Caddy after changing its service environment. In staging,
confirm two clients behind the edge get distinct rate-limit keys and an
untrusted client's supplied headers cannot change its key.

## TLS and reverse proxy

Use [`deploy/Caddyfile`](../deploy/Caddyfile): Caddy provisions TLS
automatically, caps request bodies at the edge, and adds HSTS,
`X-Content-Type-Options`, `X-Frame-Options`, a referrer policy, and a CSP that
allows the bundled app, the Google Fonts requests used by `index.html`, and
the opt-in local AnkiConnect service at `http://127.0.0.1:8765`.
The tracked site name is `finne.st`; install this exact file on the host rather
than maintaining a divergent copy.

### Public edge controls

Caddy on a single VPS is not a WAF. Before a public launch, put `finne.st`
behind an edge provider with WAF and rate-limiting support (the recommended
setup is Cloudflare with **Full (strict)** TLS):

1. Preserve the existing mail MX/SPF records, then proxy only the web A/AAAA
   records through the provider.
2. Restrict inbound 80/443 on the VPS firewall to the provider's published IP
   ranges. Keep SSH limited to the operator allowlist.
3. Add separate edge rate rules for `POST /api/parse`, `POST /api/auth/login`,
   `POST /api/auth/register`, and `POST /api/parse/feedback`. Keep the app's
   own per-IP and per-account limits as the second layer.
4. Install `deploy/Caddyfile`, then run `caddy validate --config
   /etc/caddy/Caddyfile` and `systemctl reload caddy`. Confirm its headers are
   present on both `/` and `/api/health` before considering the rollout live.

The Caddy site block writes JSON access logs to its service output. Those logs
include request status and duration but not bodies, so they can support abuse
and latency alerts without retaining pasted text.

## Asset versioning (cache-busting)

The app versions its own JS/CSS so a deploy never leaves a browser running stale
`app.js` (this bit an operator during manual testing after a `git pull`). It is
handled entirely in-process - no build step, no CDN config:

- On startup the server hashes `web/theme.js`, `web/app.js` and `web/styles.css` (short sha256)
  and logs the stamps: `asset app.js versioned as ?v=<hash>`.
- `index.html` is served with `Cache-Control: no-cache` (always revalidated) and
  its script and stylesheet references are re-stamped with the current hashes
  on every request. So a browser always fetches the current `index.html`, which
  points at the current asset URLs.
- `theme.js`, `app.js` and `styles.css` are served with `Cache-Control: no-cache,
  must-revalidate` and a content-hash `ETag`, so even an intermediary that
  strips the `?v=` query revalidates instead of serving stale bytes. Matching
  `If-None-Match` returns `304`.
- All other web files keep `Cache-Control: no-store`.

Implication for deploys: **the hash refreshes only when the server process
restarts** (it is computed at startup). The `systemctl restart finnestdb` step
in "Deploying an update" is what publishes new asset hashes. If you sync new
`web/` files but don't restart, `index.html` keeps stamping the old hashes.

The deck reply (`GET /api/decks/{id}`) also carries an `ETag`, a hash of the whole
reply, but with `Cache-Control: no-store`: a learner's deck must not stay in the
browser's own cache after sign-out. The page keeps the last deck in memory and
sends `If-None-Match` itself. If a proxy drops the tag, decks are simply
downloaded in full each time.

At the reverse proxy (`deploy/Caddyfile`), do **not** add caching directives for
`index.html` or `/api/`; the app's own headers are authoritative. Verify after a
deploy:

```bash
curl -sI https://<domain>/ | grep -i cache-control          # no-cache
curl -s  https://<domain>/ | grep -o 'app.js?v=[a-f0-9]*'    # current hash
curl -sI "https://<domain>/app.js?v=<hash>" | grep -iE 'cache-control|etag'
```

The stamped hash must change across a rebuild+restart when the asset content
changes.

## Services and timers

Install from [`deploy/`](../deploy/):

```bash
cp deploy/finnestdb.service deploy/finnestdb-backup.* deploy/finnestdb-purge.* /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now finnestdb finnestdb-backup.timer finnestdb-purge.timer
```

- `finnestdb.service` binds to loopback and restarts after crashes. A failed
  production dictionary check exits with status 78. The unit's
  [restart exception](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html#RestartPreventExitStatus=)
  leaves the service failed. Read `journalctl -u finnestdb`, check the file,
  permissions and both language counts, then run `systemctl start finnestdb`
  after fixing the cause. Install the updated unit and reload systemd when
  upgrading an existing deployment.
- `finnestdb-backup.timer` - nightly 03:15 UTC online backup with rotation.
- `finnestdb-purge.timer` - daily 04:00 UTC retention purge
  (`parse_sessions.source_text` older than 30 days), per the privacy policy in
  [`GO_LIVE_CHECKLIST.md`](GO_LIVE_CHECKLIST.md).

## Backups and restore

`scripts/backup-db.sh` uses SQLite's online `.backup` (safe against a live
WAL database - never `cp` the raw file while the server runs), integrity-checks
the copy before rotating anything out, gzips, and keeps 7 daily + 4 weekly.
Each tier publishes a completed archive by renaming a hidden file in the
same directory. Restore only from `finnestdb-*.db.gz`. After a hard kill,
check the service is stopped before cleaning up hidden staging files, which
can contain an uncompressed database. Check free disk space before retrying.

**Restore drill** (run it once before launch, not during your first incident):

```bash
systemctl stop finnestdb
gunzip -c backups/daily/finnestdb-<stamp>.db.gz > /opt/finnestdb/finnestdb.db
rm -f /opt/finnestdb/finnestdb.db-wal /opt/finnestdb/finnestdb.db-shm
make db-invariants
systemctl start finnestdb
curl -fsS https://<domain>/api/health
```

Keep at least one recent backup off the host (object storage or another
machine) - a dead disk must not take the only copies with it.

## Latency expectations

Measured 2026-07-02 on a dev laptop against the production-size DB (26.8M FI
forms), with real full-novel texts:

| Request | Input | Time |
|---|---|---|
| `POST /api/decks` | 550k chars / 70,234 tokens | 1.6 s |
| `POST /api/decks` | 809k chars (largest local book) | 2.0 s |
| `POST /api/parse` | same inputs | 1.3 s warm – 4.0 s cold |

Rule of thumb: ~0.2–0.6 s per 10k tokens. At the shipped input caps (4 MiB
JSON body, 1.5M-char textarea) the worst case stays far below the server's
30 s `WriteTimeout`. If production p95 for full-book requests approaches
~10 s, revisit the deferred background-job design in `TODO.md` before raising
any input caps.

### Slow book transfers

For signed-in learners, file import, Inspect, saving or opening a deck,
parser feedback and known-word lists (`GET`, `POST`, `PUT` on
`/api/known-words`) renew the 15 s read and 30 s write deadlines for each
64 KiB of progress. The first response piece gets a fresh write deadline after the
upload and processing. The transfer deadlines stop extending after 6 minutes.
At most 3 requests per account and 16 in all get these extensions. Overflow
requests, visitors and other routes keep the normal limits. Input size caps
stay in force. A restart interrupts transfers.

On Linux the Go server uses `TCP_NOTSENT_LOWAT` (16 KiB) on these connections
to avoid waiting for a large send queue to drain between writes. It restores
the previous value when the handler returns. Keep `api.SlowLineConnContext`
on the server and give any response wrapper an `Unwrap` method for deadline
control. The deadlines measure progress to the next hop, which is Caddy in
the deployment above. Recheck a throttled upload and download through the
proxy after network or proxy changes. See `internal/api/slow_line.go`.

To repeat the Linux check, build the parser and start Caddy locally with
the following test configuration. The Go test opens its own temporary
database and listens on the upstream port. Both ports must be free.

```caddyfile
{
    admin off
    auto_https off
}
http://127.0.0.1:19882 {
    bind 127.0.0.1
    encode gzip
    request_body {
        max_size 20MB
    }
    reverse_proxy 127.0.0.1:19881
}
```

```bash
export LD_LIBRARY_PATH="$PWD/parser/target/release:${LD_LIBRARY_PATH:-}"
go test -tags transferprobe ./internal/api -run '^TestProductionBookTransfers$' -v -count=1 -parallel 5 -timeout 7m
```

The check paces a signed-in Inspect request at 400 kbit/s in both directions.
It compares the complete synthetic 8 MiB result directly and through gzip,
checks that the parser slot is free during download and checks direct stall
cutoffs and recovery. A book too large to transfer in six minutes can still
fail. The proxy may buffer a response after Go returns.

### Concurrency load test

`cmd/loadtest` models concurrent anonymous-parse / signed-in-parse /
review-deck-read traffic and reports per-endpoint latency percentiles plus
429/503 counts. Local (laptop) results and the recommended
`FINNESTDB_PARSER_MAX_CONCURRENCY` / `FINNESTDB_PARSER_QUEUE_TIMEOUT_MS`
values are in
[`launch-readiness/2026-07-04-load-test.md`](launch-readiness/2026-07-04-load-test.md).
**That report must be re-run against the production host** before the
1,000-concurrent-user go-live gate can close - laptop numbers only prove the
shedding mechanism works, not the production host's actual capacity. Example:

```bash
go build -o bin/loadtest ./cmd/loadtest
./bin/loadtest -url https://<domain> -concurrency 200 -duration 30s -out /tmp/loadtest-200.json
```

## Monitoring and alerting (alpha baseline)

- **Uptime**: point an external monitor (UptimeRobot, Gatus, healthchecks.io)
  at `GET /api/health`. It returns 200 `{"status":"ok"}` only when the process
  is up and the DB answers a query; alert on non-200 for >2 minutes.
- **Error logs**: app logs go to journald. Minimum viable alert:
  a cron'd `journalctl -u finnestdb --since -10min -p err` that mails/pings on
  output. Rejected-request rate-limit logs are in the same stream for abuse
  review.

- **SQLite contention**: watch `journalctl -u finnestdb -g 'database is locked'`
  for `SQLITE_BUSY` and `SQLITE_LOCKED`. The store records the operation and
  numeric SQLite code without SQL, arguments or learner text. Correlate
  bursts with long writers and backup or import activity before retrying.
- **Access and capacity alerts**: alert from the Caddy JSON access log when
  5xx responses exceed 2% for five minutes, parse p95 exceeds five seconds for
  ten minutes, or 429/503 responses remain elevated. Alert from host monitoring
  when CPU, memory, or disk remains above 80%. Route all alerts to a monitored
  operator destination and test each alert before public launch.
- **Timer health**: `systemctl list-timers finnestdb-*` in the same cron;
  alert if a timer's last run failed (`systemctl is-failed finnestdb-backup`).
- **Disk**: alert at 80% - the DB, WAL, and backups all grow.
- **Parser saturation**: 503 responses from `/api/parse` (or deck-save) mean
  the parser concurrency semaphore is shedding load. Both 429 (rate limit)
  and 503 (parser saturation) carry `Retry-After`. Count these statuses in
  the Caddy access log. The December load run saw 503s with no matching
  app log events. Alert on a sustained rate. An occasional 503 under a
  burst is expected, but a sustained rate
  means `FINNESTDB_PARSER_MAX_CONCURRENCY` may need raising (if the host has
  spare CPU) or the host needs more capacity. Learners on slow lines do not
  cause them: `/api/parse` gives its slot back before it sends the answer, for
  up to eight answers at a time, which stay in memory until they are taken
  (about 80 MB for the largest book).

Parser-health dashboards (cache hit rates, unknown-lemma counters) are
tracked separately in TODO.md "Observability" and are not launch-gating.

## Deploying an update

Deploy the web assets and server together. After a login, check that
`session_token` remains HttpOnly. The independent `history_view` cookie is
readable by the page so other tabs can drop cached History. It cannot
authenticate a request. Preserve the `X-History-Owner` header on History
requests. The server checks it against the authenticated learner before
listing or deleting retained texts. A mismatch returns HTTP 409. No database
migration is required for History previews or slow transfers.

For the December learner-data fixes, also follow the
[upgrade steps](#learner-data-upgrade) before replacing the running instance.

Before replacing any files, retain the previous server, parser library, web
assets, backup script and word tables. Check WAL mode on the actual target
and take a verified backup before the first start. Stage both language tables
from the matching JSON inputs or use the matching prebuilt pair.

If you keep JSON fallbacks, replace both `fi_min.json` and `et_min.json`
alongside their matching `.bin` files before restarting. A stale JSON file
can cause the server to ignore the new binary. Run `make doctor` from a
checkout whose `localdata/lemmatizer-fi-et/tables/` points to the installed
tables and confirm both languages load from their `.bin` files.

```bash
set -e
cd /opt/finnestdb/src
git pull --ff-only
test "$(sqlite3 -readonly /opt/finnestdb/finnestdb.db 'PRAGMA journal_mode;')" = wal
/opt/finnestdb/scripts/backup-db.sh /opt/finnestdb/finnestdb.db /opt/finnestdb/backups
make parser
go build -o /opt/finnestdb/bin/server ./cmd/server
make gen-lemmatizer-bin  # omit when staging prebuilt .bin files
tables=localdata/lemmatizer-fi-et/tables
test -s "$tables/fi_min.bin" && test -s "$tables/et_min.bin" || exit 1
install -d "/opt/finnestdb/$tables"
install -m 644 "$tables/fi_min.bin" "$tables/et_min.bin" "/opt/finnestdb/$tables/"
install -m 755 scripts/backup-db.sh /opt/finnestdb/scripts/
install -m 755 parser/target/release/libparser.so /opt/finnestdb/parser/target/release/libparser.so.new
mv /opt/finnestdb/parser/target/release/libparser.so.new /opt/finnestdb/parser/target/release/libparser.so
# The app serves EVERYTHING under its web root. Exclude dev artifacts -
# node_modules is bloat, and Playwright test-results/ contains traces and
# screenshots that must never be publicly served.
rsync -a --delete \
  --exclude node_modules --exclude test-results --exclude tests \
  --exclude playwright.config.ts --exclude '*.ts' --exclude tsconfig.json \
  web/ /opt/finnestdb/web/
systemctl restart finnestdb
curl --retry 8 --retry-connrefused --retry-max-time 180 -fsS http://127.0.0.1:8080/api/health
```

The December performance changes run additive migrations at startup. They
add `word_count`, `token_count` and `occurrence_count` to `decks`, three
invalidation triggers on `occurrence`, and indexes for reads and deletion.
The review queue also backfills `card_state.user_id` and `card_state.lang`
from `cards` and updates the card creation trigger. Verify the owner and
language match on every joined row, run the database invariants, then check
Inspect, saving, reopening a deck and answering a card in both languages.
Check the public proxy separately on an authorized launch host.

For this batch, stop the service and restore the previous application files
together if a check fails. The older server can ignore the added columns and
indexes. Restart and repeat the checks. Restoring a database can discard
newer learner changes. Reserve that step for a confirmed data recovery need
and preserve the current database first.

### Learner data upgrade

1. Stop writes and take a verified SQLite online backup. Keep the matching
   previous binary, parser, word tables and web assets. Rehearse on a
   restored copy. Build the Rust library before the server. Serve the
   matching web bundle over HTTPS or loopback for browser action keys.
2. On startup the server creates `write_receipts` and normalizes legacy
   card surfaces once. Non-conflicting rows keep the same card IDs. When
   two keys would collide the server keeps both histories and logs a warning.
   Inspect those pairs before deciding how to reconcile progress. Compare
   card and review rows with the backup and run `make db-invariants`.
3. Preserve `Idempotency-Key` and `X-Learner-ID` on deck creation and
   review answers. A receipt contains a user, action, key, fingerprint and
   result ID. Deck deletion removes its fingerprint and keeps a spent key
   so a delayed retry cannot recreate it. Account deletion removes receipts.
   Unkeyed clients do not receive retry protection. A changed payload,
   deleted deck or mismatched learner returns 409. Refresh before continuing.
4. Test with disposable learners in both languages. Drop the reply after a
   successful save and rating. Retry and confirm one deck, one History entry
   and one rating. Change logins with a draft correction, Inspect results
   and a review card open. Check that the old text leaves all three views
   and browser storage. Check Back after sign-out in another tab, unchecked
   Anki children, zero new cards with a due review, both correction undo
   orders and single and bulk History deletion after acceptance.
5. If an old undo record is incomplete or refers to itself, the server
   refuses to guess and returns 409. Reconcile it against a known backup.
   Historical reports from before snapshots use the existing owner check.
   New Finnish imports filter dictionary captions. No bulk deletion or
   reimport runs during this upgrade.
6. Verify that `theme.js` loads from the app origin before the stylesheet
   and that a saved light or dark preference survives a cold reload.
7. Preserve `X-Learner-ID` on `DELETE /api/me`. The current browser sends
   the ID shown at confirmation. Verify that an expired session returns 401
   and a different signed-in learner returns 409. Neither may erase an
   account. Older clients without the header lack the owner comparison.
   Reload older tabs before deleting an account.
8. For large accounts, deletion revokes access, removes shared links and
   hides decks before processing books, reviews and cards in batches of
   up to 24,000 primary rows. This releases the SQLite writer between
   batches. Deleting a large collection can take longer overall.
   HTTP 200 with `deleted` confirms completion. HTTP 202 with `deleting`
   means the learner was signed out but erasure is pending. Check storage
   and lock errors, correct the fault and restart the updated server.
   Opening the database resumes committed deletions.
   Confirm `SELECT count(*) FROM pending_account_deletions;`
   returns zero and verify removal by the original user ID. Never clear a
   marker by hand or use an email address to identify a replacement account.

9. Preserve `X-Session-View` on sign-out and account deletion. This marker
   detects a changed login. Only the HttpOnly token authenticates a request.
   Guarded replies revoke access without setting shared cookies. The browser
   clears its matching readable marker, leaving the revoked token inert until
   it expires or is overwritten. Reload pre-upgrade tabs. Clients without the
   header retain the previous expiry behavior and can still clear a newer
   login. Test a delayed response for each operation and replay the old token.
10. Before the first start, take a consistent SQLite backup including committed
    WAL changes. Rehearse on a copy. The known-form migration preserves old
    source and meaning with empty display spelling and a normalized lemma key.
    It restores previously skipped inflections in owned or subscribed decks.
    Compare every prior row and card ID, schedules, review log and learner data.
    Investigate any extra card that cannot be traced to a skipped inflection.
    Run `make db-invariants` and `make gen-catalog-check` with matching tables.

For rollback, stop writes and preserve the failed database for comparison.
Restore the previous complete build and verified backup together. Reconcile
any intervening learner writes and honor all deletion requests before
reopening. Keep the service closed if a restore would revive an erased
account. Do not copy a live SQLite
file without its outstanding WAL changes.

## Seeding the cold-start starter decks

New accounts land on an empty dashboard whose CTA links to the official-decks
tab. Seed the "Top 1000 words" official decks once per language after the
admin account exists (requires the frequency baselines from
`make fetch-frequency-baselines` on the machine running the seed). Pass
`-examples` with the checked-in starter-examples artifact so cards carry a
real corpus sentence instead of a bare lemma:

```bash
go run ./cmd/seedcolddeck -db finnestdb.db -lang FI -owner-email <admin> \
    -examples testdata/starter-examples/fi-examples-v1.tsv -replace
go run ./cmd/seedcolddeck -db finnestdb.db -lang ET -owner-email <admin> \
    -examples testdata/starter-examples/et-examples-v1.tsv -replace
```

Forms are resolved to lemmas through the dictionary and ranked by summed
token mass across inflections; proper names are filtered. `-replace` deletes a
prior official deck with the same title+lang (same teardown as deleting it
from the admin UI) before reseeding, so reseeding never leaves a duplicate
deck behind. Without `-replace`, a same-title deck already existing only
prints a loud warning and still creates a duplicate - pass the flag whenever
you're intentionally reseeding.

Count bare-word fallbacks as well as total entries. In the [December
rehearsal](launch-readiness/2026-12-31-local-alpha.md#learner-results),
seeding with the supplied examples left 210 Finnish and 236 Estonian
cards without a sentence. Sign up as a fresh learner per language, add
the deck, inspect the first card and its definition and save a rating.
Do not replace an in-use deck without protecting subscriptions and study
progress. Seeding alone cannot close the quality gate.

## Pre-launch gate

Before announcing the instance, complete the "Release Verification" section of
[`GO_LIVE_CHECKLIST.md`](GO_LIVE_CHECKLIST.md) against this host - including
`make live-api-smoke` pointed at the live server - and pre-register every
`FINNESTDB_ADMIN_EMAILS` address with `bin/resetpassword -create`. Then seed
the starter decks (above).
