# `realtime-queue` binary cutover

`realtime-queue` uses one wire format at a time. The new tracker accepts
**only MessagePack**, not JSON. Old trackers can't read MessagePack. A
mixed-version deployment can acknowledge mismatched records as malformed
and lose those updates. Draining is required for the upgrade **and** any
rollback.

## Scope

- The `travigo-data-importer` release's `realtime-all` Deployment runs
  `data-importer multi-realtime`. Its GTFS-RT vehicle/trip and alert writers,
  SIRI VM, SIRI SX, and SIRI Lite vehicle/timetable and alert writers all
  publish to this queue via the importer manager. Pause any manual
  `data-importer dataset --id …` or separately scheduled copies of those
  feeds too.
- The `travigo-realtime` release's `vehicle-tracker` Deployment is the
  only payload consumer. Keep its RMQ cleaner running for drain/recovery.
- Darwin and Network Rail TRUST/TD workers write via the realtime store,
  not this RMQ queue. TfL's fallback arrivals use the separate
  `tfl-bus-queue`; events, notifications and journey-performance streams
  retain their existing wire formats.

## Upgrade

1. Choose the guarded main workflow or a manual staged rollout. The main
   workflow only restores the importer after the realtime Helm job has
   verified the tracker rollout and no non-terminal tracker pod has an
   old image. **It does not stop existing writers or drain the queue.**
   Complete steps 2 and 3 before pushing to main. For manual staging,
   dispatch the build on a non-main ref and record the `sha-<commit>` tag.
2. Stop all old writers and verify their pods/jobs are gone. Ensure no
   controller or pending deploy can bring them back. Leave the old JSON
   tracker, Redis, and cleaner up.
3. Drain **ready and total unacked to zero**, including stale/recoverable
   owners, and verify they stay zero. Use the tracker queue stats for
   `realtime-queue` and check Redis if there is any doubt about orphaned
   RMQ keys. The importer's ordinary backpressure is **not** a zero-depth
   check. Do not purge, delete the queue, or reinsert old rejected payloads.
4. Push to main to run the guarded workflow, or manually upgrade the
   `travigo-realtime` release to the new image and wait for its rollout. Confirm **all** JSON trackers
   have stopped and the new tracker is healthy while writers are still
   paused. Recheck ready/unacked zero. Do not proceed with a remaining
   old tracker, stuck RMQ owner or pending automatic rollout.
5. Upgrade/resume `travigo-data-importer` and any paused writers on
   the **same binary wire version**. Check that new observations are
   handled, malformed-event counters don't grow, and ready/unacked
   depth behaves normally.

To roll back, pause MessagePack writers, drain with MessagePack trackers
and the existing cleaner until both counts stay zero, then roll back
trackers and wait for all of them before resuming JSON writers. If a
working same-format reader is unavailable, stop and recover it before
trying to drain; never use the other decoder to clear the backlog.
