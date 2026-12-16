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

1. Build the new image using **Build and deploy** (`workflow_dispatch`)
   on a **non-main** ref and record its immutable `sha-<commit>` tag. Use
   staged, operator-controlled rollout for this conversion. Do **not**
   push/merge it to main first: its ordinary Helm jobs can run in
   parallel, and the importer chart restores its configured replica even
   if the Deployment was manually scaled to zero.
2. Stop all old writers and verify their pods/jobs are gone. Ensure no
   controller or pending deploy can bring them back. Leave the old JSON
   tracker, Redis, and cleaner up.
3. Drain **ready and total unacked to zero**, including stale/recoverable
   owners, and verify they stay zero. Use the tracker queue stats for
   `realtime-queue` and check Redis if there is any doubt about orphaned
   RMQ keys. The importer's ordinary backpressure is **not** a zero-depth
   check. Do not purge, delete the queue, or reinsert old rejected payloads.
4. Upgrade the `travigo-realtime` release to the new immutable image and
   wait for the vehicle tracker rollout. Confirm **all** JSON trackers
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
