# Cassandra topology options for multi-region deployments

**Status:** analysis, 2026-12-09. No topology decision is recorded here. The replication
settings and bootstrap procedure are in [DEPLOY.md](./DEPLOY.md#step-m4--deploy-order);
concrete deployment topology belongs in the private deployment repository.

This compares per-DC replication factors (RF) for three regions against the consistency
levels SesameFS actually uses. DC names follow [DEPLOY.md](./DEPLOY.md): `dc-na`, `dc-eu`,
`dc-asia`. Layouts are written as RF per DC, with the first DC as the "main" region where a
layout gives one region more replicas. A DC needs at least as many nodes as its RF.

## What SesameFS asks of Cassandra

| Consistency | Used for | Needs |
|---|---|---|
| `LOCAL_QUORUM` | Default session consistency (`CASSANDRA_CONSISTENCY`) for ordinary reads and writes and for LWT commit acknowledgments when the query inherits it | Majority of the replicas in the coordinator's DC |
| `SERIAL` | Paxos prepare and propose for LWTs such as HEAD CAS, identity claims, block install and leases. Also serial reads that resolve ambiguous outcomes | Majority of **all** replicas |
| `EACH_QUORUM` | Publication repair, some cross-DC sync reference lookups, block-reference and pending-publication absence proofs, identity deletion, adopted-HEAD visibility, and GC | Majority of the replicas **in every DC** |
| `QUORUM` | Comparison for global acknowledgments | Majority of all replicas |

Cassandra uses the serial consistency for Paxos and the regular consistency for commit
acknowledgments. HEAD writers pin global `SERIAL` and inherit the regular consistency
from the session, normally `LOCAL_QUORUM`. Other LWTs may use a different regular
consistency. Apply both requirements to the particular query. See the
[Cassandra 5.0.9 CAS implementation](https://github.com/apache/cassandra/blob/cassandra-5.0.9/src/java/org/apache/cassandra/service/paxos/Paxos.java#L621-L636)
and the [HEAD decision](./DECISIONS.md#pc-d1-inherited-dependency-continuity-owner).

Uploads run several global Paxos rounds besides the HEAD CAS. See the
[hot-path Paxos record](./HOTPATH-PAXOS-CHARACTERIZATION.md).

`EACH_QUORUM` paths fail closed when any DC lacks a quorum. No topology lets them run during
a whole-region outage; topology only decides how many nodes per DC they tolerate.

## Arithmetic

- `SERIAL` majority = `floor(total RF / 2) + 1`.
- `LOCAL_QUORUM` and the per-DC part of `EACH_QUORUM` = `floor(DC RF / 2) + 1`.
- A replica set of RF 1 or 2 in a DC tolerates no node loss for a per-DC quorum (the quorum
  of 2 is 2). Only RF 3 or more tolerates one.

## Layouts

The table assumes stable replica placement, reachable surviving replicas and a
coordinator in a surviving DC. The `SERIAL` columns cover the global majority.
The last column gives each DC's local quorum budget. `EACH_QUORUM` requires every DC
to stay within that budget.

| Layout (RF per DC) | Minimum nodes | `SERIAL` majority | Where a global majority can form | Global majority after losing a region | Node losses tolerated per DC by `LOCAL_QUORUM` and `EACH_QUORUM` |
|---|---|---|---|---|---|
| **1 / 1 / 1** | 3 | 2 of 3 | Always needs a second region | Survives any one region, with no further margin | 0 / 0 / 0 |
| **3 / 1 / 1** | 5 | 3 of 5 | All in the main region is enough | Main lost: **unavailable everywhere** (2 < 3). Other region lost: survives | 1 / 0 / 0 |
| **3 / 2 / 2** | 7 | 4 of 7 | Always needs a second region, also from the main region | Main lost: 4 of 4 remain, no further margin. Other region lost: survives with 1 spare | 1 / 0 / 0 |
| **3 / 3 / 3** | 9 | 5 of 9 | Always needs a second region | Any region lost: survives with 1 spare | 1 / 1 / 1 |

### 1 / 1 / 1

Global Paxos needs a response from another region. A single node is a whole DC, so one
node down stops `EACH_QUORUM` and removes `LOCAL_QUORUM` from that DC. The two remaining
DCs have exactly enough replicas for global Paxos.

### 3 / 1 / 1

If all three main-region replicas respond, global Paxos coordinated there can reach
a majority using local responses. The commit at `LOCAL_QUORUM` also has a local quorum.
A full upload can still need cross-region responses. For example, sync can fall back to
`EACH_QUORUM` for a missing local block reference. Paxos coordinated in either smaller
region needs responses from the main region.

Loss of the main region leaves two replicas, below the three required for global Paxos.
HEAD publication stops. A value accepted by a majority entirely in the main region
may exist only in that region. Ordinary writes at `LOCAL_QUORUM` can continue in
each surviving DC while its replica is reachable.

### 3 / 2 / 2

Global Paxos needs another region and retains a majority after the loss of any one DC.
Losing the main DC leaves exactly four replicas, so a further node loss removes the
global majority. Each RF-2 DC needs both replicas for `LOCAL_QUORUM`. For example,
after losing one RF-2 DC and one node in the other RF-2 DC, four replicas remain for
Paxos, but a coordinator in the degraded DC lacks its two replicas for a
`LOCAL_QUORUM` commit.

### 3 / 3 / 3

This is the only layout here that retains every DC's local quorum with one node down
per DC. After any one region is lost, six replicas remain, one more than global Paxos
needs. Global Paxos always needs responses from at least two regions.

## Availability is not geographic durability

The `SERIAL` columns above describe whether global Paxos can still form a majority. They
do not say where an acknowledged ordinary write lives. A write at `LOCAL_QUORUM` is
acknowledged by replicas in the coordinator's DC; other DCs receive it asynchronously.
If a region is lost permanently, writes it acknowledged that had not yet reached another
DC are lost. This holds for every layout here, including 3 / 3 / 3: RF changes how many
copies exist inside a DC, not whether an acknowledgment waited for another region. Only
the consistency level would change that, and no change to it is proposed here.

## Not available: "a quorum with at least one ack outside the main region"

`QUORUM` counts acknowledgments without regard to DC. `EACH_QUORUM` requires a majority
in every DC. A layout where no DC holds a global majority makes global Paxos span regions,
while normal write acknowledgments still follow the regular consistency level.

## Changing the replication factor

- Set the target layout through `CASSANDRA_REPLICATION_DCS` before first boot; see
  [DEPLOY.md](./DEPLOY.md#step-m4--deploy-order). To increase RF with existing data,
  apply the new policy to both `sesamefs` and `system_auth`, then run full repair for
  both keyspaces across all token ranges. Until that repair completes, quorum reads can
  reach new, still-empty replicas, so SesameFS must stay stopped during the window. See
  [Step M4.7](./DEPLOY.md#step-m4--deploy-order) and the
  [upgrade procedure](./DEPLOY.md#upgrading-from-a-pre-networktopologystrategy-build).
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

Prefer **3 / 3 / 3** if node count allows. It preserves the global Paxos majority
after losing any one DC and tolerates one node loss per DC for per-DC quorums while
all DCs remain online. **3 / 2 / 2** keeps a global majority after losing any one DC
with two fewer nodes, but either RF-2 DC loses its local quorum if one replica fails.
**3 / 1 / 1** lets Paxos use local responses in the main region when all three replicas
respond, but losing that region blocks global Paxos and HEAD publication. The
[open hot-path issue](./KNOWN_ISSUES.md#issue-hotpath-global-paxos-01-every-upload-runs-global-paxos-rounds-per-new-fs-object-besides-the-per-block-install)
tracks the number of Paxos rounds per upload. The choice is the maintainer's.
