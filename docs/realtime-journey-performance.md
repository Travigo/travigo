# Realtime journey performance

## Collection model

Journey performance is collected through a source-neutral observation stream.
A matched timetable supplies the service date, stop occurrence and scheduled
time. The recorder freezes these alongside the signed delay and source.
Prediction-derived journeys without an independent timetable (including the
current TfL Arrivals paths) cannot supply a baseline.

The strongest available evidence wins for each arrival, in this order.

1. `provider_actual` — TRUST, explicit SIRI Lite actuals or Darwin AT.
   TRUST takes priority over minute-resolution Darwin times.
2. `observed_at_stop` — a timestamped GTFS-RT STOPPED_AT or SIRI VehicleAtStop.
3. `gps_estimate` — a timestamped position within 30 metres of a single
   matched stop. A nearby vehicle may pass without stopping.
4. `forecast` — the latest terminal arrival prediction issued by its ETA.
   Includes explicit GTFS-RT arrival times and delays, trip-only delays,
   SIRI expected arrivals and Darwin ET. No aimed time or missing offset
   is treated as a prediction.

Repeated sightings during a dwell retain the earliest timestamp. Repeated
stop references require an unambiguous occurrence. Forecasts are retained
only for the terminal to avoid storing every predicted call. The timestamp
field `actualAt` holds the selected event time or ETA, so consumers must
check `evidenceClass` before treating it as an actual.

Observations are queued in Redis and persisted to the MongoDB
`realtime_journey_performance` collection. The consumer group retries failed
writes and reclaims abandoned messages. Each run retains stop-level arrivals
and departures with their source evidence. A schedule fingerprint is stored
once per stop occurrence, and the terminal arrival summary points to its stop
observation instead of duplicating it. The unused stop-reference array and its
multikey index are omitted. Records expire 7 days after the service date.

## Punctuality API

The original `terminalArrival` summary and `terminalObserved` flag remain
confirmed-only. `observedAtStop`, `gpsEstimate` and `forecast` provide separate
summaries using the same inclusive 2/5/10 minute thresholds. Early arrivals
qualify. Each eligible terminal contributes to at most one summary. Forecasts
enter the summary after the ETA, even if no later observation confirms
arrival. They measure predicted punctuality, not whether a vehicle arrived.
Amended routes cannot establish a replacement terminal for these totals.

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

## Planner and journey history

The WebUI requests `include_performance=true` on the web planner view. A single projected query reads the selected calls for the preceding seven service dates. Matching requires the same timetable fingerprint and call index. Only provider-confirmed and observed-at-stop times count. Arrival figures count final vehicle arrivals less than five minutes late. A feasible connection requires paired arrival and departure observations with enough time for the planned change or walk. These figures describe the observed sample, including its size. Missing evidence contributes no sample.

The private journey history stores a snapshot when a passenger starts monitoring. It keeps stop names, occurrence indexes and a timetable fingerprint so the WebUI can reject changed paths. The passenger can mark the trip as travelled after scheduled arrival. This saves available endpoint observations with their evidence labels before the underlying performance records expire. Missing observations remain unknown. Travel totals use completed entries on the loaded pages. Journey history is retained until removed by the passenger, independently of the short-lived monitor.

The account can stop alerts and keep history using `DELETE /core/journey_monitor/?historyId=…&keepHistory=true`. Undo omits `keepHistory`. A mismatched or missing ID on a history-backed monitor returns 409. Legacy monitors without a history entry still accept an unversioned delete. Removing history alone leaves active alerts running.
