# Timetable clocks and service dates

A journey departing at 25:30 on the 12 July timetable belongs to **12 July**, even if the passenger boards on 13 July. Use the service date for availability, cancellations, realtime matching and the run identifier. Use the resolved instant to sort a board, plan transfers and measure delays. These are the country-independent service-day rules for [#156](https://github.com/Travigo/travigo/issues/156).

## Reading a timetable

| CTDF value | Meaning |
| --- | --- |
| `ServiceDate` | Calendar label in the operating timezone. `DateOf(t)` reads the calendar fields in the supplied location. Convert an observation to the operating timezone **before** selecting its date. Preserve an explicit provider date as supplied. |
| `ServiceTime` | Recurring timetable offset on a journey or call. The zero value is missing. `NewServiceTime(0)` is midnight. `ServiceTimeAt(25, 30, 0)` retains the full offset. |
| `time.Time` | Dated departure, arrival, prediction or observation. |
| `time.Duration` | Elapsed interval such as a delay. Apply it after resolving the scheduled instant. |

Use [the shared resolver](../../pkg/ctdf/service_time.go) with the journey's IANA `DepartureTimezone` and `ClockConvention()`. Use `ServiceDate.AddDays` to move between calendar labels. When a local clock change skips midnight, `Midnight` returns the start of that date, such as 01:00 in Santiago on 6 September 2026. It returns zero if the entire date was skipped.

Board requests use the stop timezone to select dates. Each journey resolves the selected date in its own timezone. A caller's timezone is the fallback for schedules with no usable zone. A board can skip tomorrow only when it already has enough calls by the earliest possible start of that date in any operating timezone (UTC+14).

- **GTFS** (`DataSource.OriginalFormat == "gtfs-schedule"`) counts elapsed time from local noon minus 12 hours. On 29 March 2026 in London, 00:30 resolves to 23:30 UTC on 28 March.
- **CIF, Darwin, TransXChange and NeTEx** use local clocks. An explicit day offset advances calendar days. London 00:30 on the same March timetable resolves to 00:30 UTC on 29 March. For a repeated or skipped local hour with no offset, the resolver uses Go's `time.Date` choice for that IANA zone.

The CIF importer stores 23:55 followed by 00:10 as 23:55 and 24:10. At pickup-only and set-down-only stops, it uses the single advertised time for both sides of the call so an unpublished `0000` cannot trigger a rollover. Boards resolve the matched call directly from its offset and still check the previous service day. For older journeys with wrapped clocks, `ScheduledLegTimesOnServiceDate` and `VisitScheduledLegs` can resolve the sequence in order.

Darwin supplies undated local times. At ingestion, choose the closest local occurrence on the reference day or the adjacent days. Use the feed timestamp for actuals and arrival evidence, and the scheduled call for estimates. For each date, also consider the reference's UTC offset when it yields the same local clock in a repeated hour. A missing scheduled call falls back to the feed timestamp, then to receipt time. With no usable reference the clock stays missing. An exact tie favours the reference day. Old undated predictions are still resolved on read. A provider-supplied absolute timestamp retains its instant.

## Wire format and rollout

- Board and planner `ServiceDate` and realtime `JourneyRunDate` use `YYYY-MM-DD`. Readers also accept old RFC 3339 run dates, retaining the written calendar date before any timezone conversion. The empty date is missing. Board `Time`, dated journey `ScheduledDepartures` and realtime stop times are RFC 3339 instants.
- Recurring `DepartureTime`, `Calls[].Arrival`, `Calls[].Departure` and corresponding legacy `Path` fields retain the [existing encoding](../../pkg/ctdf/service_time_wire.go). Midnight is `0000-01-01T00:00:00Z`, 25:30 is `0000-01-02T01:30:00Z`, and missing is absent or `0001-01-01T00:00:00Z`. Treat these as offsets. Never apply a timezone conversion to the encoded value.
- [MongoDB journey records](journey-path-storage-design.md) keep BSON datetimes at millisecond precision and omit missing times. Existing indexes, equality and range queries continue to work. Older Darwin timetable clocks based on year one are accepted. The exact Go zero timestamp represents missing.
- Compact Redis JSON and MessagePack snapshots keep their existing clock encoding. The run-date slot carries the label at UTC midnight for compatibility. Read its calendar fields directly. GTFS schedules retain the stop sequence presence flag. Graph snapshots keep their integer seconds, day keys and GTFS flag.
- Deploy the graph reader before the board API so graph responses carry the source convention. The board journey cache uses `boardjourneys-v6` because earlier entries dropped the source format. It repopulates on demand and the previous keys expire after 18 hours.
- After deploying the importer, refresh and publish `gb-nationalrail-timetable` to store explicit day offsets on existing rail journeys. Prefer doing this before deploying the board API. Otherwise, the board can misdate overnight calls until the refreshed timetable reaches the graph and any older board cache entries expire. No migration script, collection wipe or index rebuild is needed.

`TestJourneyClockQueriesAcrossImporterVersions` in the GTFS MongoDB integration suite exercises mixed old and new records through the departure-time index.
