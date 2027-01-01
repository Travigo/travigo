# Rail Redis cache wire migration

Two standalone Redis string values written by the realtime rail workers use
generated MessagePack:

| Keys | Writers/readers | Expiry and unchanged behavior |
| --- | --- | --- |
| `gb-tiploc-*`, `gb-stanox-*` positive stop entries | Darwin and NROD/TRUST through the rail stop cache | Existing 90-minute TTL; plain `N/A` negative entries remain unchanged. Existing hits, including malformed entries, do not trigger a Mongo lookup or renew expiry. |
| `darwin:working-rid:*` | Darwin working identity storage | The fixed timestamp prefix stays unchanged. Expiry remains relative to the feed observation (at most 72 hours). Stale/equal timestamps cannot overwrite or renew an identity. The Lua script compares identity fields only when JSON and MessagePack differ in format; an unchanged tuple does not trigger a new projection. |

Historic JSON remains readable. Darwin working-edge Redis hashes, native
datatypes, basic strings, HTTP payloads and existing compressed
departure-board results are not migrated by this change.

## Rollout

New writes use MessagePack without a flag. Follow the
[coordinated cache cutover](realtime-details-cache-migration.md#rollout)
so old rail readers do not encounter new binary values. Values convert
only on ordinary writes.

For rollback, keep readers that handle both formats until no binary
entries remain. The stop payload begins with `TVRS` and Darwin binary
identities have a `TVRI` payload after their fixed timestamp. Ordinary
reads do not refresh or convert rail stop entries. A JSON-only rail
worker can treat a binary entry as missing and suppress live updates.

## Stops with additional accessibility details

Stops without the new assistance or boarding details retain their original
`TVRS` versions 1 and 2. With these fields, version 3 (or 4 with services)
appends a MessagePack tuple for each non-null assessment after the stop and
before any services. The order is the stop first, then its platforms in
stored order. This keeps a platform report separate from the stop report.

Upgrade rail readers before importing a timetable with these additional
fields. Earlier readers cannot decode versions 3 and 4. Before rolling back,
stop writes of these versions and let existing entries expire (90 minutes).

### Accessibility in a train profile

Stops and trains share a CTDF accessibility profile. Importing a stop
assessment does not set fields on a train. Ordinary train profiles keep
their original 31-field tuple in queue events, journey details, rail
loading and allocations. When a train itself carries the additional
fields, readers receive a pair containing the original tuple and the
same extra tuple used by stops. This also keeps the fields with the
right train when several trains form a service.

Older readers cannot read that pair. Before a feed supplies the extra
fields on trains, follow the [queue cutover](realtime-queue-wire-cutover.md)
and [cache rollout](realtime-details-cache-migration.md#rollout).
For rollback, stop those writes and drain affected queue entries.
Keep compatible readers until the affected cache entries expire.
