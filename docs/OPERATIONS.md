# Operations Guide

## Memory Implications

### Buffered Channels

| Channel | Default Size | Memory per Item | Purpose |
|---------|--------------|-----------------|---------|
| Output channel | 500 | ~200 bytes | Notifications to consumer |
| Broker input | 500 | ~200 bytes | Internal broker queue |
| Keyspace channel | 500 | ~100 bytes | Redis pub/sub messages |

**Base memory per client:** ~300KB for channels alone

### Per-Stream Memory

Each active stream consumes:
- **Goroutine stack:** ~2KB (grows as needed)
- **Mutex state:** ~200 bytes (redsync mutex)
- **StreamLocksInfo:** ~150 bytes (LBSInfo + metadata)

**Formula:** `Total = Base(250KB) + Streams × 2.5KB`

| Active Streams | Approximate Memory |
|----------------|-------------------|
| 10 | ~275 KB |
| 100 | ~500 KB |
| 1,000 | ~2.75 MB |
| 10,000 | ~25 MB |

### Redis Memory

| Key Type | Count | Memory |
|----------|-------|--------|
| Mutex keys | 1 per active stream | ~100 bytes each |
| LBS stream | 1 per service | Grows until acknowledged |
| Consumer group | 1 per service | Small, fixed |

## Operational Limits

### Recommended Limits

| Metric | Recommended | Hard Limit | Notes |
|--------|-------------|------------|-------|
| Concurrent streams per client | < 1,000 | ~10,000 | Beyond 1K, monitor Redis load |
| Clients per LBS | < 50 | ~100 | Consumer group overhead |
| Total concurrent streams (cluster) | < 10,000 | ~50,000 | Depends on Redis capacity |
| Stream hold time | < 30 min | Hours OK | Longer = more memory |
| hbInterval | 10-60s | > 5s | Lower = more Redis ops |

### What Breaks First

**At 1,000+ streams per client:**
- Redis EXPIRE commands scale linearly (one per stream per `hbInterval/2`)
- 1,000 streams × 10s interval = 200 EXPIRE/sec per client
- Usually fine, but monitor if Redis is shared

**At 5,000+ streams per client:**
- Timer scheduling overhead noticeable
- ~10MB memory for goroutine stacks
- Redis command rate: 1,000+ ops/sec just for lock extension
- Consider if this is the right architecture

**At 10,000+ streams per client:**
- Current per-stream goroutine model becomes inefficient
- ~20MB+ memory, 2,000+ Redis ops/sec
- Batch lock extension would be needed (not currently implemented)

### Scaling Patterns

**Horizontal scaling (recommended):**
```
10 pods × 100 streams/pod = 1,000 total streams ✓
20 pods × 100 streams/pod = 2,000 total streams ✓
```

**Vertical scaling (less ideal):**
```
1 pod × 1,000 streams = approaching limit ⚠️
1 pod × 5,000 streams = monitor closely ✗
```

### Pod Failure Impact

When a pod fails, its streams expire after `hbInterval` and redistribute:

| Cluster Size | Pods Failed | Streams Redistributed | New Load/Pod |
|--------------|-------------|----------------------|--------------|
| 10 pods × 100 | 1 | 100 | ~111 |
| 10 pods × 100 | 2 | 200 | ~125 |
| 10 pods × 100 | 5 | 500 | ~200 |

**Design for 2× normal load** to handle failure scenarios.

### When to Consider Alternatives

This library is optimized for:
- Hundreds to low thousands of concurrent streams per client
- Stream hold times of seconds to minutes
- Distributed processing across multiple pods

Consider alternatives if you need:
- 10,000+ concurrent streams per client → batch lock extension (not implemented)
- Sub-second stream handoff → different coordination mechanism
- Millions of streams → dedicated job queue (SQS, Kafka)

## Backpressure & Slow Consumers

### What Happens

1. **Output channel fills up** (default: 500 notifications)
2. **Broker blocks** waiting for space
3. **Upstream backs up** - LBS reader, keyspace listener, key extenders block
4. **Redis consumer lag increases** - messages accumulate in PEL

### Symptoms

- Growing `XPENDING` count in Redis
- Increased Redis memory usage
- Delayed notifications
- Streams getting reclaimed by other consumers

### Mitigation

```go
// 1. Process notifications concurrently
for notification := range outputChan {
    go handleNotification(notification)
}

// 2. Use worker pool for controlled concurrency
workerPool := make(chan struct{}, 10)
for notification := range outputChan {
    workerPool <- struct{}{}
    go func(n notifs.RecoverableRedisNotification) {
        defer func() { <-workerPool }()
        handleNotification(n)
    }(notification)
}

// 3. Call DoneStream() promptly
client.DoneStream(ctx, streamName)
```

## Monitoring

### Redis Commands

```bash
# Check pending messages per consumer
redis-cli XPENDING my-service-input my-service-group

# Check consumer lag
redis-cli XINFO CONSUMERS my-service-input my-service-group

# Check LBS stream length
redis-cli XLEN my-service-input

# Check memory usage
redis-cli INFO memory

# Check keyspace notifications enabled
redis-cli CONFIG GET notify-keyspace-events

# Inspect the dead-letter stream (if RecoveryConfig.DLQStream is set)
redis-cli XLEN my-service-dlq
redis-cli XRANGE my-service-dlq - + COUNT 10
```

**Recovery scan load:** each consumer issues one `XPENDING` per `ReconciliationInterval` (plus jitter)
and an `EXISTS`/`XACK`/`XADD` per recoverable message. Increase `ReconciliationInterval` or lower
`BatchSize` if scan load is significant on a shared Redis. Track recovery via the
`RecordReconciliationScan` / `RecordReQueue` / `RecordDLQRouting` / `RecordMutexAliveSkip` metrics
(see [METRICS.md](METRICS.md)).

**ClusterModeOSS:** keyspace notifications and `XPENDING` scans run against every master. Set
`notify-keyspace-events KEx` in `redis.conf` on every node (and create the client with
`impl.WithForceConfigOverride()`), and call `ReinitTopology(ctx)` whenever the set of masters changes
(failover, a master added or removed, a master restarted without the config). It is not needed for
replica changes, an old master rejoining as a replica, or resharding between existing masters. It
returns `errs.ErrClusterNotSettled` until the nodes agree on the topology; retry it then. See
[Cluster Topology Changes](USAGE.md#cluster-topology-changes-clustermodeoss).

### Alert Thresholds

| Metric | Warning | Critical |
|--------|---------|----------|
| XPENDING count | > 2× baseline | > 10× baseline |
| Consumer lag | > 30s | > 5min |
| Goroutines per pod | > 1,500 | > 5,000 |
| Stream hold time | > 30min | > 2hr |

### Application Metrics to Export

```go
// Goroutine count
runtime.NumGoroutine()

// Active stream count (implement in your code)
activeStreams.Load()

// Processing latency histogram
processingDuration.Observe(elapsed.Seconds())
```

## Troubleshooting

### "POD_NAME or POD_IP not set"

Set one of the required environment variables:

```bash
export POD_NAME=my-consumer-$(date +%s)
# OR
export POD_IP=$(hostname -I | awk '{print $1}')
```

### No Notifications Received

**Check keyspace notifications:**
```bash
redis-cli CONFIG GET notify-keyspace-events
# Should include "K" and "x" (Redis reports KEx as xKE)
```

**Check LBS stream exists:**
```bash
redis-cli XINFO STREAM my-service-input
```

**Check consumer group:**
```bash
redis-cli XINFO GROUPS my-service-input
```

### "Failed to claim expired stream" Errors

**Expected behavior.** `Claim` re-queues the expired stream (`XACK` + `XADD`); when multiple
consumers (and the periodic reconciliation scan) race to recover the same stream, only one wins and
the rest get `errs.ErrAlreadyClaimed`. Do not process the stream after `Claim` — wait for the
`StreamAdded` that follows when the re-queued stream is picked up.

Handle gracefully:
```go
if err := client.Claim(ctx, notification.Payload); err != nil {
    log.Debug("Another consumer (or the scan) recovered it first")
}
```

### High Memory Usage

**Check streams not being acknowledged:**
```bash
redis-cli XPENDING my-service-input my-service-group
```

**Ensure `DoneStream()` called:**
```go
defer client.DoneStream(ctx, streamName)
```

**Check stream length (trim if needed):**
```bash
redis-cli XLEN my-service-input
redis-cli XTRIM my-service-input MAXLEN ~ 10000
```

### Consumer Appears Stuck

**Possible causes:**
1. Network issues to Redis
2. Processing taking longer than idle time
3. Deadlock in processing logic

**Solutions:**
- Implement timeouts in processing
- Use context cancellation
- Increase `RecoveryConfig.MinIdleTime` if processing legitimately runs long (the lock-liveness
  check already protects slow-but-alive consumers, but a larger `MinIdleTime` avoids unnecessary scan
  work for long-running streams)

### A Stream Starts Late After a Consumer Shuts Down

**Symptom:** a message added to the LBS stream around the time a consumer stopped (deploy,
scale-down) is picked up 30-90 seconds later than usual, and its `_retry_count` is one higher than
expected. The reconciliation scan logs a re-queue for it.

**Cause:** the message was read by the consumer just before it stopped, and could not be handed
back. When the client stops, `Done()` interrupts the blocking `XREADGROUP` with `CLIENT UNBLOCK`,
and any messages that read had just returned are given back to the LBS stream as new messages for a
live consumer. If the process dies in that window (SIGKILL, OOM, eviction), or Redis cannot be
reached while they are given back, the messages stay in that consumer's pending list until the scan
re-queues them (`MinIdleTime` plus up to one `ReconciliationInterval`). There is no duplicate
processing.

One case is not recovered: giving a message back takes three commands (`XACK`, then `XADD`, then
`XDEL`). If the `XACK` succeeds and the `XADD` fails, or the process dies between them, the message is
no longer pending and was not re-added, so the scan cannot find it and it is lost. The client logs
"XADD failed after XACK" and records `RecordAckAddGap` (not when the process is killed). `reQueue` has
the same gap; making both atomic is tracked in #159.

**Solutions:**
- Nothing is needed for an occasional occurrence.
- Lowering `RecoveryConfig.MinIdleTime` shortens the delay, at the cost of more scan work and less
  tolerance for slow-but-alive consumers.
- Frequent occurrences consume `MaxRetries`; watch the DLQ if consumers are often killed.

### Output Channel Closed Unexpectedly

Check `StreamTerminated` notification for reason:

```go
case notifs.StreamTerminated:
    log.Error("Channel closed", "reason", notification.AdditionalInfo["info"])
```

Common causes:
- Context cancellation
- Redis connection error: the node serving the LBS stream stayed unreachable for longer than
  `RetryConfig.FailoverTimeout` (default 60s), or another read error repeated more than
  `RetryConfig.MaxRetries` times. If this happens during failovers, raise `FailoverTimeout` above the
  time your cluster takes to promote a replica (about `cluster-node-timeout` plus a few seconds).
- Explicit `Done()` call

## Memory Management Best Practices

```go
// 1. Always call DoneStream()
defer client.DoneStream(ctx, streamName)

// 2. Implement circuit breaker
const maxStreams = 1000
if activeCount > maxStreams {
    log.Warn("Too many streams, rejecting")
    return
}

// 3. Tune channel sizes if memory constrained
client, _ := impl.NewRedisStreamClient(
    redisClient,
    "my-service",
    impl.WithKspChanSize(50),
)

// 4. Monitor and alert on stream count
go func() {
    for range time.Tick(time.Minute) {
        if activeStreams.Load() > 800 {
            alerting.Warn("Approaching stream limit")
        }
    }
}()
```

## Error Handling in Operations

### Sentinel Errors

Sentinel errors are predefined constants that represent specific error conditions. They allow for quick checks and consistent handling across the codebase.

### Wrapped Errors

Wrapped errors provide additional context to errors, making debugging easier. Use `errors.Unwrap` to retrieve the original error.

### Operational Example

```go
if errors.Is(err, rediserr.ErrStreamNotFound) {
    log.Warn("Stream not found during operation", "stream", streamName)
} else {
    log.Error("Operation failed", "error", err)
}
```
