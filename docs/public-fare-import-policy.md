# Public fare import policy

The active catalogue is for everyday rider prices. Apply restrictions before
creating products, offers and pricing rules; do not drop unrelated schedule data.

* **National Rail RSPS5045:** allowlisted Standard walk-up Anytime, Off-Peak and
  Super Off-Peak codes, with compatible class and ticket fields. Exclude private
  settlement, non-adult base flows, mandatory reservations, advance-purchase
  conditions and nominal prices of 10p or less. Keep supported public Railcards
  and their discount/minimum-fare records, not staff or unreviewed discount codes.
  Route, operator, time and eligibility checks still apply. A published price
  does not establish live retail availability.
* **GTFS Fares v2:** use feed-declared rider categories and explicit product
  labels to reject staff-only, private, promotional and advance-only products.
  Keep public concessions as separate rider variants and remove rules whose
  eligible product or leg group was removed. GTFS v1 lacks eligibility metadata
  and has no portable way to detect restricted products. Do not guess from price
  or opaque identifiers.
* **NeTEx:** use declared user profiles, booking access, purchase windows and
  promotion type, including known references. Never price only the public part
  of a mixed bundle as if the package price applied to it alone. Preserve public
  concessions and capping metadata already supported. This does not add a new
  cap evaluator. Unclassified fares cannot be screened for unencoded restrictions.

## Journey prices

Use the scheduled boarding time to check travel validity. New UK catalogues
store those dates in the offer's usage fields. Older catalogues stored them in
the sales fields. A computed price gives no assurance of retail availability.

The planner prices eligible single tickets only. A quoted ticket identifies
its offer, product and inclusive range of transit legs, numbered from one.
Walks are excluded. Through rail tickets require a shared catalogue, same-stop
changes and satisfied conditions across the covered legs. Separate purchases
are marked with `split`. Unresolved conditions, including unverified rail
routing and unsupported NeTEx time or group restrictions, exclude that offer.
Partial journeys can show computed component prices but have no overall price.

The response shows up to 12 eligible options and samples up to 12 exclusions.
The transfer evaluator retains the cheapest equivalent entitlement and stops
at 4,096 distinct states per boundary. Debug logs record catalogue load time,
rules loaded, quote time, outcomes and the sampled exclusion reasons.

## Rollout

Deploy the planner before switching the Web UI to the new eligibility field.
Reimport `gb-dft-bods-netex-fares` to rebuild nested conditions and indexed
stage numbers. Review the expected, successful, failed and withdrawn feed IDs
in the import report. A still-listed feed that previously succeeded and now
fails blocks publication. The previous version stays active and its travel
validity dates still apply. A feed absent from the complete published list can
be withdrawn. Check the Cambridge 7 for adult and child fares and verify that
restricted rail tickets stay off other operators' services.


Run a fare reimport for affected datasets after deployment. An unchanged source
may otherwise be skipped; use `travigo data-importer dataset --id <dataset> --force`
where appropriate. Use a current **full** National Rail baseline rather than
replaying an old or already-applied changes-only feed. The importer publishes
a new active catalogue version; don't manually delete the old version. Check
import counts and verify representative ordinary fares, public Railcard
eligibility, and the Cambridge to King's Cross regression before wider rollout.

The National Rail replay snapshot also drops unreviewed ticket and Railcard codes
by stable record key. It retains mutable source fields needed to apply future
deltas; those rows are not customer offers. If the code allowlists are expanded,
seed a fresh full baseline so previously omitted rows can be recovered.
