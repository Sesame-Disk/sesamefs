# Pilot Priorities — January 2027

**Date:** 2026-12-22. **Code:** `main@102c7cbad`.
**Question:** what must close before real users put real data on SesameFS?

This page orders the work. Status per issue stays in [KNOWN_ISSUES](./KNOWN_ISSUES.md), where
every `ISSUE-…` below is described. It closes no issue and no gate: PRE-GC/A1 stay OPEN and
`GC_ENABLED=false` stays on every replica.

## Verdict

**Not ready today, for either phase.** The main path works: login, upload, download, sharing,
trash and desktop sync across three regions. But with the decisions below, five defects can
lose a file, block a user or leave the data without a way back:

1. On one geographic domain, a web upload whose chunks reach two regions answers
   `200 {"success":true}` and **the file does not exist**.
2. Two people saving the same file from the desktop client leave the second one stuck: that
   client **stops syncing the whole library**.
3. No backup or restore procedure exists. A drill on this code shows that one is feasible.
4. The table key that makes regions block each other can only be changed cheaply **before
   real data arrives**.
5. One user with read access can restart a region's backend with one kind of request.

Items 1–4 block the internal phase. Item 5 and the authorization items block invited users.

## Premises

Maintainer decisions, 2026-12-22. They replace the "disposable pilot" of
[2026-11-06](./PROD-READINESS-VERIFICATION-20261106.md#maintainer-decisions-2026-11-06).

| Decision | Consequence |
|---|---|
| Pilot data must survive | Backup and restore become a prerequisite. The first real upload freezes `001` |
| Internal users first, then invited customers | Two closing lists. Invited users do not start until the second one closes |
| Web and Seafile desktop from the first day | Mobile, SeaDrive and OnlyOffice are out of this list |
| Three regions, one geographic domain | State held per process becomes a defect in normal use, not only with several backends |

## Decisions needed first

| # | Decision | Recommendation and trade-off |
|---|---|---|
| D1 | Rekey `libraries` to `((org_id, library_id))` ([option B](./HOTPATH-PAXOS-CHARACTERIZATION.md#option-b-study-2026-12-08)) | **Do it before real data.** Afterwards it needs a new table and a data copy. It touches the HEAD path, so X1 evidence must be re-run, and the study's evidence list is still owed. If refused, record that concurrent writers of one organization in different regions will see failures |
| D2 | Chunked uploads on one domain | **Never answer success without a file, and make the upload link name a regional host.** The alternative, shared chunk storage, has no regional hostname but is a larger change |
| D3 | Desktop conflict on the same file | **Keep both versions: publish the second as a conflict copy**, after confirming the naming and behaviour the official client expects. Leaving `503` protects the content but blocks the user |
| D4 | Recovery targets: how much data may be lost and how long a restore may take | Needed to size backup frequency. Daily is a starting proposal, not a measured need |
| D5 | May an `rw` recipient reshare a library? (`ISSUE-FILESHARE-RW-RECIPIENT-RESHARES-01`) | **No**, unless the product wants it. It changes behaviour for existing sharers |
| D6 | Deletion for invited customers while GC is off | **Tell them in writing** that deleted content stays in storage. Erasure needs PRE-GC/A1 or a separate procedure |

## Phase 1: before internal users

In this order. D1 comes first because it recreates the keyspaces.

| # | Close | Done when | Evidence today |
|---|---|---|---|
| 1 | D1, then freeze `001` (`ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`) | Option B merged with its evidence, or refused in writing; later changes go in `002+` | Docker: with about 80 ms RTT, 28 of 36 uploads from three regions to different libraries succeeded, 8 returned 500; see [limits](#limits) |
| 2 | Backup and restore (`ISSUE-BACKUP-RESTORE-MISSING-01`) | Scheduled Cassandra and bucket backup stored outside the three hosts, secrets included; a restore from it on a clean environment; an alert when it fails | Docker: [drill](#backup-and-restore-drill) recovered 283 of 283 files. No script or runbook exists |
| 3 | Login and desktop SSO state in Cassandra (`ISSUE-OIDC-PKCE-STATE-NODE-LOCAL-01`, `ISSUE-SSO-PENDING-TOKEN-NODE-LOCAL-01`) | Both flows pass when started in one region and finished in another | Docker: web login `401 state not found`; the desktop client waits forever while its browser shows success |
| 4 | Chunked uploads (`ISSUE-UPLOAD-CHUNK-MULTINODE-01`) | D2 done; no path answers success without a file | Docker: lost in 2 of 2 attempts, all three chunks `200`. The web client uses 8 MiB chunks, so larger files are exposed |
| 5 | Desktop conflict (`ISSUE-SYNC-CONFLICT-CLIENT-STUCK-01`, new) | Two real clients edit one file, both versions survive and both keep syncing | Docker, `seaf-cli`: stuck in 2 of 2 runs, across regions and inside one region |
| 6 | Repair and lost-host runbook (`ISSUE-CASSANDRA-REPAIR-RUNBOOK-01`) | Repair scheduled within `gc_grace_seconds`; the replacement steps written and rehearsed on the real deployment | Docker: repair finished; replacing a lost node failed with one method and worked with [another](#losing-a-region) |
| 7 | Monitoring and alerts | Alerts on `/ready`, external `/api2/ping` per region, disk, bucket size, backup age, clock offset and 5xx rate. Host clocks disciplined by NTP without steps | Read: metrics exist, no alert stack ships. `/ping` answers 200 with the backend down (`ISSUE-HEALTH-PING-FALSE-OK-01`) and upload failures log at `INFO` (`ISSUE-LOG-PRINTF-LEVEL-01`) |
| 8 | Clean start and acceptance | Keyspaces and buckets recreated, nothing carried over; the acceptance list below passes on the real three regions | Not run |

**Accepted for this phase, stated to the users:** an upload takes about 2.7 s at 80 ms RTT and
took 3.3–11.9 s on the real regions in November (`ISSUE-HOTPATH-GLOBAL-PAXOS-01`); do not
permanently delete a library while someone may be restoring it
(`ISSUE-GC-HARD-DELETE-LEASE-NONFENCING-01`); deleted data keeps using storage.

## Phase 2: before invited customers

| # | Close | Done when | Evidence today |
|---|---|---|---|
| 1 | Links to libraries the caller cannot open (`ISSUE-APIKEY-LEGACY-SHARE-LINK-CREATE-01`) | The legacy route is removed or checks access like v2.1. Small: worth doing in phase 1 | Docker: a user without access created a link (`201`); v2.1 refuses (`403`) |
| 2 | `pack-fs` memory (`ISSUE-SYNC-FSID-WORK-AMPLIFICATION-01`, `ISSUE-SYNC-METADATA-CONCURRENCY-01`) | Work and memory bounded per request and per node, and stopped when the client leaves | Docker: 9 requests from a reader killed the backend at its 4 GiB limit (kernel OOM). They kept running after the clients had disconnected |
| 3 | API-key scope on every mutating route ([debt §14](./TECHNICAL-DEBT.md#14-api-key-scope-hardening-follow-up-2026-04-04), `ISSUE-APIKEY-SHARELINK-MUTATION-SCOPE-01`, `ISSUE-APIKEY-LEAVE-SHARE-REPO-SCOPE-01`, `ISSUE-APIKEY-SMARTLINK-CREATE-SCOPE-01`) | A route-by-scope test matrix covers every mutation. Until then, issue no API keys to invited users | Docker: a `read` key created and deleted a public link |
| 4 | Share authority (D5, `ISSUE-FILESHARE-LIST-NO-AUTHORITY-01`, `ISSUE-CUSTOM-SHARE-PERMISSION-GET-NO-AUTHORITY-01`, `ISSUE-BLOCK-CROSS-LIBRARY-READ-01`) | Each has a test for a user without access | Docker, except the last one, which was only read in the documents |
| 5 | Permanent delete against restore (`ISSUE-GC-HARD-DELETE-LEASE-NONFENCING-01`) | The final batch proves it still owns the lease | Documented; not reproduced |
| 6 | Frontend dependencies | The 2 critical and the reachable high advisories fixed or shown unreachable. #324 cannot merge as it is: `seafile-js` 0.2.241 drops two calls the system-admin pages use | Scan: 2 critical, 21 high in production dependencies, among them stored XSS in `@seafile/sdoc-editor` |
| 7 | CI on every PR | Unit, integration and frontend suites run without a person | Read: no workflow in the repository |
| 8 | Customer onboarding (`ISSUE-ACCOUNTS-PROVISIONING-RUNBOOK-01`) | A written path creates an organization and its users; one organization per customer | Docker: unknown users are refused; a superadmin can create platform users |
| 9 | Record of who granted access (`ISSUE-AUDIT-TRAIL-INCOMPLETE-01`) and D6 | Grants and link creation logged; the deletion statement delivered | Documented |
| 10 | Screens that promise what does not happen (`ISSUE-TRASH-CLEAN-01`, `ISSUE-LIB-RETENTION-01`, `ISSUE-SHARELINK-DIR-TRAILING-SLASH-404-01`) | Hidden or fixed | Docker: "Clean trash" answers success and removes nothing with GC off; "Don't keep history" reads back as "keep all"; links to a shared folder return 404 |

## Fix along the way

`ISSUE-TAG-CLEANUP-COUNTER-BATCH-01`, `ISSUE-DEFAULT-REPO-01` (a new user sees no library),
`ISSUE-FRONTEND-SECURITY-HEADERS-01`, `ISSUE-DEPLOY-CENTRAL-NGINX-REFERENCE-01`,
`ISSUE-LIBRARY-LATE-UPDATE-PARTIAL-ROW-01`, `ISSUE-LIBRARY-ORG-READ-ERRORS-AS-EMPTY-01`, six
reachable `excelize` advisories without a tagged fix.

**Not needed for this pilot:** enabling GC and its PRE-GC/A1 work, mobile, SeaDrive,
OnlyOffice, antivirus, cold storage, email notifications, new admin features.

## Acceptance on the real deployment

1. Web and desktop login, started in one region and finished in another.
2. A 100 MB web upload with a region change in the middle: the file is complete or the user
   sees an error.
3. Two real desktop GUI clients in different regions, including both editing one file.
4. Three regions writing in one organization at once; record the failure rate and times.
5. One region stopped for an hour, then repaired.
6. Last night's backup restored elsewhere and compared file by file.

## Evidence (2026-12-22)

`docker-compose.prod.yml` with the [three-DC harness](../scripts/rehearsal/prod-3dc/README.md),
images built from this commit, GC off, all on one host.

| Check | Result |
|---|---|
| Bootstrap and first migration | Converged on attempt 2; no backend restart |
| Cross-region matrix: login, plain and encrypted files, links, trash, restore, delete | 36 of 36 |
| Web UI in Chromium: login, library, 5 MB upload, identical download, share link | Pass |
| Two `seaf-cli` clients in two regions | 200 KB in 22 s, 20 MB in 42 s, different files at once merged; same file fails (phase 1, item 5) |
| User without access: list, create, rename, delete, upload, download | 403 in all |
| One upload at about 80 ms RTT | Median 2.7 s, the same as in November |
| `govulncheck` / `npm audit --omit=dev` | 6 reachable, all `excelize` / 46: 2 critical, 21 high |

Suites on the revision merged as #343 earlier the same day: unit, vet and race pass;
integration 582 pass, 0 fail, 76 skip; API 20 of 20, OIDC 1 of 1, sync 11 of 11. They were not
repeated for this document.

### Backup and restore drill

A snapshot of the `sesamefs` keyspace from one region's node, then a copy of the three buckets.
With GC off referenced blocks are not deleted, so taking Cassandra first leaves them all in the
later copy. Restored into a new one-node cluster and new buckets: schema from
`DESCRIBE KEYSPACE` with one DC, `nodetool import` of 62 tables with data out of 115, then the
backend. It reported ready, all 283 files in unencrypted libraries had the same SHA-256 as the
live system, and a new upload worked. Not covered: encrypted libraries, large data, a restore
to three regions, and writes that had not yet reached the node copied.

### Losing a region

With one region's Cassandra stopped, account, listing, download, upload, library creation and
links worked from all three regions, 18 of 18. Its data volume was then destroyed:

- Starting a new node with `replace_address_first_boot` failed on every attempt with
  `Unable to contact any seeds`. The cause was not isolated.
- `nodetool removenode`, then starting an empty node, joined, streamed the data and passed the
  same checks.

### Limits

- **Failure rates from this run are not reliable.** The Docker VM clock stepped about 3 s every
  33 s, and Cassandra dropped messages between nodes. Even with no added latency, 2 of 180 sequential
  uploads failed after 11 s, probably for that reason. November's idle-host
  runs gave 24 and 31 of 36 for the case in phase 1, item 1.
- Not run: real DNS, TLS, the desktop GUI, mobile, OnlyOffice, long runs, large libraries and
  the real deployment.
- Two entries are out of date and are corrected with this page: starring a deleted library is
  refused (`ISSUE-LIB-DELETED-FENCE-01`), and tenant users cannot reach platform
  statistics (`ISSUE-ORG-STATS-SCOPE-01`).
