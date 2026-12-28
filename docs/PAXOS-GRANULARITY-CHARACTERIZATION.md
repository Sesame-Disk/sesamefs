# Where the publication lock should sit: organization, library or file (2026-12-28)

**Status:** characterization only; no runtime or schema change. Decision
[D1](./PILOT-PRIORITIES-2027-01.md#d1-in-detail) stays with the maintainer. **Base:**
`main@de8335347`. **Issues:** `ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`,
`ISSUE-SEAFHTTP-UPLOAD-FINALIZE-LEASE-ERROR-500-01`. It adds the before-and-after
measurement that the [option B study](./HOTPATH-PAXOS-CHARACTERIZATION.md#option-b-study-2026-12-08)
owed, and answers a question raised in review: why not one lock per file, when many people
in different regions share a library?

## Findings

1. **People sharing a library across regions already get errors at office pace, and rekeying
   does not help them.** Six people, three in Europe and three in Asia, each uploading every
   10–30 s to one library: 59 of 72 uploads succeeded with today's key and 60 of 72 with one
   partition per library.
2. **Rekeying `libraries` per library removes the failures between different libraries.** Three
   regions at once, one library each: 58 of 72 before, 72 of 72 after. Folder creation: 52 of
   72 before, 72 of 72 after.
3. **A lock per file does not solve the shared library.** Every change still has to advance
   the library's single version (HEAD). In the raw model it behaves like today's key.
4. **All the upload failures inside one library stop at the finalize lease,** not at the HEAD. A
   lease attempt that times out can leave the lease held by nobody until it expires, 30 s
   later. No key of `libraries` changes that.
5. **No acknowledged change was missing** from the listing in any run.

**Recommendation:** approve the per-library key before `001` freezes, and treat the shared
library as separate work, starting with the lease. The key does not close any of the options
for that work.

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
  the finalize lease. Folder creation takes no lease and also fails in one library, so
  fixing the lease alone may move part of the failures to the HEAD.
- In every run the wall clock did not move against the monotonic one, and Cassandra dropped no
  internode message. Both had made December's earlier rates unreliable.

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
is **not a forecast of upload rates**. Three runs of 20 s; the last row ran twice.

| What is locked | Model of | Changes per second | Failed |
|---|---|---:|---:|
| A row in one organization partition | Today's key, one library each | 0.0 | 36 of 36–37 |
| One partition per library | Option B, one library each | 15.4–15.8 | 0 |
| One row for all | Today or option B, one shared library | 0.0 | 36 of 36–37 |
| **The file, then the library version** | **A lock per file** | **0.0–0.1** | **35–36 of 36–37** |
| One row, each region groups its waiting changes | Grouped publication | 0.6–0.7 | 21–29 of 37–43 |
| One row, one region publishes for all, still global `SERIAL` | One publisher per library | 12.3–12.7 | 0 |

## Why not a lock per file

- **One version per library.** Changing a file changes its folder, every folder above and
  the root. HEAD points to that root. Two files changed at once are two candidates for the
  same HEAD, and one must rebase on the other. File contents are already stored independently.
- **The desktop client depends on it.** The Seafile protocol asks for the library's HEAD and
  publishes a commit against it. History, snapshots, trash and restore use the same chain.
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
| Per-file lock | – | Not solved | New sync protocol, history and trash | Yes |
| Recover the lease after a timeout, and poll less often than every 25 ms | – | Untested; targets where every upload failed | Changes lease semantics; needs its own evidence | No |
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
- Not measured: desktop clients (`put-commit` and HEAD without the lease), chunked and block
  uploads, more than six people, large libraries, latency of lists, a region down, the X1
  suites on the new key and SAI against a scan. The rest of the
  [option B evidence list](./HOTPATH-PAXOS-CHARACTERIZATION.md#evidence-an-implementation-needs)
  is still owed.
- The logs are not published. The commands below repeat the measurement.

## Repeat it

See the [harness](../scripts/rehearsal/prod-3dc/README.md) for requirements. One series takes
about 16 minutes: shapes run one after another because running them together would change
the result.

```bash
R=scripts/rehearsal/prod-3dc/rehearse.sh
$R up && $R latency add 40 && $R writers A1 ; $R granularity-probe ; $R down
export REHEARSAL_SCHEMA=per-library
$R up && $R latency add 40 && $R writers B1 ; $R writers B2 ; $R down
```
