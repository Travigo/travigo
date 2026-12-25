# Accessibility data in Travigo

This note records what the supported transport feeds can say about accessibility, how those statements map into CTDF, and what the current UI can show. Accessibility data is a publisher report, not a guarantee that every part of a journey will be usable.

## What the supported formats provide

| Format | Accessibility content | Travigo handling |
| --- | --- | --- |
| GTFS Schedule | `stops.txt` wheelchair boarding; `trips.txt` wheelchair accessibility; `pathways.txt` describes station connections, including stairs, elevators, slopes, widths and signs. `0` means unspecified (or inherited for a child stop), `1` yes, `2` no. | Stop and journey profiles retain yes/no; station pathways are stored on the station with their endpoint refs and physical details. |
| GTFS Realtime | Alerts can have `effect=ACCESSIBILITY_ISSUE`, for example an elevator outage. | Imported alerts retain an `AccessibilityIssue` type so the UI can distinguish them from general updates. |
| NaPTAN | Version 2.5 `StopAccessibility` covers overall mobility access, wheelchair, step-free, lift-free and escalator-free access, service access defaults, assistance, vehicle boarding conditions, sensory information, notes and links. | The importer accepts 2.4 and 2.5. It maps 2.5 accessibility data to a stop profile; 2.4 does not define this profile. |
| NeTEx Schedule | Inline `AccessibilityAssessment` can describe overall mobility access and limitations such as wheelchair, step-free, lift-free, escalator-free, audible and visual signs. | Inline assessments on `StopPlace`, `Quay` and `ServiceJourney` are imported. Referenced assessments outside those XML elements are not resolved yet. |
| TransXChange | `VehicleType` can describe wheelchair accessibility, low floor, ramps, hoists, boarding conditions, wheelchair areas and booking, plus audio, visual and tactile passenger information. | Inline journey vehicle types, service-level defaults and referenced vehicle types populate the journey profile. BODS TransXChange schedule feeds currently import services and journeys, not standalone stop records, so stop-level TransXChange access is not published yet. |
| CIF | CIF supplies rail timetable data; accessibility is not a CIF timetable field. | The existing rail-class catalogue's `DisabledAccess` value is mapped to the train profile when present. It is a coarse yes/no value from the catalogue, not from CIF. |
| SIRI-VM | Realtime vehicle extensions can report wheelchair capacity and occupancy. | Existing realtime occupancy fields remain the source for live wheelchair-space occupancy; they do not describe fixed vehicle accessibility. |
| OSM stop amenities | `wheelchair` tags on nearby toilets and parking can say yes, no or limited. | The stop detail importer retains the typed wheelchair status alongside the existing boolean for compatibility. |

GTFS field meanings are documented in the [official GTFS Schedule Reference](https://gtfs.org/documentation/schedule/reference/). The DfT describes TransXChange as carrying stop and service accessibility, and the UK PTI profile details vehicle equipment and passenger information in [TransXChange](https://www.gov.uk/government/collections/transxchange) and its [accessibility profile](https://pti.org.uk/system/files/files/TransXChange_UK_PTI_Profile_v1.1.A.pdf). NaPTAN's [schema guide](https://naptan.dft.gov.uk/naptan/schema/2.5/doc/NaPTANSchemaGuide-2.5-v0.67.pdf) and the [NeTEx stop profile](https://netex-cen.eu/wp-content/uploads/2015/06/Stop-profile.pdf) describe the stop-level assessment model. Network Rail describes CIF as an extract of train schedules in its [Catalogue of Railway Code Systems](https://www.networkrail.co.uk/wp-content/uploads/2021/04/Catalogue-of-Railway-Code-Systems.pdf).

## CTDF model

`AccessibilityProfile` is attached to a stop, scheduled journey, or individual rail train. It records the characteristics available across the formats above. Each status is optional and uses `yes`, `no`, `partial`, `unknown` or `not_applicable`; an empty field means the source did not supply a statement. Numeric values and booking requirements use pointers so an explicit zero/false differs from missing data. Text notes and source links are kept as supplied.

GTFS station paths use a separate `AccessibilityPathway` edge list on the station CTDF stop. Each edge keeps source and destination stop refs, mode, direction, length, traversal time, stair count, slope, width and the source's forward and reverse sign text. The UI shows pathway types and supplied sign text, but does not claim that the graph contains an end-to-end accessible route or use it to filter planner results.

The existing `WheelchairBoarding`, `WheelchairAccessible`, `RailTrain.DisabledAccess`, and amenity `Accessible` fields stay available for older records and clients. New imports populate the typed profile alongside them. Unknown values are not presented as an affirmative or negative assessment.

## UI

Stop details show station/stop and platform access statuses, available boarding details, notes and links, plus a compact count of station pathway types. Journey details show vehicle access and information features, including wheelchair areas and booking requirements where supplied. Stop amenity cards distinguish accessible, limited, explicitly not accessible and unreported wheelchair status. Realtime accessibility alerts use their own alert label.

Planner results show wheelchair access reports for each vehicle and wheelchair and step-free reports for the stops. The optional filter hides returned options with an explicit barrier. Partial and missing reports remain visible with their own labels. Search still uses the regular timetable graph, so filtering all returned options does not rule out other accessible routes.

## Limits to be aware of

- Access profiles are descriptive. Planner routing does not yet evaluate stop access or test whether a station pathway graph connects an entrance to a specific platform without barriers.
- NeTEx access assessments referenced by ID are not looked up across frames or files.
- TransXChange stop-level accessibility is present in some profiles, but the current schedule importer does not emit independent stop records from those files. Vehicle-level accessibility is imported.
- A CIF journey cannot be marked wheelchair accessible from CIF alone. The current coarse status depends on a matching rail-class catalogue entry.
