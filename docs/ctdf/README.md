# Common Transport Data Format

The Common Transport Data Format (CTDF) is a standardised transport data format that is used in Travigo and is used to model everything related to public transport.

The Travigo data-importer is used to convert other formats into CTDF, which the main Travigo application & API then uses - this simplifies the application as all servcies only need to know how to parse CTDF and not the many other formats that transport data comes in

See [Timetable clocks and service dates](service-time.md) for provider rules, API fields and storage compatibility across midnight and timezone changes.
