# Finding scheduled runs that lack realtime data

Query the stats API for one operator or service while vehicles are running.

```http
GET /stats/realtimejourneys/coverage?period=live&operatorid=gb-noc-SCCM
```

Use `serviceid` in place of `operatorid` for a single service. Omit `date`.
The snapshot checks the current and previous local service dates to include
overnight runs. Historical coverage uses the existing daily totals.

## Reading the counts

`scheduled` counts runs currently in their scheduled operating window.
`expected` counts the subset whose timetable has a configured realtime feed.
The feed may cover only some of the operator's vehicles. Runs marked
`unlinked` are excluded from the coverage calculation.

For nonzero `expected`, use `fresh / expected` for the live coverage rate.
Each expected run contributes to one of three counts.

* `fresh` means a GPS position or a forecast for an upcoming stop was
  updated within five minutes. The check allows one minute of clock skew.
* `stale` means a stored run has neither form of fresh evidence.
* `missing` means no realtime record remains for that run. Expired records
  also fall into this group.

The GPS count can overlap with provider predictions, estimates based on GPS,
or forecasts based on a trip-wide delay. A forecast alone counts as coverage.

## Investigating a gap

For stale or missing runs, inspect `runs[].gtfsEvidence` where available.

| Value | Interpretation |
| --- | --- |
| `unmatched` | A recent GTFS identification attempt found no usable match. |
| `matchedOtherJourney` | The tracker selected another journey. Check for equivalent regional copies. |
| `matchedWithoutFreshData` | The tracker identified this journey. Check the observation times and persistence results. |
| `noRecentMapping` | No recent mapping remains in the cache. The feed may still have sent an update. |

These checks use current GTFS cache entries. They cannot establish whether
an upstream feed omitted a vehicle or whether SIRI supplied an update.
