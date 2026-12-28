# Run a churn soak with `chaos`

`chaos` treats the scenario as an **envelope** rather than a target. For the
whole duration it creates *and* deletes planned resources at random, seeded
intervals, keeping the live population inside the scenario's counts. It reports
latency and error rates bucketed over time, so degradation shows up rather than
being averaged away.

For what the knobs actually control, see
[The churn engine](../explanation/churn-engine.md).

## Run a built-in profile

Every built-in profile except `scenarios/c5c3/small.yaml`, whose namespace has
no `chaos`, ships a `chaos:` block, so they run with no flags at all:

```console
$ dizzy neutron chaos --scenario scenarios/neutron/small.yaml    # 5m
$ dizzy cinder chaos  --scenario scenarios/cinder/small.yaml     # 5m
$ dizzy keystone chaos --scenario scenarios/keystone/small.yaml  # 5m
$ dizzy nova chaos --scenario scenarios/nova/small.yaml          # 5m
$ dizzy glance chaos --scenario scenarios/glance/small.yaml      # 5m
$ dizzy barbican chaos --scenario scenarios/barbican/small.yaml  # 5m
$ dizzy octavia chaos --scenario scenarios/octavia/small.yaml    # 5m
$ dizzy placement chaos --scenario scenarios/placement/small.yaml  # 5m
$ dizzy designate chaos --scenario scenarios/designate/small.yaml  # 5m
$ dizzy mix chaos --scenario scenarios/mix/small.yaml            # 5m
```

The topology is torn down at the end of the run, followed by a leak check.

Run `octavia chaos` against an amphora provider with `--timeout 5m`: every load
balancer the churn creates boots an amphora VM, which takes longer than the
default `--timeout` of `1m`. See [`chaos`](../reference/cli.md#chaos).

`designate chaos` fills its envelope slowly, because every create waits until
Designate reports it `ACTIVE`. At 5 to 10 seconds per write, the `small`,
`medium`, and `large` profiles are estimated to reach 70% of their envelope
after about 1, 6, and 22 minutes; they run for 5, 30, and 60. `medium` needs a
zone quota of 20 and `large` one of 50, while Designate's default is 10. The
command checks the quota first, counts the zones already in the project, and
creates nothing when the plan does not fit; see
[Deal with the quota pre-check](raise-quotas.md).

## Set the duration

`--duration` sets when the run ends on its own; Ctrl-C ends it earlier. A flag
overrides the scenario's `chaos:` block:

```console
$ dizzy neutron chaos --scenario scenarios/neutron/medium.yaml --duration 2h
```

A run may outlive the cloud's token lifetime (Keystone's `[token] expiration`,
one hour by default). When a request answers 401, the client authenticates
again with the `clouds.yaml` credentials and repeats the request once, so the
duration does not depend on the token lifetime. A `clouds.yaml` entry that
authenticates with a pre-issued `token` cannot do this and fails once that token
expires. If Keystone itself rejects the new authentication, the operation fails
with `Unable to re-authenticate:` and is counted under error kind `other`.

## Run until stopped

To keep a lab under load until you stop it, pass `--duration 0`:

```console
$ dizzy neutron chaos --scenario scenarios/neutron/small.yaml --duration 0
```

Stop it with Ctrl-C or SIGTERM. The run schedules nothing more. If operations
are still in flight, it writes a checkpoint of its run record and lets them
finish. `--timeout` bounds each attempt and each wait phase of an operation, so
with retries one operation can take several timeouts. The run then writes its
final record, tears the topology down and runs the leak check, as a bounded run
does when its duration elapses, and exits 0. A second signal ends the process at
once, without the final record or the teardown; clean up from the checkpoint
with `cleanup --run`. Only the flag selects this mode: `duration: 0` in the
`chaos:` block means unset.

Such a run slices its time series into buckets of `--bucket-width`, one hour by
default and at least one minute:

```console
$ dizzy neutron chaos --scenario scenarios/neutron/small.yaml --duration 0 --bucket-width 15m
```

The series keeps every bucket, so it is the one part of the run record that
grows: about 0.6 kB per bucket, 24 buckets per day at the default width.

## Tune the churn

```console
$ dizzy neutron chaos --scenario scenarios/neutron/medium.yaml \
    --duration 1h \
    --target-fill 0.9 \
    --churn-ratio 0.5 \
    --min-interval 50ms --max-interval 500ms \
    --max-parallel 16
```

| Flag | What it does |
|---|---|
| `--target-fill` | How **full** the envelope stays, on average. `0.9` keeps the project near the scenario's counts |
| `--churn-ratio` | How **fast** it turns over once at target. `0.5` balances creates and deletes for maximum turnover |
| `--min-interval` / `--max-interval` | The random delay drawn between ticks. Tighten both to increase pressure |
| `--max-parallel` | Per-tick fan-out cap, itself bounded by the global `--concurrency` |

Raising `--max-parallel` above `--concurrency` has no effect; the global worker
pool is the real ceiling.

## Add mutations

Cinder, Keystone, Nova, Glance, Barbican, Octavia, Placement, Designate, and
Horizon can mutate live resources instead of only creating and deleting them.
Mutations do not change the population.

```console
$ dizzy cinder chaos --scenario scenarios/cinder/medium.yaml \
    --duration 2h --resize-ratio 0.5

$ dizzy keystone chaos --scenario scenarios/keystone/small.yaml \
    --duration 30m --token-ratio 0.5

$ dizzy barbican chaos --scenario scenarios/barbican/small.yaml \
    --duration 30m --retrieve-ratio 0.5

$ dizzy octavia chaos --scenario scenarios/octavia/small.yaml \
    --duration 30m --update-ratio 0.5

$ dizzy placement chaos --scenario scenarios/placement/small.yaml --os-cloud admin \
    --duration 30m --query-ratio 0.7 --lifecycle-ratio 0.5

$ dizzy designate chaos --scenario scenarios/designate/small.yaml \
    --duration 30m --update-ratio 0.5

$ dizzy horizon chaos --scenario scenarios/horizon/small.yaml \
    --horizon-url https://horizon.example.com --duration 30m --browse-ratio 0.5
```

`--resize-ratio` is the probability per churn step of extending a live,
not-yet-resized volume to its planned target. `--token-ratio` is the probability
of one of three authentications: issuing a scoped token as a live, assigned
user, or authenticating with a live application credential or, as its
trustee, with a live trust. `--retrieve-ratio` is the probability of one of
three read-backs: reading back the payload of a live secret the plan marks for
read-back and comparing it byte for byte with the payload stored, reading back
the users of a live ACL, or finding a live consumer in its container's list.
`--update-ratio` is the probability of setting a live listener or member to
`admin_state_up=false` and back to `true`, waiting after each change until its
load balancer is ACTIVE again. For `designate chaos`, `--update-ratio` is the
probability of giving a live recordset the plan marks for an update its new
records and TTL, and waiting until it is `ACTIVE` again. `--browse-ratio` is the
probability that a live dashboard session browses: it loads its pages and
switches project as its plan says. Set any of them to `0` to disable.

`keystone chaos` churns application credentials and trusts under their
assignment. Each is parented on the assignment node of the grant it carries,
so the engine creates it only while that grant is live and deletes it before
the grant. `--token-ratio 0` switches all three Keystone authentications off.

`barbican chaos` churns ACLs and consumers under their secret or container.
Each ACL is parented on its secret and each consumer on its container, so the
engine creates it only while that parent is live and deletes it before the
parent. `--retrieve-ratio 0` switches all three Barbican read-backs off.

A Barbican read-back that returns data that differs from what was written does
not stop the churn. The run finishes and tears down as usual, then
`barbican chaos` exits non-zero, and the run record's `error` names the
count, e.g.
`read-back mismatch (run <id>): 2 read-back(s) returned data that differs from what was written`.
`horizon chaos` fails the same way, after its teardown, when Horizon rejected a
login or answered a step with something its status does not promise, e.g.
`horizon checks failed (run <id>): 2 login(s) rejected, 0 response(s) mismatched`.
So does `designate chaos` when a nameserver has not answered a lookup with the
planned data within `--timeout`, e.g.
`nameserver lookups failed (run <id>): 2 mismatch, 1 no answer`. The bundled
profiles look nothing up; `--set distribution.lookup_ratio=1` looks up every
recordset (see [Monitor Designate](monitor-a-cloud.md#monitor-designate)).
No other `chaos` command fails on an operation error. These three do because a
failed check means the service returned wrong data or none, which is a
correctness failure rather than a latency one.

Each resource instance is mutated at most once per lifetime, and re-armed when it
is deleted and recreated. The exception is the `mix` Legacy persona: its
servers, volumes and ports are never deleted and are changed again and again
(see [Mix workloads in one run](#mix-workloads-in-one-run)).

`placement chaos` also sends queries, which belong to no live resource.
`--query-ratio` is the probability per churn step of one allocation-candidate
query, and `--lifecycle-ratio` the probability, for a step without a query, of
changing the inventory totals of one live provider in place. With the command
above 70% of the steps are queries, and an update is drawn on half of the rest.
Once every live provider has had its update, such a step creates or deletes
instead. Set
`--query-ratio 0` or `--lifecycle-ratio 0` to switch either off. The churn needs
the admin role, and it must not run while a `placement monitor
--reclaim-orphans` runs anywhere on the same cloud, since that sweep deletes its
providers.

## Keep the resources for inspection

By default a churn run tears down at the end **and on interrupt** — the first
Ctrl-C cleans up rather than abandoning. To interrupt and inspect instead:

```console
$ dizzy neutron chaos --scenario scenarios/neutron/small.yaml --no-cleanup
```

Then remove them explicitly when done:

```console
$ dizzy neutron cleanup --run run-<id>.json
```

## Make a run reproducible

Fix the seed and keep every other setting identical:

```console
$ dizzy neutron chaos --scenario scenarios/neutron/small.yaml --seed 12345
```

The whole decision schedule — timings, fan-out, create-versus-delete, which
resource — replays exactly. The order in which the concurrent cloud calls
*complete* does not, since that is the cloud's business.

## Mix workloads in one run

`mix chaos` runs several workload personas side by side, each in its own
project, and ends with one run record. Give each persona a project of its own
by adding one `clouds.yaml` entry per project. A persona that names no entry
uses `--os-cloud`:

```yaml
clouds:
  soak:                           # the --os-cloud default
    auth:
      auth_url: https://keystone.example.com/v3
      username: soak
      password: <password>
      project_name: soak
      user_domain_name: Default
      project_domain_name: Default
    region_name: RegionOne
  tenant-ci:                      # the CI persona's project
    auth:
      auth_url: https://keystone.example.com/v3
      username: soak-ci
      password: <password>
      project_name: soak-ci
      user_domain_name: Default
      project_domain_name: Default
    region_name: RegionOne
  tenant-gardener:                # the Gardener persona's project
    auth:
      auth_url: https://keystone.example.com/v3
      username: soak-gardener
      password: <password>
      project_name: soak-gardener
      user_domain_name: Default
      project_domain_name: Default
    region_name: RegionOne
  tenant-legacy:                  # the Legacy persona's project
    auth:
      auth_url: https://keystone.example.com/v3
      username: soak-legacy
      password: <password>
      project_name: soak-legacy
      user_domain_name: Default
      project_domain_name: Default
    region_name: RegionOne
```

Point each persona at its entry and run the soak:

```console
$ dizzy mix chaos --scenario scenarios/mix/small.yaml --os-cloud soak \
    --set personas.ci.cloud=tenant-ci --set personas.gardener.cloud=tenant-gardener \
    --set personas.legacy.cloud=tenant-legacy
```

The Gardener persona's workers boot into server groups with the
`soft-anti-affinity` policy in the bundled profiles, so a cluster boots on a
lab with fewer compute hosts than it has workers. To make the scheduler put
every worker of a cluster on a host of its own, add
`--set personas.gardener.policy=anti-affinity`; a worker it cannot place then
shows as a failed create, and a later replacement of that worker tries again.
The project needs room for one server group per cluster in its
`server_groups` quota; the quota pre-check stops the run before it creates
anything when it lacks it.

To put load balancers in front of the Gardener clusters, opt in to Octavia
with `--set services=octavia`. In the bundled profiles each cluster then keeps
one load balancer on its own network, with listeners on ports 80 and 443 whose
pools hold every worker of the cluster. A replacement takes the worker's
members out of the pools before it deletes the worker and adds them again once
the new server is up, so a slow member update holds up the next replacement
in the cluster. The Gardener persona's cloud needs a load-balancer endpoint
and a role Octavia's policy allows to create load balancers. An amphora
provider boots a VM per load balancer and needs a longer `--timeout`:

```console
$ dizzy mix chaos --scenario scenarios/mix/small.yaml --os-cloud soak \
    --set personas.ci.cloud=tenant-ci --set personas.gardener.cloud=tenant-gardener \
    --set personas.legacy.cloud=tenant-legacy \
    --set services=octavia --set personas.gardener.octavia.provider=amphora \
    --timeout 5m
```

On an OVN provider, set `personas.gardener.octavia.provider=ovn` and leave
`--timeout` at its default; a release without TCP health monitors also needs
`--set personas.gardener.octavia.health_monitors=false`. The run logs
`opt-in service bound` with the numbers of load balancers, listeners, members
and health monitors the persona keeps, and its teardown deletes the load
balancers before the cluster networks.

To make Octavia read certificates from Barbican during the soak, opt in to both
services. Half of the persona's load balancers, rounded up, then terminate TLS
on port 443 with a self-signed certificate the run stores in Barbican;
`--set personas.gardener.octavia.tls_share=1` does so on all of them:

```console
$ dizzy mix chaos --scenario scenarios/mix/small.yaml --os-cloud soak \
    --set personas.ci.cloud=tenant-ci --set personas.gardener.cloud=tenant-gardener \
    --set personas.legacy.cloud=tenant-legacy \
    --set services=octavia,barbican --set personas.gardener.octavia.provider=amphora \
    --timeout 5m
```

The Gardener persona's cloud then also needs a key-manager endpoint, and its user
a role that Barbican's policy allows to create secrets: `creator` or `admin`
under the legacy policy, `member` once the secure-RBAC defaults are enforced.
Without one, the store fails as `http_403`, and the run goes on without the TLS
listener. The create and the time-to-ready of the TLS listener record under
`tls_listener`, next to those of the TCP listeners under `listener`.

When the create of the TLS listener fails with `http_400`, Octavia most likely
could not read the certificate. Ask the cloud's operator for the Keystone user
ID of Octavia's service user, not its name, and let dizzy grant it read access
with `--set personas.gardener.octavia.service_user=<user id>`.

The OVN provider terminates no TLS. There the run logs
`TLS listener skipped: the load balancer's provider does not terminate TLS` for
each such load balancer, keeps its listener on port 80 and goes on without the
one on port 443, so the same command works on both kinds of cloud.

The Legacy persona's servers stay for the whole run and are stopped and
started, resized between `flavor` and `resize_flavor`, and live- and
cold-migrated; their volumes and ports are detached and attached again. The
migrations need the admin role in the persona's project and two usable compute
hosts. Without them the run logs `live migration disabled for this run` and
`cold migration disabled for this run` and goes on without migrations. The
resizes need the flavor `resize_flavor` names, `m1.small` in the bundled
profiles; `--set personas.legacy.resize_flavor=` turns them off instead.

On a cloud that can live-migrate a server and cannot cold-migrate it, add
`--set personas.legacy.cold_migration=false`. Nova's libvirt driver reaches the
destination host of a cold migration over ssh by default
(`[libvirt] remote_filesystem_transport`), so a cloud whose compute hosts have
no ssh client fails every cold migration. The run then logs
`cold migration disabled for this run` at info level and draws each server's
mutations from the operations that remain. A resize to another host moves the
disk the same way, so such a cloud usually needs
`--set personas.legacy.resize_flavor=` as well.

To churn images and identities in the same run, switch on the Glance and
Keystone lanes. Each runs its service's bundled `small` profile in an engine
of its own, under the identity `<id>-glance` or `<id>-keystone`. The Keystone
lane needs admin rights or a domain manager, so point it at a `clouds.yaml`
entry that has them, here `soak-admin`; the Glance lane uses `--os-cloud`:

```console
$ dizzy mix chaos --scenario scenarios/mix/small.yaml --os-cloud soak \
    --set personas.ci.cloud=tenant-ci --set personas.gardener.cloud=tenant-gardener \
    --set personas.legacy.cloud=tenant-legacy \
    --set lanes.glance.enabled=true \
    --set lanes.keystone.enabled=true --set lanes.keystone.cloud=soak-admin
```

A lane whose pre-check fails stops the run before it creates anything, with an
error that starts with `lane "keystone": ` or `lane "glance": `; switch that
lane off with `--set lanes.keystone.enabled=false` and run again. The run
prints a `Lanes` table after the `Personas` table.

Every persona's and lane's teardown prints its own
`deleted N resource(s) for run <id>-<name>` line, and the run ends with one
leak check across all of them.
To re-query a run that is still live, or one kept with `--no-cleanup`:

```console
$ dizzy mix status --run run-<id>.json --os-cloud soak
```

To reclaim a killed or kept run, pass the record; the record names each
persona's and lane's cloud and identity:

```console
$ dizzy mix cleanup --run run-<id>.json --os-cloud soak
```

Without a record, pass the run id together with the scenario and every `--set`
the run used, the lane keys and `services` included:

```console
$ dizzy mix cleanup --run-id <id> --scenario scenarios/mix/small.yaml --os-cloud soak \
    --set personas.ci.cloud=tenant-ci --set personas.gardener.cloud=tenant-gardener \
    --set personas.legacy.cloud=tenant-legacy
```

`--concurrency` and `--max-parallel` bound each persona and each lane
separately. See [Combined runs](../explanation/combined-runs.md) for how the
personas share the server envelope and how the lanes run next to them.

## Read the results

The run record carries the standard per-operation metrics plus a `chaos` object:
create / delete / mutate counts, completed create→delete cycles, the live
population's min / mean / max against the controller's target, and time-bucketed
latency and error rates.

```console
$ dizzy neutron report --run run-<id>.json
$ dizzy neutron report --run run-<id>.json --format html > soak.html
```

The HTML report renders the time buckets as a chart, which is the quickest way to
see whether the control plane got slower as the run went on. Compare `popMean`
against `targetFill` to confirm the controller held the population where you
asked.

The record on disk is current to the minute: a churn run rewrites it once a
minute while it runs. `report` works on it at any time and marks a record
written mid-run as incomplete. If the process is killed or its node is lost,
reclaim what the last record lists:

```console
$ dizzy neutron cleanup --run run-<id>.json
```

Resources created in the last minute before a kill are not in that record;
`cleanup --run-id <id>` finds the ones a tag or metadata identifies.

## Export live metrics instead

```console
$ dizzy neutron chaos --scenario scenarios/neutron/medium.yaml --duration 4h --otel
```

The exporter is flushed on exit. See
[Export metrics to OpenTelemetry](export-to-otel.md).
