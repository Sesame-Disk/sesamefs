# Hot-path Paxos characterization (2026-11-09)

**Status:** characterization only; no runtime or schema change. The options at the end need a
maintainer decision. **Issues:** `ISSUE-HOTPATH-GLOBAL-PAXOS-01` (registered here) and
`ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`. The per-block install stays with X4,
`ISSUE-UPLOAD-PER-BLOCK-PAXOS-01`, and its [X1/X4 record](./UPLOAD-PAXOS-HOT-PATH-X1-CHARACTERIZATION.md),
which owns its design constraints; this record only measures its count. **Test:**
`internal/integration/hotpath_paxos_characterization_test.go`, gate
`SESAMEFS_REQUIRE_HOTPATH_PAXOS_CHARACTERIZATION`.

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
| HEAD CAS | 1 | 1 | `libraries ((org_id), library_id)` | `SERIAL`, pinned |

The HEAD CAS of every library of an organization runs in one Paxos state, the organization's
partition. The second test shows it: publications in two libraries of one organization
advance the same `system.paxos` row, keyed by `org_id`, and no library has a row of its own.
The block, identity-claim and lease tables have one partition per block, object or library.
Block and claim rounds do not contend with each other; they cost latency. The finalize lease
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
| **B. `libraries` keyed `((org_id, library_id))`** | One Paxos state per library; point reads and LWTs keep their `WHERE` clause | Same count, no contention between libraries | At least 12 whole-organization reads (`WHERE org_id = ?`) need an organization index table, and some of them need it complete, not a projection. Touches the HEAD path, so X1 evidence must be re-run | Primary key: only cheap while `001` is editable |
| **C. A home DC per library** | HEAD and the lease run with `LOCAL_SERIAL` in the library's home DC; other regions forward the publication | Same count, but those rounds stay in one DC; a remote upload pays one forward round trip | A library cannot be written while its home DC is down, until a fenced handover. Contradicts the current decision that HEAD writers use global `SERIAL`. Blocks are per organization, not per library: extending this to the block install is X4's placement-domain question. X1 evidence must be re-run | One added column, possible after `001` freezes |

A and B together leave, per web upload, N block installs (X4), the lease and one HEAD CAS
without contention between libraries. Concurrent uploads to one library still contend on the
lease, and on its HEAD row. C is a separate design. Only B depends on when `001`
freezes.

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

### B: still open

Checked in the code: 12 whole-organization reads use `WHERE org_id = ?` on `libraries`.
They cover the library list, search, trash, organization and system admin, and three GC reads
(`ListLibrariesForOrg`, `ListLibrariesByOwner`, `ensureOrgHasNoLiveChildren`). The last one
decides whether an organization can be hard-deleted, so the index it reads must be complete.
An LWT cannot share a batch with another partition, so the index write needs its own ordering.
Changing the key means recreating every keyspace, including the pilot's. B removes contention
between libraries; it does not reduce rounds, so it leaves the latency of a single upload
unchanged.

### Next steps

1. Keep the commit, file and directory claims.
2. The direct commit LWT, if pursued, gets its own PR with the evidence above.
3. Dropping directory claims needs a design that closes items 1–3 with evidence: cross-DC,
   after deletion, mixed deployment and rollback, and the certifier's scope.
4. B needs a maintainer decision while `001` is still editable.
