# MessagePack for structured realtime Redis cache values

Cache dependencies are separate from the MessagePack realtime queue. The
cache release reads historic JSON and versioned MessagePack, and writes
MessagePack by default. There are no writer switches. It does not require
draining the queue or flushing Redis.

## Value families

Journey details (including tracker, full and merged snapshots), location
payloads, rail allocation and loading, vehicle history, Darwin RID identity,
and positive rail stop records convert on normal writes, not in bulk.
All new values in these families use MessagePack, including full timetables,
inline detailed rail and hydrated stop services. Oversized valid values are
not rewritten as JSON. Each binary cache value is limited by the default
Redis string ceiling (512 MiB), not the former 16 MiB cutoff. Collection
lengths are checked against remaining bytes; large collections grow as
their elements decode rather than allocating the entire advertised count.
Invalid UTF-8 is normalized as historical JSON readers saw it. An invalid
timestamp or non-finite float is not silently written as JSON: encoding
fails without replacing the previous value (best-effort caches skip it).
Bus enrichment upgrades a historic compact JSON snapshot on a successful
patch, preserving its timetable and expiry. Unknown JSON extensions prevent
the partial rewrite rather than being silently discarded.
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

The deployed reader-first revision understands both v1 and v2 but retains the old writer formats and limits. Once every affected reader is demonstrably on that revision or newer (including long-running importer jobs), this writer revision may roll normally alongside those compatible readers. No flag, cache flush or queue drain is needed.

For installations upgrading directly from v1-only readers, deploy all affected Redis readers and writers together, without overlap with those older readers. Detailed rail
(TVDS), hydrated stops (TVRS), and allocation metadata longer than 65,535
bytes have a v2 wire representation; unaffected records retain v1. Starting
multiple Kubernetes rolling updates at the same time does not ensure this. Stop the old affected processes before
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


## Removing legacy reads later

Start the clock at the last *old writer*, not at the first MessagePack
deployment. History expires after 15 minutes, positive stops after 90 minutes,
allocation after 24 hours and Darwin identities within 72 hours of observation.
Journey details and their overlays use configured journey timeouts; dated
cancellations can extend retention. Check each family with a complete
rate-limited SCAN and examine its prefix and TTL (including any missing TTL).
Do not remove JSON readers merely because 72 hours have passed.
