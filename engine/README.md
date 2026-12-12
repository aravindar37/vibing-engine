# Simulation engine

A load simulator for MongoDB Atlas. It pretends to be up to 600 small apps (5,193 API endpoints in all, in two batches of 300), each with its own database, and sends a steady, configurable request rate to them. It measures what the cluster does under that load: client latency, server-side work, missing indexes and connection use.

Two programs share this Go module:

- **simengine**: the app runtime, load generator, metrics, control plane and web UI. This is what the first half of this file is about.
- **seeder**: fills each app's database from [../app-definitions.json](../app-definitions.json). Its section is at the end.

The app definitions are generated data: see [../app-definitions.md](../app-definitions.md) for the reference and [../app-definitions.html](../app-definitions.html) for a browsable version.

## Contents

1. [How it works](#1-how-it-works)
2. [Build](#2-build)
3. [Configure](#3-configure)
4. [Run a test](#4-run-a-test)
5. [Read the results](#5-read-the-results)
6. [Capacity and sizing](#6-capacity-and-sizing)
7. [Deploy on EC2](#7-deploy-on-ec2)
8. [Troubleshooting](#8-troubleshooting)
9. [What has and has not been tested](#9-what-has-and-has-not-been-tested)
10. [Code layout](#10-code-layout)
11. [Seeder](#seeder)

## 1. How it works

```
 scenario (apps ON/OFF, tps per API, profile)
        |
   load generator --HTTP on loopback--> app runtime --MongoDB driver--> Atlas cluster(s)
   (one rate loop per API)              (one route per API,             (one database per app)
        |                                one client + pool per
   metrics, 1 s windows                  active app)
        |
   run files, web UI, Prometheus
```

- **App runtime.** Each API is an HTTP route, `<METHOD> /apps/<app-id><path>`. A request runs one real MongoDB operation (find, aggregate, insert, update, delete, transaction and so on). Only apps that are ON open a connection pool, so an OFF app costs nothing.
- **Load generator.** Each enabled API gets its own rate loop, default 1 request per second. Requests are sent on a schedule whether or not the previous one has finished (open loop), and latency is measured from the scheduled start, so a slow database shows up as latency and not as a lower request rate.
- **Control plane.** A REST API and a single-page web UI edit the scenario while a run is going. Switches and tps changes take effect within a second.
- **Guards.** A run is stopped (or held, for ramp and step profiles) if the error rate, p99 latency or scheduling lag stays over its limit.

The kinds of load it can produce (operation mix, indexed and unindexed apps, hot keys, ramps and steps, secondary reads, and so on) are listed in the [workload patterns](../README.md#workload-patterns-it-simulates) of the main README.

The default scenario is the 100 apps flagged `on` in the definitions, at 1 tps per API: 789 requests per second and about 500 planned connections.

## 2. Build

Needs Go 1.24 or newer.

```
cd engine
go build -o simengine ./cmd/simengine
go test ./...                                         # unit tests, including an end-to-end run against the stub backend

# for a Linux EC2 instance (static binaries, no runtime dependencies)
GOOS=linux GOARCH=amd64 go build -o simengine-linux-amd64 ./cmd/simengine     # Intel/AMD instances
GOOS=linux GOARCH=arm64 go build -o simengine-linux-arm64 ./cmd/simengine     # Graviton instances
```

The Linux builds were cross-compiled and checked with `file` (statically linked ELF). They have not been run on a Linux host.

## 3. Configure

```
cp config.example.yaml config.yaml
export SIM_CLUSTER_URI='mongodb+srv://user:pass@<cluster-host>/'    # ${NAME} in the file reads the environment variable
```

`config.example.yaml` is commented line by line. The settings you will change most:

| Setting | Default | Meaning |
|---|---|---|
| `listen` | `127.0.0.1:8080` | Address for the UI, `/api`, `/metrics` and the `/apps/...` routes. Loopback only by default |
| `token` | empty | Bearer token required for `/api`. Set one if the port is reachable by anyone else |
| `defs` | `../app-definitions.json` | The 600 app definitions (batch 1: app-0001 to app-0300, batch 2: app-0301 to app-0600) |
| `data_dir` | `data` | `state.json`, `secrets.json` (mode 600) and `runs/<id>/` |
| `data_scale`, `anchor` | 1, from the definitions | Must equal the values the data was seeded with |
| `clusters[].uri` | none | Full URI, or a template with `{user} {pass} {app} {db}` for per-app users |
| `clusters[].tier` | `M10` | A label that sets the default connection limit (M10 1,500; M20 and M30 3,000; M40 6,000) |
| `cluster_rules` | none | Map app ranges to clusters, for example `{apps: "app-0001..app-0200", cluster: atlas-1}` |
| `pool` | max 5, min 1, 5 s max time | Per-app connection pool and the server-side time limit for every operation |
| `guards` | stop at 5% errors, p99 5 s, lag 1 s | Safety limits. `min_requests: 200` and `consecutive: 3` stop a single blip from aborting a run |
| `max_inflight` | 4000 | Requests in flight at once. Beyond it requests are counted as `dropped` |
| `stub` | false | Answer instantly without MongoDB. Measures the engine itself |

**Connection budget.** The engine opens up to `pool.max` connections for every active app. Defaults: 100 apps x 5 = 500. All 300 apps of one batch x 5 = 1,500, which is the whole connection limit of an M10, so lower `pool.max` or use a bigger tier; all 600 apps need 3,000 (an M20 or M30) at the default `pool.max`, or go through a proxy that pools the connections. For more than 200 apps per cluster, map app ranges to clusters with `cluster_rules`. `simengine check` prints the planned total and the run refuses to start when it is over the limit.

## 4. Run a test

```
./simengine check -c config.yaml                      # what would run; connects to nothing
./simengine smoke -c config.yaml --apps app-0001      # call every endpoint of an app twice
./simengine smoke -c config.yaml --apps all           # all read endpoints; add --writes app-0244,... for write endpoints
./simengine serve -c config.yaml                      # engine and UI at http://127.0.0.1:8080
./simengine run -c config.yaml -s scenario.yaml       # headless run, prints a summary and exits
./simengine run -c config.yaml -s scenario.yaml --explain   # also runs explain checks afterwards
./simengine run -c config.yaml -s scenario.yaml --stub      # no database: calibrates the engine
```

Use `--listen 127.0.0.1:18080` on a headless `run` if `serve` is already using the port.

### Scenario file

```yaml
name: sustained-2min
duration: 2m              # measured time
warmup: 15s               # runs at full rate but is left out of the cumulative results
profile: steady           # steady | ramp | step
multiplier: 0.1           # 1 = the tps of every API as configured
arrival: constant         # constant | poisson
# ramp: 5m                # ramp profile: rise from 0 to the multiplier over this time
# steps:                  # step profile: hold each multiplier in turn
#   - {multiplier: 0.1, hold: 2m}
#   - {multiplier: 0.25, hold: 2m}
apps:
  app-0269: {enabled: true}              # turn an off-by-default app on
  app-0007: {enabled: false}             # or an on-by-default app off
apis:
  app-0007.cards_per_assignee: {tps: 5}  # per-API rate (also {enabled: false}, {arrival: poisson})
```

A run starts with a short "opening pools" phase: pools open at 10 per second, so 100 apps take about 10 seconds.

### Reading from secondaries

Some apps read from a secondary member of the replica set, as real apps do: through a `readPreference` in the connection string, or per operation. The engine simulates both, so that a proxy or a cluster can be tested with read load that is not all on the primary.

```yaml
read_preference: secondaryPreferred       # default; secondary | primaryPreferred | nearest are also allowed
apps:
  app-0036: {enabled: true, secondary_reads: url}   # readPreference=... in the connection string: every read of the app
  app-0015: {enabled: true, secondary_reads: ops}   # primary by default; the stale-tolerant endpoints read from a secondary
```

* `url`: the app's connection string gets `readPreference=<mode>`. Its finds, aggregates, counts and distincts may be served by a secondary; writes, transactions and the read that precedes a `deleteMany` stay on the primary.
* `ops`: the connection string is unchanged. The collection handle of the endpoints listed in `secondary-reads.json` for the app's blueprint carries the read preference; every other endpoint reads from the primary.
* `secondary_reads` needs `secondary_reads: ../secondary-reads.json` in the configuration. The file classifies the 120 blueprints (`app`: every read tolerates stale data; `ops`: the listed endpoints do; the others never move) with the reason for each (`secondary-reads.md`, generated by `catalog/secondary_reads.py`). **A run is refused** if the scenario puts an app in a scope the classification does not allow (for example `url` for a task manager, or `ops` for a variant that has none of the listed endpoints). `simengine check` prints the same check.
* `scripts/secondary_scenario.py BASE.yaml OUT.yaml --url 0.10 --ops 0.10` takes a scenario and gives 10% of its ON apps `url` and another 10% `ops`, chosen at random among the apps that the classification allows (seeded, spread over as many blueprints as possible).

The engine does not see which member answered. To check, look at the proxy (`/status`: requests per app by target `primary` or `secondary`) or at the secondaries' counters in Atlas. A proxy that sends every request to the primary, whatever the app asks, shows no `secondary` counts for any of these apps.

### Web UI

Open `http://127.0.0.1:8080` (on EC2, through an SSH tunnel, see section 7). Five screens:

- **Apps**: all 600 apps with filters (including a batch filter), an ON/OFF switch, an app drawer with its APIs, per-API tps, a write-only database URL and a Test button.
- **Scenario**: duration, warm-up, profile, global multiplier, bulk edits (for example "all unindexed apps ON"), save, load, import and export as YAML.
- **Clusters**: clusters, tiers, URIs (write-only) and which apps go to which cluster.
- **Run**: start and stop, live tiles (rate, p50, p99, errors, in flight, connections), charts, and edits that apply while the run is going.
- **Results**: past runs, roll-ups, slowest APIs and apps, explain results, and a comparison of two runs.

### Which load to start with

Do not start at the full default rate. Run these in order:

1. `smoke` on a few apps: proves the URI, the data and the user rights.
2. `--stub` run: proves the host can generate the load (section 6).
3. A **warm-up** run at `multiplier: 0.1` for about 3 minutes. A cold Atlas cache makes the first scans slow; a 30-second run on an idle cluster gave timeouts that a warm cluster did not.
4. The measured run, raising the multiplier in steps (0.1, 0.25, 0.5, 1) and watching the Atlas charts and the guards.

## 5. Read the results

Every run writes a folder `data/runs/<run-id>/`:

| File | Content |
|---|---|
| `summary.json` | Totals, roll-ups by category, group, complexity, index profile, size, operation, cost class and cluster; per-app and per-API tables; query shapes; explain results; collector summary |
| `global_1s.csv` | One row per second: requests, errors, rate, p50, p95, p99, DB time, scheduling lag, in flight, connections |
| `cluster_1s.csv` | The same per cluster |
| `api_5s.csv` | Per API, every 5 seconds |
| `requests.ndjson` | Every error, every request slower than `slow_ms` (100 ms), and a 1% sample of the rest |
| `atlas_samples.csv` | Server-side counters every 10 seconds: operations per second, scanned documents and keys, connections, cache, queued readers and writers |

Things to look at first:

- **`errors` and `dropped`.** Non-zero `dropped` means the generator was not able to keep up, so the results understate the load. Check `lag p99` too.
- **`latency` versus `db`.** `db` is the part spent in the driver call. From a laptop both are dominated by the network round trip.
- **Scanned documents per second** (`atlas_samples.csv`). Collection scans from the unindexed apps are what stress a small cluster. On the M10 used for testing, about 570k docs/s was fine and about 1M docs/s queued readers and caused timeouts.
- **Explain results** (`--explain`). For every read API: the plan, documents examined and returned, and whether an index was expected but a collection scan ran.

Other outputs: Prometheus text at `/metrics` (add `?detail=app` or `?detail=api` for more series), and the REST API under `/api` (`/api/overview`, `/api/apps`, `/api/scenario`, `/api/run`, `/api/runs/{id}` and so on; see `internal/control/server.go`).

## 6. Capacity and sizing

### What the engine costs

Measured on an Apple M4 Pro (12 cores) in stub mode, which includes the HTTP layer, the rate loops and the metrics but no MongoDB. CPU is user plus system time divided by wall time, for the whole process including start-up and shut-down.

| Load | Requests per second | CPU used | Peak memory | Latency added by the engine (p99) |
|---|---|---|---|---|
| Default 100 apps x1 | 789 | 0.3 core | 98 MB | 3.1 ms |
| All 300 apps x1 | 2,379 | 0.5 core | 237 MB | 0.4 ms |
| All 300 apps x5 | 11,895 | 1.4 cores | 239 MB | 0.3 ms |
| Real Atlas, default 100 apps x0.1 | 85 | 0.16 core | 251 MB | not applicable |

The same stub runs on a `c6i.2xlarge` (8 vCPU, Amazon Linux 2023, Linux amd64 build, 2026-12-09):

| Load | Requests per second | CPU used | Peak memory | Latency added by the engine (p99) |
|---|---|---|---|---|
| Default 100 apps x1 | 789 | 0.14 core (2% of 8) | 88 MB | 1.2 ms |
| All 300 apps x1 | 2,379 | 0.34 core (4%) | 223 MB | 1.2 ms |
| All 300 apps x5 | 11,895 | 1.37 cores (17%) | 512 MB | 1.4 ms |

No requests were dropped at any level, so this host can generate five times the full default load with plenty of room; the database, not the generator, is the limit.

The tables below were measured with the 300 apps of batch 1 (2,379 endpoints); batch 2 has 2,814 endpoints, so "all 600 apps x1" is 5,193 requests per second. The engine reached every target rate with no dropped requests. Memory with real connection pools was about 150 MB above the stub run for 100 active apps, so roughly 1.5 MB per active app; all 300 apps would be about 0.7 GB (an estimate, not measured).

Real runs cost more CPU per request than the stub (TLS, BSON encoding and the driver). I only measured real mode at x0.1, so the 5x row below includes a safety margin and is not a measurement.

### Minimum EC2 instance

| Load you want to generate | Minimum | Notes |
|---|---|---|
| Default 100 apps, up to x1 (about 800 req/s) | 2 vCPU, 4 GB, for example `c6i.large` | Measured 0.3 core and 0.25 GB |
| All 300 apps, up to x1 (about 2,400 req/s) | 2 vCPU, 4 GB, for example `c6i.large` | Measured 0.5 core; lower `pool.max` or use an M20+ cluster for the connections |
| All 300 apps at x5 (about 12,000 req/s) | 4 vCPU, 8 GB, for example `c6i.xlarge` | Measured 1.4 cores in stub mode; the extra cores are margin for TLS and the driver |
| As above plus Prometheus and Grafana on the same host, or split `api` and `loadgen` roles | 8 vCPU, 16 GB, for example `c6i.2xlarge` | The plan's starting size |

Also needed:

- **Same region as the cluster**, ideally the same availability zone. From a laptop the round trip was about 300 ms, which hides everything else.
- **Disk:** 20 GB gp3 is plenty. A 5-minute run at the default load wrote 6.4 MB; all 300 apps write about three times as much per minute.
- **Open files:** at least 65,536 (set in the service unit below).
- **Network:** nothing special. The default load returns about 1.3 MB/s from Atlas, all 300 apps about 4 MB/s.
- **Avoid burstable `t` instances** for measured runs: when CPU credits run out the host slows down and the latency numbers become meaningless. Graviton (`c7g`) is fine with the arm64 build, which has not been run.
- **Operating system:** Amazon Linux 2023 or Ubuntu 22.04 or newer. Nothing but the binary and two files is needed.

Confirm the host with a stub run on the instance itself (`--stub`, x1 and x5 with all apps). Before trusting any database result, the run should show `dropped 0`, scheduling lag p99 under a few milliseconds and CPU well below 60%.

## 7. Deploy on EC2

### 7.1 Prerequisites

1. **Region.** Find the region of the cluster's **primary** node (Atlas console, cluster, Configuration; for a multi-region cluster, the highest-priority region) and launch the instance in that region. You can see where the nodes are from the instance: `dig +short <cluster>-shard-00-00.<id>.mongodb.net` returns a CNAME that contains the AWS region. Across regions the round trip is much longer (hundreds of milliseconds), which makes the results network-bound, as from a laptop.
2. **Network path to Atlas.** Use one of:
   - *Allow list* (simplest): attach an Elastic IP to the instance and add it in Atlas, Network Access, IP Access List. Traffic goes over the public internet but within the region.
   - *VPC peering* or *PrivateLink* (private, and the cheapest data transfer): set it up in Atlas, then use the private connection string (the `-pri` host) in `SIM_CLUSTER_URI`.
3. **Instance.** Section 6. A security group with no inbound rules except SSH (or use Session Manager and open nothing). The engine's port is never exposed.
4. **Cost.** Same-region transfer is about $0.01 per GB, while internet egress from Atlas is about $0.09 per GB. At the default load that is roughly $1 against $10 a day.

### 7.2 Install

On your machine, build and copy:

```
GOOS=linux GOARCH=amd64 go build -o simengine-linux-amd64 ./cmd/simengine
GOOS=linux GOARCH=amd64 go build -o seeder-linux-amd64 ./cmd/seeder
scp simengine-linux-amd64 seeder-linux-amd64 ../app-definitions.json ec2-user@<host>:/tmp/
```

On the instance:

```
sudo useradd --system --home /opt/simengine --shell /usr/sbin/nologin simengine
sudo mkdir -p /opt/simengine /etc/simengine
sudo install -m 755 /tmp/simengine-linux-amd64 /opt/simengine/simengine
sudo install -m 755 /tmp/seeder-linux-amd64   /opt/simengine/seeder
sudo install -m 644 /tmp/app-definitions.json /opt/simengine/app-definitions.json
```

`/etc/simengine/env` holds the secret and is readable by root only:

```
sudo install -m 600 /dev/null /etc/simengine/env
echo "SIM_CLUSTER_URI=mongodb+srv://user:pass@<cluster-host>/" | sudo tee /etc/simengine/env >/dev/null
```

`/opt/simengine/config.yaml` (start from `config.example.yaml`):

```yaml
role: all
listen: 127.0.0.1:8080
token: ""
defs: /opt/simengine/app-definitions.json
data_dir: /var/lib/simengine
clusters:
  - {id: atlas-1, name: Test cluster, tier: M10, uri: "${SIM_CLUSTER_URI}"}
```

Set `tier` to the real tier, and `data_scale` and `anchor` to the values used for seeding if you changed them.

### 7.3 Service

`/etc/systemd/system/simengine.service`:

```
[Unit]
Description=simengine load simulator
After=network-online.target
Wants=network-online.target

[Service]
User=simengine
EnvironmentFile=/etc/simengine/env
WorkingDirectory=/opt/simengine
StateDirectory=simengine
ExecStart=/opt/simengine/simengine serve -c /opt/simengine/config.yaml
Restart=on-failure
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
```

```
sudo systemctl daemon-reload
sudo systemctl enable --now simengine
journalctl -u simengine -f
curl -s http://127.0.0.1:8080/healthz              # ok
```

`StateDirectory` creates `/var/lib/simengine`, owned by the service user; runs are written to `/var/lib/simengine/runs/`.

### 7.4 First run on the instance

```
sudo bash -c 'set -a; . /etc/simengine/env; export SEED_URI="$SIM_CLUSTER_URI"; set +a
  /opt/simengine/seeder ping                                    # URI, rights, write/read/drop test in a scratch database
  /opt/simengine/simengine smoke -c /opt/simengine/config.yaml --apps app-0001'
```

Then:

1. Open the UI through a tunnel from your own machine: `ssh -L 8080:127.0.0.1:8080 ec2-user@<host>`, then browse to `http://127.0.0.1:8080`.
2. Run the stub calibration (`simengine run ... --stub`) and check `dropped 0`.
3. Warm up the cluster at x0.1 for about 3 minutes, then run the measured scenarios (section 4).
4. Copy results back: `scp -r ec2-user@<host>:/var/lib/simengine/runs/<id> .`

For a headless run while the service is up, stop the service or give the run a different port: `simengine run -c config.yaml -s scenario.yaml --listen 127.0.0.1:18080`. Only run one test at a time on a cluster.

### 7.5 Secrets and safety

- Keep the URI in `/etc/simengine/env` (mode 600), not in the config file. The UI can store per-app and per-cluster URLs; they go to `secrets.json` (mode 600) and are never shown again.
- Use a database user with only the rights needed. The monitor user needs `clusterMonitor` for the server-side samples.
- Keep `listen` on loopback and use the SSH tunnel. If it must be reachable, set `token` and restrict the security group to your address.
- A load test writes: inserts, updates and deletes change the seeded data. Run `seeder verify --allow-growth` to check, or re-seed an app with `seeder seed --apps <id> --drop --yes`.
- Do not share a cluster with anything you care about while testing, and tell your Atlas contacts before a high-rate run.

### 7.6 Two hosts (not tested)

`role: api` runs the app runtime and `role: loadgen` runs the generators, with `api_url` pointing at the API host. The endpoints are written (`/internal/activate`, `/internal/deactivate`), but this split has not been tested. Use it only if a single host cannot generate the load.

## 8. Troubleshooting

| Symptom | Likely cause and fix |
|---|---|
| Run ends early with `aborted by guard` | Read the reason. `p99 above 5000 ms` with timeouts: the cluster is saturated or cold. Lower the multiplier, warm up first, or move to a larger tier |
| Timeouts in the first 30 seconds only | Cold cache after idle. Run a warm-up scenario first |
| Planned connections above the limit | Lower `pool.max`, turn apps off, or set the real `tier` |
| `dropped` above 0 | The generator is behind (`lag p99` high) or `max_inflight` was reached. Use a bigger host, or fewer apps per host |
| `serve` fails with address in use | An earlier process still holds the port (shut-down takes up to 2 seconds). Wait, or pick another `--listen` |
| Every request fails right away | Wrong URI, the instance's IP is not on the Atlas access list, or the user lacks rights. Run `seeder ping` and `simengine smoke` |
| Latencies of 300 ms or more | You are running from a laptop, or a different region from the cluster |
| `data_scale` or `anchor` mismatch | The engine's values do not match the seeded data. Check `_sim_seed` in an app database |

## 9. What has and has not been tested

Tested on a Linux EC2 instance in the same region as the cluster: the Linux binary and service install (the service starts, serves `/healthz` and the API, and has a 65,536 open-files limit), stub runs at three load levels (section 6), and from the instance `seeder ping`, `seeder verify` and a `smoke` of four apps. No credentials are stored on the instance; they are passed for each command over the SSH channel.

Tested on a laptop against a real Atlas cluster (about 12 GB across 300 apps): `smoke` on all apps (read endpoints) and on six small apps (writes, including transactions), runs of 60 and 120 seconds at x0.1, and a run at x0.25 that the guard stopped at p99 above 5 seconds. Stub runs of 1 and 5 minutes at the default load, and 30-second stub runs for all 300 apps at x1 and x5. The unit tests pass (`go test ./...`).

Secondary reads were tested against a local three-node replica set behind the mongodb-atlas-proxy: apps with no `secondary_reads` sent no read to a secondary, `url` apps sent most of their reads there, `ops` apps only their listed endpoints, with no errors; a scenario with a non-qualifying app was refused.

**Not tested:** the `api` and `loadgen` roles on separate hosts; the Atlas Admin API client; per-app database users in the engine (`creds`); a run at the full default rate or at x5 on a real cluster; two clusters; the step and ramp profiles and the `hold` guard action on a real cluster; arm64 binaries (built, not run).

## 10. Code layout

```
cmd/seeder/         the seeding tool
cmd/simengine/      the engine: serve | run | check | smoke
internal/defs/      loads app-definitions.json
internal/gen/       deterministic generators (SHA-256 + SplitMix64), shared by seeder and engine
internal/seed/      app selection, plan, MongoDB / NDJSON sinks, seeding, verify
internal/config/    config file, scenario, profiles
internal/secondary/ which apps and endpoints may read from a secondary; read preference in a connection string
internal/model/     compiled apps: ordered query specs, typed parameters, wire encoding
internal/host/      app runtime: one route per API, one MongoDB client per active app
internal/runner/    load generator, run lifecycle, guards, windows, reports
internal/metrics/   log-bucket histograms and counters
internal/atlas/     server-side collector, Atlas Admin API client
internal/explain/   explain checks
internal/control/   state, REST API, Prometheus, web UI (ui/index.html)
```

# Seeder

Requires Go 1.24 or newer. The MongoDB driver is v1.17 (driver v2 needs Go 1.25).

## Build and test

```
cd engine
go build -o seeder ./cmd/seeder
go test ./...
python3 ../catalog/crosscheck_go.py ./seeder     # the Go and the Python generators produce identical documents (needs pymongo)
```

## Which apps

By default only the **100 apps enabled by default** are seeded. Change this with `--apps`:

| Selector | Apps |
|---|---|
| `default` | the 100 apps flagged `on` (default) |
| `all`, `off` | all 600, or the 500 that are off by default |
| `batch:1`, `batch:2` | the 300 apps of batch 1 (app-0001 to app-0300) or of batch 2 (app-0301 to app-0600) |
| `xl` or `size:XL` | the ten apps with 500,000+ documents, five in each batch (also `size:M` and so on) |
| `cat:crm`, `idx:indexed` | one category, or one index profile |
| `app-0007`, `7`, `app-0001..app-0050` | one app, or a range |
| `default,xl`, `all,-default` | union, and removal with `-` |

`seeder list --apps xl` shows what a selector picks.

## Typical use

```
export SEED_URI='mongodb+srv://user:pass@<cluster-host>'   # keeps the password out of the command line
./seeder ping                                      # connect, version, roles, write/read/drop test in scratch db _sim_ping
./seeder plan --apps default                       # documents, size, time estimate; writes nothing
./seeder seed --apps app-0001 --creds ../secrets/credentials.A.json \
      --uri-template 'mongodb+srv://{user}:{pass}@<cluster-host>/?retryWrites=true&w=majority'      # smoke test on one app
./seeder verify --apps app-0001 --creds ../secrets/credentials.A.json --uri-template '...'
./seeder seed --apps default --creds ... --uri-template '...'     # the default 100 apps
./seeder verify --apps default --creds ... --uri-template '...'
./seeder seed --apps xl --creds ... --uri-template '...' --app-workers 2   # later, for slow-query tests
```

Credentials file: one entry per app, either a full `uri` or a `username` and `password`:

```json
{ "app-0001": {"username": "sim_app_0001", "password": "..."},
  "app-0002": {"uri": "mongodb+srv://user:pass@host/?appName=app-0002"} }
```

Each app is seeded with its own database user, which also checks that the user can write its own database. For a quick test with one all-powerful user, use `--uri` instead of `--creds`.

## Batch 2 (apps 301 to 600) and the seeding scripts

Batch 2 adds 300 apps in new domains (travel, logistics, hospitality, HR, health, community, government, IoT, sports, media, finance, education, AI and developer tools, marketing, home). 70% of its apps (210) are indexed, against 34% in batch 1 (102 apps), and none of them is on by default, so the default scenario and its 789 requests per second are unchanged. The definitions are in [../app-definitions.md](../app-definitions.md) (section 2 has the numbers).

Two scripts in `scripts/` wrap the seeder, one for each batch, so a batch can be generated and loaded with one command. They read the connection string from `SEED_URI`, never from the command line:

```
export SEED_URI='mongodb+srv://user:pass@<cluster-host>'     # a user that can write the app databases
scripts/seed-batch2.sh                  # ping, plan, seed, verify the 300 apps of batch 2 (about 17.6 million documents, 2.2 GB data and 1.4 GB indexes before compression)
scripts/index-batch1-extra.sh           # creates only the indexes of the 12 batch-1 apps that became indexed on 2026-12-12 (seeder --indexes-only: no document is touched); run it once per cluster that already holds the data
MODE=plan scripts/seed-batch2.sh        # only the plan: documents, size, time estimate; writes nothing
DRY_RUN=1 scripts/seed-batch2.sh        # generate and count the documents, write nothing
SKIP_XL=1 scripts/seed-batch2.sh        # leave the five XL apps for later; run again without SKIP_XL to add them
scripts/seed-batch1.sh                  # the same for the 300 apps of batch 1
```

`SEEDER`, `DEFS`, `APP_WORKERS`, `INSERT_WORKERS` and `EXTRA` (extra seeder flags, for example `--resume`) are described at the top of `scripts/lib-seed.sh`. Both scripts only add data to the app databases `app_0001` to `app_0300` or `app_0301` to `app_0600`; they do not touch each other's databases, so batch 2 can be loaded into a cluster that already holds batch 1.

## Behaviour to know

- **Order:** all documents first, then indexes. Indexed apps get the indexes of the definitions; for unindexed apps every index other than `_id` is dropped (`--keep-extra-indexes` turns that off).
- **Re-running** skips collections that already have the right number of documents. A partly filled collection stops the run unless you add `--resume` (duplicates are ignored) or `--drop --yes` (start over).
- **Deterministic:** the same definitions, `--anchor` and `--scale` always give the same documents. Anchor and scale are stored in each app database (collection `_sim_seed`) and in `seed-manifest.json`.
- **Load:** `--app-workers` (default 4) apps in parallel times `--insert-workers` (default 2) inserts each. Keep the total connections under the cluster tier's limit; the tool prints the number it will use.
- **Files instead of a database:** `--ndjson-dir out/` writes extended JSON that `mongoimport` can load. `--dry-run` only counts.
- **After a load test** the collections hold more documents than were seeded. Use `verify --allow-growth`, or re-seed with `--drop --yes`.

## What has and has not been tested

**Batch 2:** `seed-batch2.sh` loaded 300 apps (17.6 million documents, 0 mismatches on verify, 40,000 to 55,000 documents per second); a read smoke of all 300 apps (3,510 calls, 0 failed) and a write smoke of 8 apps (every write operation type); a 5-minute run of all 300 apps at about 200 requests per second with 0 errors and a p99 of 86 ms; explain checks on the live data (indexed apps: 0 missing indexes; unindexed apps: 459 of 523 reads scan the collection). Not tested for batch 2: the full default rate, batch 1 and batch 2 together, per-app database users.

Tested against a real cluster (MongoDB Atlas 8.0, one `atlasAdmin` user via `--uri`, laptop to Atlas): `ping`, then `seed` and `verify` of two apps (app-0001, app-0133: 271,000 documents, about 5.4k documents/s with 4 apps in parallel), then the default 100 apps. Per-app users (`--creds`) have not been exercised against a real cluster. Also tested: selection, document counts (equal to the definitions for all 300 apps), generators (known vectors, determinism, Zipf skew), seeding, re-run, resume and NDJSON output through unit tests.

The throughput numbers in `plan` are assumptions (20,000 documents per second overall). Generation itself runs at about 2 million documents per second on a laptop, so the cluster and network will be the limit.
