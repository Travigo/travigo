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
