# CLI reference

A single binary, `dizzy`, with one command namespace per OpenStack service:
`neutron`, `cinder`, `keystone`, `nova`, `glance`, `barbican`, `octavia`,
`placement`, and `designate`. Each of them offers the same verbs.

| Verb | Touches the API | Purpose |
|---|---|---|
| `generate` | no | Expand a scenario into a plan and dump it |
| `apply` | yes | Create the plan's resources, record a run |
| `chaos` | yes | Continuous randomized create/delete churn within the scenario envelope |
| `monitor` | yes | Repeat `apply` → `cleanup` unattended, exporting metrics |
| `status` | yes | Re-query the current state of a run's resources |
| `report` | no | Render metrics from a run record |
| `cleanup` | yes | Delete a run's resources |

`neutron` additionally has `list-networks` (an auth smoke test) and `verify` (a
stub that returns "not implemented yet").

`keystone` additionally has `pressure`, a closed-loop load on Keystone's token
validation, revocation and role listings; see [`pressure`](#pressure).

A tenth namespace, `mix`, runs several workload personas side by side in one
churn run. It has its own subset of the verbs; see
[The `mix` namespace](#the-mix-namespace).

An eleventh namespace, `c5c3`, orders Keystone resources from Cobalt Core's
c5c3-operator as Kubernetes custom resources and checks in Keystone what the
operator made of them. It has six of the verbs, all but `chaos`; see
[The `c5c3` namespace](#the-c5c3-namespace).

A twelfth namespace, `horizon`, logs in to the Horizon dashboard the way a
browser does, loads pages, switches project and logs out, and checks every
response. It has all seven verbs and takes `--horizon-url`; see
[The `horizon` namespace](#the-horizon-namespace).

## Global flags

Accepted by every command.

| Flag | Default | Description |
|---|---|---|
| `--os-cloud <name>` | `$OS_CLOUD` | Cloud name in `clouds.yaml` |
| `--concurrency <n>` | `8` | Maximum number of parallel API calls |
| `--timeout <duration>` | `1m` | Per-operation timeout |
| `--seed <int>` | — | Override the scenario's RNG seed |
| `--log-level <level>` | `info` | `debug`, `info`, `warn`, or `error` |
| `--otel` | off | Export metrics via OpenTelemetry OTLP |
| `--listen-address <host:port>` | off | Serve Prometheus metrics on `/metrics` and a health check on `/healthz` |
| `--health-stall-timeout <duration>` | `15m` | With `--listen-address`: `/healthz` turns unhealthy after this long without progress; `0` disables the check |
| `--version` / `-v` | — | Print the version and exit |

In the `c5c3` namespace `--os-cloud`, `--concurrency`, `--timeout` and
`--seed` mean something else; see
[The `c5c3` namespace](#the-c5c3-namespace).

`--otel` is the *only* thing that enables export. The standard
`OTEL_EXPORTER_OTLP_*` environment variables configure the exporter but never
switch it on, so a globally exported `OTEL_EXPORTER_OTLP_ENDPOINT` does not
change the behavior of a command run without `--otel`. See
[Metrics](metrics.md).

Without `--listen-address` no listener opens. With it, `apply`, `chaos`,
`pressure` and `monitor` serve `/metrics` and `/healthz` at that address, e.g.
`--listen-address :9464`; every other verb accepts the flag and opens no
listener. The listener and `--otel` are independent of each other.
`--health-stall-timeout` must be greater than twice `--timeout`, since a
readiness wait can last a whole `--timeout` and the call after it is recorded
only when it returns. `0` disables the check, and `/healthz` then always
answers 200. See
[Prometheus scrape endpoint](metrics.md#prometheus-scrape-endpoint).

**Dead connections.** Every HTTP/2 connection to an OpenStack API or to
Horizon has a health check. When no frame arrives for 15 s, dizzy sends a
PING, and when no answer arrives within another 15 s, it closes the
connection. A request in flight on that connection fails with
`http2: client connection lost` and the error kind `other`, and the next
request opens a new connection. A server that vanishes without a reset, such
as a deleted proxy pod, therefore costs at most 30 s of failed requests, not
the 15 minutes or so the kernel takes to give up on the connection. A server
that only answers slowly keeps its connection. Both intervals are fixed.
HTTP/1.1 connections have no such check and need none: a request that times
out there closes its connection.

Progress output from `apply`, `chaos`, `pressure`, and `cleanup` goes to stderr
at `info` level, so `--log-level warn` silences it while keeping warnings and
errors. The metrics summary and the run-record path always go to stdout.

## Scenario flags

Accepted by `generate`, `apply`, `chaos`, and `monitor` in every namespace, and
by `keystone pressure`.

| Flag | Description |
|---|---|
| `--scenario <path>` | Path to the scenario YAML file (**required**) |
| `--set <key>=<value>` | Override one scenario value; repeatable |

`--set` takes a dotted path into the scenario schema, e.g.
`--set resources.networks=200`. An unknown key is an error:

```console
$ dizzy neutron apply --scenario scenarios/neutron/small.yaml --set resources.bogus=1
error: unknown override key "resources.bogus"
```

Each service has its own schema and therefore its own `--set` keys, so a typo in
one service's scenario keeps failing loudly rather than being silently accepted
by another. See [Scenario schema](scenario-schema.md).

Note that some counts are not the whole story: `--set resources.networks=10` on a
scenario with `router_links: 1` yields **11** networks, because each router link
adds its own dedicated transit network.

## `generate`

Expands a scenario into a plan and writes it as JSON. Never touches the API.

| Flag | Description |
|---|---|
| `--out <path>` | Write the plan to this file instead of stdout |

```console
$ dizzy neutron generate --scenario scenarios/neutron/small.yaml --out plan.json
```

## `apply`

Creates the plan's resources in dependency order, polls their states, and writes
a `run-<id>.json` run record.

Common flags:

| Flag | Description |
|---|---|
| `--dry-run` | Validate the scenario and print the plan summary without making API calls |
| `--keep-on-abort` | On interrupt, leave created resources in place and print the cleanup hint instead of tearing them down. For `placement` after a failed apply too |

Namespace-specific flags:

| Flag | Namespace | Description |
|---|---|---|
| `--external-network <name>` | `neutron` | External network for gateways and floating IPs (default: auto-detect the first one) |
| `--volume-type <name>` | `cinder` | Volume type to create volumes with (default: the cloud's default type) |
| `--privilege auto\|admin\|domain-manager` | `keystone` | Privilege tier; default `auto` (detect) |
| `--domain <name>` | `keystone` | In-scope domain for domain-manager mode (default: the token's domain; ignored in admin mode) |
| `--roles <csv>` | `keystone` | Existing roles to reuse in domain-manager mode (default `member,reader`; ignored in admin mode) |
| `--privilege auto\|admin` | `placement` | What a denied privilege pre-check does: `auto`, the default, stops the run; `admin` warns and goes on |
| `--resource-classes custom\|standard` | `placement` | `custom`, the default, gives the providers resource classes of dizzy's own. `standard` maps the plan's classes to `VCPU`, `MEMORY_MB` and `DISK_GB`, and Nova can then schedule real servers onto them; lab clouds only |
| `--nameserver <host[:port]>` | `designate` | Nameserver to ask in every lookup instead of the ones Designate lists for the zone; port 53 unless given; repeatable. Name authoritative servers, not a caching resolver, which counts down the TTL dizzy compares. If the plan marks no recordset for a lookup, the flag has no effect and logs a warning |
| `--horizon-url <url>` | `horizon` | Base URL of the Horizon dashboard, including its `WEBROOT` path if any; required without `--dry-run` |

`neutron apply`, `cinder apply`, `nova apply`, `barbican apply`,
`octavia apply`, and `designate apply` run a read-only **quota pre-check**
against the expanded plan and abort with an itemized message before creating
anything if the quotas are insufficient.
`keystone apply` and `placement apply` run a read-only **privilege pre-check**
instead, since Keystone has no default per-resource quotas and Placement no
quotas at all. `glance apply` runs **no**
pre-check: Glance exposes no project-quota API (its image count and size caps
are deployment config), so an over-limit request surfaces as a fast-failed 413
during the run rather than being caught up front. See
[Deal with the quota pre-check](../how-to/raise-quotas.md)
and [Privilege models](../explanation/privilege-model.md).
`horizon apply` runs no pre-check of its own: it authenticates the
`clouds.yaml` entry at Keystone before its first dashboard request, see
[The `horizon` namespace](#the-horizon-namespace).

`nova apply` takes no service-specific flags: the boot image, flavor, and resize
flavor are named in the scenario (`image`, `flavor`, `resize_flavor`) and
resolved to cloud ids at apply time — dizzy uploads no image and creates no
flavor. A name that does not exist fails with an actionable list of the
available images or flavors. Its compute quota pre-check counts instances,
cores, and RAM (see [raise-quotas](../how-to/raise-quotas.md)). If the plan
schedules any live migration, `nova apply` also runs a **fail-open
live-migration pre-check**: it needs the admin role and at least two usable
compute hosts, and when either is missing it skips live migration for the run
with a warning and continues — a missing admin capability never aborts a run.

`glance apply` takes no service-specific flags: every image is created by dizzy
with a synthetic, generated data payload of a configurable size, so a run
references no pre-existing image (`resources.images` and
`distribution.image_size_mib` shape it). Image import through web-download and
multi-store placement are out of scope: every image enters through the direct
data-upload path into the cloud's default store. A payload larger than the
default `--timeout` allows may need `--timeout` raised, since each upload is one
operation bounded by it.

`barbican apply` takes no service-specific flags: every secret is stored by
dizzy with a synthetic payload whose size `distribution.payload_bytes` draws, so
a run references no pre-existing secret. It runs eight stages in order. It
stores each secret and stamps the run's `dizzy_run` metadata onto it, submits
each AES-256 key order and waits for it to turn ACTIVE before stamping the
secret Barbican generated, groups stored secrets into generic containers, sets
each ACL on its secret, and registers each consumer on its container. It then
reads back the payloads the plan selects, byte-comparing each with the bytes it
stored, then every ACL, comparing its users with the plan's, and then the
consumer list of each container that has consumers, which must hold exactly
the plan's consumers of that container. A read-back that returns data that
differs from what was written, or an order that ends in ERROR, fails the run
without a retry. Each order wait is one operation bounded by `--timeout`, and
an order still pending at the deadline fails the run too. See
[Secret ACLs and container consumers](scenario-schema.md#secret-acls-and-container-consumers)
for the requests each ACL and consumer costs.

Its quota pre-check reads the project's effective Barbican quotas and compares
them with the plan's secrets, orders, containers, and consumers, counting one
secret per order on top of the stored ones, since each order generates a
secret. Barbican has no quota for ACLs. A denied quota read (HTTP 403) skips
the pre-check with a warning; any other read failure, including an answer
without a `quotas` object, aborts the run before anything is created. Barbican
limits a secret by its `max_allowed_secret_in_bytes` setting, which it checks
against the base64 text dizzy sends. The default of 20000 holds the shipped
profiles' largest payload of 8192 bytes, 10924 characters once encoded, but a
deployment still on the older default of 10000 refuses a payload above 7500
bytes with HTTP 413, which fails the store as `http_413` without a retry. The
project user needs a role that Barbican's policy allows to create secrets,
orders, and containers: `creator` or `admin` under the legacy policy, `member`
once the secure-RBAC defaults are enforced. Without one, the first store fails
as `http_403`. Setting an ACL and registering a consumer need no role beyond
that one.

`octavia apply` takes no service-specific flags: dizzy creates every object
itself, and the scenario names the provider (`provider`, empty for the cloud's
default). It runs six stages in order. It creates the VIP networks with one
subnet each, then the load balancers with their VIP on those subnets, then the
TCP listeners, one default pool per listener, the members at synthetic
addresses in the upper half of each VIP subnet, and the TCP health monitors on
the pools the plan selects. After every write it waits until the load balancer
is ACTIVE again and records that wait as the time-to-ready of the kind it just
created. A load balancer that reaches ERROR fails the run as
`provisioning_error` without a retry, and one that is not ACTIVE again at the
`--timeout` deadline fails it too.

Writes to one load balancer are serialized, because a load balancer that is not
ACTIVE answers the next write with HTTP 409, so concurrent writes would measure
retries rather than the provider. Up to `--concurrency` load balancers proceed
in parallel. `--set provider=ovn` or `--set provider=amphora` selects a
provider. The provider each load balancer reports back binds the algorithm of
its pools, `SOURCE_IP_PORT` for `ovn` and `ROUND_ROBIN` for any other, and the
log names the pair as `load balancer provider bound`.

An amphora load balancer boots a VM and takes one to two minutes to build,
longer than the default `--timeout` of `1m`, so run an amphora provider with
`--timeout 5m`. A load balancer still building at the deadline fails the run
with an error that says to raise `--timeout`. Every object carries the run
tags, which needs Octavia API version 2.5 (Stein) or later; an older API
refuses the `tags` attribute with HTTP 400 at the first load balancer create.
For an OVN provider without TCP health monitor support, run a profile with
`--set resources.health_monitors=0`. A member's operating status is not a
failure: nothing answers at its synthetic address, so it reads `ERROR` under a
health monitor and `NO_MONITOR` without one. dizzy waits on the load balancer's
provisioning status only.

The project user needs a role that Octavia's policy allows to create load
balancers: `load-balancer_member` under Octavia's default policy, `member`
under the secure-RBAC defaults. Without one, the first load balancer create
fails as `http_403`. Each amphora load balancer boots one VM, two in an
`ACTIVE_STANDBY` topology, so the `large` profile's 15 load balancers hold 15
to 30 amphorae until cleanup.

`placement apply` builds a forest of synthetic resource providers and runs what
Nova asks of Placement against it, in six stages in order. It creates the custom
resource classes and traits. It creates the providers, one tree level after the
other. It gives each provider its inventories, its traits and the run's
aggregate, one write after another, since each needs the generation the previous
one returned. It sends the `GET /allocation_candidates` queries. It claims each
allocation with one `PUT /allocations/{consumer}`. Last, it changes the
inventory totals the plan marks, in place and under the claims. Independent
work of a stage runs up to `--concurrency` at a time.

> **Placement objects are global to the cloud.** They belong to no project, and
> every provider sits next to the ones Nova and Neutron keep. With the default
> `--resource-classes custom` no provider offers a class a server asks for, so
> Nova never picks one. `--resource-classes standard` gives up that guarantee
> until cleanup and logs a warning first. Run it only on a cloud that schedules
> nothing you care about.

A write that carries a stale generation is refused with a 409. dizzy reads the
generation again and resends, up to five attempts, and counts each refusal as
`generation_conflict`. A write that loses all five is a measurement and not a
failure: the run logs
`generation conflict on every attempt; going on without this write` and exits 0.
A provider left without inventories this way takes no claim and no update, and
each claim on it is skipped with a warning. Any other error stops the run.

With `standard`, a query or a claim asks for real classes, and dizzy adds
`member_of` with the run's aggregate to every query, so no real host answers
one. The plan may then hold at most three resource classes, so the `large`
profile needs `--set resources.resource_classes=3`.

The command needs microversion 1.38 (Xena) and a project-scoped token with the
`admin` role, or `service` where the cloud's policy grants it as much. It checks
all three before the first write; see
[Privilege models](../explanation/privilege-model.md#placement-one-role-no-tiers).

`designate apply` creates primary zones and fills them with recordsets of the
types A, AAAA, CNAME, TXT, MX and SRV, in three stages in order. It creates the
zones and waits until each is `ACTIVE`. It creates the recordsets of each zone
one after another and waits once per zone until all of them are `ACTIVE`. Last,
it sends new records and a new TTL to the recordsets the plan marks for an
update, and waits once per zone again. Up to `--concurrency` zones proceed in
parallel. Each write records its own time-to-ready, under `zone` or `recordset`.
A zone or recordset that reaches `ERROR` fails the run as `propagation_error`
without a retry.

Every zone is created below the scenario's `zone_suffix`, `dizzy.test.` in the
bundled profiles. Pass `--set zone_suffix=<domain>.` on a cloud that allows only
certain top-level domains, or where another project owns a parent zone of the
suffix.

With its default settings, Designate reports a nameserver it cannot reach as
`ERROR` only after 2.5 to 4.5 minutes, longer than the default `--timeout` of
`1m`. A write still `PENDING` at the deadline fails the run with an error that
says to raise `--timeout`. Pass `--timeout 5m` to see Designate's own `ERROR`.

With `distribution.lookup_ratio` above 0, which no bundled profile sets, the
plan marks a share of the recordsets for a lookup. After each create and update
of a marked recordset has turned `ACTIVE`, dizzy asks every nameserver of the
zone over DNS until each one answers with the planned records and TTL, and
records how long after `ACTIVE` that took. Without `--nameserver` it asks the
nameservers Designate lists for the zone, so this host has to resolve their
names and reach their port 53. A nameserver that answered by the `--timeout`
deadline, but never with the planned records and TTL, fails the run as
`mismatch`, and one that never answered fails it as `no_answer`. An `NXDOMAIN`,
`SERVFAIL` or `REFUSED` counts as an answer, and a lookup with both failures
counts as `mismatch`. The lookups of one zone run up to `--concurrency` at once,
inside up to `--concurrency` zones.

The quota pre-check counts the zones already in the project against the `zones`
quota and names what is left, e.g.
`plan exceeds project quota; raise these quotas before applying: zones need 20, available 7 (limit 10, used 3)`.
It compares the recordsets and records of the plan's largest zone, and the
records of its largest recordset, with their limits, and counts 2 recordsets on
top of the planned ones for the SOA and NS Designate adds. Designate's default
is 10 zones, so `medium` needs its `zones` quota raised to 20 and `large` to 50.
A token without a project or a denied read (HTTP 403) skips the pre-check with a
warning; any other read failure aborts the run before anything is created. A
write refused with HTTP 413 during the run counts as `quota` and stops the run
without a retry. Designate's default policy lets a project `member` do
everything the command needs.

**On interrupt.** SIGINT/SIGTERM writes the run record first, then tears the
partial topology down in reverse dependency order, logs the deletion count, and
exits non-zero naming the run id. A second signal aborts hard, leaving the record
for a manual `cleanup`. `--keep-on-abort` skips the teardown. A *successful*
apply always keeps its resources — that is the point of the run record.

An apply that *fails* keeps what it created for inspection, and the run record
lists it. `placement apply` is the exception: it tears down after a failure as
it does on an interrupt, because what it leaves behind is visible to the whole
cloud. `--keep-on-abort` switches both teardowns off. On an interrupt it starts
no new call and lets those under way finish, each within `--timeout`, before it
tears down, because Placement completes a request whose client has gone. A
create that ran into `--timeout` can still land later for the same reason, so
the error then ends with the `placement cleanup --run-id <id>` command to run
once more.

## `chaos`

Uses the scenario as a spatial **envelope** rather than a target: for the whole
duration it creates *and* deletes planned resources at random, seeded intervals,
so the live population never exceeds the scenario's counts and only planned
resources are ever created. See [The churn engine](../explanation/churn-engine.md).

Every flag can instead be set in a `chaos:` block in the scenario YAML; flags
override the block. Every built-in profile except `scenarios/c5c3/small.yaml`
ships such a block, so `chaos` runs them with no extra flags; the `c5c3`
namespace has no `chaos`.

| Flag | Default | Description |
|---|---|---|
| `--duration <duration>` | — | Total wall-clock runtime (required, via flag or the `chaos:` block). `0` runs until SIGINT or SIGTERM; only the flag selects this, since `duration: 0` in the block means unset |
| `--bucket-width <duration>` | `1h` | Width of one time bucket in the series of a run with `--duration 0`, at least `1m`. A bounded run ignores it and keeps ten equal buckets |
| `--min-interval <duration>` | `200ms` | Minimum random delay between scheduled actions |
| `--max-interval <duration>` | `3s` | Maximum random delay between scheduled actions |
| `--max-parallel <n>` | `--concurrency` | Maximum concurrent in-flight churn operations |
| `--churn-ratio <float>` | `0.5` | Create bias at steady state, 0–1 |
| `--target-fill <float>` | `0.8` | Fraction of the envelope to keep populated on average, 0–1 |
| `--no-cleanup` | off | Leave resources in place at the end of the run *and* on interrupt |

Namespace-specific:

| Flag | Namespace | Default | Description |
|---|---|---|---|
| `--external-network <name>` | `neutron` | auto-detect | As for `apply` |
| `--volume-type <name>` | `cinder` | cloud default | As for `apply` |
| `--resize-ratio <float>` | `cinder` | `0.3` | Probability per churn step of extending a live, not-yet-resized volume to its planned target; `0` disables |
| `--token-ratio <float>` | `keystone` | `0.3` | Probability per churn step of issuing a token as a live, assigned user or authenticating with a live application credential or trust; `0` disables all three |
| `--lifecycle-ratio <float>` | `nova` | `0.3` | Probability per churn step of mutating a live server (stop/start, resize, or live-migrate); `0` disables |
| `--lifecycle-ratio <float>` | `glance` | `0.3` | Probability per churn step of mutating a live image (deactivate/reactivate, visibility flip, member add/remove, or metadata churn); `0` disables |
| `--retrieve-ratio <float>` | `barbican` | `0.3` | Probability per churn step of one read-back: the payload of a live stored secret the plan marks for read-back, byte-compared; the ACL of a live secret; or a live consumer in its container's list; `0` disables all three |
| `--update-ratio <float>` | `octavia` | `0.3` | Probability per churn step of setting a live listener or member to `admin_state_up=false` and back to `true`; `0` disables |
| `--query-ratio <float>` | `placement` | `0.5` | Probability per churn step of one allocation-candidate query; `0` disables |
| `--lifecycle-ratio <float>` | `placement` | `0.3` | Probability per churn step that sends no query of changing the inventory totals of a live provider in place; `0` disables |
| `--update-ratio <float>` | `designate` | `0.3` | Probability per churn step of giving a live recordset the new records and TTL its plan holds, at most once per lifetime; `0` disables |
| `--browse-ratio <float>` | `horizon` | `0.3` | Probability per churn step that a live session browses: loads its pages and switches project as its plan says, at most once per login; `0` disables |
| `--horizon-url <url>` | `horizon` | | As for `apply`; required |
| `--privilege`, `--domain`, `--roles` | `keystone` | | As for `apply` |
| `--privilege` | `placement` | `auto` | As for `apply` |
| `--nameserver <host[:port]>` | `designate` | | As for `apply` |

`barbican chaos` churns stored secrets, containers, ACLs and consumers and
never touches the plan's orders. A container is created only while the secrets
it references are live, and a secret is not deleted while a live container
references it. An ACL is set only while its secret is live and a consumer
registered only while its container is live, and neither a secret with a live
ACL nor a container with a live consumer is deleted. Before it creates
anything, the command runs the quota pre-check of `barbican apply` against the
plan's secrets, containers and consumers only; an abort there writes no run
record. It reads back a secret's payload only when the plan marks the secret
for read-back, and may read back any ACL or consumer, each at most once per
lifetime. A consumer's read-back checks only that the consumer is in its
container's list. A read-back that returns data that differs from what was
written does not stop the churn: the run finishes, tears down unless
`--no-cleanup` is set, and then exits non-zero. The run record's `error`
names the count, e.g.
`read-back mismatch (run <id>): 2 read-back(s) returned data that differs from what was written`.
The leak check finds a secret by its `dizzy_run` metadata, or, for a secret
without any metadata, by its `creator_id` being the user of the command's
token; with a token that names no user, it cannot see a stored secret whose
stamp failed.

`octavia chaos` churns seven kinds of node: the VIP networks, their subnets,
the load balancers, listeners, pools, members, and health monitors. The subnet
and the pool are nodes of their own, so the run record lists them as an
`apply` record does. An object is created only while its parents are live and
deleted only once its children are gone, along the chain network, subnet, load
balancer, listener, pool, and then the members and health monitors of a pool.
Operations on one load balancer and its objects run one at a time, because
Octavia answers a write to a load balancer that is not ACTIVE with HTTP 409;
different load balancers proceed in parallel. Every create in a load
balancer's family, every delete of a listener, pool, member, or health
monitor, and every admin-state toggle waits until the load balancer is ACTIVE
again, and a load balancer delete waits until the load balancer is gone. A
load balancer that reaches ERROR fails that operation as `provisioning_error`,
and the churn goes on. During the churn each delete removes a single object,
without cascade. When a child whose own delete failed is still attached,
Octavia refuses the delete of its load balancer with HTTP 400; the run keeps
that load balancer in the record and deletes it again before its next create.
Only the teardown cascades, as `octavia cleanup` does.

With probability `--update-ratio` per churn step, the command sets a live
listener or member to `admin_state_up=false`, waits until the load balancer is
ACTIVE again, sets the object back to `true`, and waits again. Each listener
or member is toggled at most once per lifetime. A disable that fails sends no
re-enable, and a re-enable that fails leaves the object disabled until its
node's next delete. A provider that refuses the change answers HTTP 501, which
records one failed `update` as `http_other`. Before it creates anything, the
command runs the quota pre-check of `octavia apply` against the whole plan,
since the churn populates every kind the plan holds; an abort there writes no
run record. The leak check lists the run's load balancers, subnets, and
networks by tag; listeners, pools, members, and health monitors cannot outlive
the cascade of their load balancer. Run an amphora provider with
`--timeout 5m`, as for `apply`: every time the churn creates a load balancer
again, the provider boots a new amphora VM.

`placement chaos` churns resource providers and allocations. A provider is
created, with its inventories, traits and aggregate, only while its parent is
live, and an allocation only while every provider it claims from is; a provider
is deleted only once its children and allocations are gone, which is Placement's
own rule. The custom resource classes and traits are created before the churn
starts and deleted by the teardown. If that fails, the run tears down what it
created and exits non-zero without a run record.

Each churn step first draws a query with probability `--query-ratio`. Only a
step that draws none can update a provider, with probability
`--lifecycle-ratio`, and only a step that does neither creates or deletes. With
the defaults half of the steps are queries and an update is drawn on 15%. A
provider is updated at most once per lifetime, so a draw that finds none left to
update creates or deletes instead, and far fewer steps end up as updates. A
query belongs to no resource, so it runs even while the population is empty and
finds nothing. An update moves each planned inventory of a provider to its
second total, never below what the plan claims from it. The churn
always uses dizzy's own resource classes; `--resource-classes` exists on `apply`
alone. Do not run it while a `placement monitor --reclaim-orphans` runs on the
same cloud, from whatever project.

`designate chaos` churns zones and recordsets. A recordset is created only
while its zone is live, and a zone is deleted only once its recordsets are
gone. Recordsets of one zone are written in parallel. Each create and update
waits until the zone or recordset it wrote is `ACTIVE`, and each delete until
Designate answers 404. A zone or recordset that reaches `ERROR` fails that
operation as `propagation_error`, and the churn goes on. Before it creates
anything, the command runs the quota pre-check of `designate apply` against the
whole plan; an abort there writes no run record. Pass `--timeout 5m` to see
Designate's own `ERROR`, as for `apply`.

With probability `--update-ratio` per churn step, the command sends a live
recordset the new records and TTL its plan holds. Only the recordsets the plan
marks for an update, a share set by `distribution.update_ratio`, can get one,
each at most once per lifetime. A draw that finds none left to update creates or
deletes instead. An update drawn for a recordset whose create failed is counted
but not sent.

A recordset marked for a lookup is looked up after its create and after its
update, as in `apply`. A failed lookup does not stop the churn: the run
finishes, tears down unless `--no-cleanup` is set, and then exits non-zero. The
run record's `error` names the counts, e.g.
`nameserver lookups failed (run <id>): 2 mismatch, 1 no answer`. The leak check
lists the run's zones by name and stamp, as `designate cleanup` does.
Recordsets go with their zone.

By default a churn run tears its resources down at the end **or when
interrupted**, then runs a leak check. `--no-cleanup` is the single opt-out,
leaving them for an explicit `cleanup`.

With `--duration 0` the signal is the normal end of the run. It writes the final
run record, tears down and runs the leak check as a bounded run does when its
duration elapses, and exits 0 when they succeed. With `--no-cleanup` it prints
`churn complete`.

While it runs, every churn run rewrites `run-<id>.json` once a minute, starting
one minute after the start, so a killed process or a lost node leaves a record
at most about a minute old. A run stopped by a signal while operations are still
in flight rewrites it once more before it waits for them. A record written this
way carries `"incomplete": true` and its `finishedAt` is the checkpoint time;
the final record omits the key. A checkpoint that cannot be written logs a
warning and the run goes on.

## `pressure`

`keystone` only. Runs a closed-loop load against Keystone's token validation,
revocation and role-listing path: a fixed number of workers each send one
request after another, with no pause in between, for the whole duration. The
churn of `chaos` never reaches this path, because its only token operation is
a password login. With `probe` or the propagation probe, the run also sends
the pool's tokens to Nova, Neutron, Cinder and Glance, and `bad_token` sends
those services tokens they have to reject. See
[Pressure mode](../explanation/pressure-mode.md).

> **Run `pressure` on a lab, never on a shared cloud.** Every `revoke` and
> every revocation of the propagation probe is a real revocation event, and on
> Keystone 2026.2 each one flushes the token validation cache for every user
> of that Keystone, not only for the run's own users. The verb, with `probe`,
> `bad_token` and the propagation probe, belongs on a lab or on the
> [`devstack-c5c3`](../how-to/run-against-devstack-c5c3.md) stack.

A `pressure:` block in the scenario YAML sets the duration, the bucket width,
the workers, the token pool, the churn users, the mix, the propagation probe
and the stages; the flags override all of these but the stages, which have no
flag. Every built-in Keystone profile ships such a block, so `pressure` runs
them with no extra flags. See
[The `pressure:` block](scenario-schema.md#the-pressure-block).

| Flag | Default | Description |
|---|---|---|
| `--scenario <path>` | — | Path to the Keystone scenario YAML file (**required**) |
| `--set <key>=<value>` | — | Override one scenario value; repeatable. Takes the Keystone scenario's keys; the `pressure:` block has none |
| `--duration <duration>` | — | Total wall-clock runtime of the workers (required, via flag or the `pressure:` block). `0` runs until SIGINT or SIGTERM; only the flag selects this, since `duration: 0` in the block means unset |
| `--bucket-width <duration>` | `1h` | Width of one time bucket in the series of a run with `--duration 0`, at least `1m`. A bounded run keeps ten equal buckets of a tenth of its duration, but a value under `1m` still fails, e.g. `pressure bucket-width must be at least 1m0s, got 30s` |
| `--workers <n>` | `16` | Closed-loop workers, 1 to 1024. `0` takes the block's value or the default |
| `--tokens <n>` | `100` | Size of the token pool. `0` takes the block's value or the default |
| `--churn-users <n>` | `1` | Users reserved for `grant_churn`, taken from the end of the plan's regular users, so a fan user is never one; they never enter the token pool. Reserved only when `grant_churn` has a positive weight; `0` reserves none and then needs a `grant_churn` weight of `0`. A negative value fails with `--churn-users must not be negative, got -1` |
| `--mix <operation>=<weight>` | see below | Weight of one operation; repeatable |
| `--propagation-every <duration>` | `0` | Revoke one pool token at this interval and poll a service with it until it answers 401; `0` switches the propagation probe off, also when given as a flag over a scenario block. A negative value fails with `--propagation-every must not be negative, got -1s`. See **The propagation probe** below |
| `--propagation-timeout <duration>` | `10m` | Ceiling of one propagation probe; a probe still accepted after it counts as a timeout. A negative value fails whether or not the propagation probe is on, and `0` fails while the probe is on, both with `--propagation-timeout must be positive, got <value>`, e.g. `--propagation-timeout must be positive, got 0s` |
| `--no-cleanup` | off | Leave resources in place at the end of the run, on interrupt *and* after a failed setup |
| `--privilege auto\|admin\|domain-manager` | `auto` | Privilege tier. `auto` classifies the caller's token, `admin` asserts the admin tier without classifying it, and `domain-manager` fails before any API call. Only the admin tier runs |
| `--domain <name>` | the token's domain | Without effect, since only the admin tier runs. Setting it logs `--domain and --roles are ignored: keystone pressure runs in the admin tier only` |
| `--roles <csv>` | `member,reader` | Without effect, since only the admin tier runs. A value other than the default logs the same warning as `--domain` |

A worker draws each operation with probability its weight divided by the sum
of the weights, so a weight of `0` switches an operation off. Each `--mix`
sets one weight and leaves the others at the block's value or the default;
when two `--mix` values name the same operation, the later one wins.

| Operation | Default weight | What one draw sends |
|---|---|---|
| `validate` | `60` | `GET /v3/auth/tokens` with the admin token as `X-Auth-Token` and a pool token as `X-Subject-Token`, the request keystonemiddleware makes on a cache miss |
| `effective` | `5` | For a fan user when the scenario has one, otherwise for the user of a pool token: `GET /v3/role_assignments?user.id=<id>&effective=true`, then `GET /v3/users/<id>/projects`, then `GET /v3/auth/projects` sent with that user's token. With fan users, a draw picks one at random, and the token is the fan user's own, outside the pool. The first error ends the draw |
| `revoke` | `2` | Takes a token out of the pool and sends `DELETE /v3/auth/tokens` with it as `X-Subject-Token`, then a password login (`POST /v3/auth/tokens`) for the same user and project, whose token goes back into the pool. The login runs even when the revocation failed. The draw succeeds only when both calls do |
| `grant_churn` | `2` | Unassigns one of the churn users' role assignments (`DELETE /v3/projects/<project>/users/<user>/roles/<role>`, or `/v3/domains/<domain>/...` for a domain-scoped one) and assigns it again with a `PUT` to the same path, so Keystone's assignment caches keep being invalidated. The `PUT` runs even when the `DELETE` failed, and the draw fails with the first error. One worker at a time churns a given assignment |
| `issue` | `1` | A password login (`POST /v3/auth/tokens`) for the user and project of a pool token, whose new token replaces it. The old token is not revoked, so the draw measures the login alone. When the login fails, the old token goes back into the pool |
| `probe` | `0` | Picks a pool token and, at random, one of the services its catalog lists, and sends that service's cheapest authenticated read with the token as `X-Auth-Token`: `GET <compute>/limits` to Nova, `GET <network>/v2.0/networks?limit=1` to Neutron, `GET <block-storage>/limits` to Cinder, whose catalog URL already carries `/v3/<project_id>`, or `GET <image>/v2/images?limit=1` to Glance. One request, whose body is discarded. See **Probes** below |
| `bad_token` | `0` | Picks a pool token and, at random, one of the services its catalog lists, and sends the request of a `probe` with a token the service has to reject in place of the pool token: a revoked pool token or a random one. A 401 is the expected answer and counts as a success; a 2xx fails as `accepted`. See **Bad tokens** below |

Every draw is one sample under its operation's name, whatever calls it made:
a `revoke` sample covers the revocation and the reissue together. No operation
retries, so a failed call is a failed sample. When the reissue of a `revoke`
fails, the pool shrinks by one and the run logs the warning
`token pool shrank; a reissue failed`; a draw that finds the pool empty fails
as `pool-empty`. The error breakdown labels a failure
`canceled`, `timeout`, `forbidden`, `not-found`, `unauthorized` (a 401, e.g.
a service refusing a live pool token), `transient` (a 500, 502, 503, 504 or
429), `other` (any other failure, a 400 or a 501 among them), `pool-empty`,
`no-service` (a `probe` or `bad_token` draw whose token's catalog lists none
of Nova, Neutron, Cinder and Glance) or `accepted` (a service that answered a
`bad_token` draw with a 2xx).

Before it makes any API call, the command checks its input. A mix whose
weights are all `0` fails with
`pressure mix: every weight is 0; at least one operation needs a positive weight`.
A `--mix` value that is not `<operation>=<weight>`, names an unknown operation
or carries a weight that is not a non-negative integer fails with an error
that starts with `--mix:`, e.g. `--mix: unknown operation "nope"`. Without a
duration from the flag or the block, the command fails with
`pressure duration must be set and positive, got 0s`.

A run goes through these steps:

1. **Privilege pre-check.** With `--privilege auto`, the read-only pre-check
   of `apply` classifies the caller's token; `--privilege admin` asserts the
   admin tier and skips the classification. Only the admin tier runs:
   validating and revoking other users' tokens and listing their role
   assignments are admin operations in Keystone's default policy. A detected
   domain-manager tier fails before any write, and `--privilege domain-manager`
   fails before any API call:

   ```console
   $ dizzy keystone pressure --scenario scenarios/keystone/small.yaml --privilege domain-manager
   error: keystone pressure needs the admin tier: validating and revoking other users' tokens and listing their role assignments are admin operations; the caller resolved to tier "domain-manager"
   ```

2. **Provisioning.** Creates the plan's domains, roles, implied-role rules,
   projects, users and role assignments exactly as `apply` does, without
   `apply`'s token stage.
   The fan users and their grants are among them.
3. **Granting the reader role.** After the check of the plan against the
   options below, a run with a positive `probe` weight or with the
   propagation probe looks up the cloud's `reader` role by name and grants it
   to the user of every pool pair, the distinct `(user, project)` pairs the
   pool's tokens are scoped to, on that pair's project. Neither a churn user
   nor a fan user gets it, and a run whose only request to the services is
   `bad_token` looks up and grants nothing. The lookup and each grant retry
   a transient failure as a fan user's grant of a stage does, `--timeout`
   bounding each attempt; the lookup is no call in the metrics summary. At
   most `--concurrency` grants are in flight. The grants count as
   `role_assignment` calls in the metrics summary and as
   `role_assignment`/`create` in the `--otel` export, as the provisioning's
   grants do. They join the run's created resources and go with the teardown;
   the `reader` role is the cloud's and stays. A pool user's `effective`
   listing, which a run without fan users draws, counts the grant too. The
   run then logs
   `granted reader role to the pool users` with `grants`, the number of
   grants, e.g. for the `small` profile with `--mix probe=30`:

   ```text
   level=INFO msg="granted reader role to the pool users" grants=14
   ```

   When the lookup fails, e.g. on a cloud without a role named `reader`, the
   run makes no grant, logs the warning
   `pool users get no reader role; a service whose read policy asks for it refuses the probes with 403`
   with the `error`, `role "reader" not found` for a missing role, and goes
   on. The first failed grant ends the setup with
   `granting reader role (run <id>): granting role "reader" to the pool users (<n> of <m> granted): …`,
   whose `<m>` counts the pool pairs. See **Probes** below for why the run
   needs the role.
4. **Priming the token pool.** Issues `--tokens` project-scoped tokens, round
   robin over the distinct `(user, project)` pairs of the plan's
   project-scoped role assignments in plan order, leaving out the churn users
   and the fan users. Then it issues one more token per fan user, scoped to
   the project of the fan user's first project-scoped grant in plan order;
   these tokens stay outside the pool. Each issue is a password login, which
   Keystone spends about 175 ms on in bcrypt, with at most `--concurrency`
   issues in flight: 1000 tokens at the default `--concurrency 8` take about
   22 s before the first worker starts. The first failed issue stops the
   priming, e.g. `priming token pool (3 of 7 issued): …`, whose counts include
   the fan users' tokens. A run with a positive `probe` or `bad_token` weight
   or with the propagation probe needs at least one of Nova, Neutron, Cinder
   and Glance in the first pool token's catalog. When that catalog lists none
   of them, the priming fails before any token enters the pool with
   `pressure probe needs at least one of nova, neutron, cinder, glance in the pool users' catalog; the first pool token's catalog lists none`.
5. **The workers** run for the duration, or with `--duration 0` until SIGINT
   or SIGTERM. A draw in flight when the run ends finishes or times out on
   its own, and the run waits for it. A run with stages runs them one after
   the other; see **Stages** below.
6. **Results.** Prints the metrics summary and the `Pressure` table to stdout,
   writes `run-<id>.json` with a `pressure` object and prints
   `run record written to run-<id>.json`. See
   [What `report` renders](metrics.md#what-report-renders).
7. **Teardown and leak check**, as for `chaos`: prints
   `deleted <n> resource(s) for run <id>`, then
   `leak check: no run-named resources remain` or
   `leak check: <n> run-named resource(s) still present after teardown`.

**The token pool.** A draw that needs a token picks one from the pool at
random. The pool lives in process memory only: no token and no password
reaches the run record, the logs or a checkpoint, so a killed run cannot
resume its pool. A refresher re-issues every pool token and every fan user's
token that comes within a margin of its expiry, the smaller of 5 minutes and
a quarter of the token lifetime, so a run longer than the lifetime keeps
valid tokens. The lifetime is that of the first pool token. The refresher
looks every half margin, with at most `--concurrency` issues in flight, and
swaps a new token in only after its issue succeeded; a failed issue keeps the
old token until the next look. When the first pool token reports no usable
expiry, the refresher does not start and the run logs a warning. The issues
of the priming and of the refresher count as `token` calls in the metrics
summary and are no pressure operation. `validate`, `revoke`, `issue`,
`probe`, `bad_token` and the propagation probe take their tokens from the
pool only, so a fan user's token is never validated, revoked, replaced or
sent to Nova, Neutron, Cinder or Glance, and `grant_churn` never touches a fan
user's grant.

After provisioning and before the reader grants and the priming, the command
checks the plan against the options, and each failure goes through the
setup-failure path below:

- `pressure needs at least one project-scoped assignment outside the churn and fan users to issue pool tokens from; the plan has none`
- `pressure fan user "<name>" holds no project-scoped assignment to scope its token to`
- `pressure.churn_users (<n>) must leave at least one user outside the churn set; the plan has <m> users`,
  where `<m>` counts the regular users, while `grant_churn` has a positive
  weight
- `pressure grant_churn needs the churn users to hold at least one assignment; the last <n> regular user(s) of the plan hold none`,
  while `grant_churn` has a positive weight, so a run with `--churn-users 0`
  needs a `grant_churn` weight of `0`

**Probes.** `probe`, `bad_token` and the propagation probe send their requests
to the endpoints in the pool token's own catalog, not in the admin's. Every
token the command issues for the pool, in the priming, the refresher, a
`revoke`, an `issue` or the propagation probe, keeps the URLs of Nova,
Neutron, Cinder and Glance from the catalog that comes with it, picked with
the region and the interface of the clouds.yaml entry, and with the public
interface when the entry names none or one other than `internal`,
`internalURL`, `admin` and `adminURL`. Cinder's catalog URL carries the project
id, `/v3/<project_id>`, so every token goes to the Cinder endpoint of its own
project; the admin's catalog would name the admin's project, and Cinder
refuses a member token of another project there. A service the token's
catalog does not list is left out for that token, and a draw picks among the
services that remain. A catalog that cannot be read fails the issue with
`reading the token's catalog: …`. A request to a service never
re-authenticates, so a 401 is the answer to that one request, and a `probe`
draw that gets one fails as `unauthorized`.

A pool user holds only the plan's roles, which are the run's own, and a
scenario's implied-role rules link them only to each other, so no service's
policy names them. Under their default policies, Cinder's
`GET /v3/<project_id>/limits` and Glance's `GET /v2/images` ask for `reader`
on the token's project, and without it they refuse every probe with a 403,
which fails as `forbidden`. A run with `probe` or the propagation probe
therefore grants the pool users the cloud's `reader` role on their projects
before the priming (step 3 above), and the teardown removes the grants with
the rest of the run's resources. `bad_token` gets no grant: a service refuses
its tokens before any policy check.

Every `probe` draw is one sample of `probe` in the `Operations` table, as every
draw is. A draw that sends its request is also one sample under its service in
the record's [`pressure.probes`](run-record.md#probes), which the `Pressure`
table prints as a `Probes` table with one row per service; a draw that fails
as `pool-empty` or `no-service` sends none and is not in it. The `bad_token`
draws go to `pressure.badTokens` and a `Bad tokens` table the same way. Both
tables have the columns of the `Operations` table with `SERVICE` in place of
`OPERATION`, and their `OPS/S` divides by the same time as the `Operations`
table's. After the priming, a run with a positive `probe` or `bad_token`
weight or with the propagation probe logs `probe services` with `services`,
those the first pool token's catalog lists:

```text
level=INFO msg="probe services" services="[nova glance]"
```

**The propagation probe.** `--propagation-every`, or `propagation.every` in
the block, starts a probe that measures how long a service keeps accepting a
revoked token. It runs beside the workers, not as a weighted draw. At every
interval it takes a token out of the pool, revokes it and reissues a token for
the same user and project into the pool, as a `revoke` draw does: the reissue
runs even when the revocation failed, and a failed reissue shrinks the pool
and logs `token pool shrank; a reissue failed`. These revocations are real
revocation events. `revocations` and the buckets' `REVOCATIONS` count the
`revoke` draws only; the probe's revocations count as `token` calls under
`metrics`, and as `token`/`revoke` in the `--otel` export. The probe then
polls one service with the revoked token, sending the request of a `probe`
once a second until the service answers 401. The delay is the time from the revocation to that 401.
The probes take the services in turn, in the order `nova`, `neutron`,
`cinder`, `glance`, among those the first pool token's catalog lists; when the
revoked token's own catalog lacks the service in turn, the probe polls the
first service that catalog lists. A poll that fails another way, e.g. with a
5xx, a 403 or a timeout, does not end the probe; it costs a second until the
next poll. `--timeout` bounds the revoke and the reissue each, and each poll
ends at `--timeout` or at the probe's ceiling, whichever comes first.

A probe whose service has not answered 401 when `--propagation-timeout`, or
`propagation.timeout` in the block, has passed since the revocation counts as
a timeout, with the ceiling as its delay, and logs a warning with `service`
and `timeout`:

```text
level=WARN msg="propagation probe timed out; the service still accepted the revoked token" service=nova timeout=10m0s
```

A new probe starts at every interval while earlier ones still poll, so a slow
probe never delays the next: with an interval of `30s` and the default ceiling
of `10m`, about 20 are in flight at once. A probe skipped before its first
poll records no delay and logs `propagation probe skipped; the token pool is empty`,
`propagation probe skipped; the revoke failed` with the `error`, or
`propagation probe skipped; the token's catalog lists no service`. A probe
still running when the run ends is abandoned without a log line and recorded
neither as a delay nor as a timeout. The end of the run does not cut a revoke
or a reissue short: a probe it catches during either finishes both, each
within `--timeout`, and still puts a new token for the user and project into
the pool. The `starting pressure run` log line carries `propagation`, the
interval or `off`.
The record keeps the interval, the ceiling, the number of probes, the
timeouts and the delays as `pressure.propagation`, and the delays also as the
`revocation` entry of `metrics.readiness`; see
[`propagation`](run-record.md#propagation). The `Pressure` table prints them
as a `Propagation` block after the `Probes` and `Bad tokens` tables, every
duration rounded to the millisecond, with `-` on the `delay:` line when no
probe completed.

**Bad tokens.** A `bad_token` draw picks a pool token for its length and its
catalog's services, then sends a token the service has to reject in its
place. When the run holds a pool token that `revoke` or the propagation probe
revoked at least 5 minutes earlier, about half the draws send one of those.
The others, and every draw before then, send a random string as long as the
pool token, drawn from `A-Za-z0-9-_`, the alphabet of a Fernet token. Five
minutes is keystonemiddleware's default token cache time, so a `bad_token`
draw never measures the cache the propagation probe measures. The run keeps
the last 256 revoked tokens in process memory only, as it keeps the pool. A
401 is the expected answer and counts as a success with its latency; a 2xx
fails as `accepted`, and every other failure keeps its label. The operation
exists to load the services' rejection path and is off by default. It belongs
on a lab, never on a shared cloud.

For a run with `--mix probe=30 --mix bad_token=20 --propagation-every 30s`
whose pool tokens list Nova and Glance, the `Pressure` table continues after
the `Operations` table with:

```text
Probes
SERVICE    OPS     OK  FAILED  OPS/S      MIN      MEAN       P50       P90       P95       P99        MAX
glance   61204  61204       0  170.0  5.912ms  13.873ms  12.604ms  19.311ms  22.147ms   29.85ms  118.402ms
nova     60877  60877       0  169.1  3.481ms   8.226ms   7.519ms  11.642ms  13.408ms  18.733ms   96.115ms

Bad tokens
SERVICE    OPS     OK  FAILED  OPS/S      MIN     MEAN      P50      P90      P95       P99       MAX
glance   40981  40981       0  113.8  2.204ms  5.187ms  4.713ms  7.395ms  8.531ms  11.906ms  64.287ms
nova     40640  40640       0  112.9  2.117ms  4.968ms  4.502ms  7.081ms  8.214ms  11.473ms   58.92ms

Propagation
  every:     30s
  timeout:   10m0s
  probes:    12
  timed out: 0
  delay:     p50 2.1s / p95 4.8s / p99 6.2s / max 6.2s
```

See [What `report` renders](metrics.md#what-report-renders).

**Stages.** A `stages:` list in the `pressure:` block divides a bounded run
into consecutive stages, each of which can grow the fan users' grants; see
[Stages](scenario-schema.md#stages) for its keys and checks. There is no flag
for it. The command gives each stage a window of the run duration, from the
flag or the block. A stage with a `duration` keeps it. The stages without one
share what the others leave equally, the last of them taking the remainder of
the division. When every stage has a duration and they add up to less than
the run duration, the last stage runs to the end. Four stages without a
duration over `--duration 20m` run 5m each, a stage of `2m` and two without a
duration over `5m` run 2m, 1m30s and 1m30s, and stages of `1m` and `1m` over
`3m` run 1m and 2m.

The run enters the first stage before the first worker starts. At the end of
every later window, each worker finishes the draw it has in flight and waits,
so no draw is in flight while the run enters the next stage; the workers
resume once it is entered. Entering a stage with `fan_assignments` grants
every fan user a role on more projects until it holds that many: on the first
projects in plan order it holds no grant on, with the plan's roles in turn.
A grant retries a transient failure as a provisioning grant does. The time a
stage takes to enter comes out of its window, so the run still lasts its
duration. A stage entered after its window ended records no operations, and
the run logs
`stage entered after its window ended; it records no operations`. A stage
whose entry is still running when the run's duration ends is not recorded:
the run logs
`the run ended while a stage was being entered; the stage is not recorded`,
the record and the `Stages` table list only the stages before it, the grants
that entry made are in [`created`](run-record.md#created) and are torn down
with the rest, and the run counts as completed. Size the stage windows so
that their grants fit. Each stage logs `entering stage` with `run` and
`stage`, numbered from 1, and a stage with `fan_assignments` adds
`fanAssignments`, `granted`, the grants it made, and `took`:

```text
level=INFO msg="entering stage" run=1a2b3c4d stage=2 fanAssignments=1000 granted=500 took=6.728945112s
```

The `starting pressure run` log line carries `stages`, the number of stages.
A staged run prints a `Stages` table after the `Operations` table and any
`Probes`, `Bad tokens` or `Propagation` output, with an `all` row and one row
per operation for each stage, e.g. for stages of
`fan_assignments` 500 and 1000 over `--duration 4m`:

```text
Stages
STAGE   FAN  START     END   OPERATION     OPS      OK  FAILED   OPS/S     P50     P95     P99
    1   500  2ms       2m0s  all        214920  214920       0  1791.0  11.8ms  15.6ms  19.4ms
    1   500  2ms       2m0s  effective  143280  143280       0  1194.0  12.4ms  15.9ms  19.7ms
    1   500  2ms       2m0s  validate    71640   71640       0   597.0  2.01ms  2.84ms  3.66ms
    2  1000  2m6.731s  4m0s  all         63560   63560       0   561.1  40.2ms  47.8ms  55.1ms
    2  1000  2m6.731s  4m0s  effective   42373   42373       0   374.1  41.7ms  48.3ms  55.6ms
    2  1000  2m6.731s  4m0s  validate    21187   21187       0   187.0  2.09ms  2.95ms  3.82ms
```

`START` is the offset at which the workers resumed in the stage and `END` the
end of its window; see [What `report` renders](metrics.md#what-report-renders).
The command checks the stages against the run duration before it makes any
API call:

- `pressure.stages need a bounded run; --duration 0 selects a run without an end`
- `pressure.stages: the stage durations add up to 4m0s, more than the run duration 3m0s`
- `pressure.stages: the stages with a duration fill the run duration 3m0s, leaving nothing for the 1 stage(s) without one`

A stage that fails to enter ends the run like a failed setup; see the table
below.

**Global flags.** `--concurrency` bounds the provisioning, the reader grants,
the priming of the pool, the refresher and the grants of a stage, not the
workers; `--workers` sets their number. `--timeout` bounds each draw of a
worker, all of its calls together, each issue of the priming and the
refresher, each provisioning and teardown call, the lookup of the `reader`
role, each attempt of a reader grant or a stage grant, and the revoke, the
reissue and each poll of a propagation probe. `--seed` overrides the scenario seed, which
also seeds the workers' generators and the propagation probe's. `--otel`
exports the client's calls, among them `token`/`validate` and `token`/`revoke`,
the requests to the services under the kinds `probe`, `bad_token` and
`propagation` with the service as the operation, and each propagation delay
as a time-to-ready of kind `revocation`; see [Metrics](metrics.md).

**Connections.** The identity client keeps up to `--workers` plus
`--concurrency` idle connections to the Keystone endpoint, where other verbs
keep 2. Over HTTP/1.1 a smaller pool would close most connections after each
request, and the latency samples would then include a TCP and TLS handshake.
The requests to Nova, Neutron, Cinder and Glance share the identity client's
connection pool. The same limit holds for each service host, but all hosts,
Keystone included, share one total: 100 idle connections, net/http's default,
or the per-host limit when that is larger.

**End of the run.** By default the run tears its resources down at the end or
when interrupted, then runs the leak check, as `chaos` does. With
`--duration 0` the signal is the normal end of the run. `--no-cleanup` leaves
the resources in place and prints the hint to reclaim them, with
`pressure interrupted; …` after an interrupt of a bounded run:

```text
pressure complete; resources left in place — reclaim with: keystone cleanup --run run-1a2b3c4d.json
```

When the run record could not be written, the hint names `--run-id <id>`
instead of `--run`.

A failure before the workers start, while provisioning, checking the plan
against the options, granting the reader role or priming the pool, first
writes a record with `error` set and the resources created so far, the reader
grants made before the failure among them, and prints its path. It then tears
those resources down and prints `deleted <n> resource(s) for run <id>`, with
no leak check, or with `--no-cleanup` prints
`pressure setup failed; resources left in place — reclaim with: keystone cleanup --run run-<id>.json`.
A stage that fails to enter, because one of its grants failed, takes the same
path: the run ends there, and the record carries no `pressure` object and
lists the grants the stages made so far among the resources, so the teardown
removes them too. The command exits non-zero with an error that names the
step and the run id:

| Step | Error |
|---|---|
| Provisioning | `provisioning plan (run <id>): …` |
| Checking the plan against the options | `building pressure set (run <id>): …` |
| Granting the reader role | `granting reader role (run <id>): granting role "reader" to the pool users (<n> of <m> granted): …` |
| Priming | `starting pressure run (run <id>): priming token pool (<n> of <m> issued): …`, or, for a run with `probe`, `bad_token` or the propagation probe, `starting pressure run (run <id>): pressure probe needs at least one of nova, neutron, cinder, glance in the pool users' catalog; the first pool token's catalog lists none` |
| Entering a stage | `running pressure (run <id>): entering stage <n>: …`, e.g. `running pressure (run <id>): entering stage 2: growing fan user "fan-0001" to 1000 assignments (0 granted): …` |

A teardown that fails partway appends
`; teardown incomplete after deleting <n> resource(s): …` and the
`keystone cleanup` hint to the error.

While the run goes on, the command rewrites `run-<id>.json` once a minute,
starting one minute after the run starts, marked `"incomplete": true`, as
`chaos` does. The run starts when the workers start or, in a staged run, when
it begins entering the first stage, so a checkpoint can fall while the first
stage's grants are made and then lists no stage. It writes no checkpoint
during provisioning or priming, and none once the run ends, a signal
included; the final record follows once the draws in flight have returned. A
checkpoint that cannot be written logs a warning and the run goes on.

## `monitor`

Repeats the single-shot pipeline — pre-flight sweep → `apply` → `cleanup` —
unattended, so one installation can be observed over time.

| Flag | Default | Description |
|---|---|---|
| `--interval <duration>` | `0` | Target cadence between iteration *starts*; `0` runs iterations back-to-back |
| `--iterations <n>` | `0` | Stop after this many iterations; `0` runs forever |
| `--error-wait <duration>` | `0` | Extra pause after a failed iteration; `0` is off |
| `--keep-run-records` | off | Write a `run-<id>.json` per iteration |

Namespace-specific:

| Flag | Namespace | Description |
|---|---|---|
| `--external-network <name>` | `neutron` | As for `apply` |
| `--volume-type <name>` | `cinder` | As for `apply` |
| `--reclaim-orphans` | `keystone` | Before each iteration, delete leftover `dizzy-` identity resources across **all** tester runs cloud-wide (off by default) |
| `--cleanup-retry-budget <duration>` | `keystone` | How long one iteration's cleanup retries list and delete calls that fail with a 5xx, 429, timeout, or connection error (default `5m`); `0` makes one attempt per call |
| `--privilege`, `--domain`, `--roles` | `keystone` | As for `apply` |
| `--reclaim-orphans` | `placement` | Before each iteration, delete the providers, allocations, traits and resource classes of **every** dizzy run on the cloud (off by default) |
| `--privilege` | `placement` | As for `apply` |
| `--nameserver <host[:port]>` | `designate` | As for `apply` |
| `--reclaim-orphans` | `horizon` | Before each iteration of a plan with users, delete the `dizzyhorizon-` users and projects of **every** run on the cloud (off by default) |
| `--horizon-url <url>` | `horizon` | As for `apply`; required |

With `--interval` omitted or `0`, the next iteration starts the moment the
previous one finishes. A positive `--interval` is the target time between
iteration starts: a fast iteration waits out the remainder, one that overruns
starts the next immediately. Either way iterations never overlap and no backlog
builds up.

Run records are **off by default** because in a long-running loop they accumulate
unboundedly; `--otel` is the intended way to keep the data.

The plan is expanded once at startup, so every iteration reuses the same seed and
therefore the same topology — that is what makes latency trends comparable
across iterations. To broaden coverage, run several monitors with different
`--seed` values.

> **Do not run `monitor` concurrently with another `dizzy` run in the same
> project.** For `neutron`, `cinder`, `nova`, `glance`, `barbican`, `octavia`,
> and `designate` the pre-flight sweep is always on and reclaims any
> tester-created resource in the project, so it would tear a concurrent run down
> mid-flight.
> For `keystone` the equivalent sweep is opt-in via `--reclaim-orphans`, and
> because an admin token lists cloud-wide it is only safe when no other `dizzy`
> process targets the cloud at all. For `horizon` the sweep is opt-in via
> `--reclaim-orphans` too, runs only for a plan with users, and is safe only
> when no other `dizzy horizon` process uses the cloud. For `placement` it is
> opt-in as well, and with it no other `dizzy placement` command may run on the
> cloud, not even in another project. For `c5c3` the sweep
> is always on and takes every dizzy order in the Kubernetes namespace, so run
> one `dizzy` process per namespace.

`keystone monitor` retries an iteration's cleanup calls that fail with a 5xx,
a 429, a timeout, or a connection error for up to `--cleanup-retry-budget`,
backing off from 250ms to at most 30s between attempts, and a call that still
fails no longer stops the rest of the cleanup. It keeps each iteration whose
cleanup still fails, at most 20, with the resources whose delete or disable
failed; past that it drops the oldest with an error log. Before each later
iteration it cleans every kept iteration up again, with one attempt per call:
it deletes what it still finds by the run id and the resources the failed
cleanup left behind, not the ones that cleanup already deleted. It forgets the
iteration once that succeeds and otherwise keeps what this attempt left
behind. A leftover that is already gone, because its delete failed on the
client but reached Keystone or because it went with its domain, answers 404
and counts once as `error_kind="http_404"` in `dizzy_operation_errors_total`.
Scoped to its own run ids, this cleanup is safe beside a concurrent
run. The kept iterations live in memory only, so a restart forgets them; at
shutdown the monitor logs each one still pending with its
`dizzy keystone cleanup --run-id <id>` command. The `iteration complete` log
line carries how many are pending.

`barbican monitor` runs the quota pre-check once at startup, where an
oversized plan exits before the first iteration, and again in each
iteration's apply, where it fails that iteration. Its sweep takes `dizzy-`
containers and orders by name, and a secret only when its `dizzy_type=secret`
metadata confirms it, a swept order generated it, or it carries no metadata
and the user of the monitor's token created it. A read-back mismatch fails
its iteration while the loop goes on, so the command exits 0 and the mismatch
shows as a failed iteration and as `error.kind=mismatch`.

`octavia monitor` needs a project-scoped credential: when the auth result
names no project, it exits before the first iteration, because its sweep never
lists beyond the token's project. Octavia and Neutron list every project's
objects for an administrator, so the sweep sends `project_id` with each listing
and checks each answer's project again. It runs the quota pre-check once at
startup and again in each iteration's apply, as `barbican monitor` does. The
sweep takes every load balancer tagged `dizzy:type=loadbalancer` in the project
with cascade, waits until it is gone, then takes the subnets and networks
tagged `dizzy:type=subnet` and `dizzy:type=network`, which Neutron and Nova
runs carry too. A load balancer that a killed iteration left in
`PENDING_CREATE` answers its delete with HTTP 409 until it settles. The sweep
sends the delete again every 2s and takes the load balancer once Octavia
accepts it, which delays the iteration. Only a load balancer still in a
`PENDING_*` status at `--timeout` fails the iteration, and the next sweep takes
it. A network that still holds a port, a Neutron run's router interface for
example, fails every sweep until that run is cleaned up through its own
namespace. An amphora load balancer takes one to two minutes to build, so run
an amphora provider with `--timeout 5m`.

`placement monitor` checks the microversion and the privilege once at startup,
where a failure exits before the first iteration. Without `--reclaim-orphans` it
touches only what its own iterations created, so several monitors can share a
cloud. With it, the sweep lists every provider of the cloud and deletes those
whose name and UUID both prove a dizzy run made them, then the traits and
classes of the exact form dizzy names them in. When the provider listing fails,
the sweep deletes nothing and the iteration fails before it creates anything. An
iteration whose cleanup fails, or whose apply ended on a timeout, is cleaned up
again by its run id before each later one, at most 20 of them, in memory only.
The `iteration complete` log line carries how many are pending, and each one
dropped or still pending at shutdown is logged with its
`dizzy placement cleanup --run-id <id>` command.

`designate monitor` needs a project-scoped credential: when the auth result
names no project, it exits before the first iteration, because its sweep never
lists beyond the token's project. The sweep takes every zone of the project
whose name starts with `dizzy-` and whose description carries dizzy's stamp,
whatever run created it, and waits until each is gone. At startup the command
compares the plan with the quota limits alone and exits when the plan exceeds
them. That check ignores the zones already in the project, so a restarted
monitor can reclaim the zones of a killed run even when they fill the quota.
Each iteration then runs the pre-check of `designate apply` after its sweep,
where existing zones count, and a refusal fails that iteration. A failed lookup
fails its iteration while the loop goes on, so the command exits 0 and the
failure shows as a failed iteration and as `error.kind=mismatch` or
`error.kind=no_answer`.

**On interrupt.** SIGINT/SIGTERM stops the loop, tears the current iteration
down on a context that survives the signal, flushes the metrics exporter, and
exits. A second signal aborts hard.

## `status`

Re-queries the current state of a run's resources from the API.

| Flag | Description |
|---|---|
| `--run <path>` | Path to the run record to re-query (**required**) |

## `report`

Renders metrics from a run record. Never touches the API. The same command
builder backs all twelve namespaces, so `dizzy cinder report` and
`dizzy neutron report` are the same code.

| Flag | Default | Description |
|---|---|---|
| `--run <path>` | — | Path to the run record to report on (**required**) |
| `--format <fmt>` | `table` | `table`, `json`, `csv`, or `html` |
| `--compare <path>` | — | Path to a second `keystone pressure` run record; the report then prints both records' percentiles and throughput per operation, per service of the probes and bad tokens and per stage, their propagation delays, and the second minus the first as the difference. See [Comparing two runs](#comparing-two-runs) |
| `--allow-mismatch` | off | Compare two records whose scenario, seed, workers, token pool, mix, propagation probe or stages differ. Needs `--compare` |

- **table** — human-readable, one row per resource kind plus an overall row.
- **json** — the aggregate metrics, machine-readable.
- **csv** — one row per resource kind plus an overall row.
- **html** — a self-contained, offline report with inline SVG charts for
  latency, throughput, and error rates; for a churn run, also the per-bucket
  degradation over time; for a `keystone pressure` run, a `Pressure` section
  with a throughput and a latency chart over time per operation.

A record a churn or pressure run wrote while it was still running
(`"incomplete": true`) renders in every format and is marked as follows:

- **table** — a first line `Run incomplete: checkpoint written at <time>`, with
  the checkpoint time in RFC 3339 UTC, then a blank line and the usual output.
- **json** — `"incomplete": true` next to `metrics` and `chaos` for a
  single-service churn run, next to `metrics` and `pressure` for a pressure
  run, and next to `metrics` and `personas` (with `services` and `lanes` when
  present) for a `mix chaos` run. An `apply` or `monitor` record stays the
  bare metrics object; neither command writes a checkpoint.
- **csv** — unchanged; the format has no place for a marker.
- **html** — a yellow `Run incomplete` banner with the checkpoint time instead of
  `Run completed`. A record that carries an error still shows `Run failed`.

### Comparing two runs

With `--compare`, `report` reads two `keystone pressure` records and prints
their comparison instead of the `--run` record's report. The `--run` record is
the base and the `--compare` record the other, and every delta is the other
minus the base. With the build without a change as `--run` and the build with
it as `--compare`, a negative latency delta and a positive `ops/s` delta mean
the change made the path faster.

```console
$ dizzy keystone report --run run-1a2b3c4d.json --compare run-5e6f7a8b.json
Comparison
  base:  run 1a2b3c4d, scenario small, seed 42, workers 8, tokens 20, mix validate=60
  other: run 5e6f7a8b, scenario small, seed 42, workers 8, tokens 20, mix validate=60

Operations
OPERATION  METRIC    BASE   OTHER    DELTA  CHANGE
all        p50     1.84ms  1.42ms   -420µs  -22.8%
all        p95     2.61ms  2.05ms   -560µs  -21.5%
all        p99     3.48ms  3.51ms    +30µs   +0.9%
all        ops/s   4120.0  5310.4  +1190.4  +28.9%
validate   p50     1.84ms  1.42ms   -420µs  -22.8%
validate   p95     2.61ms  2.05ms   -560µs  -21.5%
validate   p99     3.48ms  3.51ms    +30µs   +0.9%
validate   ops/s   4120.0  5310.4  +1190.4  +28.9%
```

The `Operations` table has four rows per operation, `p50`, `p95`, `p99` and
`ops/s`: first for `all`, the run's draws together, then for every operation
either record drew, sorted by name. When either record has probe draws, a
`Probes` table follows with the columns `SERVICE`, `METRIC`, `BASE`, `OTHER`,
`DELTA` and `CHANGE` and the same four rows for every service either record
probed, sorted by name, and when either has `bad_token` draws, a `Bad tokens`
table follows the same way. When either record ran the propagation probe, a
`Propagation` table follows with the columns `METRIC`, `BASE`, `OTHER`,
`DELTA` and `CHANGE` and the rows `p50`, `p95`, `p99`, `max`, `probes` and
`timed out`. There, a record without the probe, or whose probe completed
none, shows `-` in its cell, in `DELTA` and in `CHANGE`. The `base:` or
`other:` line of a record with the probe ends with its settings, e.g.
`, propagation every=30s,timeout=10m0s`. For a base whose services kept
accepting a revoked token for minutes and an other whose services refused it
within seconds:

```text
Propagation
METRIC      BASE  OTHER     DELTA  CHANGE
p50         3m0s     3s    -2m57s  -98.3%
p95        4m50s   5.4s  -4m44.6s  -98.1%
p99         5m0s     6s    -4m54s  -98.0%
max         5m0s     6s    -4m54s  -98.0%
probes        12     12        +0   +0.0%
timed out      0      0        +0       -
```

When either record has stages, a `Stages` table follows last with the same
rows as the `Operations` table per stage and operation, the stages of the two
records paired by their index. A record written as a checkpoint
(`"incomplete": true`) compares like a final one, and its line under
`Comparison` carries ` (incomplete)` after the run id. See
[Comparing two runs](metrics.md#comparing-two-runs) for every format.

The two records have to come from the same load. When their scenario, seed,
workers, token pool, mix, propagation probe, number of stages or a stage's
`fan_assignments` differ, the command names every difference and fails:

```console
$ dizzy keystone report --run run-1a2b3c4d.json --compare run-9c0d1e2f.json
error: comparing run-1a2b3c4d.json with run-9c0d1e2f.json: the records come from different loads (seed 42 vs 43; workers 8 vs 16); pass --allow-mismatch to compare them anyway
```

The propagation probe differs when its interval or its ceiling does, e.g.
`propagation every=30s,timeout=10m0s vs off` for a base with the probe and an
other without it.

`--allow-mismatch` compares them anyway and prints the differences on a
`loads differ:` line under the two runs. Only `keystone pressure` records
compare. The flags exist on the `report` of every namespace, since all share
one builder, and a record without pressure statistics fails with
`run <id> has no pressure statistics; the comparison needs two keystone pressure records`.
An error of the comparison is wrapped as `comparing <run> with <compare>: …`,
with the two paths as given. Before it reads either record, the command
rejects `--allow-mismatch` without `--compare` with
`--allow-mismatch needs --compare`, and `--compare` with `--format csv` with
`--compare is not available for --format csv; use table, json or html`.

## `cleanup`

Deletes a run's resources in reverse dependency order. Idempotent: a 404 counts
as success, so running it twice is harmless.

| Flag | Description |
|---|---|
| `--run <path>` | Path to the run record whose resources to delete |
| `--run-id <id>` | Delete resources for this run id directly, without a record |

Discovery differs per service, and so does what `--run-id` alone can reach:

- **neutron** — resources are found by the `dizzy:run=<id>` tag. Address scopes
  are the exception: some Neutron releases refuse to tag them, so they are
  reclaimed from the run record by id. Removing them therefore needs `--run`,
  not a bare `--run-id`.
- **cinder** — volumes and snapshots are found by their `dizzy:run=<id>`
  metadata, with the run record's created list as a fallback. Snapshots are
  deleted before their volumes.
- **keystone** — projects are found by tag (falling back to the name prefix);
  domains, users, and roles by the `dizzy-<runid>-` name prefix. Role
  assignments are best reclaimed *with* a record, which is their authoritative
  handle. Implied-role rules have no name; they are deleted by id from the
  run record, after the projects and before the roles. Without a record they
  go with their roles, because Keystone deletes a role's implied-role rules
  when it deletes the role. The cleanup deletes no application credential or
  trust on its own, with a record or without one: they go with their users,
  because Keystone deletes a user's application credentials and every trust
  the user is trustor or trustee of when it deletes the user. The
  `deleted <n> resource(s)` count leaves them out. A failed call does not stop
  the cleanup: the remaining listings, disables, and deletes still run (a
  domain whose disable failed is not deleted), every failure is reported, and
  the command exits non-zero. Users, domains, and projects are listed 500 per
  page, since Keystone 29 cuts a listing without a page size at
  `max_db_limit` (1,000 entries) without saying so.
- **nova** — servers and data volumes are found by their `dizzy:run=<id>`
  metadata; the companion networks, subnets, and ports by the `dizzy:run=<id>`
  tag. Servers are deleted first (so their attachments release), then ports,
  volumes, and networks (a network delete cascades its subnet). A
  boot-from-volume root volume carries no dizzy identity — it is delete-on-
  termination, so it dies with its server.
- **glance** — images are found by the `dizzy:run=<id>` Glance image tag, filtered
  server-side by the list API's `tag` parameter, with the run record's created
  list as a fallback. Images are a single kind with no ordering, so a bare
  `--run-id` reaches everything the run created.
- **barbican**: containers and secrets are found by their `dizzy-<runid>-` name
  prefix, a secret only once its `dizzy_run=<id>` metadata confirms the run, a
  discovered order names it as its `secret_ref`, or it carries no metadata at
  all and its `creator_id` is the user of the command's token, and orders by
  the same
  prefix on their `meta.name`, all filtered client side, with the run record's
  created list as a fallback. Barbican spells the key `dizzy_run`, not the
  `dizzy:run` of the other services, because its metadata keys must match
  `[A-Za-z0-9_-]`. Containers are deleted first, since they reference secrets.
  Then each discovered order's generated secret is deleted before the orders
  themselves, since deleting an order leaves its secret behind and the order is
  the one handle on an unstamped secret that does not depend on who runs the
  cleanup; a cleanup that stops in between leaves the order for a rerun to
  find the secret through. The remaining secrets, stored and generated alike,
  go last. Barbican deletes synchronously, so nothing is waited on. A bare
  `--run-id` reaches every container and order by the prefix, every secret
  that carries `dizzy_run`, every secret a run order generated, stamped or
  not, and every secret of the run without metadata that the token's user
  created: one whose stamp failed, one Barbican kept although the store failed
  or was canceled (the store's
  `create failed; a secret with this name may be orphaned in the cloud`
  warning names it), and the first secret of a retried store. Two cases stay
  out of reach. A cleanup run as another user, or with a token that names no
  user, leaves a secret without metadata and logs a warning; `--run` still
  deletes a stamp-failed one by id. A create Barbican commits after the
  cleanup listed the secrets is left for the next `barbican monitor` sweep or
  a second `barbican cleanup --run-id`. The cleanup deletes no ACL or
  consumer on its own, with a record or without one: they go with their
  secrets and containers, because Barbican deletes a secret's ACL and a
  container's consumers when it deletes the secret or the container. The
  `deleted <n> resource(s)` count leaves them out.
- **octavia** — everything is found by the `dizzy:run=<id>` tag: load
  balancers, VIP networks, and subnets are discovered by it, with the run
  record's created list as a fallback. Load balancers are deleted first, with
  cascade, so Octavia removes their listeners, pools, members, health monitors,
  and VIP ports with them; the recorded children are never deleted on their
  own. A delete refused with HTTP 409 while a load balancer is still in a
  `PENDING_*` status is re-sent until `--timeout`, and each accepted delete is
  waited on until the load balancer is gone. Subnets go next, then networks. A
  subnet or network still in use at `--timeout` holds a port dizzy did not
  create: cleanup stops with an error that says so and never deletes a port.
  Everything an Octavia run creates carries the tag, so a bare `--run-id`
  reaches all of it.
- **placement**: every UUID and name follows from the run id, so `--run` and a
  bare `--run-id` reach the same objects. Providers are found in a listing of
  every provider of the cloud, by a `dizzy-<runid>-` name whose UUID is the one
  derived from it; a provider of such a name with another UUID stays.
  Allocations are found on those providers by their consumer type `DIZZY`, and
  one of any other type stays, with a warning that names its UUID and type.
  Placement then refuses the provider's delete with HTTP 409, and the command
  fails with it. Allocations go first, then the providers from the deepest tree
  level up, then the traits, then the resource classes. When the provider
  listing fails, the command deletes the members of the run's aggregate instead,
  leaves the traits and classes, and exits non-zero with the listing error. A
  run id that is not 8 lowercase hex characters is refused before any listing.
- **designate**: zones are found by their `dizzy-<runid>-` name prefix together
  with the stamp `dizzy:run=<id> dizzy:type=zone` in their description. A zone
  with the name and without the stamp stays, with a warning. Zones in the run
  record's created list are deleted by ID, even when the stamp is gone. Deleting
  a zone removes its recordsets, so the cleanup deletes none on its own and the
  `deleted <n> resource(s)` count leaves them out. Each delete is waited on
  until Designate answers 404 for the zone. That does not prove that the
  nameservers dropped the zone, because Designate also removes a zone whose
  delete failed on them. A bare `--run-id` reaches every zone of the run that
  still has its stamp, whatever `zone_suffix` the run used. A run id that is not
  8 lowercase hex characters is refused before any listing.
- **c5c3**: orders are found by the `dizzy/run=<id>` label in one Kubernetes
  namespace, with the run record's created list as a fallback, and deleted
  kind by kind in the order the operator's holds require. A bare `--run-id`
  reaches every order but needs `--namespace`. See
  [`c5c3 cleanup`](#c5c3-cleanup).

See [Resource identity and cleanup](../explanation/resource-identity.md).

## The `mix` namespace

`mix` runs several workload personas side by side in one churn run. Each
persona has its own churn engine, its own cloud project and its own identity,
and the whole run shares one seed, one run id and one run record. This build
has three personas: `ci`, whose servers are short-lived; `gardener`, whose
servers form clusters in anti-affinity server groups and are replaced one
worker at a time; and `legacy`, whose servers stay until teardown and are
changed in place. Next to the personas, a run can churn single services as
background lanes: `cinder`, `glance`, `keystone` and `neutron`. A lane runs the
churn graph of that service's own `chaos` command in an engine of its own,
under the identity `<run-id>-<lane>`. Every lane is off unless the scenario's
`lanes:` block or `--set lanes.<name>.enabled=true` switches it on, and a run
still needs a persona with a server. See
[Combined runs](../explanation/combined-runs.md).

| Subcommand | Touches the API | Purpose |
|---|---|---|
| `mix generate` | no | Expand a mix scenario into a plan and dump it |
| `mix chaos` | yes | Run one churn engine per persona and per enabled lane |
| `mix status` | yes | Re-query the current state of a mix run's resources, per persona and lane |
| `mix report` | no | Render metrics from a run record, the shared `report` |
| `mix cleanup` | yes | Delete every persona's and lane's resources of a mix run |

There is no `mix apply` and no `mix monitor`: a persona is a behavior over
time, which a one-shot build does not have.

`--concurrency` and `--max-parallel` apply to each persona and each lane
separately. A run of three personas and two lanes can have up to five times
`--concurrency` API calls in flight.

This build supports two opt-in services. `octavia` gives the `gardener` persona
load balancers in front of its clusters, and `barbican`, which needs `octavia`
next to it, lets a share of them terminate TLS with a certificate kept in
Barbican; see [`mix chaos`](#mix-chaos).
`mix generate`, `mix chaos`, `mix status` and `mix cleanup` reject an opt-in
service under `services` that this build does not support, before they make
any API call:

```console
$ dizzy mix generate --scenario scenarios/mix/small.yaml --set services=designate
error: opt-in service "designate" is not supported by this build of dizzy (supported: barbican, octavia)
```

`mix generate`, `mix chaos` and `mix cleanup --run-id` also reject a scenario
that lists `barbican` without `octavia`, with
`opt-in service "barbican" gives the gardener persona's load balancers TLS listeners and needs opt-in service "octavia", which services does not list`.

### `mix generate`

Expands a mix scenario into its plan and writes it as JSON: every persona with
at least one server, with its share, its servers, its seed and its compute
plan, and under `lanes` every enabled lane, with its seed and the plan of its
service. A lane's scenario comes from the service's bundled profile or from
the file the lane names. Never touches the API.

| Flag | Description |
|---|---|
| `--scenario <path>` | Path to the mix scenario YAML file (**required**) |
| `--set <key>=<value>` | Override one scenario value; repeatable |
| `--out <path>` | Write the plan to this file instead of stdout |

### `mix chaos`

Runs the combined churn. Each persona authenticates with the `clouds.yaml`
entry its scenario block names under `cloud`, or with `--os-cloud` when that
is empty, and churns its share of `resources.servers` under the identity
`<run-id>-<persona>`. Before anything is created, every persona resolves the
image and flavor and runs the compute quota pre-check against its own plan in
its own project. For the `gardener` persona, whose plan has server groups, the
pre-check also counts the groups against the `server_groups` limit and the
largest group against the `server_group_members` limit. When two personas or
lanes authenticate against the same project, the run logs
`lanes share a project; each quota pre-check saw only its own plan`, with the
names under `lanes`, and goes on.

A persona whose plan migrates servers, `legacy`, also runs the migration
pre-check in its own project. Live and cold migration need the admin role and
at least two usable compute hosts. Without them the persona logs two warnings,
each with the `reason` attribute, and runs without migrations:

```text
level=WARN msg="live migration disabled for this run" reason="credentials lack the admin role"
level=WARN msg="cold migration disabled for this run" reason="credentials lack the admin role"
```

A scenario that sets `personas.legacy.cold_migration: false` plans no cold
migration. The pre-check then decides live migration alone, and the persona
logs one line after its pre-check lines:

```text
level=INFO msg="cold migration disabled for this run" reason="personas.legacy.cold_migration is false"
```

With `--set services=octavia`, or `octavia` under the scenario's `services`,
the `gardener` persona keeps load balancers in front of its clusters, shaped
per cluster by the `personas.gardener.octavia` block: load balancers with their
VIP on the cluster's network, TCP listeners on ports 80, 443 and then 8080
onward, one pool per listener with every worker of the cluster as a member,
and a TCP health monitor per pool. The persona then also authenticates against
the load-balancer endpoint of its cloud and, before anything is created, runs
the quota pre-check of `octavia apply` against these objects in its own
project. A failure there ends the run with an error that starts with
`persona "gardener": opt-in service "octavia": `. Once Octavia is bound to the
persona's lane, the run logs one line, with `provider` the block's provider or
`cloud default` when that is empty:

```text
level=INFO msg="opt-in service bound" service=octavia persona=gardener run=1a2b3c4d-gardener provider="cloud default" loadbalancers=1 listeners=2 members=4 healthMonitors=2
```

The load balancers, listeners, pools and health monitors stay for the whole
run. A replacement of a worker deletes the worker's members first and creates
them again once the new server is `ACTIVE`, and the next replacement in the
cluster waits for them. An amphora load balancer takes one to two minutes to
build, longer than the default `--timeout` of `1m`, so run an amphora provider
with `--timeout 5m`. The teardown deletes the persona's load balancers with
cascade and waits until each is gone before it deletes the Gardener networks,
which a VIP port would otherwise hold, and the leak check lists the run's load
balancers too.

With `--set services=octavia,barbican`, in either order, the listener on port
443 terminates TLS on the share of the persona's load balancers that
`personas.gardener.octavia.tls_share` sets. For each of them the run creates a
self-signed certificate, stores it as one secret in Barbican and creates the
listener with that secret and an HTTP pool. With
`personas.gardener.octavia.service_user` set, it also gives that Keystone user
read access to the secret. The persona then also needs the key-manager endpoint
of its cloud and a role that Barbican's policy allows to create secrets, as
[`barbican apply`](#apply) does. The run checks the project's `secrets` quota
against one secret per certificate before anything is created. A failure there
ends the run with an error that starts with
`persona "gardener": opt-in service "barbican": `. A second line, logged before
that of `octavia`, says how many certificates the persona stores and whether
they get a read grant:

```text
level=INFO msg="opt-in service bound" service=barbican persona=gardener run=1a2b3c4d-gardener certificates=1 grant=false
```

The OVN provider terminates no TLS. On a load balancer that runs on it, the run
stores no secret, leaves out the listener on port 443 with its pool, members and
health monitor, and logs one warning:

```text
level=WARN msg="TLS listener skipped: the load balancer's provider does not terminate TLS" loadbalancer=lb-0001 listener=lsn-0002 provider=ovn
```

The teardown deletes the secrets after the load balancers and before the
Gardener workers and networks, and the leak check lists them too. See
[Opt-in services](../explanation/combined-runs.md#opt-in-services).

After the personas, each enabled lane authenticates with the `clouds.yaml`
entry its block names under `cloud`, or with `--os-cloud` when that is empty,
and runs the read-only pre-checks of its service's `chaos` command against its
own plan: the volume type and the quota pre-check for `cinder`, the external
network and the quota pre-check for `neutron`, and the privilege pre-check for
`keystone`; `glance` has none. Nothing is created before every persona and
every lane has passed. A lane whose pre-check fails, or whose cloud is not in
`clouds.yaml`, ends the run before anything is created, with an error that
names the lane; a lane is never dropped from a run with a warning:

```console
$ dizzy mix chaos --scenario scenarios/mix/small.yaml --set lanes.keystone.enabled=true
error: lane "keystone": caller is neither cloud admin nor domain manager: token carries roles [member reader]; keystone needs the 'admin' role (any scope) or the 'manager' role on a domain-scoped token (use --privilege to override)
```

On a cloud without those rights, switch the lane off with
`--set lanes.keystone.enabled=false`, or bind it with
`--set lanes.keystone.privilege=domain-manager` and the lane's `domain` and
`roles`. Once every pre-check has passed, the `keystone` lane creates its
domain and role scaffold, or binds the existing domain and roles in
domain-manager mode, and only then do the engines start. When the scaffold
fails, the run deletes what it created and exits with
`provisioning lane "keystone" (run <run-id>-keystone): binding scaffold: …`.

| Flag | Default | Description |
|---|---|---|
| `--scenario <path>` | — | Path to the mix scenario YAML file (**required**) |
| `--set <key>=<value>` | — | Override one scenario value; repeatable |
| `--duration <duration>` | — | Total wall-clock runtime (required, via flag or the `chaos:` block). `0` runs until SIGINT or SIGTERM |
| `--bucket-width <duration>` | `1h` | Width of one time bucket in the series of a run with `--duration 0`, at least `1m` |
| `--max-parallel <n>` | `--concurrency` | Maximum concurrent in-flight churn operations of each persona and lane. Without it, a lane takes `parallel.max` from its own scenario |
| `--no-cleanup` | off | Leave every persona's and lane's resources in place at the end of the run *and* on interrupt |

There are no `--min-interval`, `--max-interval`, `--churn-ratio` or
`--target-fill` flags: each persona's block sets them, and `--set` overrides
them, e.g. `--set personas.ci.target_fill=0.8`. A lane takes them from its own
scenario's `chaos:` block; see [Lanes](scenario-schema.md#lanes). The run
writes and checkpoints one `run-<id>.json` the way `chaos` does, with a
per-persona and per-lane breakdown.

At the end it prints the overall metrics summary, then a table of the
personas, then a table of the lanes when the run has any, then the record
path:

```text
Personas
NAME      PROJECT                           SHARE  SERVERS  OPS   OK  FAILED    P50    P95    P99
ci        5c3f1e0a9b2d4e6f8a7b9c0d1e2f3a4b    50%        3  412  410       2  310ms   1.9s   3.2s
gardener  7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b2a    30%        2   64   63       1   1.8s  41.5s  58.3s
legacy    9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b    20%        1   96   95       1   2.4s  38.2s  52.1s

Lanes
NAME      PROJECT                           SCENARIO        OPS   OK  FAILED    P50    P95    P99
glance    5c3f1e0a9b2d4e6f8a7b9c0d1e2f3a4b  small/glance     88   88       0  420ms   2.1s   3.4s
keystone  2b1a0f9e8d7c6b5a4f3e2d1c0b9a8f7e  small/keystone  240  239       1   95ms  310ms  480ms
run record written to run-1a2b3c4d.json
```

Teardown then deletes each persona's and lane's resources by its identity,
prints one line per persona and lane, and runs one leak check across all of
them:

```text
deleted 14 resource(s) for run 1a2b3c4d-ci
deleted 6 resource(s) for run 1a2b3c4d-gardener
deleted 5 resource(s) for run 1a2b3c4d-legacy
deleted 3 resource(s) for run 1a2b3c4d-glance
deleted 9 resource(s) for run 1a2b3c4d-keystone
leak check: no run-tagged resources remain
```

When resources remain, the last line is
`leak check: <n> run-tagged resource(s) still present after teardown`. A
persona or lane whose teardown fails does not stop the others; the command
then exits non-zero naming every failing one, as
`tearing down persona "ci" (run 1a2b3c4d-ci): …` or
`tearing down lane "keystone" (run 1a2b3c4d-keystone): …`, and prints no
leak-check line. A failing leak check reports
`leak check for lane "keystone": …` or `leak check for persona "ci": …`.

With `--no-cleanup` the resources stay in place and the command prints the
hint to reclaim them, `churn interrupted; …` after an interrupt:

```text
churn complete; resources left in place — reclaim with: mix cleanup --run run-1a2b3c4d.json
```

When the run record could not be written, the hint is
`mix cleanup --run-id <id> --scenario '<file>'` instead, followed by one
`--set '<key>=<value>'` for every `--set` the run was given. Either hint ends
with `--os-cloud '<name>'` when the run took its cloud from `--os-cloud` or
`$OS_CLOUD`, the cloud of every persona and lane whose block names none.
Values are single-quoted so the hint pastes into a POSIX shell unchanged.

### `mix status`

Re-queries the current state of a mix run's resources, each persona and lane
under the cloud and identity the record names for it. A persona or lane whose
cloud now authenticates against another project than the record's `projectID`
fails before anything is queried, because its resources would all show as
`gone`.

| Flag | Description |
|---|---|
| `--run <path>` | Path to the mix run record to re-query (**required**) |

For each persona it prints a heading `persona <name> (run <run-id>-<name>)`,
for each lane a heading `lane <name> (run <run-id>-<name>)`, and then the
status table of the resources that persona or lane created. It visits every
persona and lane and exits non-zero when any table failed, with
`re-querying <n> of <m> personas failed`, or
`re-querying <n> of <m> personas and lanes failed` for a record with lanes.

For a record whose `services` lists `octavia`, the command binds Octavia to
the `gardener` persona as `mix chaos` does, so the persona's cloud needs a
load-balancer endpoint, and its table also holds the persona's load balancers,
listeners, pools, members and health monitors. When `services` lists `barbican`
too, the cloud needs a key-manager endpoint, and the table holds the
certificates of the TLS listeners as `secret` resources.

### `mix report`

The shared [`report`](#report). A mix record adds per-persona and per-lane
output in every format; see
[What `report` renders](metrics.md#what-report-renders).

### `mix cleanup`

Deletes every persona's and lane's resources of a mix run, each by its
identity, `<run-id>-<persona>` or `<run-id>-<lane>`, and in the project of the
cloud it ran under. A persona follows the `nova` discovery rules of
[`cleanup`](#cleanup). Server groups carry neither metadata nor tags, so a
persona's server groups are found by the name prefix
`dizzy-<run-id>-<persona>-` and deleted after its other resources, even when
one of those deletes failed. A lane follows the discovery rules of its
service's `cleanup`. Idempotent.

When the record, or with `--run-id` the scenario and its overrides, lists
`octavia` under `services`, the command binds Octavia to the `gardener`
persona as `mix chaos` does, so the persona's cloud needs a load-balancer
endpoint. It deletes the persona's load balancers first, found by the
`dizzy:run` tag and in the record, with cascade, and waits until each is gone.
With `barbican` in the list too, the persona's cloud needs a key-manager
endpoint, and the certificates of its TLS listeners go next, found by the
discovery rules of `barbican cleanup` and in the record. The persona's Nova
cleanup runs last, also when a delete before it failed. A VIP port left on a
cluster network blocks that network's delete, and the command then reports both
errors. With `--run-id`, pass `--set services=octavia` or
`--set services=octavia,barbican` when the run had it.

| Flag | Description |
|---|---|
| `--run <path>` | Path to the mix run record whose resources to delete |
| `--run-id <id>` | Delete resources for this run id directly, without a record; needs `--scenario` |
| `--scenario <path>` | With `--run-id` only: the scenario the run used, which names the personas, the lanes and their clouds |
| `--set <key>=<value>` | With `--run-id` only: an override the run used; repeatable |

Exactly one of `--run` and `--run-id` is required. With `--run`, the personas,
the lanes, their clouds and identities come from the record, and a persona or
lane whose cloud now authenticates against another project than the record's
`projectID` fails before anything is deleted:

```console
$ dizzy mix cleanup --run run-1a2b3c4d.json --os-cloud other
error: persona "ci" authenticated against project <id>, but the run record says it ran in project <id>; authenticate with the cloud the run used
```

A lane reports the same with `lane "<name>"`, and a lane whose cloud is not in
`clouds.yaml` fails with `creating <api> client for lane "<name>": …`, where
`<api>` is `block storage`, `image`, `identity` or `network`.

With `--run-id`, they come from the scenario and overrides, which must be the
ones the run used. A lane needs only its name and cloud, so its scenario is
not read again: a lane scenario file moved or changed since the run does not
stop the cleanup. Without a record, the `neutron` and `keystone` lanes cannot
reclaim everything `neutron cleanup` and `keystone cleanup` reclaim with one,
and the command logs their warnings under the lane identity before it deletes
anything:

```text
level=WARN msg="cleaning up by id without a run record; resources that cannot be discovered by tag (e.g. address scopes) will not be reclaimed — pass --run to reclaim them" run=1a2b3c4d-neutron
level=WARN msg="cleaning up by id without a run record; role assignments are best reclaimed with a record — pass --run to use it" run=1a2b3c4d-keystone
```

It prints `deleted <n> resource(s) for run <run-id>-<name>` per persona and
lane and continues past a failing one, then exits non-zero naming it, as
`cleaning up persona "ci" (run …): …` or
`cleaning up lane "keystone" (run …): …`.

`nova cleanup --run` on a mix record fails with
`run record is for service "mix", not "nova"`, and `mix cleanup --run` on a
`nova` record fails the same way the other way round.

## The `c5c3` namespace

`c5c3` orders Keystone resources from Cobalt Core's c5c3-operator as
Kubernetes custom resources of `c5c3.io/v1alpha1` and checks in Keystone what
the operator made of them. It is the one namespace that writes through the
Kubernetes API. Its only Keystone requests are token issues with the
credentials the operator delivers. A run orders a `KeystoneUser`, a
`KeystoneProject`, a `KeystoneRoleAssignment`, a `KeystoneCatalogEntry` and a
`KeystoneApplicationCredential` in the Kubernetes namespace its scenario
names, which a ControlPlane must assign. See
[Test c5c3-operator orders](../how-to/test-c5c3-orders.md) for the
assignment, the rights the process needs and the endpoint override.

| Subcommand | Touches the API | Purpose |
|---|---|---|
| `c5c3 generate` | no | Expand a c5c3 scenario into its plan and dump it |
| `c5c3 apply` | yes | Create the orders, wait for the operator, check the delivered credentials in Keystone, record a run |
| `c5c3 monitor` | yes | Repeat sweep, `apply` and `cleanup` unattended, exporting metrics |
| `c5c3 status` | yes | Re-query the orders of a run record |
| `c5c3 report` | no | Render metrics from a run record, the shared `report` |
| `c5c3 cleanup` | yes | Delete a run's orders and check that their credentials stop working |

There is no `c5c3 chaos`: the namespace has no churn graph.

| Verb | Flags beside the global ones |
|---|---|
| `generate` | `--scenario` (required), `--out`, `--set` |
| `apply` | `--scenario` (required), `--dry-run`, `--set`, `--keep-on-abort`, `--kubeconfig`, `--kube-context` |
| `monitor` | `--scenario` (required), `--set`, `--interval`, `--iterations`, `--error-wait`, `--keep-run-records`, `--kubeconfig`, `--kube-context` |
| `status` | `--run` (required), `--kubeconfig`, `--kube-context` |
| `cleanup` | `--run`, `--run-id`, `--namespace`, `--kubeconfig`, `--kube-context` |

Every flag but the three below means what it means for the other namespaces.

| Flag | Description |
|---|---|
| `--kubeconfig <path>` | Kubeconfig file to read. Without it dizzy reads `$KUBECONFIG` or `~/.kube/config`, and uses the pod's service account when it finds no kubeconfig |
| `--kube-context <name>` | Kubeconfig context to use in place of the current one |
| `--namespace <name>` | `cleanup` only: the Kubernetes namespace of the run's orders; see [`c5c3 cleanup`](#c5c3-cleanup) |

`generate` and `apply --dry-run` build no Kubernetes client, so they run
without a kubeconfig.

Four global flags mean something particular here:

- `--os-cloud`, or `$OS_CLOUD`, names a `clouds.yaml` entry whose `auth_url`
  and TLS settings (`verify`, `cacert`, `cert` and `key`) replace those of
  every document the operator delivers, and the `ca.crt` beside it. dizzy
  authenticates nothing with the entry and leaves its credentials unused. With
  neither set, dizzy reads no `clouds.yaml` and logs in with each document as
  delivered. For an `https://` address in the cluster the operator delivers
  the CA certificates as `ca.crt` in the same Secret, and the login trusts
  those and no others. gophercloud applies the environment variables
  `OS_CACERT`, `OS_CERT` and `OS_KEY` to every login with a delivered
  document, ahead of the TLS settings of the document or of the entry, and
  `OS_CACERT` replaces the delivered `ca.crt`. A delivered document names no
  client certificate, so `OS_CERT` without `OS_KEY`, or the other way round,
  fails every login.
  `apply`, `monitor` and `cleanup` read the entry once at startup, so a
  missing `clouds.yaml` fails before the first order, and an entry without
  `auth_url` fails with `clouds.yaml entry "<name>" has no auth_url`.
  `status` sends no Keystone request and reads no entry.
- `--concurrency` bounds the parallel creates and deletes.
- `--timeout` bounds each Kubernetes or Keystone request, the catalog check of
  `apply` and `cleanup`'s wait for a deleted order's Secret to go. The waits
  for the operator, and the polls within them, are bounded by the scenario's
  `timeouts.ready` and `timeouts.gone` instead, since an order takes minutes
  where an API call takes seconds.
- `--seed` has no effect. A c5c3 plan has no seed, and the run record's
  `seed` is `0`.

Every poll of a wait for the operator records a `get` operation for each
read, of the order's kind for the order and of kind `secret` for a Secret, so
the health check of `--listen-address` counts a wait of several minutes as
progress. The
catalog check records one `validate` over all its logins when it ends, at the
latest once `--timeout` has passed.

### `c5c3 generate`

Expands a c5c3 scenario into its plan and writes it as JSON: the namespace, the
ControlPlane, the five orders, the two refusals, the grace period, both
timeouts and whether the Secret repair check runs. The plan depends on the
scenario alone, so the same scenario always yields byte-identical output. Never
touches the API.

```console
$ dizzy c5c3 generate --scenario scenarios/c5c3/small.yaml --out plan.json
```

### `c5c3 apply`

Creates the orders, waits for the operator, checks the delivered credentials
in Keystone, and writes a `run-<id>.json` record. With `--dry-run` it prints
the plan summary instead and builds no Kubernetes client. For the bundled
profile:

```text
Plan for scenario "small"
  namespace:      dizzy-orders
  control plane:  openstack/controlplane
  order:          user (keystone_user)
  order:          project (keystone_project)
  order:          role (keystone_role_assignment) user=user project=project role=member
  order:          catalog (keystone_catalog_entry) service_type=dizzy-probe endpoint_url=https://dizzy-probe.invalid/v1
  order:          appcred (keystone_application_credential) user=user project=project
  refusal:        refused-appcred (keystone_application_credential) user=user project=project, expects NoRoleOnProject
  refusal:        refused-role (keystone_role_assignment) user=user project=project role=dizzy-refused, expects RoleNotAllowed
  grace period:   2m0s
  ready timeout:  15m0s
  gone timeout:   15m0s
  secret repair:  on
```

Every order is named `dizzyorder-<runid>-<logical>` and carries the labels
`dizzy/run=<runid>` and `dizzy/type=<kind>`; see
[Resource identity and cleanup](../explanation/resource-identity.md). Each
references the scenario's ControlPlane in `spec.controlPlaneRef`, with a
`namespace` only when the scenario sets `control_plane.namespace`.

Before it creates anything, the command lists each of the five resources in
the namespace with a limit of 1. When the cluster does not serve one, because
the operator's CRDs are missing, or answers the listing with 403, the command
stops with an error that names the resource, and for a 403 also the
namespace, and writes no record.

It then runs seven stages in order. The first failure stops the run, and the
record lists the orders created so far.

1. Orders `user` and `project` in parallel and waits until each is ready,
   then reads the user's Secret and logs in with it, unscoped.
2. Orders `refused-appcred`, an application credential before any role
   exists, and waits until the operator refuses it with `NoRoleOnProject`,
   then orders `refused-role`, a role assignment for `refused_role`, and waits
   for `RoleNotAllowed`. It deletes both and waits until they are gone.
3. Orders `role` and `catalog` in parallel and waits until each is ready. With
   the user's credential it issues a token scoped to the project and domain
   the `project` order reports, which must carry the scenario's `role`. It
   issues that token again until its catalog lists a service of type
   `catalog.service_type`, with the service name the `catalog` order reports
   and a public endpoint at `catalog.endpoint_url`, for at most `--timeout`.
4. Orders `appcred`, waits until it is ready, reads its Secret and logs in
   with it. The token must be scoped to the project the `project` order
   reports.
5. Only with `checks.secret_repair` on, first for `user` and then for
   `appcred`: overwrites the key of the Secret the operator owns, `password`
   or `application_credential_secret`, and waits until the operator restores
   the Secret, then deletes the Secret and waits again, then logs in with the
   restored one. A 403 on the patch or the delete fails the stage with an
   error that names `checks.secret_repair`.
6. Rotates the password. It raises `spec.passwordGeneration` above the
   generation the status reports and waits until the order is ready at the
   new generation and its Secret carries a new password, which must log in;
   the old one must fail. It sends no login in between, because upstream
   documents that the old password stops working when Keystone applies the
   new one, before the Secret is rewritten.
7. Rotates the application credential the same way through
   `spec.credentialGeneration`, while a prober reads the Secret and logs in
   with it every 5 seconds; the prober's first failure ends the stage. A probe
   under way when the stage's checks end runs to its end before the stage
   returns, and its failure fails the stage; the stage's own end cuts no probe
   short. When the status names the superseded credential with more than 5
   seconds of its grace period left, that credential must still log in;
   otherwise the run logs that the grace period was already over and skips
   the login. The stage then waits until the operator has deleted the
   superseded credential, which must then fail to log in.

The password rotates before the credential. K-ORC creates the successor
credential through the operator's `mint-cloud` document, which carries the
user's password, so a completed credential rotation proves that the document
carries the new password before cleanup deletes the credential order. Stage 7
lasts at least the grace period, so a run of the bundled profile takes at
least 2 minutes.

An order is ready when its `Ready` condition is `True` and
`status.observedGeneration` equals `metadata.generation`. A wait polls with a
GET at once and then at an interval that starts at 500 ms, grows by a factor
of 1.5 and is capped at 5 s.
`timeouts.ready` bounds each wait for readiness, a rotation, a restored Secret
or a refusal, `timeouts.gone` each wait for a deleted order, and the wait for
the superseded credential to go lasts up to the grace period plus
`timeouts.gone`. A wait ends at once with error kind `refused`, quoting the
condition's reason and message, when a condition with status `False` carries
one of the reasons the operator does not retry: `NamespaceNotAssigned`,
`ControlPlaneNotFound`, `ClusterNameTooLong`, `ControlPlaneMismatch`,
`ServiceAccountCollision`, `ProjectCollision`, `ServiceCollision`,
`RoleNotAllowed`, `CatalogNotAllowed`, `DuplicateRoleAssignment`,
`KeystoneNotPublished` or `DeliveryRefused`. Every other reason is waited
through: the `*Failed` and `*Error` reasons, which the operator retries, and
`UserNotFound`, `ProjectNotFound` and `NoRoleOnProject`, which the operator's
cache can report for a moment about an order dizzy has just seen ready. An
order that disappears while dizzy waits for it to turn ready ends the wait
with an error.

A rejected login is a `mismatch` only when the credential did not change
around it. A rejection is a 401, and for an application credential also a
404, which is how Keystone answers a login with a credential id it does not
know. For a user it is a mismatch when the order was ready before and after
the login and the Secret's `resourceVersion` stayed the same; for an
application credential, when `status.credentialID` or
`status.previousCredentialID` named the credential dizzy sent before and
after the login. Any other rejection raced a change, or could not be checked
because a read around it failed, and fails as `http_401` or `http_404`. A
login that has to fail and gets a token fails as `accepted`.

Each single request of the stages, except the catalog check and a login that
has to fail, is retried on a 429, a 500, 502, 503 or 504, a 409 to a merge
patch, or a connection error, up to five attempts with a backoff. The catalog
check logs in again on such an error until `--timeout`. A timeout ends the
call with error kind `timeout`, and none of these errors becomes a mismatch.
When the retry of a create whose answer was lost finds the order already
there, with this run's `dizzy/run` and `dizzy/type` labels, `apply` takes it
as created. No log line, error, plan or run record carries a password or a
credential secret.

**On interrupt.** SIGINT/SIGTERM writes the run record first, then deletes the
orders with the steps of [`c5c3 cleanup`](#c5c3-cleanup), unless
`--keep-on-abort` is set. A successful apply keeps its orders.

### `c5c3 monitor`

Repeats sweep, `apply` and `cleanup` unattended, with the cadence, the
iteration bound, the error wait and the run records of every
[`monitor`](#monitor). It builds the Kubernetes client and reads the
`--os-cloud` entry once at startup and lists the five resources there, so a
missing CRD or right fails before the first iteration. Each iteration gets a
new run id. It sweeps, lists the five resources again, applies, and cleans up
by its run id. A failed sweep skips the iteration's apply, and its cleanup
still runs.

The sweep is always on. It runs the steps of [`c5c3 cleanup`](#c5c3-cleanup)
over every order in the namespace that carries the `dizzy/type` label,
whatever run created it, so it reclaims the orders of a killed iteration and
would tear down those of a second dizzy process in the same namespace. Run one
dizzy process per Kubernetes namespace. The plan has no seed, so every
iteration orders the same five orders under a new run id, and `--seed` does
not broaden coverage. The iterations' metrics carry `service=c5c3`.

### `c5c3 status`

Re-queries every order of a run record by its `<namespace>/<name>` id, each
read bounded by `--timeout`, and prints the status table with one row per
order. The state is `Ready` for a ready order, otherwise the reason of its
first condition with status `False`, otherwise `Pending`, `gone` for an order
that no longer exists, and `error` for one it could not read, which makes the
command exit non-zero. The command sends no Keystone request.

| Flag | Description |
|---|---|
| `--run <path>` | Path to the run record to re-query (**required**) |

A record of another service fails, e.g.
`run record is for service "barbican", not "c5c3"`.

### `c5c3 report`

The shared [`report`](#report). A c5c3 record renders in every format with
nothing of its own.

### `c5c3 cleanup`

Deletes a run's orders and checks that the credentials they delivered stop
working. Idempotent: it finds the orders by label again on every run, and a
404 counts as success.

| Flag | Description |
|---|---|
| `--run <path>` | Path to the run record whose orders to delete |
| `--run-id <id>` | Delete the orders of this run id directly, without a record; needs `--namespace` |
| `--namespace <name>` | The Kubernetes namespace of the orders |

Exactly one of `--run` and `--run-id` is required. The namespace is
`--namespace` when given; otherwise, with `--run`, the namespace half of the
record's first `created` id. Otherwise the command fails with
`--namespace is required with --run-id, or with a run record that lists no order`.
A record of another service fails as for `c5c3 status`.

The command has no scenario, so it bounds both of its waits for the operator
by 15 minutes, where a monitor iteration and an interrupted apply use the
scenario's `timeouts.ready` and `timeouts.gone`. It runs six steps:

1. Lists each kind by the `dizzy/run=<id>` label and adds the orders of the
   record. When it finds none, it deletes nothing and succeeds.
2. Waits until the password generation in each user order's status has caught
   up with its spec, or the order is being deleted. It skips a user order
   whose status still reports password generation 0, a user Keystone never
   provisioned, and counts one that is already gone as settled. When the
   bound passes, it logs a warning and goes on. Upstream documents that
   deleting a credential order while its user's password rotates can strand
   the credential order's finalizer, and an apply interrupted in stage 6
   leaves exactly that state.
3. Reads the Secret of every user and application credential order it found.
   It reads them after the wait of step 2, so a user's Secret carries the
   password a finished rotation delivered. An order without a readable Secret
   has nothing to check in step 6.
4. Deletes kind by kind in the order the operator's holds require:
   application credentials, role assignments, catalog entries, projects,
   users. Within a kind the deletes run in parallel up to `--concurrency`,
   each retried as in `apply` and bounded by `--timeout`, then it waits until
   each order is gone. The next kind starts when the previous one is gone. An
   order that was already gone counts as deleted.
5. When an order is still present when its wait ends, the deletes of the
   remaining kinds are still sent, so the held orders go once the hold lifts,
   but their waits are skipped. The command then fails with an error that
   names each order still present with what it reports, e.g.
   `ReferencedByApplicationCredentials`.
6. For each credential of step 3 whose order is gone, it waits up to
   `--timeout` for the Secret to disappear, which the garbage collector
   removes with its order, and then sends one login with it that must fail.
   A Secret still present fails as `mismatch`, a credential that still logs
   in as `accepted`. Every credential is checked before the first of these
   errors is returned.

An order whose finalizer the operator never releases stays until someone
removes its K-ORC children in the ControlPlane's namespace, where dizzy has no
rights. Every later cleanup and monitor sweep then reports it by name. See
[Release a stranded finalizer](../how-to/test-c5c3-orders.md#release-a-stranded-finalizer).

## The `horizon` namespace

`horizon` uses the Horizon dashboard the way a browser does: every session
loads the login form, posts it with the form's CSRF token, loads pages,
switches project and logs out, and dizzy checks every response. It is the one
namespace that speaks plain HTTP to a web application. A session logs in as
the user of the `clouds.yaml` entry, or, with `resources.users` above 0, as
one of the users the run creates on projects it creates. See
[Check the Horizon dashboard](../how-to/check-horizon.md) for what each step
checks, the two identities and the rights they need.

| Subcommand | Touches the API | Purpose |
|---|---|---|
| `horizon generate` | no | Expand a Horizon scenario into its plan and dump it |
| `horizon apply` | yes | Create the plan's users and projects, if any, run every session's journey, record a run |
| `horizon chaos` | yes | Churn sessions: log them in and out at random and let live ones browse |
| `horizon monitor` | yes | Repeat sweep, `apply` and `cleanup` unattended, exporting metrics |
| `horizon status` | yes | Re-query in Keystone the users and projects of a run record |
| `horizon report` | no | Render metrics from a run record, the shared `report` |
| `horizon cleanup` | yes | Delete a run's users and projects |

| Verb | Flags beside the global ones |
|---|---|
| `generate` | `--scenario` (required), `--out`, `--set` |
| `apply` | `--scenario` (required), `--dry-run`, `--set`, `--keep-on-abort`, `--horizon-url` |
| `chaos` | `--scenario` (required), `--set`, `--duration`, `--bucket-width`, `--min-interval`, `--max-interval`, `--max-parallel`, `--churn-ratio`, `--target-fill`, `--browse-ratio`, `--no-cleanup`, `--horizon-url` |
| `monitor` | `--scenario` (required), `--set`, `--interval`, `--iterations`, `--error-wait`, `--keep-run-records`, `--reclaim-orphans`, `--horizon-url` |
| `status` | `--run` (required) |
| `cleanup` | `--run`, `--run-id` |

Every flag but the three below means what it means for the other namespaces.

| Flag | Default | Description |
|---|---|---|
| `--horizon-url <url>` | — | Base URL of the dashboard. Required by `chaos`, `monitor`, and `apply` without `--dry-run`. A path in it, Horizon's `WEBROOT` such as `/dashboard`, prefixes every request; trailing slashes are dropped |
| `--browse-ratio <float>` | `0.3` | `chaos` only: probability per churn step that a live session browses, at most once per login; `0` disables |
| `--reclaim-orphans` | off | `monitor` only: before each iteration of a plan with users, delete the `dizzyhorizon-` users and projects of every run on the cloud. Safe only when no other `dizzy horizon` process uses that cloud |

`--horizon-url` comes from a flag rather than from the scenario, as the other
cloud-specific inputs do, so the bundled profiles run against any cloud
unchanged. An empty value fails with
`--horizon-url is required: the base URL of the Horizon dashboard, e.g. https://horizon.example.com`,
and so does, with its own message, a scheme other than `http` or `https`, a
URL without a host, and one with a query or a fragment, each before any
request. An `http` URL logs one warning that passwords travel unencrypted.
`generate` and `apply --dry-run` read no `clouds.yaml` and send no request.

Three global flags mean something particular here:

- `--os-cloud`, or `$OS_CLOUD`, names the entry that `apply`, `chaos` and
  `monitor` authenticate at Keystone before the first dashboard request. A
  wrong password fails there, once. The token supplies the user name and the
  domain name every login sends, and the entry's TLS settings (`cacert`,
  `verify`) apply to the dashboard's connections too.
- `--concurrency` bounds the journeys that run at once and the parallel
  Keystone calls that create and delete users and projects.
- `--timeout` bounds each attempt of one step: one request to the dashboard or
  one Keystone call. A 429, a 5xx or a failed connection is retried, up to
  five attempts in all; a rejected login or a mismatch is not.

Before its first dashboard request, a run also checks its identity, and
fails with one of these when it does not hold:

| Condition | Error |
|---|---|
| The sessions log in as the `clouds.yaml` user and the entry has no password, e.g. an application credential | `horizon logs in as the clouds.yaml user and the entry has no password; use a username and password entry, or set resources.users to log in as created users` |
| A session switches and the `clouds.yaml` user has no enabled project | `the clouds.yaml user has no enabled project to switch to` |
| The plan creates users and the scenario's `role` does not exist | `role "<name>" not found in Keystone; set role in the scenario` |

It then logs one line naming the URL, the identity (`cloud` or `created`), the
user and the domain. No cookie, CSRF token or password is written to a plan,
a record, a log line or an error text.

### `horizon generate`

Expands a Horizon scenario into its plan and writes it as JSON: the role, the
projects and users a run creates (both `[]` without users), the pages, and
each session's user, pages, switch decision and switch draw. The same
scenario and seed give byte-identical output. Never touches the API.

```console
$ dizzy horizon generate --scenario scenarios/horizon/small.yaml --out plan.json
```

### `horizon apply`

Creates the plan's projects, then its users, each with a fresh random
password, then one role assignment per user and project, and runs every
session's journey, up to `--concurrency` at a time. A journey logs in, loads
its pages, switches project when its plan says so, and logs out whenever the
login succeeded. A failed login ends its journey; any other failed step does
not stop the next one. Every journey runs to its end, and the command exits
non-zero with `<n> of <total> journeys failed` when one failed. It prints the
metrics and writes a `run-<id>.json` record either way. With `--dry-run` it
prints the plan summary instead:

```console
$ dizzy horizon apply --scenario scenarios/horizon/small.yaml --dry-run
Plan for scenario "small" (seed 42)
  identity:        the clouds.yaml user
  sessions:        5
  page api_access (/project/api_access/): 4 session(s)
  page identity (/identity/): 5 session(s)
  switches:        5
```

A successful apply keeps the created users and projects for `status` and
`cleanup`. On SIGINT or SIGTERM every logged-in session logs out, the record
is written, and the created users and projects are deleted; `--keep-on-abort`
leaves them and prints `horizon cleanup --run <path>`. A 403 on a create
stops the run without a retry, with a hint that `resources.users` needs an
entry that may create projects and users in its domain.

### `horizon chaos`

Provisions the plan's users and projects once, then churns its sessions: a
create logs a session in, a delete logs it out, and a mutate, drawn with
`--browse-ratio`, loads its pages and switches project. A failed provisioning
deletes what it created and returns. The record's `created` lists the
provisioned users and projects, never the sessions. The teardown always logs
out every session still logged in. Unless `--no-cleanup`, it then deletes the
users and projects and runs a leak check; with `--no-cleanup` it prints
`horizon cleanup --run <path>`. A rejected login or a mismatch does not stop
the churn, but after the teardown the command exits non-zero, e.g.
`horizon checks failed (run <id>): 2 login(s) rejected, 0 response(s) mismatched`.

### `horizon monitor`

Repeats sweep, `apply` and `cleanup` unattended, with the cadence, the
iteration bound, the error wait and the run records of every
[`monitor`](#monitor). It authenticates once at startup, so a wrong URL, a
wrong password or a missing role fails before the loop, and again in every
iteration, with a fresh run id and a fresh collector; a failed
authentication fails its iteration and not the loop. The sweep runs only with
`--reclaim-orphans` and a plan with users. Cleanup deletes the iteration's
own users and projects and sends nothing for a plan without users.

### `horizon status`

Re-queries in Keystone every user and project of a run record and prints the
status table: `enabled`, `disabled`, or `gone`. A record without created
resources prints the header alone and reads no `clouds.yaml`. It sends no
dashboard request. A record of another service fails, e.g.
`run record is for service "keystone", not "horizon"`.

### `horizon report`

The shared [`report`](#report).

### `horizon cleanup`

Deletes the users and then the projects of a run, found by their
`dizzyhorizon-<id>-` name prefix and the project tag `dizzyhorizon:run=<id>`,
unioned with the record's `created` list, and prints
`deleted N resource(s) for run <id>`. A resource without the `dizzyhorizon-`
prefix is skipped with a warning. Idempotent: a 404 counts as gone, so a
second run deletes nothing. Exactly one of `--run` and `--run-id` is
required. It sends no dashboard request: a session needs no cleanup.

## `list-networks`

Lists the project's networks. A working auth and connectivity smoke test with no
side effects. `neutron` namespace only; takes no flags beyond the global ones.

## `verify`

A stub. Returns `not implemented yet`. Reserved for reconciling a run against the
OVN northbound/southbound databases and OVS flows.
