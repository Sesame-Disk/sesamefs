# Hot-path Paxos characterization (2026-11-09)

**Status:** characterization, plus [option B, implemented on 2026-12-28](#option-b-implementation-2026-12-28).
The other options need a maintainer decision. **Issues:** `ISSUE-HOTPATH-GLOBAL-PAXOS-01` (registered here) and
`ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`. The per-block install stays with X4,
`ISSUE-UPLOAD-PER-BLOCK-PAXOS-01`, and its [X1/X4 record](./UPLOAD-PAXOS-HOT-PATH-X1-CHARACTERIZATION.md),
which owns its design constraints; this record only measures its count. **Test:**
`internal/integration/hotpath_paxos_characterization_test.go`, gate
`SESAMEFS_REQUIRE_HOTPATH_PAXOS_CHARACTERIZATION`.

**Update (2026-12-28):** option B was measured with a prototype, next to a lock per file and other
ways to share a library across regions: [granularity record](./PAXOS-GRANULARITY-CHARACTERIZATION.md).

Every conditional write (LWT) and every `SERIAL` read runs a Paxos round. Under global `SERIAL`
on three DCs, each round waits on another DC. This record counts those rounds on the two upload
routes clients use, says what each one protects, and lists the ways to take the rounds other
than the block install off the hot path.

## Measured shape

The test runs the production handlers in-process on a session with a query observer, against
real Cassandra 5.0.9 and MinIO. The count does not depend on topology, so one node is enough.
Repeated runs gave the same numbers; driver retries were 0. The counts are for one upload at
a time whose finalization ends within 10 s; see the finalize lease below. The test pins how
many rounds run on each table, not their Paxos domain: the "Paxos domain" column below comes
from the code, and switching one of those statements to `LOCAL_SERIAL` would not fail the
test.

| Route | Paxos rounds per request |
|---|---|
| Web upload, one request (`/seafhttp/upload-api`), new file in the root | 8 |
| Same, file two directories deep | 10 |
| Web upload, chunked (resumable.js), N new blocks, root | 7 + N |
| Desktop push (Sync), M new files with one block each, root | 2M + 4 |

In general, with N new blocks and a file d directories below the root:

| Operation | Web upload | Desktop push | Table and partition | Paxos domain |
|---|---|---|---|---|
| Block install (`InstallBlockMetadata`) | N | one per `put-block` | `blocks ((org_id, block_id))` | `SERIAL`, pinned |
| Finalize lease, acquire and release | 2, plus renewals and waiting; see below | 0 | `gc_leases`, row `upload-finalize:<repo>` | session default (`SERIAL` in prod) |
| Identity claim, per new fs object | d + 2 (file, each directory, root) | one per object in `recv-fs` | `identity_authority_claims ((library_id, kind, id))` | `SERIAL`, pinned |
| Identity claim and `SERIAL` read of the commit | 2 | 2 (`put-commit`) | same | `SERIAL`, pinned |
| HEAD CAS | 1 | 1 | `libraries ((org_id), library_id)`; since option B, `((org_id, library_id))` | `SERIAL`, pinned |

The HEAD CAS of every library of an organization runs in one Paxos state, the organization's
partition. The second test shows it: publications in two libraries of one organization
advance the same `system.paxos` row, keyed by `org_id`, and no library has a row of its own.
The block, identity-claim and lease tables have one partition per block, object or library.
Block and claim rounds do not contend with each other; they cost latency. One exception, found
2026-12-28: every new folder claims the same empty-folder object of its library
(`ISSUE-EMPTY-FOLDER-IDENTITY-CLAIM-CONTENTION-01`). The finalize lease
does contend, within one library, by design: it serializes finalizations there. From the code
(`acquireSeafHTTPDistributedUploadFinalizeLeaseWithIntervals` and the renewer in
`internal/api/seafhttp.go`), not measured:

- A finalization that waits for a lease held by another process retries the acquire LWT every
  25 ms on the same partition until it wins: about 40 rounds a second, all contending with the
  holder's renewal and release. Waiters in the holder's own process queue on a local permit
  and issue no rounds; the polling comes from other processes, in any region.
- The holder renews with one LWT every 10 s, so a finalization that lasts longer adds one
  round per 10 s. On three DCs the N sequential block installs make long finalizations likely
  for large files.

The measured 2 is therefore a floor. The test counts renewals apart and leaves them out of the
pinned shape, so a slow run does not change it.

## What each round protects

| Round | Protects | Consumer today |
|---|---|---|
| Block install | First-writer arbitration: concurrent materializations of one new block settle on one canonical placement while deduplication stays organization-wide; X1 builds on it. The X1/X4 record finds that removing it needs an equivalent global arbitration, and that keeping it is a valid outcome | Runtime placement; GC, which is off |
| Finalize lease | Serializes upload finalizations in one library across processes | Runtime |
| Identity claims | Durable identity provenance for commits and fs objects ([PC-D1B](./PC-D1B-METADATA-IDENTITY-AUTHORITY.md)) | Runtime writers: a commit or fs object cannot be replaced by a different projection (`PutCommit` answers 409, `recv-fs` a conflict), an exact retry reuses the stored `created_at`, and a delete that misses the row locally needs the claim to issue its `EACH_QUORUM` tombstone ([X1 §5](./X1-CRITICAL-PATH.md#5-publicationcoordinator-and-the-pc-d1-line)). Also the continuity certifier, which has no production caller; frozen since the [X1 reset](./X1-CRITICAL-PATH.md) and not an X1 prerequisite |
| HEAD CAS | A HEAD that never forks or goes back | Runtime; the Seafile desktop protocol needs the answer in the request |

## Ordering, from the code

These facts are code-verified, not timed:

- Chunked finalization stores up to 8 blocks in S3 in parallel, then installs each block's
  metadata under a permit with capacity 1 for the whole process
  (`finalizeUploadBlockMetadataConcurrency` in `internal/api/seafhttp.go`). The N
  block-install rounds of a large upload run one after another, and other chunked
  finalizations in the same process wait behind them. Already characterized under X4; the
  one-request path does not take this permit.
- The identity gateway runs its claims sequentially
  ([PC-D1B claim-cost table](./PC-D1B-METADATA-IDENTITY-AUTHORITY.md#pr-231-measured-claim-cost-characterization)).
- A one-request web upload stores the whole file, up to 1 GiB, as one block. The comment
  above it in `HandleUpload` still describes splitting large files; only chunked uploads
  split into 8 MiB blocks.
- The Seafile desktop protocol needs the HEAD answer in the request: OK, or not a fast-forward,
  after which the client merges. Publishing HEAD from a background worker would break it.

## Cost

Not measured on the real hosts. On three DCs with one replica each, global `SERIAL` needs two
of three replicas, so every phase of a round waits for the nearest other DC. A Paxos v1 round
has four phases (prepare, read, propose, commit). Measured contention at 80 ms simulated RTT:
see `ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`.

### Observed on a three-region deployment (2026-11-10)

First deployment on three hosts, one Cassandra node per DC (North America, Europe, Asia),
from a smoke test through the public API: one upload at a time, one-request web upload
(`/seafhttp/upload-api`, 8 rounds), new file in the root of a new library. Times are
**client-side wall clock** from one client in North America, including the upload-link
request, TLS and the client's own network; nothing was measured server-side.

| Region written | File | Upload | Download of the same file, same region |
|---|---|---|---|
| North America | 1 KiB | 3.3 s | 0.7 s |
| North America | 3 MiB | 8.4 s | 1.1 s |
| North America | 24 MiB | 9.1 s | 1.9 s |
| Europe | 2 MiB | 7.2 s | 2.2 s |
| Asia | 2 MiB | 11.9 s | 4.2 s |

Inter-DC round trip by `ping` between hosts: Asia–North America about 230 ms, Asia–Europe
about 150 ms; North America–Europe not measured.

These are end-to-end times. In North America an upload took 3.3 s at 1 KiB, 8.4 s at 3 MiB
and 9.1 s at 24 MiB, so the time grows with size, mostly between 1 KiB and 3 MiB. The 1 KiB
upload took about 2.6 s more than its download. Eight global rounds of four phases, each
waiting on the nearest other DC, would take about 2.6–2.9 s (8 × 4 × 80–90 ms) for the North
American node, but that is an inference: how much of the time is Paxos was not measured, nor
were the North America–Europe round trip, the Paxos variant in use or the per-round latency.
The counts above come from a client-side query observer: they are CQL statements the
application issued, with driver retries recorded apart, not Paxos phases seen by the server. Confirming it needs a
server-side measurement from inside a region, such as the backend's request latency for the
upload and a `TRACING ON` `SERIAL` write from a node's `cqlsh`.

## Options

None is implemented; see [Option evaluation](#option-evaluation-2026-12-08) for what the
audit found. Each changes code that X1 evidence or a maintainer decision depends on. The
block install is not reopened here: its options belong to X4. The X1/X4 record rejects
switching a multi-DC deployment to `LOCAL_SERIAL` as a performance shortcut, because two DCs
could each accept a decision; option C below differs only in that every writer of one
identity goes through the same DC, which is what has to be designed and proved.

| Option | What changes | Rounds after it | Cost and risk | Schema |
|---|---|---|---|---|
| **A. Identity claims off the hot path** | Writers stop claiming. If the certifier is ever activated, it uses the fenced cutover PC-D1B already allows for unproven identities. The writers' own protection goes too; see [Option evaluation](#option-evaluation-2026-12-08) | Web N + 3 (blocks, lease, HEAD); push M + 1 (blocks, HEAD) | Reverses part of PC-D1B and PR #231. Removes the runtime write-once protection the writers rely on today, not only the certifier's input. The certifier stays frozen until that cutover exists | None |
| **B. `libraries` keyed `((org_id, library_id))`** | One Paxos state per library; point reads and LWTs keep their `WHERE` clause | Same count, separate HEAD Paxos state per library | Four of the 12 organization reads move to point reads. Eight need a canonical organization read, including user trash. SAI on `org_id` is a candidate that requires evidence before it can back the purge guard. A full-table scan is the comparison baseline. The HEAD statements keep their text ([study](#option-b-study-2026-12-08)). X1 evidence must be re-run on the new key | Primary key: only cheap while `001` is editable |
| **C. A home DC per library** | HEAD and the lease run with `LOCAL_SERIAL` in the library's home DC; other regions forward the publication | Same count, but those rounds stay in one DC; a remote upload pays one forward round trip | A library cannot be written while its home DC is down, until a fenced handover. Contradicts the current decision that HEAD writers use global `SERIAL`. Blocks are per organization, not per library: extending this to the block install is X4's placement-domain question. X1 evidence must be re-run | One added column, possible after `001` freezes |

B splits HEAD contention by library. The block installs, finalize lease, identity claims and
HEAD CAS still run. Concurrent uploads to one library still contend on its HEAD and lease.
The edit to `001` is only available before the baseline freezes.

## Option evaluation (2026-12-08)

A static audit of `main` at `cf16cc7ce`, in two passes: a first proposal and an independent
review of it. Every finding below comes from reading the code. None was reproduced, and no
code, Docker, Cassandra/S3, Seafile client or `-race` run was done for this evaluation.

### Outcome

The maintainer excluded option C. The rest is the audit's recommendation, for the maintainer to
accept on review: reject A full, do not approve the variant of A that drops only directory
claims as proposed, and treat the direct commit LWT as a separate candidate. B stays open.

### A, full: recommended for rejection

Removing every claim removes a guarantee that [X1 §5](./X1-CRITICAL-PATH.md#5-publicationcoordinator-and-the-pc-d1-line)
keeps as current-runtime value: a writer cannot replace a claimed commit or fs_object digest.
Without the claim, the only check left is the read before the write in
`verifyCommitSourceProjection` and `verifyFSObjectSourceProjection`, at `LOCAL_QUORUM`
(`internal/db/identity_gateway.go:286`, `:339`). The shipped writes are also `LOCAL_QUORUM`
(`configs/config.prod.yaml`). A writer in another DC that does not yet see the row is not
stopped by that read.

- **Commits.** `PutCommit` compares the commit ID in the body with the one in the URL
  (`internal/api/sync.go:1493`); it does not check that the ID derives from the content.
  Immutability is the gateway's claim. Without it, a second projection for the same commit ID
  written from another DC replaces the first: the last write wins. The effect on `fs:`
  references and GC was not shown.
- **File layouts.** A file has two layouts. The SHA-1-only `INSERT` omits
  `seafile_block_ids_sha1`; the paired one writes it (`internal/db/identity_gateway.go:768`
  and `:770`–`:774`). A concurrent paired write (web upload) and SHA-1-only write (Sync) of
  the same `fs_id` in one library, with the Sync write landing last, leaves the SHA-1
  `block_ids` from the Sync writer and `seafile_block_ids_sha1` from the web writer, because
  the Sync `INSERT` does not touch that column. Readers then take that row as paired with
  SHA-1 IDs as canonical. Writing the same columns from every writer and avoiding timestamp ties
  could prevent that mix. The SHA-256 list that the file digest fixes today
  (`FileIdentityDigest`, `internal/db/identity_authority.go:257`) would still not be
  preserved.
- **Deletes.** On a `LOCAL_QUORUM` miss, `DeleteFSObjectIdentity` reads the claim and then
  issues the `EACH_QUORUM` tombstone (`internal/db/identity_gateway.go:841`, `:890`;
  `TestIdentityAuthorityGatewayBlindDCDeleteEmitsTombstone3DC`).

### A without directory claims: not ready as proposed

The proposal kept the file and commit claims and dropped the directory claims, arguing that a
directory's ID is the SHA-1 of its content. That argument does not hold as stated:

1. **Sync's SHA-1 does not replace the claim.** `recv-fs` checks the SHA-1 of the JSON it
   receives (`internal/api/sync.go:3262`). The claim binds a SHA-256 digest of the object type
   and the exact `dir_entries` bytes the server stores (`DirectoryIdentityDigest`,
   `internal/db/identity_authority.go:236`). The gateway checks the shape of a projection
   (`internal/db/identity_gateway.go:558`), not that it matches the `fs_id`. Four
   initialization paths derive the empty root's ID from `1\n[]` (`internal/api/sync.go:1095`,
   `internal/api/v2/fs_helpers.go:1112`, `internal/api/v2/libraries.go:578`, `internal/api/v2/admin_libraries.go:540`), not
   from Sync's JSON form. One file key also arbitrates a file claim against a directory claim
   (`TestIdentityAuthorityConcurrentFileDirectoryClaimsShareOneKey3DC`). Comparing the local
   row keeps the rejection while that row is visible. The cross-DC case and the protection
   that survives deletion of the row (`TestIdentityAuthorityClaimSurvivesCrossDCDeleteAndRecreate3DC`)
   are unproven. Rewording X1 §5 would document a weaker guarantee.
2. **Deletes across DCs stay open.** A `NotFound` at `LOCAL_QUORUM` can mean that the directory
   is still visible in another DC. Today the claim authorizes the `EACH_QUORUM` tombstone.
   Without a local row or a claim, the gateway cannot tell a directory from a file. Returning
   success without deleting can leave the remote row; deleting without that distinction widens
   the current authorization. Publication cleanup is not a consumer:
   `CleanupFailedPublishArtifacts` takes `fsIDs` but does not use them
   (`internal/api/v2/publish_repair.go:1230`). The consumer that matters is the GC library
   cascade (`internal/gc/worker.go:2843`), and destructive GC is off.
3. **Mixed versions and rollback return 409.** If the new version writes a directory without a
   claim, the current version, on an identical `recv-fs` retry, finds a complete row, requires
   the claim and fails with a conflict (`internal/api/sync.go:1397`–`:1428`). The certifier
   returns `identity_unproven` for any reachable directory without a claim
   (`internal/db/library_continuity_certifier.go:628`), including new directories under
   commits that do have one. The [greenfield contract](./X1-CRITICAL-PATH.md) limits mixed
   deployments, but a plan has to say how it deploys and how it reverts once data is written.

The counts given for this variant during the evaluation were not measured. Six rounds for a
web upload at any depth is inferred for one block, without contention or retries. The latency
saving and the inter-DC replication window it assumed were not verified.

### Direct commit LWT: separate candidate

`AuthorizeCommitProjection` reads the claim at `SERIAL` before its LWT
(`internal/db/identity_gateway.go:81`). Issuing the LWT directly removes one global round
from creating a commit. With the current conflict handling, an exact retry with a different
`created_at` goes from one `SERIAL` read to two LWTs. Evidence needed before approving it, on
real Cassandra: `created_at` recovery, the 200/409 responses, ambiguous (unknown) results,
and the cost of creation and of a retry, measured separately. It extends
`TestSyncCommitIdentityIsWriteOnceAndRaceSafe` and the three-DC gateway tests,
`TestIdentityAuthorityGatewayCommitWinnerGlobalSerial3DC` and
`TestIdentityAuthorityGatewayClaimCostCharacterization3DC`.

### B: candidate before `001` freezes

See the [Option B study](#option-b-study-2026-12-08). A per-library key separates the HEAD
Paxos state shared by the libraries in `ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`. The
CQL operation count stays the same. The effect on single-upload latency and cross-region
failures remains unmeasured.

### Next steps

1. Keep the commit, file and directory claims.
2. The direct commit LWT, if pursued, gets its own PR with the evidence above.
3. Dropping directory claims needs a design that closes items 1–3 with evidence: cross-DC,
   after deletion, mixed deployment and rollback, and the certifier's scope.
4. B needs a maintainer decision while `001` is still editable; the study below gives the
   design, its cost and the evidence an implementation needs.

## Option B study (2026-12-08)

A static audit of `main` at `d81adec28` and probes on a disposable single-node Cassandra
5.0.9. Nothing was implemented. The effect on the cross-region failure rate was not measured;
it is the main evidence an implementation owes. A review of the first draft refuted its
membership-table design for the organization hard-delete guard; the design below replaces it.

### What changes and what does not

`libraries` becomes `PRIMARY KEY ((org_id, library_id))`. Every other column stays.

- **The HEAD path keeps its statements.** Of the 126 statements on `libraries` outside tests,
  105 name both `org_id` and `library_id` in `WHERE`, six are `INSERT`s, three are full-table
  scans and 12 read a whole organization. A composite partition key accepts the same
  `WHERE org_id = ? AND library_id = ?`, so every HEAD, initial-HEAD, rollback and continuity
  LWT (`internal/api/sync.go:3802`, `internal/api/v2/fs_helpers.go:701`, `:977`,
  `internal/api/v2/write_helpers.go:900`, `internal/db/library_continuity.go:98`, `:136`,
  `:173`) keeps its text, its conditions and its `SerialConsistency`. The mutation scripts
  that match those statements keep matching.
- **Each LWT still touches one row.** None conditions on two libraries, and no conditional
  batch touches `libraries`. Linearizability per library is all the code asks of Paxos there.
- **The three existing full-table scans keep their CQL:** `cmd/sesamefs/main.go:271`,
  `internal/api/v2/admin_extra_system.go:35`, `internal/gc/store_cassandra.go:4823`.
- **The 12 whole-organization reads (`WHERE org_id = ?`) need a path.** Without one,
  Cassandra rejects them with `InvalidRequest`. That is not always visible to a client. Six
  of the 12 can answer success after a failed read:
  - The two library counts (`internal/api/v2/org_admin.go:304`,
    `internal/api/v2/admin_extra.go:788`) and the user trash
    (`internal/api/v2/deleted_libraries.go:90`) ignore the error from `iter.Close()`.
  - The superadmin trash clean-up (`internal/api/v2/admin_libraries.go:1269`) ignores it too
    and answers `success: true`.
  - The two search reads (`internal/api/v2/search.go:132`, `:180`) return the error, but the
    handler (`:106`, `:114`) drops it and answers `200`.

  An initial read failure can yield `200` with zero, an empty list or a successful clean-up
  that misses the affected organization's candidates. A later page failure can leave a
  partial count or trash listing, and the clean-up can process the candidates already read.
  When only one search branch fails, the handler can return results from the other branch.
  These outcomes already occur on read errors such as timeouts
  ([`ISSUE-LIBRARY-ORG-READ-ERRORS-AS-EMPTY-01`](./KNOWN_ISSUES.md#issue-library-org-read-errors-as-empty-01-six-organization-library-reads-answer-success-after-a-failed-read)).

### The organization hard-delete guard needs an authoritative read

`ensureOrgHasNoLiveChildren` (`internal/gc/store_cassandra.go:6523`) reads the organization
partition. It also sees partial rows. `RenameLibrary`, `UpdateLibrary` and `ChangeStorageClass`
read the live state and then read the canonical row again to build the admin projections.
If the library is hard-deleted after that last successful read and before `batch.Exec()`,
the unconditional update recreates a row without HEAD or owner. The review reproduced the
CQL sequence on Cassandra 5.0.9. The HTTP interleaving remains untested. A late owner
transfer can also recreate the new owner's listing projection. The follow-up records the
pre-existing writer races and the lease held by each GC cascade:
[`ISSUE-LIBRARY-LATE-UPDATE-PARTIAL-ROW-01`](./KNOWN_ISSUES.md#issue-library-late-update-partial-row-01-a-late-library-update-recreates-a-partial-row-after-hard-delete).
Today's guard query returned the row; a membership table, `libraries_by_org`, written in the
creation and deletion batches, returned nothing. A logged batch also lets a reader see the
canonical row before an index row in another partition. A membership table is therefore not
an authoritative list. Counting it would also include a library between the rollback's
canonical delete and its later cleanup (`internal/api/v2/library_rollback.go:25`), which the
current count excludes. That design is withdrawn.

Two candidates for reading the canonical table under the new key:

- **A SAI index on `org_id`.** A one-node Cassandra 5.0.9 probe accepted `CREATE INDEX ...
  ON libraries (org_id) USING 'sai'` on the composite key. The current `WHERE org_id = ?`
  query ran with `LIMIT 1` and `count(*)`, the HEAD CAS applied, and the indexed query and
  count included the partial row recreated by the late update. SAI reads token ranges and
  excludes replicas whose indexes are unavailable. The one-node probe cannot establish
  equivalence with a canonical read across replicas or measure the fan-out cost.
  [Apache Cassandra SAI read path](https://cassandra.apache.org/doc/stable/cassandra/developing/cql/indexing/sai/sai-read-write-paths.html)
- **A full-table scan filtered by organization.** This reads canonical rows and provides the
  comparison for SAI at the configured consistency. It can inspect rows from every
  organization. For an existence check, stop at the first match after filtering by
  `org_id`. An empty result requires exhausting the scan without error. The guard runs
  rarely, which makes this path a candidate if its cost is acceptable.

The purge guard can use SAI as its sole read only after the distributed checks below
establish equivalence for the tested failure schedules. A read error, including when too
few replicas have a queryable index to satisfy the read consistency, must block purge
unless a canonical scan can complete and find no matching row. Compare both reads with the
current organization-partition read at the same consistency. The pilot's `LOCAL_QUORUM`
only describes visibility in the coordinator's DC, so agreement between the two reads
alone does not establish visibility in other DCs. The guard still needs a maintainer
decision before using SAI. The current baseline has no secondary indexes and the migration
test asserts that decision.
[Schema audit J](./SCHEMA-BOTTLENECK-AUDIT.md#j-starred_files-secondary-index--reverse-lookup-projection)
[SAI index readiness](https://cassandra.apache.org/doc/stable/cassandra/developing/cql/indexing/sai/operations/monitoring.html)

### The 12 organization reads

| Reads | Where | With SAI (candidate) | Without an index |
|---|---|---|---|
| Library lists, two | `internal/api/v2/libraries.go:292`, `:1416` | Point reads, `IN` in chunks, over the accessible set the handler already builds with `GetUserLibraries` (owned libraries from `libraries_by_owner` plus shares). Today they read the whole organization and discard what the user cannot access. Keeps the fan-out off a list the desktop client polls | Same |
| Search, two | `internal/api/v2/search.go:132`, `:180` | The same, over the accessible map they already filter by | Same |
| User trash | `internal/api/v2/deleted_libraries.go:90` | Unchanged query through the index, with owner and deletion state filtered from the canonical rows in Go | Full-table scan filtered by organization, canonical owner and deletion state |
| Library counts, two | `internal/api/v2/admin_extra.go:788`, `internal/api/v2/org_admin.go:304` | Unchanged text, through the index | Count rows from a canonical scan filtered by organization |
| Trash clean-up, two | `internal/api/v2/admin_libraries.go:1269`, `internal/api/v2/org_admin_repos.go:400` | Unchanged text, through the index | Full-table scan |
| GC, three | `ListLibrariesByOwner` (`internal/gc/store_cassandra.go:5813`), `ListLibrariesForOrg` (`:6344`), `ensureOrgHasNoLiveChildren` (`:6526`) | Unchanged text, through the index. Callers: the user cascade (`internal/gc/worker.go:3098`), the organization cascade (`:3402`) and the organization hard-delete guard | Full-table scan |

Four reads move to point reads. The other eight can keep their CQL with SAI or scan the
canonical table without it. User trash needs canonical enumeration. `GetUserLibraries`
filters out soft-deleted owned entries, and even an enumeration that includes them can
miss a library if it relies on `libraries_by_owner`. The admin transfer handler allows
transfer of a soft-deleted library. Its logged batch changes the canonical owner and
writes the new owner's projection in separate partitions. If the canonical change is
visible first, the current trash query can see the library for its new owner while a
projection-first read has no ID to verify.
[Admin transfer](../internal/api/v2/admin_libraries.go#L657) ·
[Owner update batch](../internal/api/v2/write_helpers.go#L195) ·
[Cassandra batch isolation](https://cassandra.apache.org/doc/stable/cassandra/developing/cql/dml.html#batch)

### Cost

- **Upload path.** The CQL operation count stays the same, with one HEAD Paxos state per
  library. SAI adds index maintenance on `libraries`. Its cost for HEAD CAS remains
  unmeasured.
- **Lists and search.** One organization partition read becomes point reads over the user's
  accessible set, local DC, no Paxos. That is more requests per list but fewer rows read when
  the user sees a fraction of the organization. Not measured; the desktop client polls the
  list.
- **Trash, admin and GC reads.** SAI uses indexed range reads. The fallback scans the
  full table. The number of replicas contacted depends on token coverage, query limit and
  consistency. Measure the user trash latency, the cost of counting all of an organization's
  rows and the cost of proving it empty.
- **Storage.** One small partition per library instead of one wide partition per
  organization, spread over the ring, plus the index.

### Schema, deployment and rollback

Cassandra cannot change a primary key. The change belongs in `001` while it is editable, which
recreates every keyspace: development, CI and the three pilot regions. The pilot's data is
disposable under the [maintainer's pilot decision](./PROD-READINESS-VERIFICATION-20261106.md#maintainer-decisions-2026-11-06).
After `001` freezes, B needs a differently named table, rewritten statements and a copy
of the data. Startup checks the applied migration checksum before serving requests. A
binary with the old embedded `001` stops on the checksum mismatch after the new schema is
applied. With a queryable SAI index, Cassandra still accepts the old organization-only CQL.
For rollout and rollback, stop all processes that can use or initialize the keyspace
before recreating it, then start only binaries with the matching migration. The checksum
check runs at startup. An already running process has passed that check, and a stale binary
can initialize an empty keyspace if it starts first. The implementation must preserve the
HTTP and Seafile sync contracts.
[Migrator checksum validation](../internal/db/migrator.go) and [Server startup](../cmd/sesamefs/main.go)

### What B leaves open

- Single-upload latency, including SAI write cost, remains unmeasured
  (`ISSUE-HOTPATH-GLOBAL-PAXOS-01`).
- Contention within one library: the finalize lease and the HEAD row
  (`ISSUE-SEAFHTTP-UPLOAD-FINALIZE-LEASE-ERROR-500-01`).
- The block install (X4).

### Evidence an implementation needs

1. `TestHotPathPaxosLibraryHeadSharesOrgPartition` turned around: two libraries of one
   organization each advance their own `system.paxos` row and the organization has none. RED
   on the current schema, GREEN after the change.
2. Reproduce the [cross-region rehearsal](./PROD-READINESS-VERIFICATION-20261106.md#three-dc-rehearsal)
   behind `ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01` with both schemas. Use three
   regions, three libraries of one organization and two repetitions of 36 uploads at about
   80 ms RTT. Compare failure rates at each timeout setting (historical 1 s CAS contention and
   2 s writes, then 5 s for both). Record the failing stage to distinguish HEAD timeouts from
   those on the remaining Paxos operations.
3. On real Cassandra, the final organization hard-delete guard must reject deletion while
   a live library or a partial row from a late rename still exists. Exercise that guard
   separately from the cascade, which may remove a row before the guard runs. Compare
   both cascades with their current contracts. The organization enumerates its libraries,
   and a user cascade enumerates rows whose canonical `owner_id` equals that user.
   The late-rename row has no owner and must still count for the organization guard.
4. Compare indexed and canonical reads at the same consistency. Cover the three-DC pilot
   layout (RF 1 per DC, `LOCAL_QUORUM`) and disagreement inside one DC (RF 3,
   `LOCAL_QUORUM`), with a replica missing an insert or delete. Compare against the
   current partition read and the rekeyed canonical scan with the same data and fault
   schedule. Cover an empty organization, an unavailable or building index, and a read
   error before or during pagination. Put nonmatching rows before the matching row to
   verify that the scan applies the existence limit after filtering by organization.
   A failed read must not count as absence. Measure range-read cost with multiple nodes per DC.
5. Verify successful responses through the current HTTP endpoints and Seafile clients.
   Include a soft-deleted library whose transfer is visible in `libraries` while the new
   owner's projection is missing. Check both owners' trash lists and compare both counts
   with canonical rows. For the six reads that currently mask errors, test failures before
   the first row and after a successful page. Include mixed search where only one branch
   fails, and trash clean-up after some candidates or organizations have already been
   processed. Check that the response reports the failure and accounts for any completed
   work. Changing when these endpoints return `200` requires caller evidence and a
   compatibility assessment. Check index queryability on the serving replicas before
   enabling SAI-dependent reads.
6. Rerun the X1 three-DC HEAD suites on the rekeyed table in an isolated test stack.
7. Measure list latency in a large organization and sequential single-upload latency before
   and after the change. Measure HEAD CAS with and without SAI to isolate the index write cost.

## Option B implementation (2026-12-28)

`libraries` is `PRIMARY KEY ((org_id, library_id))` in `001`. The HEAD statements did not change.

**No index was added.** The study's candidates were a SAI index or a scan for eight reads. Two
read models already list an organization's libraries in one partition, so only the GC needs a scan:

| Reads | Now |
|---|---|
| Library lists and search, four | Canonical rows by id, 50 per query, over the libraries the user can access |
| User trash and trash clean-up, three | `libraries_deleted_by_org` and `libraries_by_org_updated` name the candidates; the canonical row decides whether each one is deleted and who owns it |
| Library counts, two | `libraries_by_org_updated`, which the administrator lists and the library limit already use |
| GC, three, including the purge guard | Full scan of the canonical table. An error is never read as "empty" |

The study rejected a projection for the user trash because a transferred library could be missing
from `libraries_by_owner`. `libraries_deleted_by_org` is keyed by organization, so a transfer does
not move its row. That needed a fix: a transfer deleted the row it was inserting
(`ISSUE-LIBRARY-TRANSFER-DROPS-READ-MODELS-01`).

What changes for a caller:

- A deleted library is no longer in the user's trash or reached by the clean-up only if both read
  models miss it. One is not enough: the administrators' trash can prune a `libraries_deleted_by_org`
  row for good (`ISSUE-ADMIN-TRASH-PRUNES-LAGGING-ROW-01`). Neither model's `deleted_at` is trusted: a
  rename that read the library before its deletion can leave `libraries_by_org_updated` saying it is
  live. The GC finds the library through `deleted_libraries`.
- Listing the trash therefore reads the canonical row of every library of the organization.
- The counts now agree with the administrator lists and the library limit, not with the canonical
  table. They leave out a partial row that a late update recreated. They include a library whose
  creation was rolled back until its read models are cleaned, which the reaper retries every 30 s.
- The superadmin trash clean-up answers `500` when it cannot read the candidates.

### Evidence

**Failures first.** The full integration suite had one failure in this run:
`TestMultiInstanceSameRepoMovePreservesAllEntries`, one of nine concurrent moves in the *same*
library ended in `409`. It is on the [known flaky list](./KNOWN_ISSUES.md) and then passed 8 of 8
alone. The first H1 three-region run failed while writing its seed row (`EACH_QUORUM` timeout right
after the migration, before any HEAD logic); the second run passed.

**Different libraries no longer fail each other.** Three simulated regions, one Cassandra node each,
80 ms round trip between Cassandra nodes, three writers at once, one library each. Production
compose and settings, order old, new, new, old:

| Shape | Old key | New key |
|---|---|---|
| Upload, different libraries | 110 of 144; p50 4.6–5.1 s | **144 of 144**; p50 3.4–3.6 s |
| Create folder, different libraries | 117 of 144; p50 3.2–3.4 s | **144 of 144**; p50 2.1 s |
| One upload at a time | 24 of 24; p50 2.8 s | 24 of 24; p50 2.7 s |
| Upload, **same** library | 36 of 72 | 42 of 72; not an improvement, it fails at the finalize lease |

With the old key, 33 of the 61 failed requests had published their change and still answered `500`.
With the new key there were none. No run lost or duplicated a file. The 36 functional checks
between regions passed in all four rounds.

**Three-region suites**, real Cassandra with three datacenters: library HEAD `SERIAL` domain, H1
initial HEAD, PC-D1A and PC-D1B.4 passed. X2 was repeated and passed: it stays closed, because this
change does not touch the reference tables, their `EACH_QUORUM` read or the topology gate. The five
scripts lacked settings the server now requires to load; that is fixed here. Other three-region
scripts have the same gap in their migration step and were not run.

**Errors in the three-region rehearsal are not new (2026-12-29).** Repeated runs of this change showed
some `500`, `404` and `400`. The same loop ran against `main@dee1d1405` and against this change, with
no added latency: delete and restore a library and upload to another, each step in the next region.

| | Failed requests | Uploads acknowledged and listed |
|---|---|---|
| `main`, three rounds | 65 of 6,279 | 1,023 of 1,023 |
| This change, two rounds | 31 of 4,998 | 760 of 760 |

A third round of this change is not counted: both library creations it starts with answered `500`
after 5 s. On both sides failures come in blocks while Cassandra drops messages between regions as
expired, with the same reported ages (5,839 and 7,007 ms). The clock of the test machine steps 2 s
every 30 to 40 s, which is the likely cause; it is not proven. The rates are not a comparison of the
two keys.

**One Cassandra node, busy host:**

- Unit tests pass, and race tests of `db`, `api/v2` and `gc`. The library HEAD mutation gate detects
  28 of 28 mutations and every PC-D1B.4 guard mutation is detected. The `api` script suite passes,
  20 of 20, and so does `oidc`.
- `library_partition_key_test.go` covers the transfer through HTTP, the trash across several id
  chunks and the purge guard on a partial row. Its two transfer tests fail with the old projection
  code. The trash test also covers a pruned row together with a late refresh, called through the
  read-model functions and not through a concurrent rename.
- Listing the trash of an organization: 15 ms median with 100 libraries, 131 ms with 1,000 (small
  rows, one of them deleted).
- Reading a user's libraries by id: 48 ms median for 100, 430 ms for 1,000. Reading a partition of
  10,000 libraries with the old key: 179 ms. A user with very many libraries pays more than before.
- One scan of 50,000 libraries: 2.0–2.2 s. With GC on, an organization purge scans twice (cascade and
  guard) and each purged user scans once, so purging many users costs one scan of the platform each.

### Still open

- The purge guard reads one region, as before (`ISSUE-GC-ORG-PURGE-GUARD-LOCAL-VISIBILITY-01`, PRE-GC).
- Several people writing to the same library still contend.
- Not measured: more than one Cassandra node per region, and the scan while a replica is missing rows.

### Deployment

Cassandra cannot change a primary key. Every existing keyspace must be recreated, which deletes its
data: stop every backend, recreate the keyspace, then start only the new version. A keyspace with
the old `001` fails the checksum check at startup, in both directions. Rolling back is the same
procedure. After the first real upload this is no longer possible.
