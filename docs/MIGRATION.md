# Migration Guide

This guide lists the changes needed when upgrading. Release notes for every version are on the
[GitHub releases page](https://github.com/handcoding-labs/redis-stream-client-go/releases).

- [Upgrading from v0.5.0](#upgrading-from-v050)
- [Upgrading from v0.4.x to v0.5.0](#upgrading-from-v04x-to-v050): Redis Cluster support

---

# Upgrading from v0.5.0

These changes are not yet in a release.

## 1. The Redis client must be a `*redis.Client` or a `*redis.ClusterClient`

The consumer reads the LBS stream on a connection pinned to the node that serves it, so that `Done`
can interrupt the read with `CLIENT UNBLOCK`. `Init` now returns `errs.ErrUnsupportedClientType` for
any other client type, such as `*redis.Ring`. Sentinel clients (`redis.NewFailoverClient` and
`redis.NewFailoverClusterClient`) return these types and are supported.

`*redis.Ring` never fully worked: it subscribes to keyspace notifications on one shard and applies
`CONFIG SET` on one shard, so lock expiries on the other shards were only recovered by the
reconciliation scan. Use a `*redis.ClusterClient` instead.

The pinned connection comes from the client's connection pool and is kept until the client stops, so
`Init` also returns `errs.ErrPoolTooSmall` when `PoolSize` (per node for a cluster client) is below 2.
Only a pool set to 1 on purpose is affected; go-redis's default is 10 per CPU (5 per CPU per node for
a cluster client).

## 2. Allow the Redis user `CLIENT ID` and `CLIENT UNBLOCK`

The consumer reads the LBS stream on a dedicated connection, identified with `CLIENT ID`, and `Done`
interrupts that read with `CLIENT UNBLOCK`. v0.5.0 needed neither. `Init` now checks both on the node
that serves the LBS stream, before it changes any server config, and returns
`errs.ErrClientCommandNotPermitted` if either is denied.

The ACL categories differ from the `CONFIG GET` and `CONFIG SET` the client already needs for keyspace
notifications (`@admin`): `CLIENT UNBLOCK` is in `@admin` and `@connection`, but `CLIENT ID` is only in
`@connection`. A user granted `+@all`, or `@admin` and `@connection`, needs no change. Otherwise add:

```
ACL SETUSER <user> +client|id +client|unblock
```

## 3. There is no need to close the Redis client after `Done`

v0.5.0's documentation advised closing the Redis client after `Done`, so that the stopped consumer's
blocking read could not be handed a new message. `Done` now interrupts that read and waits for it,
and gives back messages it read while stopping, so this is no longer needed. `Done` still does not
close the Redis client that was passed in; the client is owned by the consumer of the library.

## 4. Connection and failover errors on the LBS read have their own timeout

Connection errors and the replies a node sends during a failover (`CLUSTERDOWN`, `TRYAGAIN`, `MOVED`,
`ASK`, `LOADING`, `READONLY`, `MASTERDOWN`) no longer count against `RetryConfig.MaxRetries`. The
reader retries them until they have lasted the new `RetryConfig.FailoverTimeout` (default 60s), so a
consumer rides out a failover after a master dies. Two consequences:

- A Redis that stays down now leads to `StreamTerminated` after about 60s instead of about 3s.
- Set `FailoverTimeout` above the time your deployment takes to promote a replica (for a Redis
  Cluster, roughly `cluster-node-timeout` plus a few seconds), or to a negative value to count these
  errors against `MaxRetries` as before.

## 5. `NotificationBroker` moved to an internal package

The broker that owns the output channel can no longer be created or closed outside the client
([#123](https://github.com/handcoding-labs/redis-stream-client-go/issues/123)).
`notifs.NewNotificationBroker`, `notifs.ErrContextDone` and `notifs.ErrAlreadyClosed` are removed.
Read notifications from the channel `Init` returns. The notification types
(`RecoverableRedisNotification`, `LBSInfo`, `LBSInputMessage`) stay in `notifs`.

---

# Upgrading from v0.4.x to v0.5.0

v0.5.0 replaces the `XCLAIM`/`XAUTOCLAIM` recovery mechanism with a cluster-safe `XACK` + `XADD`
reconciliation scan, adds OSS Redis Cluster support (#60), and introduces a `_retry_count` field with
dead-letter-queue (DLQ) routing.

## 1. Minimum Redis version

The reconciliation scan uses `XPENDING ... IDLE`, which requires **Redis 6.2 or newer**. Upgrade
your Redis deployment before upgrading the library.

## 2. `metrics.Recorder` has new methods (breaking for custom recorders)

If you implement `metrics.Recorder` yourself, add the following methods (no-op bodies are fine to
start):

```go
func (r *MyRecorder) RecordReconciliationScan(requeued, skippedAlive, dlqRouted int, d time.Duration) {}
func (r *MyRecorder) RecordReQueue(streamName string, success bool) {}
func (r *MyRecorder) RecordDLQRouting(streamName string) {}
func (r *MyRecorder) RecordMutexAliveSkip(streamName string) {}
func (r *MyRecorder) RecordAckAddGap(streamName string) {}
func (r *MyRecorder) RecordTopologyReinit(success bool) {}
```

`RecordClaimAttempt` is no longer emitted (kept on the interface for compatibility). Replace any
dashboards/alerts based on it with `RecordReQueue`. See `docs/METRICS.md` for the full list.

## 3. `Claim` semantics changed (signature unchanged)

`Claim(ctx, lbsInfo)` previously took direct ownership of an expired stream via `XCLAIM`. It now
acknowledges the dead consumer's pending message and re-adds it as a new message for normal
redistribution. Practical implications:

- You can keep calling `Claim` in response to a `StreamExpired` notification — no code change
  required. The consumer that ultimately picks up the re-queued work receives a `StreamAdded`
  notification (it may or may not be the one that called `Claim`).
- `Claim` returns `errs.ErrAlreadyClaimed` when another consumer already recovered the message
  (XACK-first dedup), which you can safely ignore.
- If you previously assumed the calling consumer immediately owned the stream after `Claim`
  returned, rely on the `StreamAdded` notification instead.

You may also rely solely on the periodic reconciliation scan and stop handling `StreamExpired` /
calling `Claim` altogether — recovery still happens. This is required in multi-shard clusters, where
keyspace notifications are not broadcast across shards.

## 4. New recovery configuration (optional)

Defaults preserve sensible behavior; tune via `impl.WithRecoveryConfig`:

```go
impl.WithRecoveryConfig(impl.RecoveryConfig{
    ReconciliationInterval: 60 * time.Second, // base scan period (jitter added)
    MinIdleTime:            30 * time.Second, // min idle before a pending msg is recoverable
    BatchSize:              50,               // max pending msgs inspected per scan
    MaxRetries:             3,                // re-queues before DLQ routing
    DLQStream:              "my-service-dlq", // empty => defaults to "<service>-input-dlq"
    DLQMaxLen:              10000,            // approx MAXLEN cap on the DLQ; 0 => unbounded
})
```

`impl.WithLBSIdleTime` and `impl.WithLBSRecoveryCount` no longer affect recovery and are deprecated.

## 5. Enabling OSS Redis Cluster mode

```go
clusterClient := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{...}})

client, err := impl.NewRedisStreamClient(
    clusterClient, "my-service",
    impl.WithClusterMode(impl.ClusterModeOSS),
)
```

Requirements and notes:

- The underlying client **must** be a `*redis.ClusterClient`; otherwise `Init` returns
  `errs.ErrClusterClientRequired`.
- The client enables keyspace notifications and subscribes on every master node.
- When the set of masters changes (a failover, or a master added or removed), call
  `client.ReinitTopology(ctx)` to re-initialize against the new topology and rebuild keyspace
  subscriptions. Resharding between masters that are already subscribed does not need it; see
  [USAGE.md](USAGE.md#cluster-topology-changes-clustermodeoss). It returns `errs.ErrClusterNotSettled` (without changing
  anything) while the nodes still disagree about the topology; call it again later.
- The default `ClusterModeSingleShard` is unchanged and remains correct for single-node,
  primary/replica, and Sentinel deployments.

## 6. `RedisStreamClient` interface gained `ReinitTopology`

If you implement the `types.RedisStreamClient` interface yourself (e.g. for mocks), add:

```go
func (m *MyClient) ReinitTopology(ctx context.Context) error { return nil }
```

## 7. Message format note

Re-queued messages carry an extra `_retry_count` stream field (and DLQ entries additionally carry
`_dlq_reason`). Your existing `lbs-input` payload is preserved unchanged. If you inspect raw LBS
entries directly, be aware of these additional fields.
