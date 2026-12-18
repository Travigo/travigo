# Reducing realtime queue work

## GTFS-RT producer

The observation cache is still process-local and strictly bounded. Its
four-way sets keep a dated run's position, prediction and combined observation
state together; a full set evicts the oldest admitted run instead of blindly
overwriting a hash slot. One source is limited to half the cache per shard.
The fixed table is about 48 MiB (up from about 28 MiB), plus a slot-bounded
resident-feed count map. A cache miss or collision publishes normally. A failed queue publish does not
commit a checksum or invalidate older cached state.

The cache bypasses lifecycle events, excluded/skipped calls, explicit actuals
and occupancy/restriction clears. A change to any observation field or the
provider timestamp is still sent. Stable run-specific phases (3–5 minutes)
spread otherwise synchronized unchanged refreshes without extending the
previous maximum suppression window. The queue admission threshold and
producer ordering are unchanged.

To replay snapshots through the real importer using a local counting queue:

```sh
TRAVIGO_GTFS_REPLAY_FILES="/path/first.pb /path/second.pb" \
  go test ./pkg/dataimporter/formats/gtfs -run '^TestGTFSObservationSnapshotReplay$' -count=1 -v
```

Two public GTFS.de snapshots captured about 60 seconds apart on 16 December
2026 produced 104,745 submissions on both cold runs. The old cache submitted
36,037 on the second poll; the four-way cache submitted 17,578 (18,459 fewer,
51.2% reduction on that poll). This is one replay using a counting queue,
not a production throughput or backlog estimate.

## Redis reads and acknowledgements

Known bus, coach, taxi and ferry services skip the two rail overlay GETs.
Unknown or conflicting modes, rail-like modes and known National Rail services
(including replacement buses) retain both parts in a single Redis pipeline.
Each key still supplies its own decode or Redis error, so an available loading
or allocation part can be used on its own.

The tracker still calls RMQ's `Delivery.Ack()`. A bounded group of these calls
can share an LREM pipeline, collected for at most 200 microseconds once the
worker can flush. The adapter receives the exact wire value from RMQ, not
`Delivery.Payload()`, which can strip optional headers. It only batches the
standalone RMQ v5.2.0 tracker unacked list and `LREM 1`; other calls use the
unchanged Redis path. A separate two-connection-capable pool disables
automatic pipeline retries. Each reply goes back to its originating call:
RMQ owns retry, shutdown and not-found outcomes. This does not add
exactly-once semantics for an ambiguous reply or byte-identical deliveries.

Tracker telemetry reports `ack_pipelines`, `ack_pipeline_commands`, ACK
duration and Redis errors. Compare those with feed submission and queue-age
figures after rollout. No production queue purge, admission-policy or worker
concurrency change is part of this work.

## Producer batching and admission

GTFS-RT groups up to 128 deliveries in one RMQ publish. The batch flushes
when it reaches 1 MiB, before an alert or a second observation of the same
run, and at the end of the poll. Each delivery still has its own submission
time and acknowledgement. Only a successful publish updates the observation
cache. Compare `trip_queue_writes` with `submitted` for the same dataset and
poll. Neither counter includes service alerts.

`empty_observations` counts scheduled full-snapshot updates with no stops,
delay, vehicle or registration provider. Zero delay is a prediction. Cancellations
and skipped stops are handled separately and retain their occurrence evidence.
A wildcard NYC bus stop is bound to the concrete schedule of the matched trip.

SIRI-VM checks the published timetable version and uses one Redis script per
batch to test existing mappings. `gtfs_owned` counts same-journey positions
covered by GTFS at observation time. `cached_misses` counts GPS misses with
more than the maximum queue wait remaining on the negative cache entry.
Missing versions, new evidence and failed checks continue to the tracker.
Neither early outcome is stored as a successfully published observation.
Tracker suppression counters alone therefore understate total suppression.

## Measuring a rollout

Compare equivalent peak periods across all tracker replicas. Use deltas of
`queue_wait_age.total_ms` divided by `queue_wait_age.count` for mean queue
wait. Subtract `cache_compact_hit` from `cache_hit` to count decoded hits.
Check evictions, BSON bytes, location queries, stale events and Redis command
counts alongside CPU and resident memory. Include the importer when measuring
Redis load. Verify NYC resolved predictions and SEPTA cancellation coverage
separately, since processing newly usable events can increase tracker work.

## Local review against 820987a1

The 17–18 December 2026 replay of NYC, SEPTA and GTFS.de snapshots used a
counting Redis client under RMQ. Batching reduced LPUSH calls from 33,339 to
268. The message count fell by only 37, to 33,302. Encoded bytes increased
from 37,888,688 to 39,568,942. Measure queue age and tracker throughput
separately from producer command counts.

Five paired runs on an Apple M2 used 27,879 synthetic SIRI-VM activities per
poll, including 8,300 fresh positions. The timed import included XML parsing,
the new publication and admission checks, and RMQ writes to local Redis.
MongoDB held 250 publication records. The mixed case seeded 3,800 positions
owned by GTFS and 500 cached GPS misses. Values are medians in milliseconds
per poll, with the baseline first.

| Cache state | Queued | Wall time | Importer CPU | Redis CPU |
| --- | ---: | ---: | ---: | ---: |
| Empty | 8,300 → 8,300 | 277 → 255 | 296 → 257 | 5.8 → 21.4 |
| Mixed | 8,300 → 4,000 | 277 → 256 | 295 → 250 | 5.9 → 27.9 |

The seeded cache determines the mixed admission rate. These measurements
exclude tracker consumption, MongoDB CPU and network latency between hosts.
Redis spent more CPU on admission in both cases. Compare total Redis CPU
with consumers active before estimating net savings.

For nearest-track matching, five paired runs cycled through 159 Manhattan
bus shapes using synthetic positions offset from shape points. Median time
per lookup fell from 28.27 to 15.42 µs with reused tracks and from 43.85 to
31.11 µs when copying each track before lookup. This measures the geometry
function alone.

## Tracker follow-up on 18 December 2026

RMQ v5.2.0 sleeps after a prefetch pass even when more work is ready.
Tracker replicas now poll every 100 ms and release a partial batch after
250 ms. Each worker still handles at most 200 messages per batch. Prefetch
remains 200 per worker. RMQ still checks for shutdown before moving each
delivery to the unacknowledged list. A pipeline hidden behind its single-pop
interface could move additional messages before RMQ accepts them.

In three local runs per setting, one replica with 17 workers drained 6,800
unique deliveries on a private Redis 7.4.2 socket. Each handler slept 11 ms
per delivery in aggregate, then used the tracker acknowledgement adapter.
All IDs arrived once and all ready, rejected and unacknowledged lists ended
empty. Median drain time fell from 5.54 s with the previous 1 s poll and
2 s batch wait to 4.91 s. A 50 ms poll and 100 ms wait varied from 4.85 to
6.14 s. This test isolates dispatch and acknowledgement. It excludes real
feed handling and network contention. Expect roughly 18 extra Redis commands
per second per idle replica, and watch partial batch sizes under load.

Arrival recording still runs before snapshot writes. It reads stop
coordinates, and live position matching adds tracks only when needed.
The upgrade preserves the earlier expiry, including negative stop lookups.

Compact journey restores use the call count recorded on initial BSON
decode. SIRI exact departure checks reuse projected times within the
estimated space remaining in the candidate cache. A full path replaces the
projection. Run the 60-call microbenchmarks with

```sh
go test ./pkg/realtime/vehicletracker ./pkg/realtime/vehicletracker/identifiers \
  -run '^$' -bench 'Benchmark(CompactJourneyRestore|SiriStopDeparture)$' -benchmem -count=4
```

Local Apple M2 medians across four runs, compared with the working tree
immediately before this follow-up, were 92.7 → 76.9 µs for a compact restore
and 33.4 → 27.2 µs for a first SIRI departure check. Allocated bytes fell
from 92,395 to 79,148 and from 35,339 to 16,784 respectively. A repeat
check on the same retained SIRI row took 0.12 µs with zero allocations.
That case excludes cache lookup, MongoDB and all other candidates. Its
frequency in production is unknown.

## Cache checks after c0bdbdef

The tracker reserves up to one third of its existing journey byte budget for
compressed schedules, with a ceiling of 256,000 compressed entries. Decoded
schedules keep one wire representation. A binary schedule generates JSON
on demand for legacy reads or fallback writes.

The shared track cache retains its 64 MiB and 1,024-entry limits. A bounded
weak index can recover evicted tracks that hydrated journeys still use.
Reusing a track preserves its original expiry. The index occupies about
1 MiB per tracker on a 64-bit system once allocated.

SIRI stop candidates share a 64 MiB estimated budget across up to 8,192
keys. Larger results are compressed. Intersections above 128 trip IDs use
the service date in the MongoDB query and the cache key. The tracker still
checks full availability rules before matching.

The following local comparisons count mocked MongoDB commands on the first
repeat scan against c0bdbdef. The journey tests shuffled 40-call schedules
under an 8 MiB budget. The track test scanned 1,600 distinct shapes in the
same order twice, keeping half the first scan's journeys alive across GC.
The SIRI test shuffled 512 one-sided service and stop lookups, each returning
16 synthetic 40-call candidates. Each test started with a cold cache.

| Repeat scan | Before | After |
| --- | ---: | ---: |
| 700 journeys | 0 | 0 |
| 1,300 journeys | 678 | 0 |
| 2,500 journeys | 2,234 | 1,675 |
| 5,000 journeys | 4,871 | 4,640 |
| 1,600 tracks | 1,600 | 289 |
| 512 SIRI lookups | 500 | 0 |

The test data deliberately spans cache capacities. Hit rates depend on
reuse distance, GC, data sizes, expiry and the mix of feeds. These counts
cannot predict MongoDB CPU savings.

After rollout, compare counter deltas per 1,000 handled events across all
replicas during comparable feed cycles. Check the following together.

- Compare `cache_miss`, `cache_compact_hit`, `cache_compact_evicted` and
  `tracked_journey_bson_bytes` with decoded hits and tracker memory.
- `track_cache_hit` counts positive LRU hits. `track_cache_reused` counts
  weak-index hits. Compare `track_cache_negative`, `track_cache_evicted` and
  `track_cache_miss` with `journey_track_query.count`. A query can load
  multiple tracks and concurrent lookups can share one query.
- Compare `siri_stop_candidate_cache_hit`, `siri_candidate_documents` and
  `siri_candidate_query.count` against SIRI volume, matching outcomes,
  queue wait and MongoDB CPU.
