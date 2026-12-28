# The churn engine

`apply` builds a topology once. That measures how a control plane handles a
burst of creates against an empty project — a real thing to measure, but not the
thing that breaks clouds.

`chaos` measures the other thing. It runs for a duration, or with
`--duration 0` until it is stopped, continuously creating *and* deleting
resources at random, seeded intervals, and reports latency and error rates
**bucketed over time**. Neutron's agents, Cinder's scheduler and
backend garbage collection, Keystone's token machinery: these tend to degrade
under sustained churn in ways an aggregate over a single build never shows.

## The plan is a ceiling, not a target

The most important design decision is what the scenario *means* in churn mode.

In `apply`, a scenario is a target: build exactly this. In `chaos`, the same
scenario is an **envelope** — an upper bound on the live population. The engine
only ever creates resources that the plan enumerates, and never more of them than
the plan contains.

Two invariants make this safe without any special-casing per resource type. The
engine models the plan as a dependency graph of nodes, and:

- a node may be **created** only when all of its parents are present;
- a node may be **deleted** only when all of its dependents are gone.

So the engine never issues a dependency-violating call of its own making. A
subnet is not created before its network. A network with live subnets is not a
delete candidate. A security group with live ports keeps existing.

A node can also be **pinned**. A pinned node is never a delete candidate, so
once created it stays until the caller's teardown, and so do its parents, since
they keep a present dependent. The engine creates the absent pinned nodes whose
parents are present before it draws anything else, one per decision, so a
pinned population exists from the first ticks on. A graph without a pinned node
never reaches that draw and keeps the schedule it had before pinned nodes
existed. The Legacy persona of `mix chaos` pins every node of its graph; see
[Combined runs](combined-runs.md#servers-that-stay).

A node can also be **rolling**. Nodes that carry the same `Roll` value form a
rolling set, and a root of the set is a rolling node none of whose parents is
in it. The engine creates absent rolling nodes first, as it does pinned ones,
and deletes a rolling node only in a roll: once every node of the set is
present, a root is a delete candidate whatever its dependents, and drawing it
deletes the root's present descendants, children before parents, and the root
last, in one step. The steps that follow create them again. Every delete of a
roll waits for every earlier operation of the set, so the cloud sees the
replacements of one set one after another. A graph without a rolling node
never takes these branches. The Gardener persona of `mix chaos` makes each
cluster a rolling set; see
[Combined runs](combined-runs.md#clusters-that-roll).

This generalizes across services for free. Cinder volumes have no parents;
snapshots are parented on their source volume. The invariant therefore gives the
right lifecycle without a line of Cinder-specific lifecycle code: a snapshot only
exists while its volume does, a volume with live snapshots is never deleted, and
snapshots naturally churn faster than the volumes under them. Keystone's domains
and roles form a stable scaffold, provisioned once; projects, users, and
assignments churn inside it. Application credentials and trusts churn under
their assignment: a credential is parented on its user, its project and the
assignment node of its grant, a trust on its trustor, its trustee, its project
and the assignment node of the trustor's grant. So neither lives without the
grant Keystone needs to authenticate with it, and an assignment with a live
credential or trust under it is never deleted. Barbican's stored secrets have
no parents; a
generic container is parented on the secrets it references. So a container is
created only while its secrets are live, and a secret a live container
references is never deleted. An ACL is parented on its secret and a consumer
on its container, so an ACL is set only while its secret is live, a consumer
is registered only while its container is live, and a secret with a live ACL
or a container with a live consumer is never deleted. Barbican's orders take
no part in the churn.

Octavia's graph follows the parent chain of a load balancer: a VIP network, its
subnet, the load balancer with its VIP on that subnet, the load balancer's
listeners, one pool under each listener, and the members and any health monitor
under each pool. Octavia locks a load balancer in a `PENDING_*` status while it
applies a write and answers a second write with 409, so every node of one load
balancer's family shares a gate, the construct Nova uses per server. The engine
lets one operation per gate be in flight and takes the gate before a
concurrency slot, so the operations on one load balancer run one after another,
an operation waiting for a busy load balancer holds no slot, and different load
balancers proceed in parallel. Every create in the family, every delete of a
listener, pool, member, or health monitor, and every admin-state toggle
includes the wait until the load balancer is `ACTIVE` again, and a load
balancer delete includes the wait until it is gone. A churn delete removes a
single object and never cascades; the cascade is reserved for the teardown.

Placement's graph has two kinds of nodes: a resource provider, parented on its
parent in the plan's tree, and an allocation, parented on every provider it
claims from. Here the second invariant is the service's own rule, since
Placement answers 409 to the delete of a provider with children or allocations.
A provider's create includes its inventories, traits and aggregate, which
Placement guards with the provider's generation, so they are written one after
another and a refused write reads the generation again before it is resent. The
custom resource classes and traits are a scaffold like Keystone's domains and
roles: `placement chaos` creates them before the churn and never churns them.

Designate's graph also has two kinds of nodes: a zone, which has no parent, and
a recordset, parented on its zone. A zone's create completes when the zone is
`ACTIVE`, and its delete when the zone is gone, since until then it holds its
name and counts against the quota. A recordset's create completes when the
recordset itself is `ACTIVE`. The zone's status cannot stand in for it, because
the zone goes back to `PENDING` with every write to one of its recordsets. The
nodes share no gate: Designate accepts concurrent recordset writes in a zone, so
the recordsets of one zone are written in parallel.

`ACTIVE` means that the nameservers Designate polls serve the change. When the
plan marks a recordset for a lookup, its create and its update go on from there:
dizzy asks each of the zone's nameservers, or each one given with
`--nameserver`, until all of them answer with the planned data, and records the
delay since `ACTIVE`. The bundled profiles mark no recordset. A recordset
created again carries the data its earlier instance was created with, so a
nameserver that still serves that instance matches at once, and the delay of a
repeated create can read too low. The delay of an update does not, since its
data is new.

## Keeping the population honest

A naive "flip a coin, create or delete" walk does one of two bad things: it
drains the population to empty, or it pins it to the ceiling. Either way you stop
measuring churn and start measuring an idle project or a full one.

So each action's create probability is computed rather than fixed:

```
p(create) = clamp(churn_ratio + (target_fill − current_fill), 0, 1)
```

Read it as a proportional controller. `current_fill` is the fraction of the plan
currently live. When the population sits exactly at `target_fill`, the correction
term is zero and `p(create)` is exactly `churn_ratio` — the neutral bias at
equilibrium. Below target, the term is positive and creates dominate; above
target, negative and deletes dominate.

The result is a population that oscillates around `target_fill` instead of
wandering off. The run record's `popMin` / `popMean` / `popMax` next to
`targetFill` let you confirm it did.

`churn_ratio` and `target_fill` are therefore doing different jobs, and it is
worth not confusing them. `target_fill` says *how full* the envelope should be.
`churn_ratio` says *how fast* it churns once it is there — at `0.5`, creates and
deletes balance and turnover is maximal.

## Readiness is part of the operation

A `creating` Cinder volume cannot be snapshotted, extended, or reliably deleted.
A Neutron port that has not gone `ACTIVE` may not yet be wired.

So a create operation is not "the API returned 201" — it completes when the
resource reaches its expected state, and the wait is recorded as time-to-ready. A
delete completes only once the resource is actually gone. A resource that lands
in `error` or `error_extending` surfaces as a **failed operation** in the
statistics, not as a wedged engine.

This is why the churn engine can safely pick any live node as a delete candidate:
"live" means ready, not "create returned".

## A failed delete is tried again

A delete can fail while the cloud is degraded: the API refuses the call, or the
resource is not gone within the operation timeout. The node is absent from that
decision on, since the inventory is logical, so the engine creates it again
later. The instance whose delete failed can still be in the cloud and count
against the project's quota, so it stays in the run record.

So the next create of the node first deletes that instance again, with the
parent ids the failed delete used, and only then creates the new one. A delete
that gave up can still finish in the cloud, so a retry that finds the resource
already gone has confirmed its removal. A retry that confirms the removal drops
the instance from the run record; one that fails leaves it to the node's next
create and, at the latest, to the teardown. Without the retry, every instance a
failed delete left behind would hold its share of the quota until the teardown,
and a run sized to the quota would fail every create once enough deletes had
failed. The retry draws nothing from the seed, so the decision schedule stays
the same, and it counts as one more delete in the statistics.

## A lost create answer is adopted

A create can fail after it reached the cloud: the connection closes before the
answer arrives, or the API answers 5xx after it committed. The server or volume
can then exist although the engine never learned its id. Left alone, it holds
its quota until the teardown, and the node's next create boots a second one
under the same name.

So dizzy stamps every server and data volume create with a create token, a
sequence number under the metadata key `dizzy:create`. The token tells the
instance of this request apart from an earlier instance of the same name, such
as one whose delete failed. After a failure that may have reached the cloud,
dizzy looks the resource up by name, run and token, and adopts a match as the
node's resource. A server Nova is already deleting is not adopted. An answer
below 500, such as a quota refusal, means the cloud created nothing, so it gets
no lookup, and a create that succeeds with no earlier token waiting issues no
extra request.

The lookup runs right after the failure, while the operation's time has not run
out, and again before the node's next create, or before a retry within the same
operation. A create that timed out or was cancelled keeps its token waiting for
that later lookup. The second lookup exists because an answer can arrive late,
after the first lookup found nothing, and because a lookup during the same
fault can fail as well, since the list request depends on the same services as
the create. The next create posts only when that lookup finds nothing. When it
fails, the create fails without posting, so a fault never boots a duplicate.

Adoption can still come too late. A failed create leaves its node without a
cloud id, so the node's delete has nothing to call, and the network under the
server can become a delete candidate before the server node is created again.
The orphan's boot port, which Nova created and which carries no dizzy tag,
keeps the network in use, and every delete of the network answers 409. So the
churn network delete first deletes this run's servers whose Nova-created port
sits on the network, and waits until they are gone. It deletes only a server
that carries the run's `dizzy:run` stamp; see
[Resource identity and cleanup](resource-identity.md#what-cleanup-will-never-do).
The lookups and these deletes draw nothing from the seed, so the decision
schedule stays the same.

Keystone needs neither the create token nor the lookup right after the
failure. A Keystone name is unique in its scope, and the run id in
`dizzy-<run id>-<logical>` is random per process, so a resource of that name
was created by this process, with the password or secret it still holds. A
Keystone orphan holds no quota and blocks no other node, and Keystone cannot
create a second resource of the name, so the node's next create answers 409.
dizzy then looks the name up and adopts the user, project, domain, role or
application credential it finds as the node's resource, and the create records
as a success. A create that Keystone committed before it answered 5xx is
adopted the same way by its retry within the same operation. A lookup that
fails or finds nothing leaves the 409 as it was.

An earlier instance of the node whose delete failed, and whose delete retry
failed again, holds the name as well, and is adopted the same way. The retired
instance and the node's new one then share one cloud id. Whichever of their
deletes comes first removes the resource, the other finds it gone, and the
teardown deletes it at most once.

A Placement provider is adopted on the same grounds. dizzy chooses its UUID, so
the lookup after a 409 for a duplicate name reads exactly one provider, and a
provider under that UUID with the expected name can only be this node's.

Designate follows the lookup rules of a server, without a create token: it
refuses a second zone or recordset of one name, so the exact name and the run's
stamp identify the object. It answers 409 only to a duplicate, so a 409 is
looked up once as well, and a match is adopted. Unlike Keystone's, that create
stays a failed call with `http_409` in the metrics, followed by one `list`. An
object Designate is already deleting is not adopted. A recordset must also hold
the planned records and TTL, because an earlier instance whose delete failed can
still hold the name with its updated records. The create then fails with the
409, and the next one first tries to delete that instance again.

## Mutations

Create and delete change the population. Some interesting operations don't.

Cinder's **extend**, Keystone's **authentications**, Nova's **server lifecycle**,
Glance's **image lifecycle**, Barbican's **read-backs**, Octavia's
**admin-state toggle**, Placement's **inventory update**, and Designate's
**recordset update** are modeled as *mutations*: with probability `resize_ratio`
(or `token_ratio`, `lifecycle_ratio`, `retrieve_ratio`, or `update_ratio`), a
churn step mutates an existing resource instead of changing the population. A
volume is extended to its
plan's target; a user with a live project assignment authenticates for a scoped
token, or dizzy authenticates with a live application credential or, as its
trustee, with a live trust; a live server is stop/started,
resized-and-confirmed, or live-migrated, in that fixed precedence; a live
image is metadata-churned, shared with a member
added/accepted/removed, deactivated-and-reactivated, and flipped to community and
public visibility, in that fixed precedence. A live secret the plan marks for
read-back has its payload read back and compared byte for byte with the bytes it
was stored with; a live ACL is read back and its users compared with the
plan's; a live consumer is looked up in its container's consumer list. A live
listener or member is set to `admin_state_up=false` and back to `true`, and
each change waits until its load balancer is `ACTIVE` again. A live provider the
plan marks for it has its inventory totals changed in place, never below what
the plan claims from it. A live recordset with a planned update gets its new
records and TTL, and the change waits until the recordset is `ACTIVE` again. An
update drawn for a recordset whose create failed is counted but not sent.

Keystone's mutation covers three authentications: the token issue and the
authentications with an application credential and with a trust.
`token_ratio` draws among the live candidates of all three, and
`token_ratio: 0` switches all three off.

Barbican's mutation covers three read-backs: a marked secret's payload, an
ACL and a consumer. `retrieve_ratio` draws among the live candidates of all
three, and `retrieve_ratio: 0` switches all three off. A consumer's read-back
checks only that the consumer is in its container's list, not the whole
list, since other consumers of the container come and go meanwhile.

Because mutations leave the population untouched, the controller's economics
above are unaffected. They still count against the per-tick fan-out, since they
are API calls like any other.

A failed mutation counts as an error in the statistics, like any failed call,
and does not fail the run. There are three exceptions. When a Barbican read-back
returns data that differs from what was written, the run still goes on to its
end and tears down, but `barbican chaos` then exits non-zero, because a mismatch
is a correctness failure, not a latency one. `horizon chaos` ends the same way
when Horizon rejected a login or answered a step with something its status does
not promise. So does `designate chaos` when a lookup failed, after a create as
well as after an update, because a nameserver had not answered with the planned
data within `--timeout`.

Each resource *instance* is mutated at most once per lifetime — a volume is
extended to its planned target and not further, a grant issues one token, an
application credential or trust is used to authenticate once, a server runs
its planned lifecycle once, an image runs its planned lifecycle once, a secret,
an ACL or a consumer is read back once, a listener or member is disabled and
re-enabled once, a provider's inventories are updated once, a recordset gets its
planned update once — and is re-armed when it is deleted and recreated.
For Cinder this is what keeps a week-long soak's gigabyte consumption inside the
envelope that the quota pre-check validated (the sum of planned final sizes),
rather than growing without bound.

A pinned node is exempt from that bound: it is never deleted, so it has a single
lifetime, and the engine may draw its mutation any number of times in it. Each
of those mutations still waits for the node's previous operation, so they run
one after another in decision order. Only the Legacy persona of `mix chaos` pins
nodes, and its changes alternate (a resize goes to the other flavor, a detached
volume or port is attached again), so its population stays inside the envelope
however often it changes.

## Queries belong to no resource

A mutation needs a live node, and it runs once per lifetime. Placement's most
important call fits neither: every Nova boot asks for allocation candidates, a
read across all providers that belongs to none of them and that a busy cloud
sends all the time. So the engine knows a third kind of operation, the
**query**. With probability `query_ratio` a churn step runs one of the plan's
queries, picked at random, and draws nothing else. It changes no population, so
it leaves the controller above alone, but it takes a place in the fan-out and a
concurrency slot like any other call, and a failed one counts as an error of its
time bucket and does not fail the run.

The draws come one after another: first a query, and only when none is drawn a
mutation, and only when that is not drawn either a create or a delete. The
mutation's probability is therefore a share of the steps a query left over. With
`query_ratio: 0.5` and `lifecycle_ratio: 0.3`, half of the steps are queries and
an inventory update is drawn on 15%. A provider takes one update per lifetime,
so a draw that finds none left to update creates or deletes instead, and far
fewer updates run.

The run record counts queries under `mutates` together with the mutations. The
metrics per kind tell them apart, `candidate_query` from `inventory`. Only
`placement chaos` has queries. A graph without any, or a ratio of 0, takes
nothing from the generator, so every other service keeps the schedule it had
before queries existed.

## Determinism

The scheduler is single-threaded and seeded. Every decision — the delay before
the next tick, the fan-out for it, query or mutation, create-versus-delete,
which node — is
determined by `scenario + seed + chaos settings`.

The completion order of the dispatched calls is not, since they run concurrently
through the same bounded worker pool `apply` uses. So a problematic run replays
its *decision schedule* exactly, while the cloud is free to respond differently.
See [Determinism](determinism.md).

## Running without an end

`--duration 0` turns the soak into a run that ends only when it is stopped, for
a lab that stays under load between releases. A run that may last weeks cannot
hold on to everything until its end the way a short run can, so its state is
fixed in size:

- The collector adds every API sample to counters and a log-bucket histogram per
  resource kind instead of storing it. A histogram has at most 2,185 keys however
  many samples it counts; the price is that run-level percentiles are estimates
  within 1%.
- The engine keeps an operation's raw latency only in the time bucket of its
  decision, and only until that bucket is sealed. Once the scheduler has moved
  past a bucket and none of its operations is still in flight, the bucket's
  statistics are computed and the raw data is dropped, so bucket percentiles stay
  exact.
- The decision log is not kept. A bounded run keeps it because the determinism
  tests read it; an unbounded run only counts its creates, deletes and mutates.

The time series is the one part that grows: one bucket per `--bucket-width`, an
hour by default. Ten equal buckets, as a bounded run has, would each span days
after a few weeks and hide the degradation they exist to show. No bucket is
dropped or merged, since the earliest ones are the baseline the later ones are
compared with.

Every chaos run, bounded or not, rewrites its run record once a minute while it
goes on, so a killed process or a lost node costs at most about a minute of
record. The checkpoint
is taken on the scheduler goroutine, between two ticks. The scheduler owns the
population state and knows which operations are in flight, so the snapshot sees
a consistent picture: a create still in flight is left out until it has a cloud
id, and a resource whose delete is still in flight stays listed. Driving the
checkpoint from the engine's clock also lets the tests run it in virtual time.
The cost is that a slow disk delays the next tick by as long as the write takes.

## Teardown is the default

A churn run tears its resources down at the end of the run **or when
interrupted**. The run record is written first, then the teardown runs on a
context that survives the signal, followed by a leak check. For a run with
`--duration 0` the signal is simply how it ends. Before that, the record on disk
is a checkpoint at most about a minute old, so even a hard kill leaves
`cleanup --run` a list to work from.

That ordering is deliberate: the first Ctrl-C should clean up, not abandon. If
you want to interrupt and inspect what is live, `--no-cleanup` is the explicit
opt-out — it leaves everything in place for a later `cleanup`. A second signal
aborts hard, and the run record plus the tag sweep remain as the recovery path.
