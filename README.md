# dizzy

A scenario-driven load and consistency tester for OpenStack control planes.

`dizzy` builds large, randomized but **reproducible** workloads through the
OpenStack APIs, records how long every operation takes and which states the
resources reach, and cleans up after itself. It covers eleven services today,
nine of them through the OpenStack APIs. The tenth, `c5c3`, orders Keystone
resources from Cobalt Core's c5c3-operator through the Kubernetes API and
checks the result in Keystone. The eleventh, `horizon`, logs in to the Horizon
dashboard over HTTP the way a browser does:

| Namespace | Service | What it exercises |
|---|---|---|
| `dizzy neutron` | Networking | Address scopes, subnet pools, networks, subnets, routers, router interfaces, security groups + rules, ports, floating IPs |
| `dizzy cinder` | Block storage | Volume create, extend (resize), snapshot |
| `dizzy keystone` | Identity | Domains, roles, implied-role rules, projects, users, role assignments, scoped token issue, application credentials and trusts, each created as its owner and authenticated |
| `dizzy nova` | Compute | Server boot (image / volume), stop/start (soft / hard), resize + confirm, live migration, volume & port attach/detach, multi-network, user data |
| `dizzy glance` | Image | Image create + synthetic data upload, metadata/property churn, visibility transitions (private / shared / community / public), member add/accept/remove, deactivate/reactivate, delete |
| `dizzy barbican` | Key manager | Secret store with a synthetic payload and metadata stamp, AES-256 key orders polled to ACTIVE, generic containers, secret ACLs and container consumers, byte-compared payload read-back, ACL and consumer read-back |
| `dizzy octavia` | Load balancer | VIP networks, load balancers polled to ACTIVE after every write, TCP listeners, pools, synthetic members, TCP health monitors |
| `dizzy placement` | Placement | Synthetic resource-provider trees with inventories, custom traits and custom resource classes, allocation-candidate queries, allocations claimed under generation checks, in-place inventory updates |
| `dizzy designate` | DNS | Primary zones and recordsets of six types (A, AAAA, CNAME, TXT, MX, SRV), polled to ACTIVE after every write, in-place record and TTL updates, optional lookups that ask the zone's nameservers until each one serves the planned records and TTL |
| `dizzy c5c3` | Keystone orders | KeystoneUser, KeystoneProject, KeystoneRoleAssignment, KeystoneCatalogEntry and KeystoneApplicationCredential orders polled to Ready, a credential and a role the operator must refuse, logins with every delivered credential, a scoped token's role and catalog, repair of an edited and a deleted Secret, password and application credential rotation |
| `dizzy horizon` | Dashboard | Login form posted with its CSRF token, page loads, project switch, logout, each response checked against what Horizon sends on success; sessions log in as the `clouds.yaml` user or as users the run creates on projects it creates |
| `dizzy mix` | Combined | Several workload personas side by side, each in its own project, in one churn run: the CI persona (short-lived servers on one network each, with data volumes), the Gardener persona (Kubernetes-style clusters of workers in anti-affinity server groups, each worker with a data volume, replaced one at a time, with load balancers kept in front of each cluster when Octavia is opted in, a share of them terminating TLS when Barbican is opted in too) and the Legacy persona (long-lived servers that are stopped and started, resized, live- and cold-migrated, and have their volumes and ports detached and re-attached until teardown), plus optional background lanes that run the Cinder, Glance, Keystone or Neutron churn next to them |

Every service namespace but `c5c3` offers the same five verbs — `generate`,
`apply`, `chaos`, `monitor`, `cleanup` — plus `status` and `report`. A scenario
expands deterministically into a plan; applying that plan produces a run record
you can re-query, report on, and tear down by tag.
`dizzy mix` offers `generate`, `chaos`, `status`, `report` and `cleanup`.
`dizzy c5c3` offers six verbs, `generate`, `apply`, `monitor`, `status`,
`report` and `cleanup`, and no `chaos`; see
[Test c5c3-operator orders](docs/how-to/test-c5c3-orders.md).
`dizzy horizon` creates nothing with its bundled profiles, which log in as the
`clouds.yaml` user; see
[Check the Horizon dashboard](docs/how-to/check-horizon.md).

`dizzy keystone` additionally offers `pressure`, a closed-loop load on
Keystone's token validation, revocation and role-listing path for a lab cloud.
It can also send its pool of user tokens to Nova, Neutron, Cinder and Glance,
to measure keystonemiddleware inside those services; see
[Pressure mode](docs/explanation/pressure-mode.md).
`dizzy keystone report --compare` prints the difference between two pressure
runs.

It is **not** a correctness suite like Tempest. It measures latency, error
rates, and state convergence under load. The two are complementary.

## Installation

Pre-built binaries for **linux/amd64**, **linux/arm64**, and **darwin/arm64**
are published on the [releases page](https://github.com/B42Labs/dizzy/releases),
alongside a `checksums.txt`, a cosign signature bundle per file, and
SPDX/CycloneDX SBOMs. Releases after `v0.1.0` also publish the container image
`ghcr.io/b42labs/dizzy:<tag>`; see
[Use the container image](docs/how-to/install-and-verify.md#use-the-container-image).

```sh
VERSION=v0.1.0
ASSET=dizzy-linux-amd64

curl -fsSLO https://github.com/B42Labs/dizzy/releases/download/$VERSION/$ASSET
curl -fsSLO https://github.com/B42Labs/dizzy/releases/download/$VERSION/checksums.txt

grep " $ASSET$" checksums.txt | sha256sum -c -
chmod +x $ASSET
sudo install $ASSET /usr/local/bin/dizzy

dizzy --version
```

To verify the cosign signature as well, and to build from source instead, see
[How to install and verify a release](docs/how-to/install-and-verify.md).

## Quick start

`dizzy` authenticates through `clouds.yaml` exactly as the `openstack` CLI does,
honoring `$OS_CLOUD` and the standard search paths.

```console
$ export OS_CLOUD=mycloud
$ dizzy neutron list-networks                                  # auth smoke test
$ dizzy neutron apply --scenario scenarios/neutron/small.yaml  # build a topology
$ dizzy neutron report --run run-<id>.json                     # see the timings
$ dizzy neutron cleanup --run run-<id>.json                    # tear it down
```

`--scenario` takes a filesystem path, and the thirty-four built-in profiles live under
`scenarios/` in this repository — so clone it even if you installed a release
binary; the container image carries them under `/usr/share/dizzy/scenarios`. The
`small` profile fits Neutron's default per-project quotas and runs against a
fresh project with nothing raised.

**New here?** Work through [Your first run](docs/tutorial/first-run.md) — it
takes about ten minutes and leaves nothing behind.

## Documentation

The documentation follows [Diátaxis](https://diataxis.fr/). Pick the column that
matches what you are doing right now.

**[Tutorial](docs/tutorial/first-run.md)** — learning by doing, start here.

- [Your first run](docs/tutorial/first-run.md)

**How-to guides** — recipes for a specific goal, assuming you know the basics.

- [Install and verify a release](docs/how-to/install-and-verify.md)
- [Monitor a cloud continuously](docs/how-to/monitor-a-cloud.md)
- [Run a churn soak with `chaos`](docs/how-to/run-a-soak.md)
- [Export metrics to OpenTelemetry](docs/how-to/export-to-otel.md)
- [Serve Prometheus metrics and a health check](docs/how-to/serve-prometheus-metrics.md)
- [Run against a Cobalt Core dev stack](docs/how-to/run-against-devstack-c5c3.md)
- [Test c5c3-operator orders](docs/how-to/test-c5c3-orders.md)
- [Check the Horizon dashboard](docs/how-to/check-horizon.md)
- [Deal with the quota pre-check](docs/how-to/raise-quotas.md)

**Reference** — dry, complete, look-it-up material.

- [CLI](docs/reference/cli.md) — every command and flag
- [Scenario schema](docs/reference/scenario-schema.md) — every YAML key, per service
- [Metrics](docs/reference/metrics.md) — instruments, attributes, PromQL names
- [Run record](docs/reference/run-record.md) — the `run-<id>.json` format

**Explanation** — why the tool is built the way it is.

- [Scenario, plan, and run](docs/explanation/scenario-plan-run.md)
- [Determinism and reproducibility](docs/explanation/determinism.md)
- [The churn engine](docs/explanation/churn-engine.md)
- [Pressure mode](docs/explanation/pressure-mode.md)
- [Resource identity and cleanup](docs/explanation/resource-identity.md)
- [Combined runs](docs/explanation/combined-runs.md)
- [Privilege models](docs/explanation/privilege-model.md) of Keystone and Placement

## Safety

- `dizzy` operates only within the project of the selected `clouds.yaml` entry,
  or, for `dizzy mix`, of the entry each persona and lane names. `dizzy c5c3`
  operates only within the one Kubernetes namespace its scenario names.
  `dizzy placement` is the exception: Placement objects belong to no project,
  so it creates them for the whole cloud and needs the admin role to do so. The
  resource providers it creates offer no resource class Nova asks for, so no
  server lands on one, unless you pass `--resource-classes standard`.
- Every resource it creates carries a run identifier — a Neutron tag, Cinder
  metadata, a Keystone name prefix, (for Nova) server and volume metadata, (for
  Glance) an image tag, (for Barbican) a name prefix plus secret metadata, or
  for a secret whose metadata never landed the name prefix plus the token's
  user as its creator,
  (for Octavia) a tag on every load balancer object and VIP network,
  (for Placement) a provider and consumer UUID derived from the run id, or the
  name prefix `CUSTOM_DIZZY_` on every resource class and trait,
  (for Designate) the run id in the name and in the description of every zone
  and recordset,
  (for Horizon) the name prefix `dizzyhorizon-` on every user and project it
  creates, plus the tags `dizzyhorizon:run` and `dizzyhorizon:type` on every
  project, or
  (for c5c3) the Kubernetes labels `dizzy/run` and `dizzy/type` on every order.
  `cleanup` deletes strictly on that identifier, so it never touches resources
  the tool did not create.
- A Horizon session carries no run identifier and cannot be listed.
  `dizzy horizon` logs out every session it opened, also on interrupt, and a
  session a killed process leaves behind expires in Horizon.
- `apply --dry-run` previews a plan without making a single API call.
- There are no destructive defaults; the cloud and project are always explicit.

One exception is worth knowing before you run `monitor`: its pre-flight sweep
reclaims **any** `dizzy`-tagged resource in the project, and for Designate any
zone with dizzy's stamp in its description, not just its own. Do not
run two `dizzy` processes against the same project concurrently, or, for
`dizzy c5c3`, against the same Kubernetes namespace. `dizzy placement monitor`
sweeps only with `--reclaim-orphans`, and then the whole cloud: it tears down a
concurrent `dizzy placement` run even when that run uses another project. The
details are in
[Resource identity and cleanup](docs/explanation/resource-identity.md).

## Development

Requires Go 1.26 (see `go.mod`).

```console
$ make build     # build ./dizzy
$ make test      # go test ./...
$ make lint      # golangci-lint
$ make fmt       # gofmt
$ make image     # build the container image (needs docker)
$ make help      # every target
```

`make devstack-osism` runs a scenario against the OSISM testbed defined in
`contrib/devstack-osism-clouds.yaml`, cleaning up afterwards; `make devstack-c5c3`
does the same against a local [Cobalt Core dev
stack](docs/how-to/run-against-devstack-c5c3.md). `make otel-up` boots a local
kind + VictoriaMetrics + Grafana stack for exercising `--otel` end to end; see
[Export metrics to OpenTelemetry](docs/how-to/export-to-otel.md).
