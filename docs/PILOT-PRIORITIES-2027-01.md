# Pilot Priorities — January 2027

**Updated:** 2026-12-24, `main@134c6fa3f`. **First written:** 2026-12-22 on `main@102c7cbad`;
the [evidence](#evidence-2026-12-22) is from that commit unless a date says otherwise.
**Question:** what must close before real users put real data on SesameFS?

This page orders the work and collects what we know, for the whole team. Status per issue
stays in [KNOWN_ISSUES](./KNOWN_ISSUES.md): search there for any `ISSUE-…` below. This page
closes no issue and no gate: PRE-GC/A1 stay OPEN and `GC_ENABLED=false` stays on every replica.
Background reading is in [related documents](#related-documents).

## Verdict

**Not ready today, for either phase.** Of the nine items of phase 1, 8 is closed, 3 closes with the
login change of 2026-12-31, and the main part of 1 is merged (#356). The
pull requests merged since the first version fixed access control, which mostly serves
phase 2 and closes phase 1, item 8: [what changed](#what-changed-since-the-first-version).

The main path works: login, upload, download, sharing, trash and desktop sync across three
regions. But five defects can lose a file, block a user or leave the data without a way back:

1. On one geographic domain, a web upload whose chunks reach two regions answers
   `200 {"success":true}` and **the file does not exist**. Reproduced again on 2026-12-23.
2. Two people saving the same file from the desktop client leave the second one stuck: that
   client **stops syncing the whole library**.
3. No backup or restore procedure exists. A drill on this code shows that one is feasible.
4. The table key that makes regions block each other can only be changed cheaply **before
   real data arrives**.
5. One user with read access can restart a region's backend with one kind of request.

Items 1–4 block the internal phase. Item 5 is [accepted for internal users only](#accepted-for-this-phase)
and blocks invited ones.

**Next step:** merge [D1](#d1-in-detail) and recreate the keyspaces, because everything after it
assumes they will not be recreated again.

## Premises

Maintainer decisions, 2026-12-22, and the upload flow, 2026-12-23. They replace the "disposable pilot" of
[2026-11-06](./PROD-READINESS-VERIFICATION-20261106.md#maintainer-decisions-2026-11-06).

| Decision | Consequence |
|---|---|
| Pilot data must survive | Backup and restore become a prerequisite. The first real upload freezes `001`. The environment can no longer be rebuilt, so enabling GC later needs an [assessment of the existing data](./X1-CRITICAL-PATH.md#first-production-deployment-contract) as well as PRE-GC/A1 |
| Internal users first, then invited customers | Two closing lists. Invited users do not start until the second one closes |
| Web and Seafile desktop from the first day | Mobile, SeaDrive and OnlyOffice are out of this list |
| Large web uploads use [web block upload](#web-uploads-two-mechanisms) | It is off in production today and has its own closing list |
| Three regions, one geographic domain | State held per process becomes a defect in normal use, not only with several backends |

## Decisions needed first

**D1 is approved (2026-12-28); the other five are pending** and the maintainer decides them. The
recommendation is a proposal.

| # | Decision | Recommendation and trade-off |
|---|---|---|
| D1 | Rekey `libraries` to `((org_id, library_id))` ([option B](./HOTPATH-PAXOS-CHARACTERIZATION.md#option-b-study-2026-12-08)) | **Do it before real data.** Afterwards it needs a new table and a data copy. It touches the HEAD path, so X1 evidence must be re-run, and the study's evidence list is still owed. It also needs a decision on [SAI](#d1-in-detail). If refused, record that concurrent writers of one organization in different regions will see failures |
| D2 | Uploads that still travel in chunks | **Never answer success without a file, whatever else is chosen**, and make the upload link name a regional host. The alternative, shared chunk storage, has no regional hostname but is a larger change. Block upload does not remove this decision: folders, encrypted libraries and public links [stay on chunks](#web-uploads-two-mechanisms) |
| D3 | Desktop conflicts: two edits, an edit against a deletion, the same new name, a file against a folder | **Never drop content.** With two contents, publish the second as a conflict copy; with an edit against a deletion, keep the edited file. First confirm the naming and behaviour the official client expects. Leaving `503` protects the content but blocks the user |
| D4 | Recovery targets: how much data may be lost and how long a restore may take | Needed to size backup frequency. Daily is a starting proposal, not a measured need |
| D5 | May an `rw` recipient reshare a library? (`ISSUE-FILESHARE-RW-RECIPIENT-RESHARES-01`) | **No**, unless the product wants it. It changes behaviour for existing sharers |
| D6 | Deletion for invited customers while GC is off | **Tell them in writing** that deleted content stays in storage and its space is not recovered. Changing that needs PRE-GC/A1 **and** the assessment of the pilot's data, which has not started, or a separate erasure procedure |

### D1 in detail

**Approved on 2026-12-28 and [implemented](./HOTPATH-PAXOS-CHARACTERIZATION.md#option-b-implementation-2026-12-28);
pending merge.** The purge check scans the canonical table and no index was added. The text below is
the question as it was put to the team.

- **Problem.** Publishing a change to a library updates one row of `libraries` with a Cassandra
  transaction (Paxos), which is serialized per partition. The partition is the organization, so
  all libraries of a company wait for each other in every region
  (`ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`).
- **Effect.** With about 80 ms between regions and 5 s timeouts, uploads from three regions into
  *different* libraries succeeded 24 and 31 times out of 36 in November. The rest
  returned an error.
- **Change.** One partition per library: `PRIMARY KEY ((org_id, library_id))`. The transactions on
  the HEAD keep their text. Of the 12 reads of a whole organization, four become point reads and
  eight need an index or a table scan.
- **Second question for the team.** May the check that runs before an organization is purged rely
  only on a Cassandra SAI index? The alternative is to scan the whole table: slower, but it reads
  the real rows and that check runs rarely. **Recommendation:** scan for that check, unless the
  study's distributed tests show that both give the same answer
  ([study](./HOTPATH-PAXOS-CHARACTERIZATION.md#the-organization-hard-delete-guard-needs-an-authoritative-read)).
- **Why now.** Cassandra cannot change a primary key. Today it means recreating empty keyspaces;
  with real data it means a new table, rewritten statements and a data copy.
- **Measured (2026-12-28), with a prototype.** Three regions, *different* libraries: 58 of 72
  uploads with today's key, 72 of 72 with the new one
  ([record](./PAXOS-GRANULARITY-CHARACTERIZATION.md)).
- **What it does not fix.** The time of a single upload, or several regions writing to the *same*
  library: six people in two regions at office pace got 59 of 72 before and 60 of 72 after.
  A lock per file does not fix it either. Prototype fixes do: twelve people in three regions went
  from 50 of 144 to 216 of 216, still with waits
  ([causes and order](./PAXOS-GRANULARITY-CHARACTERIZATION.md#recommended-order)). It is separate work that does not need `001` open
  (`ISSUE-SEAFHTTP-UPLOAD-FINALIZE-LEASE-ERROR-500-01`), and whether the pilot can start without it is undecided.
- **Cost.** It touches the path that publishes files, so the X1 three-region suites must run again.

Design, options and required evidence:
[option B study](./HOTPATH-PAXOS-CHARACTERIZATION.md#option-b-study-2026-12-08).

## Web uploads: two mechanisms

| | Chunked upload (resumable.js) | Web block upload |
|---|---|---|
| Production today | **On, used for everything** | **Off** (`web_uploads.enable_web_block_upload: false`) |
| How it works | 8 MiB chunks kept in the memory and temporary disk of one backend | 8 MiB blocks identified by their hash and stored directly in S3; the session is in Cassandra |
| Used for | Everything the other one does not take. Files up to 8 MiB travel in one request and are not exposed to the loss | Only single files of **64 MB or more**, in unencrypted libraries, uploaded from the signed-in web |
| Never used for | – | Folder uploads, encrypted libraries, public share and upload links |
| Region change in the middle | **File lost, answers success**: 2 of 2 | File complete or a visible error: see below |

**Turning block upload on is necessary but not enough.** Files between 8 and 64 MB, folders,
encrypted libraries and public links would keep using chunks and could still be lost. The 64 MB
limit is a default in the web client (`blockUploadThresholdMB`) that the server never sends, so
no configuration lowers it.

### Checked on three regions (2026-12-23, `main@134c6fa3f`)

70 MB files. The session was created in one region, the blocks alternated between the three,
and the commit was sent to a second region and then repeated in the third:

| Case | Result |
|---|---|
| Block upload, no added latency | 3 of 3 complete, identical from the three regions; repeating the commit creates no second file |
| Block upload, about 80 ms RTT | 3 of 4 complete. The fourth failed **with an error** (`401`, then `409`): one region had not yet received the session, nor the new library |
| Same, commit sent right after the last block | `409` with the list of missing blocks in 2 of those 3; it passed when sent again. The web client handles that answer by uploading them again |
| Chunked upload, 20 MB, no added latency | 2 of 2 lost, every chunk `200` |

No block upload answered success without a file. The sample is small, it was driven by HTTP
requests and not by the browser, and the [clock limit](#limits) of this host applies.

### Before turning it on

Tracked as `ISSUE-WEB-BLOCK-UPLOAD-ROLLOUT-01`; the full checklist is in
[WEB-BLOCK-UPLOAD](./WEB-BLOCK-UPLOAD.md#known-issues--deferred-debts-tracked--gated-by-the-flag-being-off-in-prod).

1. ✅ **Abandoned uploads blocked the user.** After 8 cancelled or failed large uploads, that
   user got `429` for up to 48 hours. Closed in PR #354: the web gives the place back on
   cancel, on failure and when the page closes. A browser that dies still holds one.
2. ✅ **It could damage an existing folder or file** (`ISSUE-WRITE-ROUTES-ACCEPT-FILE-AS-PARENT-01`).
   Closed in PR #351: both requests now get `400`.
3. **Make the 64 MB limit configurable** and lower it so that every eligible file above one
   chunk uses blocks.
4. **Test it in a real browser**: large file, cancel, retry, closed tab, region change. Also
   check that a cancelled upload stops accepting blocks in every region.
5. Recheck the `block id mapping conflict` diagnosis (item 20 of that list).
6. ✅ **A folder it could not read was taken as empty** (`ISSUE-UNREADABLE-FOLDER-AS-EMPTY-01`,
   P1). Closed in PR #352: the commit gets `503` and the client retries it.

## Phase 1: before internal users

In this order. D1 comes first because it recreates the keyspaces.

| # | Close | Done when | Evidence today |
|---|---|---|---|
| 1 | D1, then freeze `001` (`ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`) | Option B merged with its evidence, or refused in writing; later changes go in `002+` | Docker: with about 80 ms RTT, 28 of 36 uploads from three regions to different libraries succeeded, 8 returned 500; see [limits](#limits) |
| 2 | Backup and restore (`ISSUE-BACKUP-RESTORE-MISSING-01`) | Scheduled Cassandra and bucket backup stored outside the three hosts, secrets included; a restore from it on a clean environment; an alert when it fails | Docker: [drill](#backup-and-restore-drill) recovered 283 of 283 files. No script or runbook exists |
| 3 | **Done on merge (2026-12-31).** Login and desktop SSO state in Cassandra (`ISSUE-OIDC-PKCE-STATE-NODE-LOCAL-01`, `ISSUE-SSO-PENDING-TOKEN-NODE-LOCAL-01`) | Both flows pass when started in one region and finished in another | Before: web login `401 state not found`; the desktop client waited forever while its browser showed success |
| 4 | Web uploads (`ISSUE-UPLOAD-CHUNK-MULTINODE-01`, `ISSUE-WEB-BLOCK-UPLOAD-ROLLOUT-01`, `ISSUE-WRITE-ROUTES-ACCEPT-FILE-AS-PARENT-01`, `ISSUE-UNREADABLE-FOLDER-AS-EMPTY-01`, `ISSUE-DESKTOP-EMPTY-FILE-DOWNLOAD-01`) | No path answers success without a file; block upload is on with its [list](#before-turning-it-on) closed; D2 done for what stays on chunks; no write route accepts a file as the destination folder (**done**, PR #351) or publishes over a folder it could not read (**done**, PR #352); an empty file from a desktop client can be downloaded from the web, alone and in a ZIP (**done**, PR #353) | Docker: chunks lost in 4 of 4 attempts over two days; block upload [survives a region change](#checked-on-three-regions-2026-12-23-main134c6fa3f) |
| 5 | Desktop conflict (`ISSUE-SYNC-CONFLICT-CLIENT-STUCK-01`, new) | With two real clients, each case of D3 loses no content and both keep syncing | Docker, `seaf-cli`, two edits of one file: stuck in 2 of 2 runs, across regions and inside one region. The other cases reach the same `503` in the code; not reproduced |
| 6 | Repair and lost-host runbook (`ISSUE-CASSANDRA-REPAIR-RUNBOOK-01`) | Repair scheduled within `gc_grace_seconds`; the replacement steps written and rehearsed on the real deployment | Docker: repair finished; replacing a lost node failed with one method and worked with [another](#losing-a-region) |
| 7 | Monitoring, alerts and memory limits (`ISSUE-PROD-COMPOSE-NO-MEMORY-LIMIT-01`) | Memory limits for the backend and Cassandra on every host, checked on the real deployment. Alerts on backend restarts, `/ready`, external `/api2/ping` per region, disk, bucket size, backup age, clock offset and 5xx rate. Host clocks disciplined by NTP without steps | Read: metrics exist, no alert stack ships. `/ping` answers 200 with the backend down (`ISSUE-HEALTH-PING-FALSE-OK-01`) and upload failures log at `INFO` (`ISSUE-LOG-PRINTF-LEVEL-01`) |
| 8 | **Done.** Access fixes: tags ([#346](https://github.com/Sesame-Disk/sesamefs/pull/346)), then groups, trash and restore jobs ([#347](https://github.com/Sesame-Disk/sesamefs/pull/347)) | Both merged, with their tests and the integration suite passing | `ISSUE-TAG-ROUTES-NO-AUTHORITY-01`, `ISSUE-GROUP-LIBRARY-DELETE-NO-AUTHORITY-01`, `ISSUE-APIKEY-GROUP-MUTATION-SCOPE-01`, `ISSUE-APIKEY-TRASH-ADMIN-SCOPE-01`, `ISSUE-RESTORE-JOBS-NO-AUTHORITY-01` |
| 9 | Clean start and acceptance | Keyspaces and buckets recreated, nothing carried over; the acceptance list below passes on the real three regions | Not run |

### Accepted for this phase

Stated to the users: an upload takes about 2.7 s at 80 ms RTT and
took 3.3–11.9 s on the real regions in November (`ISSUE-HOTPATH-GLOBAL-PAXOS-01`); do not
permanently delete a library while someone may be restoring it
(`ISSUE-GC-HARD-DELETE-LEASE-NONFENCING-01`); deleted data keeps using storage.

**`pack-fs` memory** (`ISSUE-SYNC-FSID-WORK-AMPLIFICATION-01`), accepted by the maintainer on
2026-12-24 for internal users only. It replaces the acceptance of 2026-11-06, which was for
disposable data. Exposure: one user with read access can restart a region's backend and interrupt
everyone using it. Conditions: memory limits on every host (item 7), so that Cassandra on the same
host is not affected, and no invited user until phase 2, item 2 closes.

### Open P1 issues that this phase avoids instead of fixing

They do not block internal users **only while these limits hold**. Lifting one brings its issue
into phase 1.

| Limit during phase 1 | Issue it avoids |
|---|---|
| Issue no API keys | Desktop sync tokens survive the revocation of their key (`ISSUE-APIKEY-REVOKE-SYNC-TOKEN-SURVIVES-01`) |
| Do not use custom share permissions | Desktop sync ignores their flags, for example "no download" (`ISSUE-SYNC-IGNORES-CUSTOM-PERMISSION-FLAGS-01`) |
| Keep OnlyOffice off | A second person opening a document can make the first one's save fail (`ISSUE-ONLYOFFICE-SAVE-BOUND-TO-LAST-OPENER-01`, `ISSUE-ONLYOFFICE-CONFIG-NO-AUTHORITY-01`) |
| Tell users that a recipient with write access can share further | `ISSUE-FILESHARE-RW-RECIPIENT-RESHARES-01`, decision D5 |

## Phase 2: before invited customers

| # | Close | Done when | Evidence today |
|---|---|---|---|
| 1 | Links to libraries the caller cannot open (`ISSUE-APIKEY-LEGACY-SHARE-LINK-CREATE-01`) | **Done**, [#345](https://github.com/Sesame-Disk/sesamefs/pull/345) | The legacy route applies the v2.1 checks |
| 2 | `pack-fs` memory (`ISSUE-SYNC-FSID-WORK-AMPLIFICATION-01`, `ISSUE-SYNC-METADATA-CONCURRENCY-01`) | Work and memory bounded per request and per node, and stopped when the client leaves | Docker: 9 requests from a reader killed the backend at its 4 GiB limit (kernel OOM). They kept running after the clients had disconnected |
| 3 | API-key scope on every mutating route ([debt §14](./TECHNICAL-DEBT.md#14-api-key-scope-hardening-follow-up-2026-04-04)). **Partly done**: content, library and share-link writes in #345. Open: `ISSUE-APIKEY-REVOKE-SYNC-TOKEN-SURVIVES-01`, `ISSUE-APIKEY-LEAVE-SHARE-REPO-SCOPE-01`, `ISSUE-APIKEY-SMARTLINK-CREATE-SCOPE-01`, and the rest of the debt list. Tags, groups and trash are phase 1, item 8 | A route-by-scope test matrix covers every mutation. Until then, issue no API keys to invited users | Each fix has a test that fails without it |
| 4 | Share authority (D5, `ISSUE-SYNC-IGNORES-CUSTOM-PERMISSION-FLAGS-01`, `ISSUE-FILESHARE-LIST-NO-AUTHORITY-01`, `ISSUE-CUSTOM-SHARE-PERMISSION-GET-NO-AUTHORITY-01`, `ISSUE-BLOCK-CROSS-LIBRARY-READ-01`) | Each has a test for a user without access | Docker, except the last one, which was only read in the documents |
| 5 | Permanent delete against restore (`ISSUE-GC-HARD-DELETE-LEASE-NONFENCING-01`) | The final batch proves it still owns the lease | Documented; not reproduced |
| 6 | Frontend dependencies | The 2 critical and the reachable high advisories fixed or shown unreachable. #324 cannot merge as it is: `seafile-js` 0.2.241 drops two calls the system-admin pages use | Scan: 2 critical, 21 high in production dependencies, among them stored XSS in `@seafile/sdoc-editor` |
| 7 | CI on every PR | Unit, integration and frontend suites run without a person | Read: no workflow in the repository |
| 8 | Customer onboarding (`ISSUE-ACCOUNTS-PROVISIONING-RUNBOOK-01`) | A written path creates an organization and its users; one organization per customer | Docker: unknown users are refused; a superadmin can create platform users |
| 9 | Record of who granted access (`ISSUE-AUDIT-TRAIL-INCOMPLETE-01`) and D6 | Grants and link creation logged; the deletion statement delivered | Documented |
| 10 | Screens that promise what does not happen (`ISSUE-TRASH-CLEAN-01`, `ISSUE-LIB-RETENTION-01`, `ISSUE-SHARELINK-DIR-TRAILING-SLASH-404-01`) | Hidden or fixed | Docker: "Clean trash" answers success and removes nothing with GC off; "Don't keep history" reads back as "keep all"; links to a shared folder return 404 |

## What changed since the first version

| Merged | What it fixed | Moves this plan |
|---|---|---|
| [#345](https://github.com/Sesame-Disk/sesamefs/pull/345) | Read-only keys and tokens of other libraries could write content; legacy links could be created without access | Phase 2, item 1 and part of 3 |
| [#348](https://github.com/Sesame-Disk/sesamefs/pull/348) | Custom share permissions granted more than the selected flags | Phase 2, part of 4 |
| [#349](https://github.com/Sesame-Disk/sesamefs/pull/349) | Public link uploads could land outside the link's folder, and an upload could replace a file with a folder | Data protection; not a listed item |
| [#346](https://github.com/Sesame-Disk/sesamefs/pull/346) | Any signed-in user with a library ID could read and change its tags | Phase 1, half of item 8 |
| [#347](https://github.com/Sesame-Disk/sesamefs/pull/347) | Any group admin could send any library of the organization to the trash; group changes, other users' trash and restore jobs did not check enough | Phase 1, the other half of item 8 |

## Open pull requests

| PR | Recommendation |
|---|---|
| [#324](https://github.com/Sesame-Disk/sesamefs/pull/324), [#325](https://github.com/Sesame-Disk/sesamefs/pull/325) frontend dependencies | Phase 2, item 6. #324 cannot merge as it is |
| [#320](https://github.com/Sesame-Disk/sesamefs/pull/320) GC retention report | Not needed for the pilot |

**New authorization findings** go to KNOWN_ISSUES with their severity and wait for phase 2,
unless an ordinary user can lose data. Otherwise phase 1 keeps waiting.

## Fix along the way

`ISSUE-TAG-CLEANUP-COUNTER-BATCH-01`, the other open tag issues in
[KNOWN_ISSUES](./KNOWN_ISSUES.md#issue-tag-id-allocation-race-01-tags-created-at-the-same-time-overwrite-each-other)
(one PR; `ISSUE-TAG-ID-ALLOCATION-RACE-01` first), `ISSUE-DEFAULT-REPO-01` (a new user sees no library),
`ISSUE-FRONTEND-SECURITY-HEADERS-01`, `ISSUE-DEPLOY-CENTRAL-NGINX-REFERENCE-01`,
`ISSUE-LIBRARY-LATE-UPDATE-PARTIAL-ROW-01`, `ISSUE-LIBRARY-ORG-READ-ERRORS-AS-EMPTY-01`, six
reachable `excelize` advisories without a tagged fix.

**Not needed for this pilot:** enabling GC and its PRE-GC/A1 work, mobile, SeaDrive,
OnlyOffice, antivirus, cold storage, email notifications, new admin features.

## Acceptance on the real deployment

1. Web and desktop login, started in one region and finished in another.
2. Web uploads of 20 MB and 100 MB, a folder and an encrypted library, each with a region
   change in the middle: the file is complete or the user sees an error.
3. Two real desktop GUI clients in different regions, including each conflict case of D3.
4. Three regions writing in one organization at once; record the failure rate and times.
5. One region stopped for an hour while the others write, then repaired. Files written meanwhile
   open from the region that was down. `ISSUE-LIBRARY-HEAD-ADOPTED-TREE-VISIBILITY-01` records a
   related gap: a region can adopt a library's HEAD without proof that its files are visible there.
   Not reproduced; this test does not close it.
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
- The logs of these runs are not published, so the figures here are a report, not evidence that can
  be checked from the repository. The harness allows repeating the matrix.
- Not run: real DNS, TLS, the desktop GUI, mobile, OnlyOffice, long runs, large libraries and
  the real deployment.
- Two entries are out of date and are corrected with this page: starring a deleted library is
  refused (`ISSUE-LIB-DELETED-FENCE-01`), and tenant users cannot reach platform
  statistics (`ISSUE-ORG-STATS-SCOPE-01`).

## Related documents

| Topic | Document |
|---|---|
| Status and detail of every issue; open work by date | [KNOWN_ISSUES](./KNOWN_ISSUES.md), [OPEN-WORK-INDEX](./OPEN-WORK-INDEX.md), [CURRENT_WORK](../CURRENT_WORK.md) |
| D1: why regions block each other, options, option B | [HOTPATH-PAXOS-CHARACTERIZATION](./HOTPATH-PAXOS-CHARACTERIZATION.md) |
| Replicas per region and what each layout tolerates | [CASSANDRA-TOPOLOGY-OPTIONS](./CASSANDRA-TOPOLOGY-OPTIONS.md) |
| Web block upload: design and enablement checklist | [WEB-BLOCK-UPLOAD](./WEB-BLOCK-UPLOAD.md) |
| Desktop protocol, for D3 | [SEAFILE-SYNC-PROTOCOL](./SEAFILE-SYNC-PROTOCOL.md) |
| Previous verification and three-region rehearsal | [PROD-READINESS-VERIFICATION-20261106](./PROD-READINESS-VERIFICATION-20261106.md), [how to repeat it](../scripts/rehearsal/prod-3dc/README.md) |
| Deployment | [DEPLOY](./DEPLOY.md) |
| Roles, plans and API-key debt | [ROLES-AND-PERMISSIONS](./ROLES-AND-PERMISSIONS.md), [PLANS-AND-PERMISSIONS](./PLANS-AND-PERMISSIONS.md), [debt §14](./TECHNICAL-DEBT.md#14-api-key-scope-hardening-follow-up-2026-04-04) |
| Why deletion does not erase yet (D6) and GC gates | [X1-CRITICAL-PATH](./X1-CRITICAL-PATH.md) |
| Tests and how to run them | [TESTING](./TESTING.md) |
| Wider v1 plan, dated August 2026 | [V1-PRODUCTION-ROADMAP](./V1-PRODUCTION-ROADMAP.md) |
