# FinnEst local launch rehearsal, 31 December 2026

**Hold public launch.** Both languages support the core study loop, but both
starter decks gave a new learner a poor first card. Dependency checks also
failed. At high load, many signed-in parses received a busy response. The
[launch ledger](../../TODO.md#alpha-launch-issue-ledger) tracks the fixes.

Tested [the December Mac release](https://github.com/sagarinbabel/finnestdb/commit/9e14664ae204323ff6c93f9916c948f7e3d47d6d)
on Apple silicon. The release owner used Chromium with real accounts, a
private restore and local HTTPS. The walkthrough included a visual review of
first screens. This was an agent assessment. The small sample cannot establish
the 95% quality target or replace a human launch decision. No public traffic
or public host was involved.

## Learner results

The [18-case manifest](../../testdata/first-experience-rc/manifest.json)
supplied the texts. The release pack runs eight parser cases and ten browser
cases. Four browser placeholders correspond to cases the parser runs.
Real browser requests supplemented the mocked browser cases.

| Step | Finnish, 1280 × 840 | Estonian, 390 × 844 |
|---|---|---|
| Anonymous paste and explore | 33 tokens. Word list and noun filter worked. | 35 tokens. Same controls and no saved parse. |
| Register and inspect own text | 23 tokens. History stayed empty until save. | 23 tokens. History stayed empty until save. |
| Save, rate and check the account | One deck and one review. The card showed *minuuttia*, *minuutti* and a definition. | One deck and one review. *Kassajärjekord* had context and a definition marked ET. |
| Import and reload | Five confirmed words. | Three confirmed. *koer* and *sööma* stayed pending and did not inflate counts. Choosing the noun and verb respectively in Inspect gave all five expected entries after reload. |
| Ambiguity | The kuusi, tuli and voi examples opened multiple choices. | The homograph example showed multiple choices. The parser returned the expected tulema, kuusk and kuus analyses. |
| Feedback and History | Flagging created a second retained item. | Flagging created a second item. History explained the 30-day policy. |
| Admin and sign-out | The operator quarantined and restored a matching item. Sign-out ended the session. | Same result. Each isolated deck returned a review card before and after quarantine and no card during it. |
| Fresh starter account | Top 1000 subscription and review worked. First card was *ok*, labeled a noun, with “No gloss yet”. | Subscription and review worked. First card was *ga* with “Ga” as its explanation. |

The earlier [release](https://github.com/sagarinbabel/finnestdb/pull/351)
also verified all 36 actual catalog texts, credits and repeated submissions.
Opening a reading after marking a word Known preserved the selected credit.
The walkthrough helper initially used the session-only response for review
counts and expected the proposal confirmation for a flag. Corrected both
test assumptions and repeated both journeys with fresh accounts.

**Serious first impression.** Both starter cards repeated a bare word as a
sentence. Of 1,000 entries per deck, 210 Finnish and 236 Estonian examples
exactly matched the surface alone. A separate seed using the supplied TSVs
again produced 790 Finnish and 764 Estonian examples. Ensure the first reviews
offer useful context and meanings. Count coverage and sample the actual cards
before accepting a new seed. Preserve subscriptions and study history.

**Minor findings.** The Estonian feedback fixture showed *Laulis* as
*Lauli*, a proper noun. Review the analysis with the language reviewer.
Flagging and quarantine worked. The narrow word table crowds the occurrences
and status headings and the Estonian import box shows Finnish example words.
Both flows remained usable. Anonymous pages also requested the signed-in
catalog and received 401 responses without interrupting the demo.

## Local operational results

- The release bundle matched the served assets. A production-mode replica
  with both binary tables refused missing and undersized databases with exit
  78. It served the restore with 26,826,071 Finnish and 6,256,916 Estonian
  forms. Doctor found both frequency baselines. Reloaded correction guard
  data on the copy matched all 255 Finnish and 112 Estonian reference rows.
- Validated the shipped Caddyfile with Caddy 2.11.9. Used loopback ports,
  a local certificate and a private upstream for the HTTPS rehearsal.
  Health and home returned the policy headers. Verified gzip, cache
  revalidation, matching JS bytes and version, and excluded development
  paths. Three proxy fixtures checked untrusted and trusted forwarding.
  Sampled access logs carried durations and status, redacted cookies and
  did not contain the tested text or passwords.
- The 15 API smoke checks passed on a separate local HTTP process. Real
  HTTPS sign-ups set Secure, HttpOnly, SameSite=Lax cookies. A non-admin
  request to the users API was denied. Pre-registered a test operator.
  Password reset revoked both test learners' old sessions. Fresh logins
  succeeded and deletion removed the accounts and related learner records.
- The online WAL backup produced a 946,039,863-byte archive. The restore
  passed SQLite integrity and release checks, with all prior learner records
  accounted for across 14 tables. A small Sunday simulation retained the
  newest seven daily and four weekly backups. Allow about 22 GB just for
  twelve such archives, the live database and a working copy, plus headroom
  for WAL, growth, logs, the system and a rollback. Service and timer
  templates referenced the staged executables. The persistent backup and
  purge schedules were 03:15 and 04:00 UTC respectively.
- On the restore, the dry run identified five expired texts, including two
  aged test cases. The purge cleared exactly those five, preserved newer
  text and left the compared study, feedback and correction records unchanged.
  A second dry run found zero. Never use a developer database with local
  accounts or study history as the public seed.
- The slow-transfer probe passed direct and proxied 8 MiB responses and
  all three stall and recovery checks. Anonymous basic parses of 299,970
  Finnish and 299,978 Estonian characters succeeded. A 300,001-character
  request was refused. These were individual requests.
- Both parser comparisons ran with Omorfi and EstNLTK. Across 14 datasets,
  10,827 cases and 113,208 comparisons per mode, basic and custom outputs
  matched the frozen December comparison reference. Local catalog
  regeneration passed. The current GitHub workflow lacks that check.
- The same app revision had 514 Chromium passes and four placeholders,
  1,202 Go test and subtest passes and three optional Finnish analyzer skips,
  599 store/API race passes, 47 Rust passes and clean vet. Additional auth
  race checks and 67 focused guard checks passed in this rehearsal.

## Capacity

Ran the repository load generator against an isolated, direct local server.
The mix was 50% anonymous parsing, 30% signed-in parsing and 20% study reads.
Local parse rate ceilings were raised for the single load source only. Each
stage ramped for five seconds. The first three ran for 18 seconds each and
the last for 30 seconds. Other local checks overlapped some stages.

| Users | Requests | Busy responses | Anonymous parses busy | Signed-in parses busy | Deck / review p95 in ms |
|---:|---:|---:|---:|---:|---:|
| 50 | 7,338 | 0 | 0% | 0% | 140 / 133 |
| 200 | 7,924 | 698 | 23.7% | 0% | 390 / 408 |
| 500 | 9,584 | 2,673 | 47.2% | 50.4% | 726 / 908 |
| 1,000 | 19,767 | 10,351 | 73.8% | 80.8% | 1,382 / 2,071 |

No deck or review read failed. Health returned 200 after load. The smaller
anonymous pool helped at 200 users, but signed-in traffic had a higher
rejection share in both larger runs. The client counts 503 separately from
other errors. The application log contained no matching 503 events. Monitor
proxy status and latency. Tune and repeat on the proposed host before launch.

## Dependency gate

The repository scan flagged 22 Go standard-library advisories. The server
source scan alone flagged 16 with Go 1.25.12. These overlap. The locked Rust
parser includes serde_json 1.0.145 with three advisories. npm audit reported
zero. The scans alone cannot establish exploitability. Rebuild with
a supported patched Go release and update the Rust lockfile, then rerun the
scans, parser comparisons and learner checks. See
[Go's advisory](https://pkg.go.dev/vuln/GO-2026-7052) and RustSec reports
[0649](https://rustsec.org/advisories/RUSTSEC-2026-0649.html),
[0650](https://rustsec.org/advisories/RUSTSEC-2026-0650.html) and
[0659](https://rustsec.org/advisories/RUSTSEC-2026-0659.html).

## Still unverified

The release owner must rerun the [host runbook](../DEPLOYMENT.md) with
a clean launch database. The Mac could check service paths and timer settings
only. Linux library loading, systemd restart and timer execution, firewall,
public DNS and certificates, edge rules and real client attribution, capacity,
off-host recovery and delivered alerts remain outstanding. Preserve mail
records. Rate the pending readings, rerun the checks on the final candidate
and obtain the human launch decision before opening registration.
