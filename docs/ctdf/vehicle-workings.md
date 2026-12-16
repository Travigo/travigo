# Dated realtime vehicle workings

Vehicle workings describe a vehicle's previous or next service, not a
passenger connection. Static timetable workings are resolved separately from
live assertions. In the journey detail response, a live working is returned
on `RealtimeJourney`; it must not overwrite the underlying timetable fields.

## Feed writer contract

A feed adapter resolves its own IDs to `WorkingRun{Ref, Date}`, where `Ref`
is a canonical CTDF journey identifier and `Date` is that service's local
operating date in YYYY-MM-DD, not the time or date of the update. The two
services can have different operating dates. The adapter submits a
`realtimestore.WorkingFact` to `SaveWorkingFact` with:

- a stable provider namespace and source assertion ID (unchanged when that
  assertion is withdrawn, replayed or remapped);
- the previous (`From`) and next (`To`) dated journeys and the association
  location when known;
- provider event time, validity (capped at 72 hours), and a withdrawal flag
  if the association itself was cancelled or deleted;
- optional monotonic source/target identity revision times, so a corrected
  mapping or a join completed later can replace a partially projected fact.

A writer that has authenticated one endpoint but not the other can publish
an active partial fact. It blocks a speculative next or previous live link
for the known endpoint only. It never blocks that endpoint's timetable
fallback. A withdrawal can reuse a previously proven pairing for the same
provider assertion if a source mapping expired. Without such proof, it does
not remove unrelated timetable links. Do not treat cancellation of a journey as
withdrawal of its association.

Writes update both indexes atomically, ignore older source events and exact
duplicates, and let a withdrawal win an equal-time replay. The store
isolates each provider's facts and doesn't rank arbitrary provider names.
When active and withdrawn facts disagree for the same dated pairing/location,
it abstains for that direction and leaves the timetable intact. Several active
counterparts likewise do not produce a single chosen link. Matching duplicate
assertions coalesce.

## Darwin adapter

Darwin Push Port v19 publishes `NP` associations independently of schedules
(see [RDG P75301004 §3.3.2](https://www.rspaccreditation.org/downloadPublic.php?did=DPxIHFK7OCm0oWzxjECeI50XqboZ61UsitkKG0c8721erZQ6nN#page=16)).
The Darwin adapter retains those ordered edges by RID and projects them into
the generic store once the endpoints are known. RID text is not a date.
Reconciled schedule/status records provide the actual UID, SSD and CTDF
variant; a compact identity survives expiry of the train's live predictions.

A new or corrected identity reprojects known edges. Repeated train predictions
for an already mapped service do not join its pending edges again. A feed
association can also resolve an already tracked endpoint using its stored
mapping. Nothing Darwin-specific is needed in the API or WebUI. The API reads
the generic index for the requested dated journey, validates referenced
published journeys, and can include compact route/time/status summaries.

Deployment requires the updated feed worker, API and WebUI. Already discarded
raw association events cannot be reconstructed from older predictions. The
live index fills as the updated worker receives association events; timetable
fallback remains available while it fills.
