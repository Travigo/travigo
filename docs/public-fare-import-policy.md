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

## Rollout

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
