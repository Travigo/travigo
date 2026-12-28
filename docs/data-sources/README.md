# Data Sources

Travigo takes advantage of numerous different data sources to provide its functionality.

The currently supported data sources are:

* [NaPTAN](naptan.md) (Stops & StopGroups)
* [Traveline](traveline.md) (Operators & OperatorGroups)
* [Bus Open Data Service](busopendata.md)

## Provider attribution

Use the optional `provider.attributiontext` field for a credit, licence or
independence notice that should appear on the provider page. The datasource
API exposes it as `Provider.AttributionText`. The WebUI preserves line breaks
and renders HTTPS links written as `[label](https://example.org/)`.
Other text, including HTML, is displayed literally.

## Commercial restrictions

Set `commercialrestricted: true` on a dataset when its publisher requires
permission for commercial use or otherwise restricts it. The web datasource
API exposes this as `CommercialRestricted`. An omitted or false value means
no restriction has been recorded and does not establish commercial permission.
Keep the applicable terms linked in the provider website or attribution when
the publisher requires attribution. This field records the restriction and does
not enforce access or obtain permission.

```yaml
provider:
  name: Strætó
  website: "https://www.straeto.is/en/about-straeto/open-data"
  attributiontext: >-
    Based on data from ASHB. [Strætó open data licence](https://www.straeto.is/en/about-straeto/open-data)
```

## Batch import sizes

Set `datasetsize` using the sum of stops, stop groups, services, journeys,
journey tracks, operators, and operator groups in the dataset's latest
successful import report.

| Size | Reported objects | Smart mode concurrency |
| --- | ---: | ---: |
| `small` (default if omitted) | 0–9,999 | 3 |
| `medium` | 10,000–99,999 | 2 |
| `large` | 100,000 or more | 1 |

In the 12 November 2026 audit, the median was 1,343 objects. The 10,000 cutoff
put 516 of 624 measured datasets in the small group. The 100,000 cutoff
separated 25 datasets that accounted for 75% of all measured objects, leaving
83 in the middle. Object count is a scheduling proxy; import time and memory
also depend on the feed format and processing work.

From the repository root, run:

```sh
go run ./scripts/check-dataset-sizes.go
```

The checker reads the local YAML and queries the datasources API for the latest
reports. It lists mismatches and missing reports; use `-all` to see the full
audit and `-base-url` to check against another deployment. The checker exits
with status 1 for mismatches and 2 for API errors (build the script first if
you need those exact exit codes). A missing report leaves the size unverified.
Realtime and specific-runner datasets are outside the batch plan.
`enrichment` and `journey-enrichment` are scheduling stages and aren't
reclassified by object count.

## Japanese GTFS directories

The [daily updater](../../.github/workflows/update-japan-odpt.yaml) runs at
05:23 UTC. It refreshes ODPT's dated URLs and regenerates the reviewed
[GTFS Data Repository](https://gtfs-data.jp/) feeds. Those feeds use
`rid=current`, so a new timetable can be picked up without a YAML change.
After a push the updater dispatches the build and deployment workflow.
If one generator fails, the other can still publish. Both need the ODPT
index for overlap checks.

The job summary compares feed keys and review status with the previous
cached inventory. The first run after a cache miss establishes a baseline.
New repository entries need review before they enter the importer.

Run `go run ./scripts/generate-jp-odpt.go -list` to compare the GTFS Data
Repository catalogue with ODPT. This command does not change either file.
Matching publisher names or website domains flag possible overlaps. Different
publishers can also distribute the same service.

Before adding an organization/feed pair to `scripts/internal/gtfsjp/selection.go`,
compare the archives. If they differ, check stop sequences and times on shared
service dates. Keep the existing source and identifiers for duplicates. Nagai,
Keisei Transit Bus and Tosaden Streetcar had identical archives in both
directories and remain on ODPT. Keep distinct services separate, as with
Chitetsu buses and trams. Check realtime trip IDs against the chosen schedule.
Use Matsumoto's combined `guruttomatsumotobus3` feed alone. Its two component
archives repeat the same journeys with some differences in stop names.

Run `go run ./scripts/generate-jp-odpt.go -gtfs-data` to regenerate the reviewed
supplement. Run without flags to refresh ODPT. Either generator stops on a
potential cross-directory conflict involving a new selection. For offline use,
supply `-catalog-json` for ODPT and `-gtfs-data-json` for the repository.

### Regional feeds

Regional files are maintained separately. Use archives published
by the operator, its transport association or its designated tracking system.
Check the operator's own site or the authority's passenger information before
adding a vendor-hosted feed. Record the agency names and website domains in
`regionalOperators` in `scripts/internal/gtfsjp/selection.go` so both directory
generators can flag future overlaps. A shared website can cover distinct routes.

* [Hiroshima Bus Association](https://www.bus-kyo.or.jp/gtfs-open-data)
  publishes CC0 feeds. Use the current schedule where separate future and
  current archives are available. Etajima provides trip updates only.
* [Okayama Bus-Vision](https://loc.bus-vision.jp/ryobi/view/opendata.html)
  provides data for [Ryobi](https://www.ryobi-holdings.jp/bus/),
  [Okaden Bus](https://www.okayama-kido.co.jp/bus/),
  [Hakko](https://megurin-okayama.com/) and the
  [Okaden tram](https://www.okayama-kido.co.jp/tramway/). The tram feeds
  are marked as a test service.
* [Toyohashi Bus-Vision](https://bus-viewer.jp/toyotetsu/view/opendataToyotetsu.html)
  covers [Toyotetsu Bus](https://www.toyotetsu.jp/),
  [Toyohashi Railroad](https://www.toyotetsu.com/) and
  [Toyohashi City](http://www.city.toyohashi.lg.jp/10273.htm).
  Link realtime feeds only to the Toyotetsu Bus schedule.
* [Wakayama Bus-Vision](https://loc.bus-vision.jp/wakayama/view/opendataWaka.html)
  covers [Wakayama Bus](https://www.wakayamabus.co.jp/) and
  [Wakayama Bus Naga](https://wakayamabusnaga.com/).
* [Toki Liner](https://loc.bus-vision.jp/toki-liner/view/opendataNiigata.html)
  covers the Niigata express services of [Niigata Kotsu](https://www.niigata-kotsu.co.jp/),
  [Echigo Kotsu](http://www.echigo-kotsu.co.jp/),
  [Kubiki Jidosha](https://www.marukei-g.com/publics/index/61/) and
  [IK Alliance](https://www.izumi-group.jp/expressbus_kennai/).

The Bus-Vision portals publish under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
Keep the source page in the provider record and preserve each operator's
website from `agency.txt` for attribution.

### Saga timetable mismatch

On 27 December 2026, [Saga](http://opendata.sagabus.info/) reported 20
realtime trip IDs from the inactive `1_特別ダイヤ２` timetable. All 20 matched
active Sunday trips by route, ordered stops, times and boarding rules. Across
the full special timetable, 12 of 650 trips had no such match. Keep Saga out
of the registry until the published service dates and realtime IDs agree.
Replacing the timetable prefix alone could link a vehicle to the wrong trip.

## Cyprus

The [Ministry of Transport, Communications and Works](https://www.data.gov.cy/en/dataset/1069)
publishes [Motion schedules and realtime data](https://www.motionbuscard.org.cy/opendata)
under CC BY 4.0. Each operator has its own schedule and fare IDs. Poll the
shared HTTP endpoint once for both trip updates and vehicle positions.
The tracker matches a trip against `cy-motion-*-gtfs-schedule` and uses the
matched operator's timetable to resolve stop IDs. When adding another operator,
check for trip ID collisions and verify its service dates against live samples.

Motion reports the civil departure date for overnight trips. For example,
Monday 00:25 can refer to Sunday 24:25. The tracker applies this adjustment
only for a unique Motion trip with the same departure clock and an active
previous service day.
