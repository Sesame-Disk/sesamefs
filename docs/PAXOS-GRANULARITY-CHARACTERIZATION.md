# Where the publication lock should sit: organization, library or file (2026-12-28)

**Status:** characterization only; no runtime or schema change. Decision
[D1](./PILOT-PRIORITIES-2027-01.md#d1-in-detail) was approved on 2026-12-28; PR #356 implements it. **Base:**
`main@de8335347`. **Issues:** `ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`,
`ISSUE-SEAFHTTP-UPLOAD-FINALIZE-LEASE-ERROR-500-01`. It adds the before-and-after
measurement that the [option B study](./HOTPATH-PAXOS-CHARACTERIZATION.md#option-b-study-2026-12-08)
owed, and answers a question raised in review: why not one lock per file, when many people
in different regions share a library?

## Findings

1. **People sharing a library across regions already get errors at office pace, and rekeying
   does not help them.** Six people in two regions, one upload every 10–30 s: 59 of 72 succeeded
   with today's key and 60 of 72 with one partition per library. With twelve people in three
   regions it falls to 50 of 144.
2. **Rekeying `libraries` per library removes the failures between different libraries.** Three
   regions at once, one library each: 58 of 72 before, 72 of 72 after.
3. **A lock per file does not solve the shared library.** Every change still has to advance
   the library's single version (HEAD). In the raw model it behaves like today's key.
4. **The shared library can be fixed without a new schema or protocol.** With prototype fixes on
   the per-library key, the twelve people got 216 of 216 and folder creation 108 of 108.
   [Three causes](#why-writes-to-a-shared-library-fail) have to be fixed together: fixing one
   moves the failures to the next.
5. **What remains is waiting, not errors.** One library publishes one change at a time. Twelve
   people wait 14 s in the median and up to 50 s if the upload lease is kept, and 6–8 s and up to 34 s without it.
6. **No acknowledged change was missing** from the listing in any run, and no prototype
   published a file twice.

**Recommendation:** merge the per-library key before `001` freezes. Fix the shared library as
separate runtime PRs in the [order below](#recommended-order). They do not need `001` open.

## Measurements

Three-DC rehearsal of the production compose on one Docker host, about 80 ms RTT between
Cassandra nodes, 5 s Cassandra timeouts, 64 KB files. Order: current key, per library twice,
current key, each group on a fresh cluster, so that a drift of the host does not read as an
effect of the key. Each cell adds two runs.

| Shape | Current key `((org_id), library_id)` | Per library `((org_id, library_id))` |
|---|---:|---:|
| One upload at a time | 24/24; median 2.7–2.8 s | 24/24; median 2.7 s |
| **Three regions at once, different libraries** | **58/72**; 4.4–4.8 s | **72/72**; 3.4–3.5 s |
| Three regions at once, same library | 38/72 | 38/72 |
| One region, three at once, same library | 72/72; 5.1–5.4 s | 72/72; 5.2 s |
| Create folders, three regions, different libraries | 52/72; 3.2–3.3 s | 72/72; 2.0–2.1 s |
| Create folders, three regions, same library | 49/72 | 52/72 |
| **Six people, two regions, same library, 10–30 s between uploads** | **59/72** | **60/72** |
| The same six people, one library each | 72/72 | 72/72 |

- Differences of a few uploads are noise at this sample size: in one library, two runs of the same key
  gave 22 and 16 of 36.
- **Errors that had published.** With the current key, 15 changes answered `500` and were
  in the listing: 7 uploads and 8 folders. With the per-library key, none. The user sees a
  failure and a retry creates a second copy. The code reports these as an unknown outcome;
  see `ISSUE-V2-UPLOAD-HEAD-CAS-TIMEOUT-500-01`.
- **Where uploads failed.** Different libraries: always the HEAD update. Same library: always
  the finalize lease. Folder creation takes no lease and also fails in one library, for
  [another reason](#why-writes-to-a-shared-library-fail).
- Cassandra dropped no internode message in any run. Drops had made December's earlier rates
  unreliable. **Whether the clock stepped is unknown:** the harness's check overflowed and always
  printed `clock_moved=0ms`. Fixed on 2026-12-29; the same Docker VM then stepped about 2.5 s
  every 35 s, which also makes the times here a few percent too low if it did so during these runs.

### The abandoned lease

While three regions uploaded to one library, `gc_leases` was read about every two seconds.
A live holder renews every 10 s, so its TTL should not fall below about 20 s. **6 of the 15 holders seen
counted down to expiry without a renewal.** Web uploads to that library wait meanwhile, which
matches successful uploads of 31–34 s. In the code, an acquisition error returns without releasing
the token (`acquireSeafHTTPDistributedUploadFinalizeLeaseWithIntervals`), although a timed-out
Cassandra transaction may have been applied. A release that times out leaves the same state:
3 were logged in that run. The split between the two causes was not measured.

### Raw model by lock position

Nine writers, three per region, change nine files as fast as they can, straight on
Cassandra: no lease, blocks, tree or identity claims. It compares shapes under saturation and
is **not a forecast of upload rates**. Four runs of 20 s; one publisher ran three times and
its variant without grouping once. The model compares totals, so it can show a loss but cannot
prove that every acknowledged change survived.

| What is locked | Model of | Changes per second | Failed |
|---|---|---:|---:|
| A row in one organization partition | Today's key, one library each | 0.0 | 36 of 36–37 |
| One partition per library | Option B, one library each | 15.3–15.8 | 0 |
| One row for all | Today or option B, one shared library | 0.0 | 36 of 36–37 |
| **The file, then the library version** | **A lock per file** | **0.0–0.1** | **35–36 of 36–37** |
| One row, each region groups its waiting changes | Grouped publication | 0.4–0.7 | 21–29 of 35–43 |
| One row, one region publishes for all, still global `SERIAL` | One publisher per library | 12.3–12.7 | 0 |
| The same, one change at a time | The publisher without grouping | 2.8 | 0 |

A single publisher removes the failures by itself; grouping gives the rest of the speed.

## Why writes to a shared library fail

| | What times out | Seen | What the user gets |
|---|---|---|---|
| 1 | **The finalize lease** of web uploads. Every waiter asks for it with a global transaction every 25 ms | Every failed upload: 16 of 36 with three regions at once, 94 of 144 with twelve people | `500`. If the timed-out attempt had taken the lease, nobody can upload for up to 30 s |
| 2 | **The identity claim of the empty folder.** All new folders contain the same object, so each creation claims the same row again | 21 of the 22 folder failures whose cause was logged | `500` |
| 3 | **The HEAD update.** The server asks whether its change was published, but does not retry when it was not. A timeout in the read phase is taken as a definite failure without asking | Hidden behind 1 and 2; the main cause once they are fixed | `500`, sometimes for a published change |

The web client retries a file upload on its own only after a `409`, and only once
(`frontend/src/utils/upload-finalization.js`). It never retries creating a folder: `onAddFolder` in
`frontend/src/pages/lib-content-view/lib-content-view.js` shows the error. So none of these is
retried. Cause 2 is new:
`ISSUE-EMPTY-FOLDER-IDENTITY-CLAIM-CONTENTION-01`.

### What each fix adds

Prototypes on the per-library key, about 80 ms RTT, each switched on separately in the same
cluster and run in alternating order. They exist only in the rehearsal
([patch](../scripts/rehearsal/prod-3dc/compose/shared-library.patch)).

- **Lease recovery:** after an error, ask again with the same token. If the row already holds it,
  the lease is ours. Retry the release too.
- **Longer waits:** 250 ms to 1 s with jitter, not 25 ms.
- **HEAD recovery:** after a timeout, read HEAD at `SERIAL` and walk its ancestors. Published:
  success. Never published: a normal conflict, which is already retried.
- **Claim read first:** look for the claim in the local region, and run the transaction only if it
  is missing. A claim is written once and never changed or deleted, so finding it is enough.
  The prototype also repeats the read and the transaction after an error, up to four tries with
  100–500 ms between them; today's code does not retry. Every "claim read first" result includes
  those retries. The read alone was not measured.
- **No lease:** publish with the HEAD transaction alone, as folder operations, OnlyOffice, block
  uploads and desktop clients already do.

| Three regions at once, one library | Succeeded | Median | Slowest |
|---|---:|---:|---:|
| Uploads, nothing fixed | 40/72 | 5.6–6.5 s | 32.7 s |
| Lease recovery | 72/72 | 9.5–12.7 s | 37.4 s |
| + longer waits | 72/72 | 6.4 s | 13.4 s |
| + HEAD recovery | 72/72 | 6.8–7.2 s | 14.5 s |
| No lease, HEAD recovery | 142/144 | 6.0–6.7 s | 13.8 s |
| **Folders**, nothing fixed | 91/144 | 2.7–4.5 s | 8.0 s |
| Claim read first | 49/72 | 3.7–4.7 s | 9.0 s |
| HEAD recovery, read timeouts included | 25/36 | 4.1 s | 8.4 s |
| **Claim read first and HEAD recovery** | **108/108** | 4.7–5.0 s | 11.2 s |

| Office pace, one library | Nothing fixed | Lease kept and fixed | No lease |
|---|---:|---:|---:|
| Six people, two regions | 63/72; 2.7–2.8 s | 72/72; 2.9 s | 72/72; 2.2 s |
| **Twelve people, three regions** | **50/144**; 4.7–5.3 s | **216/216**; 13.6–14.2 s, slowest 50 s | **216/216**; 6.3–7.6 s, slowest 34 s |
| Two regions upload, one creates folders, all at once | 63/72 | 108/108 | 72/72 |
| Six people, all sent to one region | 72/72; 2.8 s | – | – |

- Lists were checked after every run: nothing acknowledged was missing and nothing was
  duplicated. Without fixes, 2 folders of 144 answered `500` and were published; with the claim
  read alone, 4 of 72.
- The two failures without the lease were not lease or conflict failures. One was a HEAD read timeout that this
  prototype did not cover yet. The other was the install of a block, in a run where Cassandra dropped 21 messages.
- Without the lease, people collide more: a file needed up to 9 of its 20 attempts with twelve
  people. Each attempt writes a new commit and new folder objects. Larger groups were not measured.
- Sending everyone who uses a library to one region avoids the failures with no fix. The test did
  not add the longer distance from the user to that region.

### What a fix implies

| Area | Effect |
|---|---|
| Schema | None. `001` can freeze first. The prototypes were measured only on the per-library key |
| API and clients | No new fields or codes. Some answers change from `500` to success, or to an existing `409`. The web client retries that `409` for file uploads only; for a new folder the user sees the error and must try again. The desktop protocol does not change |
| HEAD recovery | One place, `UpdateLibraryHead`, serves 19 of the 21 callers; Sync has its own function for the other two. A blind retry is not enough: if the first attempt was published and another change followed, it would create a second copy |
| Claim read first, with retry | One function, `ClaimIdentityAuthorityAt`. Repeating the same claim is idempotent. The writers' protection stays: a missing claim still goes through the transaction, and a different digest is still a conflict |
| Lease | Only web uploads (`internal/api/seafhttp.go`). Its unit tests pin today's behaviour on errors and need changes |
| X1 | HEAD and claims are in the X1 evidence. The three-region suites and the mutation scripts that match these statements must run again |
| Tests to add first | A HEAD timeout that was applied, one that was not, and one applied and then superseded; a lease insert that timed out but was applied; two regions creating folders at once |

### Recommended order

1. **HEAD recovery**, read timeouts included, for v2 and Sync. It corrects a wrong answer today
   and the other steps depend on it. **Implemented for v2 on 2026-12-29**; Sync is separate, see
   [the issue](./KNOWN_ISSUES.md#issue-v2-upload-head-cas-timeout-500-01). It differs from the
   prototype: while HEAD is unchanged it repeats the same update instead of declaring it unpublished.
   Measured alone against `main`, three alternating runs each, 80 ms RTT, one library from three
   regions: folders 72/108 → 87/108; uploads 57/108 → 60/108, that is, no real change, because the
   lease still stops them. 13 HEAD timeouts: 5 were published and 8 had lost; none stayed unknown.
   `main` answered `500` once for a published folder; the new code, never.
   **Repeated on 2026-12-31** with the v2-only change: folders 79/108 → 83/108; uploads 56/108 →
   52/108, all 56 failures at the lease. Each version had 4 HEAD timeouts, none published: `main`
   answered `500` to the 4, the new code retried them. Take the gain in folders as small.
2. **Claim read first, with the retry that was measured.** Small, and with step 1 it fixes folder
   creation. Without the retry, measure it again.
3. **Lease recovery with longer waits.** It fixes uploads and keeps the queue that exists today.
4. **Then decide whether to remove the lease.** It was faster and it is less code, but it was
   added against upload races, and this record did not rerun those tests or larger groups.
5. **One publisher per library** only if one library needs more than about one change every two
   to three seconds. It needs a new component and a plan for when its region fails.

Without step 3, a cheaper interim measure is to answer a failed lease acquisition with `409`: it
happens before publication, so retrying is safe. It does not shorten the 30 s wait. Not measured.

## Why not a lock per file

- **One version per library.** Changing a file changes its folder, every folder above and
  the root. HEAD points to that root. Two files changed at once are two candidates for the
  same HEAD, and one must rebase on the other. File contents are already stored independently.
- **The desktop client depends on it.** The Seafile protocol asks for the library's HEAD and
  publishes a commit against it. History, snapshots, trash and restore use the same chain.
- **A per-file lock added on top of HEAD** needs no new protocol, but gains nothing: the HEAD
  still decides, one change at a time.
- **Without a HEAD,** a rename or move of a folder would span many rows with no single
  transaction, two people could create the same name, and the desktop protocol would have to
  be replaced.

Two people editing the **same file** is a different problem, which no lock position solves:
the second desktop client gets stuck (`ISSUE-SYNC-CONFLICT-CLIENT-STUCK-01`, pilot phase 1).

## What each option implies

| Option | Different libraries | Shared library | Cost | Needs `001` open |
|---|---|---|---|---|
| Keep the key | Fails across regions | Fails across regions | None now; a table copy later | – |
| **Per-library key** (B) | Fixed here | Unchanged | Eight organization reads need an index or a scan; X1 three-region suites must be repeated | **Yes** |
| Per-file lock, HEAD kept | – | Not solved | One more transaction per change | No |
| Per-file versions, HEAD removed | – | Not measured | New sync protocol, history and trash | Yes |
| **Fix lease, claim and HEAD handling** | – | **No failures up to twelve people; queues remain** | [Three runtime PRs](#what-a-fix-implies) with X1 evidence | No |
| Grouped publication per region | – | Weak in the model | New component on the upload path | No |
| One publisher per library, global `SERIAL` kept | – | Best in the model | Requests forwarded between regions, choice and replacement of the publisher | No |

The last row is not option C, which the maintainer excluded. C relied on `LOCAL_SERIAL`, where
two regions could each accept a different version. Here the global CAS still decides, so a
second publisher would be refused; the single publisher only avoids contention. Replacing it when its
region fails is not designed or tested.

## Limits

- One host, simulated latency between Cassandra nodes only, one Cassandra node per region.
  Real regions have higher latency, so these rates should not be promised to users. Other
  containers were running, lightly loaded.
- The per-library backend is a prototype that exists only in the rehearsal. It runs the same
  Go code, with one line of `001` changed and a SAI index on `org_id`. The cross-region
  functional matrix passed 36 of 36 on it. That does not show that the index is safe for
  the organization purge check.
- The first series of office runs with the prototypes sent no request, because of a fault in the
  script. It was discarded and repeated; such a run now ends as `INVALID`.
- The runs checked the names in the library against the acknowledged ones. They did not download
  the files to compare their contents.
- Not measured: desktop clients (`put-commit` and HEAD without the lease), chunked and block
  uploads, more than twelve people, a server that stops while it holds the lease, large libraries, latency of lists, a region down, the X1
  suites on the new key and SAI against a scan. The rest of the
  [option B evidence list](./HOTPATH-PAXOS-CHARACTERIZATION.md#evidence-an-implementation-needs)
  is still owed.
- The logs are not published. The commands below repeat the measurement.

## Repeat it

See the [harness](../scripts/rehearsal/prod-3dc/README.md) for requirements. One series takes
about 16 minutes: shapes run one after another because running them together would change
the result.

Run it from commit `dee1d1405`, the last one with the organization key. Since then the shipped key
is per library, `REHEARSAL_SCHEMA=per-library` no longer exists, and only the last block, from
`shared-library` on, runs on the current code. HEAD recovery is part of the shipped code since
2026-12-29, so `fix` no longer offers `head-recover`.

```bash
R=scripts/rehearsal/prod-3dc/rehearse.sh
$R up && $R latency add 40 && $R writers A1 ; $R granularity-probe ; $R down
export REHEARSAL_SCHEMA=per-library
$R up && $R latency add 40 && $R writers B1 ; $R writers B2 ; $R down
export REHEARSAL_SCHEMA=shared-library
$R up && $R latency add 40
$R fix none ; $R writers none same3 mkdir-same office-same office12
$R fix lease-recover,lease-backoff,claim-recover ; $R writers fixed same3 mkdir-same office-same office12
$R down
```
