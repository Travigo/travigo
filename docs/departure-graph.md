# Rolling journey graph

The journey graph runs as a separate internal service using
`travigo departure-graph run`. It owns the complete in-memory scheduled network:
canonical stop nodes and aliases, spatial origin cells, walking/change edges,
journey path edges, service-day membership and per-stop departures.

`POST /v1/plans` performs the complete time-dependent label-setting search in
that process. Web API sends stop identifiers or origin coordinates and search
constraints directly to it. The response contains compact journey references
and timed transfer legs; Web API only batch-hydrates those journey references,
attaches realtime/reference data, and formats the public response. It does not
expand departure boards, query transfers or calculate routes. `POST
/v1/departures` continues to serve the departure board from the same graph.

Before expanding any departure times, the graph performs a bounded reverse
search over its static transit topology. Compact reverse-transfer and
stop-to-arriving-journey indexes identify the stops that can reach the requested
destination within the remaining vehicle-leg limit. The time-dependent search
only expands states inside that corridor. This is a safe superset rather than a
fixed guessed path, so timetable-valid alternatives are not discarded. Up to
eight single-destination corridors are cached on the active graph generation.

The graph refreshes from published dataset versions:

- Snapshot restore runs before the graph service starts listening. The graph
  checks `dataset_versions` every minute, comparing published journey versions
  and the linked-stop and transfer checkpoints with the versions it stores.
- While a complete graph is serving, background refreshes wait for three
  minutes without publication changes, capped at 15 minutes from the first
  detected change. If two or more datasets change their published journey
  version or write revision and the transfer checkpoint is behind, the graph
  waits up to 90 minutes from the first detected change. This includes
  retiring a published dataset. Registering a raw import alone does not
  count. A missing checkpoint uses the ordinary wait. Restarting the graph
  resets the wait timer.
- Cold builds, full replacements, routing recovery and missing days bypass
  these delays. Active publication checks still apply after any timeout.
- Changed journey datasets are scanned and replaced together with their
  departure and routing indexes. Removed datasets are withdrawn. Stop and
  transfer changes rebuild the topology. Publication state is checked again
  before installing staged changes, and a failed refresh retains the serving
  generation for retry.
- Journey and transfer publishers hold a durable per-input marker while
  changing live data. Failed writes retain the marker until a successful
  retry. Journey publishers run serially and retry interrupted datasets on
  their next run. Transfer publishers retain their per-dataset writer lock. Direct
  GTFS transfer writes also advance a topology revision.
- Day rollover scans only missing days into a separate staging graph. The
  previous generation continues serving during the scan and remains available
  if publication changes before installation.
- Snapshots without version metadata need one full baseline build. A full
  journey collection replacement also requires a full build. During either
  build, boards read live journeys from MongoDB and planning returns 503 until
  the graph is ready. A versioned snapshot resumes with its saved versions.
- Snapshot restore and refreshes retain one complete graph. Changed datasets
  and topology are staged separately. Installing them holds the graph
  write lock, during which boards use MongoDB and planning returns 503.
- A request for an incomplete stop/date performs the existing indexed MongoDB
  lookup, adds those journeys to the graph, and marks only that stop complete.
- Adding a journey indexes all of its origin stops, but propagated stops remain
  incomplete until directly filled or a full scan finishes.
- One background cursor slowly scans the journeys collection and constructs the
  configured rolling service-date window.
- A partial scan can resume after the last checkpointed MongoDB `_id` when
  its recorded input versions still match.
- The active generation is periodically checkpointed as a versioned,
  zstd-compressed snapshot using a temporary file and atomic rename. A final
  checkpoint is attempted during graceful shutdown.

An interrupted full journey replacement requires a full journey republish.
If a transfer publisher crashes while holding a marker, or manual recovery is
needed, stop every journey and transfer publisher and importer before running
`travigo data-linker stop-services recover-writers --confirm-no-publishers`.
This makes the markers retryable and advances the affected source revisions.
Retry the interrupted publications, then refresh pending stop services before
expecting the graph to advance.

Snapshot v9 encodes arrays and bucket contents in chunks of at most 4096
records, avoiding a whole-graph gob buffer. Checkpoints capture array prefixes
and copy mutable map headers/entries under the graph lock, then encode and
write outside it. The index-map copies still require memory proportional to
the number of buckets; the large path and departure arrays are shared.
Append-only scans and fills continue during checkpoint I/O. Compaction and
topology replacement wait on a separate maintenance barrier, without holding
the graph lock while they wait.

Versions 1–11 remain readable and are rewritten as v12 on the next checkpoint.
Versions before v9 use the legacy whole-value decoder. On the first restore
of a complete older snapshot, the graph rebuilds the planner departure
positions from the saved timetable. Older binaries cannot read v12, so a
rollback needs the previous snapshot or a rebuild. Complete
snapshots no longer allocate construction-only string/journey lookup maps.
An empty or structurally inconsistent restored topology is invalidated and
reloaded from MongoDB, preserving the restored timetable. Empty stop scans
fail and retry instead of permanently marking topology ready.

GTFS imports interpolate missing intermediate call times evenly by stop order
between surrounding timed calls, preserving known times, dwell and offsets
beyond 24:00. Missing endpoints, malformed times and backwards schedules are
rejected with bounded sample warnings and an aggregate count. MongoDB reads
also repair older sparse journeys, and legacy snapshots repair and reindex
their missing times during restore. An unrepairable legacy snapshot is rejected
so the service can rebuild from MongoDB. Graph insertion rejects missing or
out-of-range path times before retaining any part of a journey.

Planner departure positions use one byte for stop/day buckets with up to 256
departures, two bytes up to 65,536 and four bytes above that. Each position
is relative to the entire bucket. During refresh, once readers and checkpoints
are excluded, the graph releases the old routing indexes and reuses staged
departure slices. Compaction counts surviving entries before allocating the
replacement array to avoid reserving space for withdrawn journeys.

Journey paths are stored once even when a journey operates on several days.
Service-date membership and the departure index contain integer journey
references. Transfer adjacency uses compact fixed-width records and offsets;
stop aliases are canonicalised to graph node numbers. Coordinate origins use a
small in-memory spatial grid. Planning is a forward earliest-arrival search over
these scheduled and transfer edges with dominance by stop and vehicle-leg count.
The old reverse arrival hint index is no longer retained, freeing its
multi-million map buckets for the actual topology.

Path records contain only the fields used by departure boards and planner
searches. Destination platforms are omitted because graph-backed arrival boards
are not supported, and each origin arrival is reconstructed from the preceding
leg's destination arrival; only the first arrival is retained on the journey.
This keeps each path record at 28 bytes. After a rolling scan completes, the
graph also releases its all-string, journey-identity and completed-day build
maps, retaining a smaller stop-reference lookup for serving requests. Those
build maps are reconstructed only if the sealed generation later needs a lazy
fill or resumes construction after a restart. Rolling rebuilds append missing
days and compact the retained generation when the scan completes.

## Configuration

| Environment variable | Default | Meaning |
| --- | --- | --- |
| `TRAVIGO_DEPARTURE_GRAPH_ADDRESS` | empty | Web API URL for the internal graph service; empty disables graph requests. |
| `TRAVIGO_DEPARTURE_GRAPH_BACKGROUND_ENABLED` | `true` | Enables rolling full scans. |
| `TRAVIGO_DEPARTURE_GRAPH_SNAPSHOT_PATH` | empty | Snapshot file; persistence is disabled when empty. |
| `TRAVIGO_DEPARTURE_GRAPH_DAYS_BEHIND` | `1` | Service days retained before today. |
| `TRAVIGO_DEPARTURE_GRAPH_DAYS_AHEAD` | `1` | Service days retained after today. |
| `TRAVIGO_DEPARTURE_GRAPH_BATCH_SIZE` | `1000` | Journeys processed between pauses. |
| `TRAVIGO_DEPARTURE_GRAPH_BATCH_PAUSE` | `250ms` | Background throttle pause. |
| `TRAVIGO_DEPARTURE_GRAPH_INITIAL_BUILD_DELAY` | `30s` | Delay before an uncached initial build. |
| `TRAVIGO_DEPARTURE_GRAPH_REFRESH_INTERVAL` | `24h` | Refresh interval for loaders without dataset version tracking. MongoDB versions are checked every minute. |
| `TRAVIGO_DEPARTURE_GRAPH_RETRY_INTERVAL` | `1m` | Delay before resuming a failed background scan. |
| `TRAVIGO_DEPARTURE_GRAPH_SNAPSHOT_INTERVAL` | `15m` | Interval between restart checkpoints. |

The web API Helm chart keeps the API as its existing stateless Deployment and
adds a separate, single-replica graph StatefulSet plus an internal headless
Service. The graph pod has a restart-stable `ReadWriteOnce` claim, avoiding
concurrent snapshot writers and duplicate background MongoDB scans. It requests
10 GiB of memory and has a 22 GiB limit by default. Size these using measured
build, checkpoint and restore peaks. The default 12 GiB `GOMEMLIMIT` is a soft
runtime target.
The pod runs as UID/GID 1000 and mounts the claim with `fsGroup: 1000`, allowing
atomic snapshot creation on a newly provisioned volume.

## Operational statistics

The web API Helm chart exposes the graph's statistics handler at
`https://api.travigo.app/departure-graph/stats`, using a dedicated
HTTPRoute on the shared Travigo Gateway. The route matches only that path
with or without a trailing slash and rewrites it to `/v1/stats`. It uses
the API hostnames and its own CORS policy. It remains accessible while
the graph is rebuilding. Configure `departureGraph.statsRoute.path` to change
the public path, or set `departureGraph.statsRoute.enabled=false` to keep it
internal. Other graph routes remain internal.

`GET /v1/stats` returns a live JSON snapshot covering:

- `Requests`: departure-request totals, failures and in-flight requests; the
  completed request rate and latency over the last 60 seconds; and lifetime
  average, maximum and most recent latency.
- The existing top-level `Strings`, `Journeys`, `Paths`, `DepartureBuckets`,
  `CompleteStops` and `CompleteDays` fields remain unchanged. `Stops`,
  `StopIdentifiers`, `TransferEdges`, `StaticRideLinks`, `TopologyReady` and
  `StaticRoutingReady` report planner topology; `ArrivalBuckets` remains zero
  for compatibility. `Lookups` adds hit
  and miss counts and hit rate plus lazy-fill counts, failures, in-flight fills
  and average/maximum fill time. `RejectedJourneyDays` counts attempted
  journey-day insertions rejected for invalid path times during this process.
- `PatternIndexEntries` counts planner departure positions. `PatternIndexBytes`
  reports their backing array capacities in bytes. Compare with four times the
  entry count for the previous fixed-width layout. These figures exclude the
  pattern groups and the underlying departure records.
- `BackgroundBuild`: whether a scan is active, estimated and scanned
  journey counts, count restored from a resumable checkpoint, progress from `0`
  to `1`, scan rate, estimated time remaining, duration, active journey-day
  count and successful/failed build history.
- `Snapshot`: active write state, successful/failed write counts, last
  write and restore duration, compressed file size and latest errors.
- `Memory`: Go heap, stack, runtime system allocation, heap objects, goroutines,
  garbage collections and latest GC pause. On Linux it also reports process RSS
  and cgroup usage/limit when those kernel files are available.

The endpoint calculates metrics from counters and current runtime state; it does
not traverse the graph. `GET /livez` reports that the service process is alive
and is used for startup and liveness probes. `GET /healthz` reports graph
readiness and returns 503 while topology, timetable, or static routing indexes
are still being built. Kubernetes uses `GET /readyz`, which also accepts a
working live MongoDB departure fallback during graph builds. Health and stats
never wait for the graph lock. During
write-lock contention, counters use the latest cached observation and readiness
is conservatively reported as unavailable.
