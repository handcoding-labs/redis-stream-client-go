# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Fixed
- The consumer no longer stops receiving work when the master serving the LBS stream dies. With the default `RetryConfig` the LBS reader gave up after about 3s of connection errors and sent `StreamTerminated`, before the cluster had promoted the replica (`cluster-node-timeout` plus an election; 15s+ with the Redis default). Connection errors and failover replies (`CLUSTERDOWN`, `TRYAGAIN`, `MOVED`, `ASK`, `LOADING`, `READONLY`, `MASTERDOWN`) on the LBS read no longer count against `MaxRetries`: they are retried at least once a second until they have lasted the new `RetryConfig.FailoverTimeout` (default 60s; negative restores the old behaviour). This applies to every client type, so a Sentinel failover or a standalone restart is ridden out too. Other errors still count against `MaxRetries`.
- The LBS reader's error count was only reset by a read that returned messages, so on an idle stream errors from separate incidents added up towards `MaxRetries`. An empty read (block timeout) now resets it too.
- `Done` interrupts the consumer's blocking LBS read with `CLIENT UNBLOCK` instead of waiting for it, so it returns within milliseconds and leaves no read parked on the server. The read runs on a dedicated connection in its own goroutine, separate from the goroutine that takes locks and sends notifications. Each read blocks for at most the heartbeat interval.
- Messages the LBS reader receives just as the client stops are given back to the LBS stream as new messages (retry count unchanged), so a live consumer reads them at once. They used to stay in the stopped consumer's pending list with no lock, so no lock expiry announced them and only the reconciliation scan could recover them.
- Shutdown could panic with "send on closed channel": `Done` closed the notification broker before cancelling the goroutines that send to it, and the broker closed its multi-sender input channel. `Done` now cancels and waits for every sender before closing the output channel, and the broker no longer closes its input channel.
- `Done` no longer hangs while the LBS stream is idle. The LBS read used `Block: 0`, which go-redis does not interrupt on context cancellation.

### Added
- `RetryConfig.FailoverTimeout` (default 60s, `configs.DefaultFailoverTimeout`): how long the LBS reader keeps retrying while the node serving the LBS stream is unreachable or failing over.
- **Redis Cluster (OSS) support** ([#60](https://github.com/handcoding-labs/redis-stream-client-go/issues/60)).
  - `impl.WithClusterMode(impl.ClusterModeSingleShard | impl.ClusterModeOSS)`. In `ClusterModeOSS`
    the client enables keyspace notifications and subscribes on every master node
    ([#108](https://github.com/handcoding-labs/redis-stream-client-go/issues/108)).
  - `RedisStreamClient.ReinitTopology(ctx)` to re-initialize against the current topology and rebuild
    keyspace subscriptions after a failover or when a master is added or removed (see
    `docs/USAGE.md` for when to call it; resharding between existing masters does not need it). It only proceeds when the cluster is settled
    (every answering node reports `cluster_state:ok` and they all agree on slot ownership); otherwise
    it returns the new sentinel `errs.ErrClusterNotSettled` without changing anything
    ([#109](https://github.com/handcoding-labs/redis-stream-client-go/issues/109)).
- **Periodic reconciliation scan** that recovers pending LBS messages whose owning consumer is dead,
  configurable via `impl.WithRecoveryConfig(impl.RecoveryConfig{...})`
  ([#107](https://github.com/handcoding-labs/redis-stream-client-go/issues/107)). The scan timer is
  jittered to avoid synchronized scans across consumers
  ([#110](https://github.com/handcoding-labs/redis-stream-client-go/issues/110)).
- **`_retry_count` field and DLQ routing**: re-queued messages carry a retry count; once it exceeds
  `RecoveryConfig.MaxRetries` they are routed to `RecoveryConfig.DLQStream` (defaults to
  `<lbs>-dlq`). The DLQ is capped with an approximate `MAXLEN` trim via `RecoveryConfig.DLQMaxLen`
  (default 10000; `0` disables the cap) so it cannot grow unbounded
  ([#106](https://github.com/handcoding-labs/redis-stream-client-go/issues/106)).
- New metrics on `metrics.Recorder`: `RecordReconciliationScan`, `RecordReQueue`,
  `RecordDLQRouting`, `RecordMutexAliveSkip`, `RecordAckAddGap`, `RecordTopologyReinit`
  ([#113](https://github.com/handcoding-labs/redis-stream-client-go/issues/113)).
- Integration tests for the mutex-liveness check, XACK-first dedup, multi-shard recovery, DLQ
  routing, and (infra-gated) OSS cluster keyspace subscription
  ([#111](https://github.com/handcoding-labs/redis-stream-client-go/issues/111),
  [#112](https://github.com/handcoding-labs/redis-stream-client-go/issues/112),
  [#114](https://github.com/handcoding-labs/redis-stream-client-go/issues/114),
  [#115](https://github.com/handcoding-labs/redis-stream-client-go/issues/115)).

### Changed
- **Recovery now uses `XACK` + `XADD` instead of `XCLAIM`/`XAUTOCLAIM`.** This is cluster-safe and
  fixes a duplicate-processing bug where a slow-but-alive consumer could have its message reclaimed.
  Before re-queuing, the scan verifies the consumer's lock key no longer exists.
- `Claim(ctx, lbsInfo)` now re-queues the expired task (`XACK` + `XADD`) for normal redistribution
  rather than taking direct ownership via `XCLAIM`. The signature is unchanged; it returns
  `ErrAlreadyClaimed` when another consumer already recovered the message.
- Startup recovery is now the first pass of the reconciliation scan (the dedicated `XAUTOCLAIM`
  startup recovery was removed).

### Deprecated
- `metrics.Recorder.RecordClaimAttempt` is no longer emitted (kept for interface compatibility); use
  `RecordReQueue` instead.
- `impl.WithLBSIdleTime` and `impl.WithLBSRecoveryCount` no longer affect recovery (which is now
  governed by `RecoveryConfig`); they remain for API compatibility and will be removed in a future
  release.

### Breaking changes
- `metrics.Recorder` gained new methods; custom implementations must implement them. See
  `docs/MIGRATION.md`.
- `types.RedisStreamClient` gained `ReinitTopology(ctx) error`.
- Recovery requires **Redis 6.2+** (the scan uses `XPENDING ... IDLE`).
- `Init` requires the Redis user to be allowed `CLIENT UNBLOCK` (in `@admin`, like the `CONFIG SET` the client already needs) and returns the new sentinel `errs.ErrClientUnblockNotPermitted` otherwise. It also returns `errs.ErrUnsupportedClientType` for a Redis client other than `*redis.Client` or `*redis.ClusterClient`, such as `*redis.Ring`.
- `NotificationBroker` moved from `notifs` to an internal package, so the broker that owns the output channel can no longer be created or closed outside the client ([#123](https://github.com/handcoding-labs/redis-stream-client-go/issues/123)). `notifs.NewNotificationBroker`, `notifs.ErrContextDone` and `notifs.ErrAlreadyClosed` are removed. The notification types (`RecoverableRedisNotification`, `LBSInfo`, `LBSInputMessage`) stay in `notifs`.

See [`docs/MIGRATION.md`](docs/MIGRATION.md) for upgrade steps.
