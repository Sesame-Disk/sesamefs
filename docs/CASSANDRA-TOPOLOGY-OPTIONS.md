# Cassandra topology options for multi-region deployments

**Status:** analysis, 2026-12-09. No topology decision is recorded here. The replication
settings and bootstrap procedure are in [DEPLOY.md](./DEPLOY.md#step-m4--deploy-order);
concrete deployment topology belongs in the private deployment repository.

This compares per-DC replication factors (RF) for three regions against the consistency
levels SesameFS actually uses. DC names follow [DEPLOY.md](./DEPLOY.md): `dc-na`, `dc-eu`,
`dc-asia`. Layouts are written as RF per DC, with the first DC as the "main" region where a
layout gives one region more replicas. A DC needs at least as many nodes as its RF.

## What SesameFS asks of Cassandra

Counted in non-test Go at `9042933a4` (explicit consistency pins, not call sites per
request):

| Consistency | Occurrences | Used for | Needs |
|---|---|---|---|
| `LOCAL_QUORUM` | Default (`CASSANDRA_CONSISTENCY`) plus 16 explicit pins | Ordinary reads and writes | Majority of the replicas in the coordinator's DC |
| `SERIAL` | 57 explicit pins | LWTs on shared rows: library HEAD CAS, identity claims, block install, publication repair, GC and hard-delete leases. The finalize lease uses the configured `CASSANDRA_SERIAL_CONSISTENCY`, for which DEPLOY.md recommends `SERIAL` | Majority of **all** replicas, in every Paxos phase |
| `EACH_QUORUM` | 27 explicit pins | Publication repair, block-reference and pending-publication absence proofs, identity deletion, adopted-HEAD visibility, GC | Majority of the replicas **in every DC** |
| `QUORUM` | 2 | Not a design lever | Majority of all replicas |

The HEAD writers must use global `SERIAL`; `LOCAL_SERIAL` is not accepted for that
protocol in multi-DC ([decision](./DECISIONS.md#pc-d1-inherited-dependency-continuity-owner)). An upload runs several global Paxos
rounds besides the HEAD CAS; see the
[hot-path Paxos record](./HOTPATH-PAXOS-CHARACTERIZATION.md). Topology therefore decides two
things: where an LWT majority can be found, and which node or region losses each
consistency level survives.

`EACH_QUORUM` paths fail closed when any DC lacks a quorum. No topology lets them run during
a whole-region outage; topology only decides how many nodes per DC they tolerate.

## Arithmetic

- `SERIAL` majority = `floor(total RF / 2) + 1`.
- `LOCAL_QUORUM` and the per-DC part of `EACH_QUORUM` = `floor(DC RF / 2) + 1`.
- A replica set of RF 1 or 2 in a DC tolerates no node loss for a per-DC quorum (the quorum
  of 2 is 2). Only RF 3 or more tolerates one.

## Layouts

| Layout (RF per DC) | Nodes | `SERIAL` majority | Where an LWT majority is found | `SERIAL` after losing a region | Node losses tolerated per DC by `LOCAL_QUORUM` and `EACH_QUORUM` |
|---|---|---|---|---|---|
| **1 / 1 / 1** | 3 | 2 of 3 | Always needs a second region | Survives any one region, with no further margin | 0 / 0 / 0 |
| **3 / 1 / 1** | 5 | 3 of 5 | All in the main region is enough | Main lost: **unavailable everywhere** (2 < 3). Other region lost: survives | 1 / 0 / 0 |
| **3 / 2 / 2** | 7 | 4 of 7 | Always needs a second region, also from the main region | Main lost: 4 of 4 remain, no further margin. Other region lost: survives with 1 spare | 1 / 0 / 0 |
| **3 / 3 / 3** | 9 | 5 of 9 | Always needs a second region | Any region lost: survives with 1 spare | 1 / 1 / 1 |

### 1 / 1 / 1

Every LWT waits on the nearest other region. A single node is a whole DC, so one node down
stops `EACH_QUORUM` and leaves `LOCAL_QUORUM` with no local redundancy. Usable for testing;
it has no fault tolerance within a region.

### 3 / 1 / 1

LWTs coordinated in the main region can complete there, so uploads from the main region
avoid WAN round trips. Uploads from the other regions still wait on the main region. The
majority that accepted an LWT can be entirely in the main region: if the main region is lost,
`SERIAL` is unavailable in every region, so no region can publish a HEAD, and the latest
accepted values may exist only in the lost region. Switching non-LWT traffic to
`LOCAL_QUORUM` does not change this, because the LWTs are pinned to `SERIAL`.

### 3 / 2 / 2

No region holds a majority, so every LWT, including those coordinated in the main region,
waits on at least one other region. `SERIAL` survives the loss of any one region, but losing
the main region leaves exactly the majority, so one further node failure stops it. In the
two smaller DCs a single node failure stops `EACH_QUORUM` and leaves `LOCAL_QUORUM` without
redundancy.

### 3 / 3 / 3

The only layout here that tolerates one node down in every DC for every consistency level
SesameFS uses, and keeps one node of margin for `SERIAL` after losing a region. Every LWT
waits on at least one other region.

## Not available: "a quorum with at least one ack outside the main region"

No consistency level expresses this. `QUORUM` counts acks without regard to DC, and
`EACH_QUORUM` requires every DC. Emulating it in the client (write at `LOCAL_QUORUM`, then
read back from another region and retry) doubles round trips, has race windows and does not
apply to LWTs. It is not proposed.

## Changing the replication factor

- Set the target layout through `CASSANDRA_REPLICATION_DCS` before first boot; see
  [DEPLOY.md](./DEPLOY.md#step-m4--deploy-order). Changing RF on a running cluster needs
  `ALTER KEYSPACE` on both `sesamefs` and `system_auth`, followed by `nodetool repair` for
  each ([procedure](./DEPLOY.md#upgrading-from-a-pre-networktopologystrategy-build)).
- X2 is closed only under the stable-topology contract: changing the DC set or RF with
  existing reference state requires a separately certified migration before GC can be
  reconsidered ([DEPLOY.md](./DEPLOY.md#current-status-of-the-region-aware-library-feature)).
  Keep `GC_ENABLED=false` regardless.
- Scheduled repair is not yet defined
  ([`ISSUE-CASSANDRA-REPAIR-RUNBOOK-01`](./KNOWN_ISSUES.md#issue-cassandra-repair-runbook-01-no-scheduled-repair-procedure-for-multi-dc)).
  More replicas per DC make repair more important, not less.

## Not measured

- Inter-region round-trip times between the deployed regions, and the resulting LWT latency
  per layout. The characterization record counts Paxos rounds per upload; it does not
  measure them on the real regions.
- Behaviour of 3 / 2 / 2 and 3 / 3 / 3 under node and region loss. No real multi-node-per-DC
  rehearsal has run.

## Recommendation

Under the current contract (global `SERIAL` for LWTs, `EACH_QUORUM` for repair and GC
proofs), prefer **3 / 3 / 3** if node count allows: it is the only layout here that survives
one node down per DC for every consistency level in use and a region loss for `SERIAL`.
**3 / 2 / 2** is the smaller layout that survives a region loss for `SERIAL`, at the cost of
no node tolerance for `EACH_QUORUM` in two DCs. **3 / 1 / 1** gives the lowest LWT latency
in the main region but makes that region a single point of failure for every write. In all
layouts but 3 / 1 / 1 from the main region, each LWT pays WAN latency; reducing that is
`ISSUE-HOTPATH-GLOBAL-PAXOS-01`, not a topology choice. The choice is the maintainer's.
