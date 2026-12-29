# Three-DC rehearsal of the production compose

Runs `docker-compose.prod.yml` and `configs/config.prod.yaml` as three regions on one
Docker host, following [DEPLOY Steps M1, M4 and M5](../../../docs/DEPLOY.md#multi-region-with-docker-composeprodyml-rehearsal),
then drives real traffic through a central nginx, the frontend nginx and the backend. It
produced the [rehearsal evidence](../../../docs/PROD-READINESS-VERIFICATION-20261106.md#three-dc-rehearsal)
behind the internal pilot.

It is a rehearsal, not a certification. One host cannot show real network rates; latency
is simulated between Cassandra nodes only.

## What is real and what is stood in

| Real | Stood in |
|---|---|
| `docker-compose.prod.yml`, `configs/config.prod.yaml`, the shipped `.env.prod.example` and `prod-preflight.sh --init-env` | S3 provider: one S3-compatible container with SSE-S3, three buckets |
| Cassandra 5.0.9 with authentication, RF 1 per DC, the explicit bootstrap, one backend per regional hostname | OIDC IdP: a throwaway RS256 server (`idp/idp.go`) |
| The frontend nginx and the real OIDC client, including PKCE, nonce and audience checks | Central nginx: `compose/central-nginx.conf`, plain HTTP |

Deviations from a real host, all in `compose/override.yml`: a Docker network with fixed
IPs replaces the private network and host port publishing, so `CASSANDRA_LISTEN_ADDRESS`
is set and the backend joins that network; Cassandra data lives in a named volume; the
heap is 1 GB.

## Requirements

**Only on a dedicated test host, never on a server that runs SesameFS for real.** Nothing
stops it from running elsewhere: it creates and deletes the Compose projects `sfs-na`,
`sfs-eu`, `sfs-asia` and `r3-ext` with their volumes, and stops and recreates Cassandra
containers.

Docker with Compose v2, bash, about 8 GB free memory and 7 CPUs for the rates in the
evidence. **Run it with Docker to yourself:** a first run on a shared host produced much
worse failure rates than the clean rerun. Windows works from Git Bash. Networks named
`r3-vrack`, `r3-idpnet` and `r3-s3net` and the subnets `10.77.0.0/24`, `203.0.113.0/24`
and `172.30.51-53.0/24` must be free; `REHEARSAL_INTERNAL_PREFIX=10.78` moves the last three.
Set it for every command, `down` included. An existing `sfs-net` is reused and left in place by
`down`; one that `up` creates is removed by `down`.

## Commands

```text
rehearse.sh up                      build images, start stand-ins, three regions in M4 order, smoke test
rehearse.sh smoke                   cross-region matrix: login, uploads, encryption, share links, trash
rehearse.sh usage [label]           upload shapes: sequential, multi-block, parallel, three regions at once
rehearse.sh contention [label] [n] [p]
                                    n uploads per region into one library, p parallel, with mkdir contention;
                                    reports acknowledged-but-missing uploads (LISTWAIT=30 waits longer)
rehearse.sh latency add <ms> | del  netem delay between Cassandra nodes, one way (40 = about 80 ms RTT)
rehearse.sh timeouts <cas> <write>  rolling timeout change through the compose variables; recreates
                                    each Cassandra node and checks cassandra.yaml (drops netem)
rehearse.sh dc down|up <region>     stop or start one region's Cassandra
rehearse.sh ops prepare | check <region>... | list
                                    one probe of each main operation per region, for outage checks
rehearse.sh probe                   raw LWT and write latency per DC, without SesameFS
rehearse.sh contention-probe        raw same-partition CAS from three DCs, without SesameFS
rehearse.sh writers [label] [shape...]
                                    concurrent writers by shape: different or same library, regions,
                                    office pace, folders; reports the step where uploads failed.
                                    The shapes are listed in driver/writers.sh
rehearse.sh fix none | <name>[,<name>...]
                                    restart the backends with candidate fixes for a shared library:
                                    lease-recover, lease-backoff, no-lease, head-recover, claim-recover.
                                    Needs REHEARSAL_SCHEMA=shared-library and an image with the patch
rehearse.sh granularity-probe       raw CAS by lock position (organization, library, file...), without SesameFS;
                                    MODES=org-outcome also reads what each failed change left
rehearse.sh status | down           state, or remove everything the rehearsal created
```

Environment: `REHEARSAL_IMAGE` and `REHEARSAL_FRONTEND_IMAGE` choose image tags;
`REHEARSAL_SKIP_BUILD=1` reuses them.
`REHEARSAL_SCHEMA=shared-library` makes `up` build the backend with `compose/shared-library.patch`,
whose fixes stay off until `fix` names them. `up` checks that `libraries` has one partition per
library. The old key and the first prototype exist only at `dee1d1405`; see the
[granularity record](../../../docs/PAXOS-GRANULARITY-CHARACTERIZATION.md#repeat-it).
Generated env files go to `.rehearsal-3dc/` in the
repo root, which git ignores, and `down` deletes them. Credentials are test values or are
generated per run.

## Exit status

`up`, `smoke`, `contention`, `ops prepare`, `ops check`, `latency`, `timeouts`, `dc` and
`down` exit non-zero when their check fails, after printing the details:

- `up` stops at the first step that fails: a stand-in, an unexpected preflight `[FAIL]`
  (the plain-http IdP and the data volume are expected), a Cassandra node, the bootstrap,
  a backend that never reports ready, or the smoke matrix.
- `smoke` fails on any failed check of the matrix.
- `contention` fails when `LOST` (acknowledged, not listed at NA) or `PUBLISHED DESPITE
  ERROR` (failed, listed in any region) is not 0, when a region's listing fails, or when no
  upload was acknowledged, since then nothing was verified. HTTP 500s alone do not fail it.
- `ops check` fails when any step returns a non-2xx code or a download does not match.
  During a DC outage that is the expected result for the stopped region.
- `latency` and `timeouts` fail unless the change is verified on all three nodes. `dc down`
  fails unless a running node reports the stopped one down; `dc up` unless all three are up.
- `writers` fails when a listing or a Cassandra node cannot be read (`UNKNOWN`), operations are
  missing from the record (`INCOMPLETE`), requests got no answer or none was acknowledged
  (`INVALID`), an acknowledged change is missing, a file was published twice, or a change that
  answered an error was published. The last happens with the shipped schema. HTTP 500s alone do
  not fail it.
- `down` fails and keeps the env files when something could not be removed, so it can be
  run again.

`granularity-probe` fails only if the total is below the acknowledged changes; it does not
prove that each one survived. `usage`, `probe`, `contention-probe`, `ops list` and `status` are measurements to read;
their exit status does not judge the numbers.

## Results to expect

- `up`: the bootstrap converges on attempt 2 on a fresh cluster; every backend reaches
  ready; both Cassandra timeouts read 5000 ms.
- `smoke`: all checks pass.
- `usage` at no added latency: everything succeeds in about 0.2–0.5 s. With `latency add 40`,
  each upload takes about 2.7 s and the three-regions-at-once shape fails part of the time
  (`ISSUE-LIBRARY-HEAD-ORG-PARTITION-CONTENTION-01`).
- `contention`: a share of HTTP 500s is expected; `LOST` and `PUBLISHED DESPITE ERROR` must
  stay 0. A file reported `LOST` may only be late at NA: rerun with `LISTWAIT=30` before
  treating it as lost.

## Typical session

```bash
scripts/rehearsal/prod-3dc/rehearse.sh up
scripts/rehearsal/prod-3dc/rehearse.sh usage base
scripts/rehearsal/prod-3dc/rehearse.sh latency add 40
scripts/rehearsal/prod-3dc/rehearse.sh usage wan80
scripts/rehearsal/prod-3dc/rehearse.sh latency del
scripts/rehearsal/prod-3dc/rehearse.sh ops prepare
scripts/rehearsal/prod-3dc/rehearse.sh dc down asia
scripts/rehearsal/prod-3dc/rehearse.sh ops check na eu asia
scripts/rehearsal/prod-3dc/rehearse.sh dc up asia
scripts/rehearsal/prod-3dc/rehearse.sh ops list
scripts/rehearsal/prod-3dc/rehearse.sh down
```

The Go helpers carry the `rehearsal` build tag, so ordinary builds and tests skip them.
