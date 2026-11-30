# Realtime journey performance

## Collection model

Journey performance is collected through a source-neutral observation stream.
Each adapter supplies a matched scheduled journey, an ordered stop occurrence,
an explicit actual arrival or departure, and source metadata. The shared
normalizer resolves the scheduled event on the service date and records the
signed delay, timetable fingerprint, source, dataset, confidence, and provider
revision. A run can accumulate observations incrementally, including partial
stop sequences.

The initial adapters are National Rail TRUST movement events and SIRI Lite
actual arrival/departure fields. SIRI `Expected*` and `Aimed*` values remain
realtime predictions and are never used as performance evidence. Other feeds
can use the same observation path when they provide explicit actual times and
can be matched to a scheduled journey. The recorder skips ambiguous repeated
stops unless the source's call order identifies the occurrence.
Provider revision timestamps order corrections; opaque revision identifiers
are kept as provenance but are never treated as sortable versions.

Observations are queued in Redis and persisted to the MongoDB
`realtime_journey_performance` collection. The consumer group retries failed
writes and reclaims abandoned messages. Each run retains stop-level arrivals
and departures with their source evidence. A schedule fingerprint is stored
once per stop occurrence, and the terminal arrival summary points to its stop
observation instead of duplicating it. The unused stop-reference array and its
multikey index are omitted. Records expire 7 days after the service date.

## Punctuality API

Only a provider-reported actual arrival at the matched journey's terminal call
contributes to punctuality. Runs with an applied route amendment are kept as
stop observations for later modelling but excluded from the initial terminal
punctuality totals, so a short turn cannot redefine the original journey's
endpoint. “Within 2/5/10 minutes” means no more than that many minutes late;
early arrivals count as on time. The denominator includes only unamended runs
with an observed terminal arrival. Unobserved runs and cancellations are not
classified.

```text
GET /stats/realtimejourneys/performance?serviceid=<service-id>
GET /stats/realtimejourneys/performance?journeyid=<journey-id>
```

The default range is the latest 7 service dates in the matched timetable's
timezone. `from` and `to` accept service-date labels in `YYYY-MM-DD` format,
`limit` controls recent runs (1–100), and requests can cover at most 7 days.
Each recent run reports whether its terminal arrival was observed. The response
includes threshold counts and percentages, average
terminal delay, and recent runs with any observed stop calls. Those calls retain
the provenance needed to choose suitable data for future per-stop estimates.
The realtime performance consumer provisions its query and TTL indexes before
it starts reading observations.

## Future delay estimates

The stored stop occurrences provide a basis for learning delay by journey,
stop, service date, and time band. A prediction feature should require adequate
sample coverage, account for source quality and timetable revisions, and be
validated against later observed runs before it is used to estimate delay at
each stop.

No historical backfill is performed. Existing live snapshots and daily
coverage counts do not contain reliable actual stop times.
