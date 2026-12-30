# Travigo backend

[![Build, Test, and Deploy](https://github.com/travigo/travigo/actions/workflows/build-and-deploy.yaml/badge.svg)](https://github.com/travigo/travigo/actions/workflows/build-and-deploy.yaml)

Travigo is a public transport information and journey-planning service. It
brings together published timetables, live service updates, alerts, and fare
data so people can look up stops and departures and plan journeys across
transport networks.

This repository contains Travigo's Go backend: the importers, API, realtime
workers, journey-planning services, and jobs that keep transport data current.
Feed definitions and Kubernetes deployment charts live here too. The browser
app is maintained separately in the [webui repository](https://github.com/Travigo/webui).

## How the backend fits together

Dataset definitions in `data/datasources` tell the importer where each feed
lives, its format, refresh policy, and the objects it supplies. The importer
normalizes supported data into Travigo's Common Transport Data Format (CTDF)
and publishes it to MongoDB. The batch runner schedules Kubernetes jobs for
imports and follow-up tasks such as linking journeys, refreshing the
stop-services view, and updating search indexes.

Realtime feed importers and tracker workers run separately from scheduled
dataset imports. Redis is used for queues and shared realtime state. The API
serves transport data under `/core`; in production, it uses the separate
departure-graph service for scheduled departure boards and journey planning.

```mermaid
flowchart LR
    Registry[Feed definitions<br/>data/datasources] --> Importer[Dataset importer]
    Runner[Batch runner] --> Jobs[Kubernetes import and maintenance jobs]
    Jobs --> Importer
    Importer --> Mongo[(MongoDB / CTDF)]
    Mongo --> Linker[Data linker and stop-services view]
    Linker --> Indexer[Stop indexer]
    Indexer --> ES[(Elasticsearch)]
    Feeds[Realtime feeds] --> Realtime[Realtime importers and workers]
    Realtime <--> Redis[(Redis)]
    API[Web API] --> Mongo
    API --> Redis
    API --> ES
    Mongo --> Graph
    API <--> Graph[Departure graph<br/>boards and planner]
```

The graph is a separate service with a rolling in-memory timetable and a
persistent snapshot. Its readiness and operations are described in the
[departure graph guide](docs/departure-graph.md). The stop-services view is a
materialized index built after journey publication; see the
[stop-services guide](docs/stop-services.md).

## Services

All processes use the same `travigo` executable. The command selects the
process to run:

| Command | Role |
| --- | --- |
| `web-api run` | HTTP API for stops, boards, services, journeys, planner, realtime journeys, alerts, datasources, and account features. |
| `data-importer dataset` | Import one configured dataset. `data-importer multi-realtime` polls configured realtime datasets. |
| `batch-runner server` | Batch API that launches and tracks Kubernetes jobs; `batch-runner plan` prints the configured task plan. |
| `realtime ...` | TfL arrivals, National Rail feeds, and vehicle tracking workers. |
| `departure-graph run` | Internal scheduled-departure and journey-planning service. |
| `data-linker ...` | Merge related records and build derived views such as stop-services. |
| `indexer stops` | Build the searchable stop index in Elasticsearch. |
| `stats`, `events`, `notify`, `dbwatch` | Statistics, event and notification consumers, and database watchers. |

Run `./travigo --help` or `./travigo <command> --help` for flags and nested
commands. The charts under `deploy/charts` run these workloads:

| Chart | Workloads |
| --- | --- |
| `travigo-web-api` | Core API Deployment and departure-graph StatefulSet. |
| `travigo-data-importer` | Realtime feed importer, batch-runner API, and scheduled batch trigger. |
| `travigo-realtime` | TfL arrivals, National Rail realtime, and vehicle tracker workers. |
| `travigo-stats` | Statistics API and scheduled calculations. |
| `travigo-consumer` | Redis consumers; installed separately for events and notifications. |
| `travigo-dbwatch` | Database change watcher. |

The default batch trigger runs daily at 06:00 and 22:00 (Europe/London).
The runner rejects a new run while another is active. The GitHub Actions
workflow builds the binary and container image, then deploys the charts when
changes reach `main`.

## Data feeds and formats

The registry includes feeds from Great Britain, France, and providers across
Europe, Asia-Pacific, and North America. It is a catalogue of configured
feeds, not a promise that every feed is available or complete. Inspect
[`data/datasources`](data/datasources) for the current provider definitions.
The data includes national catalogs as well as individual network feeds.

Importer formats include GTFS and GTFS Realtime, NeTEx schedules and fares,
TransXChange, CIF, NaPTAN, Traveline NOC, SIRI VM/SX/Lite, National Rail fares,
and rail track sources. The implemented formats are registered in
[`pkg/dataimporter/manager/manager.go`](pkg/dataimporter/manager/manager.go).
For feed-specific notes, see the [data source docs](docs/data-sources/README.md)
and [NeTEx guide](docs/netex-import.md).

Dataset IDs combine the provider ID and dataset ID in the YAML. For example,
`gb-dft` plus `bods-gtfs-schedule-london` becomes
`gb-dft-bods-gtfs-schedule-london`.

### Reviewing duplicate stops

Run the read-only report against the configured MongoDB database from the repository root.

```sh
go run ./cmd/travigo data-linker run --type stop-duplicates > stop-duplicates.jsonl
jq -c 'select(.Confidence == "high")' stop-duplicates.jsonl
```

Run the report between imports. It reads `stops_raw` and the merge markers
already imported, then scans candidates again to report ambiguous groups.
It skips Redis, YAML insertion, staging, publication and oplog maintenance.
The regular `data-linker run --type stops` command applies confirmed identifier
links and high-confidence cross-feed matches. Medium, low and conflicting
candidates stay separate. An inferred group must pass every pairwise comparison.

The geographic search considers active stops with names and valid coordinates.
It checks up to 30 m for buses and coaches, 50 m for tram and metro, 200 m
for rail and 250 m for ferries. Automatic road matches require a separation
of at most 8 m, matching explicit compass directions, matching normalised names
and compatible indicators and stands. A shared route or pin alone cannot
establish road direction. GTFS `direction_id` is local to a route.

Refresh GTFS and NaPTAN inputs to populate the new evidence before evaluating
coverage. The linker clears search checkpoints for changed stops’ previous
and current owners. The next normal indexing run rebuilds those datasets.
If separate stops claim one boarding reference, only its primary owner keeps
it. The linker withholds references with no clear owner. Historical merged
IDs follow surviving source stops only while they have a single destination.

## Build and run locally

Use the Go toolchain declared in [`go.mod`](go.mod), and run commands from the
repository root because feed and transform files are loaded from `data/`.

```sh
CGO_ENABLED=0 go build -o travigo ./cmd/travigo
./travigo --help
./travigo batch-runner plan
```

The batch plan command prints the static task plan and does not connect to the
database. To start the API, run MongoDB and Redis locally, then:

```sh
./travigo web-api run --listen :8080
```

The API is served at `http://localhost:8080/core`. MongoDB defaults to
`mongodb://localhost:27017/` and database `travigo`; Redis defaults to
`localhost:6379`. Override these with `TRAVIGO_MONGODB_CONNECTION`,
`TRAVIGO_MONGODB_DATABASE`, and `TRAVIGO_REDIS_ADDRESS` (plus
`TRAVIGO_REDIS_PASSWORD` or `TRAVIGO_REDIS_DATABASE` when needed). Configure
Elasticsearch with `TRAVIGO_ELASTICSEARCH_ADDRESS`,
`TRAVIGO_ELASTICSEARCH_USERNAME`, and `TRAVIGO_ELASTICSEARCH_PASSWORD` for
indexed stop search and indexing jobs.

Import commands write to the configured database. Provider credentials are
stored in encrypted `secrets.sops.yaml`; local imports that need credentials
require the matching age identity. See [SOPS secrets](docs/sops-secrets.md)
before running credentialed imports.

## Adding or changing a feed

1. Add or update the provider and dataset entries in `data/datasources`.
2. Use a format already handled by the importer, or implement one under
   `pkg/dataimporter/formats`, add its format identifier in
   `pkg/dataimporter/datasets/dataset.go`, and register it in
   `pkg/dataimporter/manager/manager.go`.
3. Put credentials in the encrypted secrets file and refer to their nested
   paths from the feed definition. Keep API keys out of the YAML registry.
4. Put provider aliases and service overrides in the datasource YAML. Add
   shared transforms and reference records under `data/transforms` and
   `data/insert-records` when the importer needs them.

## Further documentation

- [Common Transport Data Format](docs/ctdf/README.md)
- [Data sources and batch sizing](docs/data-sources/README.md)
- [SOPS secrets](docs/sops-secrets.md)
- [Departure graph](docs/departure-graph.md)
- [Stop-services materialized view](docs/stop-services.md)
- [Developer API design](docs/developer-api-design.md)
