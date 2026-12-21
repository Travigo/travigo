# MessagePack for structured realtime Redis cache values

Cache dependencies are separate from the MessagePack realtime queue. The
cache release reads historic JSON and versioned MessagePack, and writes
MessagePack by default. There are no writer switches. It does not require
draining the queue or flushing Redis.

## Value families

Journey details (including tracker, full and merged snapshots), location
payloads, rail allocation and loading, vehicle history, Darwin RID identity,
and positive rail stop records convert on normal writes, not in bulk. Values
the binary representation cannot support retain their JSON path. Bus enrichment can patch an existing
binary snapshot without changing its timetable or extending TTL.
Tracker and enrichment compare exact original bytes. Lua ordering rules,
GPS expiry duration, timestamp watermarks, and key/index lifetimes do not
change.

Hash/list/set/zset/GEO/stream entries, counters, mapping IDs,
location descriptions and the rail stop negative sentinel (`N/A`) retain
their existing representations. The departure-board journey cache stays on
its existing compressed projection (zstd/gzip around JSON) rather than
swapping the projection or compression in this rollout. API responses,
MongoDB records and other queue formats are outside this cache change.

## Rollout

Deploy all affected Redis readers and writers together, without overlap
with JSON-only processes. Starting multiple Kubernetes rolling updates at
the same time does not ensure this. Stop the old affected processes before
starting the new ones: old map readers can mistake a MessagePack value for
a missing journey and remove its location index member. Existing JSON
cache entries remain readable throughout the cutover.

Afterwards, check decoding and compare-and-set errors, read/write latency
and CPU, location/map health, rail loading, vehicle history, GPS expiry
and enrichment.

If a rollback is needed after binary writes start, use a build that still
reads both formats. Before returning to JSON-only code, stop MessagePack
writers and confirm all binary entries have expired or been replaced.
Use a complete, bounded scan of the affected key families and inspect
their version prefixes. Cache families have different TTLs; neither a
queue drain nor a set waiting period verifies that Redis is clear.

### Reader-first transition for full MessagePack coverage

This intermediate release reads inline rail TVDS v2, hydrated stop TVRS v2,
extended allocation TVRA v2 and larger valid v1 records. Its writers retain
the previous v1/JSON output and limits. Read/modify/write paths preserve
future inline rail, schedule, ordering and TTL. It needs no feature flag or
queue drain. Do not release the new writers until the previous (pre-reader)
API, tracker, importer, job and other cache-reading processes have stopped.
A successful Helm upgrade without rollout readiness is not sufficient.
