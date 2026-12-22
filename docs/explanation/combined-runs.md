# Combined runs

`nova chaos` churns one workload in one project. A cloud in production serves
several tenants with different habits at once: a CI system boots short-lived
servers and throws them away, a legacy tenant keeps servers for months and
resizes them, a Kubernetes cluster scales node groups up and down. When the
error rate of a soak rises, the useful question is which of these patterns
caused it.

`mix chaos` runs several such patterns, called **personas**, side by side in
one run and keeps them apart in the results. This build ships three personas:
`ci`, whose servers live for minutes; `gardener`, whose servers form
Kubernetes clusters in anti-affinity server groups and are replaced one worker
at a time; and `legacy`, whose servers live for the whole run and are changed
in place. Next to the personas, a run can add the churn of single services as
background lanes. This page explains how the combined run is put together and
why.

## One engine per persona

The [churn engine](churn-engine.md) takes its interval, churn ratio and target
fill as settings of the whole engine. The CI persona churns fast and keeps its
envelope half full; the Legacy persona holds every resource and never deletes.
One engine cannot run at two tempos, so every persona gets an engine of its own,
called a **lane**, with its own config, its own node graph and its own seed.

The lanes start together, run concurrently and stop together: they share the
duration of the `chaos:` block and the signal that interrupts the run. Each
lane bounds its own fan-out, so `--concurrency` and `--max-parallel` apply to
every persona separately.

A persona's seed is the run seed XOR the FNV-64a hash of the persona's name,
the derivation Glance uses for its payloads. The whole run therefore replays
from one seed, and two personas never draw the same schedule. See
[Determinism and reproducibility](determinism.md).

## Servers that stay

A server that lives for minutes never reaches the state in which a long-lived
workload fails. Defects in resize, migration and attachment handling often
depend on history: the fifth resize of one server, a migration after several
detach and attach cycles, a port attached again to a server that has moved
twice. The Legacy persona builds that history by keeping its servers for the
whole run and changing them in place.

One node property of the churn engine makes this possible. A **pinned** node is
never a delete candidate, and the engine creates the absent pinned nodes whose
parents exist before it draws anything else, so the Legacy population exists
from the first ticks on and stays until the teardown. A pinned node is also
exempt from the engine's rule that an instance is mutated at most once in its
lifetime, since it has only the one. Every node of the Legacy graph is pinned.
The lane runs with a mutate probability of 1, so once its resources exist, every
step is a mutation.

A mutation of a kept server runs one operation: a stop and start, a resize, a
live migration or a cold migration. The operation is drawn per mutation,
uniformly among the operations enabled for that server, from a generator
seeded with the persona seed XOR the FNV-64a hash of the server name. The
engine runs one node's mutations one after another in decision order, so the
n-th mutation of a server always gets the n-th draw, and the engine's decision
log says only `mutate`. Both migrations need the admin role and two usable
compute hosts, and the pre-check turns them off without these.
`cold_migration: false` in the Legacy block turns cold migration off and
leaves live migration to the pre-check. An empty `resize_flavor` turns resize
off. Stop and start is always on.

The changes alternate instead of repeating, so the run stays inside what the
quota pre-check validated. A resize goes to `resize_flavor` while the server is
on `flavor` and back to `flavor` afterwards, and the pre-check already sizes a
resized server by the larger of its two flavors. A data volume or port is
detached by one mutation and attached again by the next, so it stays one
resource however often it moves. A port detach waits until the server itself
no longer lists the port's addresses, because Nova's interface view clears
before the compute host's network info cache does, and a live migration
started in between fails with `No valid host was found`. A volume detach waits
until the server no longer has the volume's attachment, because Cinder reports
the volume `available` before Nova drops its block device mapping, and an
attach started in between fails with `is already attached to instances`. A
toggle changes its state only when its step succeeded, so a failed resize,
detach or attach is tried again in the same direction. A step whose wait gave
up may still finish in the cloud, so the retry can find the change already
made: an attach of a volume or port that is already attached counts as done
and records as a successful call, and a resize to the flavor the server
already has turns around to the other flavor.

A kept server whose boot failed is not replaced. The engine marks a node present
when it decides to create it, so it never schedules that create again, and it
skips the node's later mutations. Replacing the server would make the engine
read an operation's outcome, and the schedule would stop being a function of
scenario, seed and settings. The failure shows as a failed create, and the
persona runs with one server fewer.

## Clusters that roll

Gardener runs Kubernetes clusters on OpenStack. The worker nodes of a cluster
boot into one server group with an anti-affinity policy, so the scheduler puts
them on different compute hosts, and a rolling update replaces them one after
another for as long as the cluster exists. The Gardener persona brings both to
the cloud: placement constraints that compete for hosts with the CI churn and
the Legacy migrations, and a steady sequence of one delete and one create per
cluster.

A cluster is one network, one server group and the workers booted into that
group on that network, each with one data volume. The persona's servers are
spread over `clusters` clusters round-robin, so cluster sizes differ by at most
one, and every group has the block's `policy`. `anti-affinity` fails a worker
the scheduler cannot put on a host of its own, so a cluster needs as many
compute hosts as it has workers; `soft-anti-affinity` spreads the workers as
far as the hosts allow. The bundled profiles use the soft policy so that they
run on a small lab.

The replacement is a third node lifecycle of the churn engine, next to
churned and pinned. The networks and server groups are pinned. Every worker and
its volume carry the name of the worker's group as their **Roll** value, and
the nodes that share one form a **rolling set**, whose roots are the workers.
The engine creates absent rolling nodes before anything else, as it does pinned
ones. Once every node of a set is present, a worker may be drawn for a delete,
and the engine then deletes the worker's volume and the worker in the same
step, children first. The steps that follow create the worker and then its
volume again under the same names.

A replacement deletes the worker first and creates it afterwards. There is no
surge server: booting the replacement before the old worker is gone would need
a spare server per cluster beyond the persona's share. While a worker is
replaced, its cluster runs one worker short.

The engine decides a replacement from its logical inventory alone. It does not
wait for a delete to return before it decides the create, or for a create to
return before it rolls the next worker. The order in the cloud comes from
operation dependencies instead: every delete of a roll waits for every earlier
operation of the same set, and a create waits for the delete before it. The
cloud therefore sees the replacements of one cluster strictly one after
another, while two clusters replace concurrently. Reading the outcomes would
make the next decision depend on how fast the cloud answered, and the schedule
would stop being a function of scenario, seed and settings.

A worker whose boot failed is still present in the inventory, since the engine
marks a node present when it decides to create it, so its cluster counts as
whole. A later roll that draws the worker deletes whatever the failed create
left, nothing at all when the create produced no server, and boots it again.
Until then the cluster runs one worker short, and a roll of another worker of
the cluster can take a second one down. A failed create of a network or a
server group is not repaired, as for every pinned node, and the workers that
need it are skipped.

## Shares divide servers

`resources.servers` is the server envelope of the whole run, and each
persona's `share` decides how many of those servers it may keep alive. A share
is not an operation budget: each lane draws its own tempo from its own
settings, and the share only bounds how large its population can grow.

The division uses the largest-remainder method because it always hands out
exactly `resources.servers` servers and because it is deterministic: every
persona gets the whole part of its quota, and the leftover servers go to the
largest fractional remainders, ties to the persona whose name sorts first. A
persona whose part rounds down to zero drops out of the plan.

## One project per persona

Each persona authenticates with the `clouds.yaml` entry its scenario block
names, so each persona can run in a project of its own, the way tenants are
separated. A persona that names no entry uses `--os-cloud`. dizzy creates no
project: that needs administrative rights the tool does not assume, so the
operator supplies one entry per persona.

## Why the identity carries the persona

dizzy stamps every resource it creates with a run identity and cleans up
strictly by it (see [Resource identity and cleanup](resource-identity.md)). In
a combined run the identity is the run id with the persona name appended,
`<runID>-<persona>`, so the CI persona's first server in run `a1b2c3d4` is
`dizzy-a1b2c3d4-ci-srv-0001` and carries `dizzy:run=a1b2c3d4-ci`.

A shared run id would not be safe. Neutron lists by tag across every project
when the caller is an administrator, so the teardown of one persona would find
the networks and ports of another persona in another project, delete them
while that persona still runs, or count them as leaked. With the suffix, each
persona's teardown, leak check and `mix cleanup` reach only that persona's
resources, whoever the caller is and whichever project the resources are in.

## Quota pre-checks see one persona

Before anything is created, each lane resolves the image and flavor and runs
the compute quota pre-check of `nova chaos` against its own plan in its own
project. For the Gardener persona the check also counts its server groups
against the `server_groups` limit and its largest group against the
`server_group_members` limit, which Nova applies to each group on its own.
When two personas, or a persona and a background lane, name entries of the
same project, each check passes on its own even when both plans together do
not fit. The run does not reject this setup, since the suffixed identities
keep their resources apart. It logs `lanes share a project; each quota pre-check saw only its own
plan` and goes on, with a weaker pre-check.

## One record, no merged time series

A combined run writes one run record with `service: "mix"`. Its top-level
metrics are exact: every persona's client records into a collector of its own,
and each of those also records into one overall collector, so the overall
numbers are the aggregate of every call of every persona.

The churn statistics are a different matter. An engine's time buckets hold
percentiles computed from that engine's own samples, and the p99 of two
engines together is not a function of their two p99s. A merged series would
show numbers that no sample produced. The record therefore has no top-level
`chaos` object; each persona carries its own, and `report` draws each
persona's series separately.

## Background lanes

The personas drive Nova, Neutron and Cinder, but they touch Glance only to look
up the boot image and Keystone only to get tokens. A **background lane** adds
the churn of one service to the run: `cinder`, `glance`, `keystone` or
`neutron`. It is the node graph that service's own `chaos` command builds, run
in a lane of its own next to the personas. Image or identity churn and the
personas' error rates then land in one record, where running a second `chaos`
command by hand would give a second seed, a second record and a second leak
check, to be lined up by wall-clock time.

A lane is switched on in the scenario's `lanes:` block and is off by default.
Its plan comes from the service's bundled profile or from a scenario file the
operator names. It has no share, because it does not divide the server
envelope, and it never runs alone: a combined run still needs a persona with a
server, and the single-service `chaos` commands already cover one service on
its own.

A lane's identity follows the persona rule, the run id with the lane name
appended, `<runID>-<lane>`, so its teardown, leak check and `mix cleanup`
reach only its own resources. Its seed is derived from the run seed and the
lane name the way a persona's is, so the seed in the lane's scenario has no
effect and the whole run still replays from one seed.

A lane keeps its own rhythm. Its interval, churn ratio, target fill, mutate
ratio and fan-out come from the `chaos:` block of its own scenario, the values
its service's `chaos` command would run with. Only what makes the lanes one
run is shared: the duration, the unbounded mode of `--duration 0`, the bucket
width and the signal that interrupts the run.

An enabled lane either runs or stops the run before it starts. Each lane runs
the read-only pre-checks of its service's `chaos` command: the Keystone
privilege pre-check, the Neutron and Cinder quota pre-checks, the lookup of
the volume type and of the external network, and the `clouds.yaml` entry it
authenticates with. A soak that runs for hours without the churn the operator
asked for measures something else, and nothing in its record would say so. A
failing pre-check therefore ends `mix chaos` with an error that names the
lane, before a single resource exists; an operator on a cloud without the
rights switches the lane off.

That rule decides one ordering. `keystone chaos` creates its domains and roles
right after its own pre-check. In a combined run the Neutron lane's pre-check
comes after the Keystone lane's, and domains created before it fails would
have to be torn down again. The Keystone lane therefore creates its scaffold in
a step of its own, once every persona and every lane has passed its
pre-checks. When that step fails, the run deletes what the step created and
stops. The domains, roles and implied-role rules it created join the record
as the lane's first resources, so the teardown and `mix cleanup` reclaim them.

A lane that names no `clouds.yaml` entry authenticates with `--os-cloud`, the
project of every persona that names none either. It then shares that
project's quota with them, and like a persona's its quota pre-check saw only
its own plan.

## Opt-in services

A mix scenario can list opt-in services under `services`. Such a service binds
its own resources to the lanes of the personas that use it: it adds nodes to
the lane's engine and wraps the lane's teardown, leak check and status lookups,
so its resources go first and are found again. This build supports two,
`octavia` and `barbican`. Both bind to the `gardener` persona; the CI and
Legacy personas run as before. `octavia` gives the persona load balancers, and
`barbican` keeps the certificates with which some of them terminate TLS, so
`barbican` needs `octavia` in the list as well. `mix generate`, `mix chaos`,
`mix status` and `mix cleanup` reject a scenario or record that names any other
service before they touch the cloud. A scenario that does not list `octavia`
never reads the `personas.gardener.octavia` block: its plan, graph and
decisions are those of a run without load balancers.

With `octavia`, every Gardener cluster keeps load balancers in front of its
workers, the way the OpenStack cloud controller manager keeps one for each
Kubernetes `Service` of type `LoadBalancer`. The block
`personas.gardener.octavia` sets the shape of one cluster: `loadbalancers`
load balancers, `listeners` TCP listeners on each, one pool per listener, and
with `health_monitors` one TCP health monitor per pool. `provider` names the
Octavia provider driver of every load balancer, and an empty value selects the
cloud's default.

A load balancer's VIP sits on the network of its cluster. dizzy creates no VIP
network and no router for these load balancers. The cloud controller manager
puts the VIP on the node subnet as well, and the OVN provider needs its members
on a subnet the VIP reaches without a router. On the cluster's own network the
VIP reaches every worker directly.

The listeners of a load balancer listen on 80 and 443, then on 8080, 8081 and
onward. Each pool holds every worker of its cluster, at the worker's own
address, on a NodePort that belongs to the pool: the persona's first pool uses
30000, the second 30001, and so on, the same port on every worker, as a
Kubernetes NodePort is. The plan draws none of this, so the frontend follows
from the persona's compute plan and the block alone.

The load balancers, listeners, pools and health monitors are pinned: the
engine creates them once the cluster's network exists, never mutates them and
keeps them until the teardown. The members belong to the rolling set of their
worker instead. A roll deletes the worker's members before the worker and,
once the replacement is `ACTIVE`, creates them again. Every delete of a roll
waits for the last operation of every node in the set, members included, so
the next replacement in the cluster starts only after the previous worker's
members have joined their pools or failed. A slow member update, or a load
balancer that stays in a `PENDING_*` status, therefore holds up the next
replacement, as it holds up a node rollout in production.

No create hands back a server's fixed IP or a network's subnet id, so the
frontend reads both from Neutron when it needs them. A load balancer create
lists the subnets of its cluster network, which must have exactly one, and a
member create lists the worker's ports on that network and takes the first
IPv4 address and its subnet. Both lookups go through the retry policy of the
Octavia calls and record as `subnet` and `port` `list` samples of the persona.
A worker without an IPv4 address on the network fails its members' creates,
and the rolls go on. A load balancer whose create failed stays failed for the
run, as a pinned network does: the creates of its members are skipped, and the
workers keep rolling.

Before anything is created, the Gardener lane also runs the quota pre-check of
`octavia apply` against its frontend: the load balancers, listeners, pools,
members and health monitors it plans, against the Octavia quotas of the
persona's project. Like the compute pre-check, it sees only the persona's own
plan.

With `barbican` listed next to `octavia`, a share of the persona's load
balancers terminates TLS on port 443, as a Kubernetes ingress behind a load
balancer often does. Such a listener comes up only after Octavia has read its
certificate from Barbican, so a slow or failing secret read shows as a slow or
failing listener.

`tls_share` sets the share over all load balancers of the persona, rounded up,
and the first ones in plan order get it. The plan therefore draws nothing for
TLS either. It names each certificate, `crt-0001` for `lb-0001`, and holds no
key: dizzy creates the self-signed certificate and its key when the load
balancer is up, keeps both in memory, and stores them as one PKCS12 bundle in
one Barbican secret. The TLS listener takes the place of the TCP listener on
port 443, so the numbers of load balancers, listeners, pools, members and
health monitors stay the same. Its pool speaks HTTP, since Octavia accepts no
TCP pool behind a listener that terminates TLS. The members and their TCP health
monitor do not change. dizzy sends no traffic through the listener.

The secret is stored and stamped with the run identity like every other
Barbican secret of dizzy. Octavia reads it as its own service user, whose access
Octavia normally grants itself with the token of the listener create.
`service_user` names that user by its Keystone user ID for a cloud where it does
not: dizzy then sets a read ACL for that user on every certificate. dizzy does
not look the user up, because that takes admin rights.

The secret has to exist before the listener. When it cannot be stored, stamped
or granted, the run counts one failed operation and leaves out the listener on
port 443 with everything below it. The listener on port 80 is created and the
workers keep rolling.

The OVN provider terminates no TLS. dizzy learns the provider of a load balancer
from Octavia's answer to its create, since an empty `provider` leaves the choice
to the cloud. On a load balancer that runs on OVN, it stores no secret, creates
no listener on port 443 and nothing below it, and logs
`TLS listener skipped: the load balancer's provider does not terminate TLS`. It
does not fall back to a TCP listener there, so a run never creates a listener
that differs from its plan. The skip is not a failure. The churn buckets count
it as one successful `create` of almost no latency, although no request was
sent; the metrics record no sample for it.

Before anything is created, the lane also checks that the `secrets` quota of the
persona's project holds one secret per certificate.

The teardown deletes the persona's load balancers first, with cascade, and
waits until each is gone. With `barbican`, it then deletes the certificates,
which no listener reads any more. The Nova teardown then deletes the workers,
their volumes, the server groups and the networks. The order matters because a
load balancer's VIP port is a port Octavia owns on the cluster network, the
Nova teardown deletes no port that has an owner, and so the network delete
fails while the load balancer exists. Every stage always runs, and the teardown
reports the errors of all of them, so a load balancer left behind shows next to
the network delete it blocked. The leak check lists the run's load balancers
and secrets next to its Nova resources. The order of the services in the list
changes none of this; see
[Resource identity and cleanup](resource-identity.md#cleanup-is-idempotent-and-ordered).

A scenario that lists `barbican` without `octavia` is refused with
`opt-in service "barbican" gives the gardener persona's load balancers TLS listeners and needs opt-in service "octavia", which services does not list`.
A scenario that lists `octavia` but cannot put a load balancer in front of a
Gardener server also stops before any API call, so a run record never claims
Octavia load the run did not produce. A Gardener share of 0 is refused with
`opt-in service "octavia" gives the gardener persona load balancers, but personas.gardener.share is 0`,
and a Gardener persona that the division of `resources.servers` leaves without
a server with
`opt-in service "octavia" gives the gardener persona load balancers, but the gardener persona received no server of resources.servers (<n>)`.

`mix status` and `mix cleanup` bind `octavia` and `barbican` to the Gardener
lane in the same way when the record lists them, or, for `mix cleanup --run-id`,
the scenario and its overrides. They need the cloud's load-balancer endpoint
and, with `barbican`, its key-manager endpoint as well: `mix status` re-queries
the persona's load balancers, listeners, pools, members, health monitors and
secrets, and `mix cleanup` deletes the load balancers, then the secrets, then
the networks.
