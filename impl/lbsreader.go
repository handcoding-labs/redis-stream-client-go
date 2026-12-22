package impl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/handcoding-labs/redis-stream-client-go/configs"
	"github.com/handcoding-labs/redis-stream-client-go/metrics"
	"github.com/handcoding-labs/redis-stream-client-go/types/errs"
)

// The LBS stream is read by two goroutines joined by an lbsPipe. The lbsReader only runs the blocking
// XREADGROUP and hands each result over; the lbsProcessor acquires locks and is the only one that
// sends notifications. Splitting them lets Done interrupt the read instead of waiting for it.
//
// go-redis does not interrupt a blocking read when its context is canceled, and Go cannot kill a
// goroutine, so the reader is interrupted through the resource it is blocked on: it reads on a
// dedicated connection, and when the context is canceled CLIENT UNBLOCK is sent for that connection
// from the shared pool. The read returns at once as if its block had timed out. A reader that were
// simply abandoned would stay parked in XREADGROUP and be handed the next LBS message, which nothing
// would process until the reconciliation scan recovered it.

// handBackTimeout bounds how long a stopping reader spends giving back messages it read but will
// not process. Done waits for the reader, so this also bounds how much longer Done can take.
const handBackTimeout = 5 * time.Second

// lbsReader reads the LBS stream on a dedicated connection to the node that serves it, and hands
// what it reads to the processor through an lbsPipe.
type lbsReader struct {
	client   redis.UniversalClient
	stream   string
	group    string
	consumer string
	// block is how long each XREADGROUP blocks: the heartbeat interval, which also bounds how long
	// Done waits if CLIENT UNBLOCK fails.
	block   time.Duration
	retry   *retryHandler
	logger  *slog.Logger
	metrics metrics.Recorder
}

func (r *RecoverableRedisStreamClient) newLBSReader() *lbsReader {
	return &lbsReader{
		client:   r.redisClient,
		stream:   r.lbsName(),
		group:    r.lbsGroupName(),
		consumer: r.consumerID,
		block:    r.hbInterval,
		retry:    newRetryHandler(r.maxRetries, r.initialRetryDelay, r.maxRetryDelay, r.failoverTimeout, r.logger),
		logger:   r.logger,
		metrics:  r.metricsRecorder,
	}
}

// lbsConn is the dedicated connection the reader issues XREADGROUP on.
type lbsConn struct {
	conn *redis.Conn
	// stop deregisters the CLIENT UNBLOCK hook.
	stop func() bool
	// unblocked is closed when the CLIENT UNBLOCK hook has finished running.
	unblocked chan struct{}
}

// close closes the connection. If the CLIENT UNBLOCK hook has already started, it first waits for
// it, so that Done does not return while the hook is still using the caller's Redis client.
func (c *lbsConn) close() {
	if !c.stop() {
		<-c.unblocked
	}
	_ = c.conn.Close()
}

// checkClientType verifies at Init that the Redis client can pin the LBS read to the node that
// serves the LBS stream, which shutdown needs to interrupt the read with CLIENT UNBLOCK, and that its
// connection pool has room for that pinned connection and at least one more.
func (lr *lbsReader) checkClientType() error {
	var poolSize int
	switch c := lr.client.(type) {
	case *redis.Client:
		poolSize = c.Options().PoolSize
	case *redis.ClusterClient:
		poolSize = c.Options().PoolSize // per node
	default:
		return errs.ErrUnsupportedClientType
	}

	// the reader holds one pooled connection for as long as it runs (see openConn), so the pool needs
	// at least one more for everything else
	if poolSize < minPoolSize {
		return fmt.Errorf("%w (PoolSize is %d)", errs.ErrPoolTooSmall, poolSize)
	}
	return nil
}

// minPoolSize is the smallest connection pool Init accepts: one connection for the LBS reader and at
// least one for everything else.
const minPoolSize = 2

// checkClientCommands verifies at Init, on the node that serves the LBS stream, that the Redis user
// may run CLIENT ID and CLIENT UNBLOCK. The reader needs CLIENT ID to open its connection at all, and
// CLIENT UNBLOCK to interrupt it on shutdown. They are prerequisites like the keyspace-notification
// config, so Init fails rather than the reader failing after Init has returned. The keyspace check
// does not cover them: CONFIG SET is in @admin, CLIENT ID only in @connection.
func (lr *lbsReader) checkClientCommands(ctx context.Context) error {
	node, err := lr.nodeClient(ctx)
	if err != nil {
		return errs.NewRedisError(errs.OpCheckClientCommands, err)
	}

	conn := node.Conn()
	defer func() { _ = conn.Close() }()

	id, err := conn.ClientID(ctx).Result()
	if err == nil {
		// CLIENT UNBLOCK on a connection that is not blocked does nothing and returns 0
		err = conn.ClientUnblock(ctx, id).Err()
	}
	if err == nil {
		return nil
	}

	// a reply from the server (NOPERM, or an unknown command where it is renamed or disabled) means
	// the command cannot be used; anything else is a connection problem
	var redisErr redis.Error
	if errors.As(err, &redisErr) {
		return fmt.Errorf("%w: %w", errs.ErrClientCommandNotPermitted, err)
	}
	return errs.NewRedisError(errs.OpCheckClientCommands, err)
}

// nodeClient returns a client for the node that serves the LBS stream. Init rejects client types
// that cannot pin one (see checkClientType), so the default case is not reached after Init.
func (lr *lbsReader) nodeClient(ctx context.Context) (*redis.Client, error) {
	switch c := lr.client.(type) {
	case *redis.Client:
		return c, nil
	case *redis.ClusterClient:
		return c.MasterForKey(ctx, lr.stream)
	default:
		return nil, errs.ErrUnsupportedClientType
	}
}

// openConn opens a dedicated connection to the node serving the LBS stream and arranges for CLIENT
// UNBLOCK to be sent for it when ctx is canceled.
func (lr *lbsReader) openConn(ctx context.Context) (_ *lbsConn, err error) {
	node, err := lr.nodeClient(ctx)
	if err != nil {
		return nil, err
	}

	conn := node.Conn()
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()

	id, err := conn.ClientID(ctx).Result()
	if err != nil {
		return nil, err
	}

	// One attempt is enough. If it lands just before the reader's XREADGROUP reaches the server, it
	// finds nothing to unblock, and the read then ends when its block runs out.
	unblocked := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(unblocked)
		if err := node.ClientUnblock(context.Background(), id).Err(); err != nil {
			lr.logger.Warn("CLIENT UNBLOCK for the LBS reader failed; its read ends within the heartbeat interval",
				"error", err)
		}
	})

	return &lbsConn{conn: conn, stop: stop, unblocked: unblocked}, nil
}

// run reads the LBS stream until ctx is done or the retry handler gives up, handing every result to
// the processor through pipe. It closes the pipe's reads when it exits.
func (lr *lbsReader) run(ctx context.Context, pipe *lbsPipe) {
	// only the reader closes reads, so the processor can tell that it has exited
	defer close(pipe.reads)

	var conn *lbsConn
	defer func() {
		if conn != nil {
			conn.close()
		}
	}()

	for {
		if ctx.Err() != nil {
			return
		}

		res, err := lr.readOnce(ctx, &conn)

		// redis.Nil means the block timed out or was interrupted by CLIENT UNBLOCK.
		idle := errors.Is(err, redis.Nil)

		if err != nil && !idle {
			if ctx.Err() != nil {
				return
			}
			// Drop the connection: after a failover or a slot move the LBS stream may now live on
			// another node, so the next attempt pins a fresh one.
			if conn != nil {
				conn.close()
				conn = nil
			}
			lr.refreshTopology(ctx)

			delay, giveUp := lr.retry.failed(err)
			if giveUp {
				pipe.handoff(ctx, lbsRead{err: err})
				return
			}
			if !sleepUnlessDone(ctx, delay) {
				return
			}
			continue
		}

		lr.retry.succeeded()

		if idle {
			continue
		}

		if !lr.deliver(ctx, res, pipe) {
			return
		}
	}
}

// readOnce opens the dedicated connection if there is none, then runs one blocking XREADGROUP on it.
func (lr *lbsReader) readOnce(ctx context.Context, conn **lbsConn) ([]redis.XStream, error) {
	if *conn == nil {
		c, err := lr.openConn(ctx)
		if err != nil {
			return nil, err
		}
		*conn = c
	}

	return (*conn).conn.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    lr.group,
		Consumer: lr.consumer,
		Streams:  []string{lr.stream, configs.PendingMsgID},
		Block:    lr.block,
	}).Result()
}

// refreshTopology asks a cluster client to reload the cluster's topology. A dedicated connection
// bypasses the cluster client's own MOVED handling; the reload runs in the background and finishes
// well within the retry delay.
func (lr *lbsReader) refreshTopology(ctx context.Context) {
	if cluster, ok := lr.client.(*redis.ClusterClient); ok {
		cluster.ReloadState(ctx)
	}
}

// deliver hands one non-empty batch to the processor and waits until the processor has finished with
// it. It reports false when the client is stopping.
//
// The read can return messages even though the client is stopping: they arrived just as CLIENT
// UNBLOCK was sent, or the read reached the server after the cancellation. If the processor has not
// taken them, nothing will process them, so they are given back rather than stranded in this
// consumer's pending list.
func (lr *lbsReader) deliver(ctx context.Context, streams []redis.XStream, pipe *lbsPipe) bool {
	if ctx.Err() != nil || !pipe.handoff(ctx, lbsRead{streams: streams}) {
		lr.handBack(streams)
		return false
	}
	return pipe.awaitProcessed(ctx)
}

// handBack gives back messages the reader took off the LBS stream but that will not be processed
// because the client is stopping.
//
// XREADGROUP has already put them in this consumer's pending list, but no lock was taken for them,
// so no lock expiry announces them to the other consumers. Left there, only the reconciliation scan
// could recover them, after MinIdleTime, and only once the entries ahead of them in the group's
// pending list fit in its batch. Each one is re-added as a new message (XACK, XADD, XDEL, as reQueue
// does) so that a live consumer reads it at once. The retry count is kept: the message was never
// processed. A message that cannot be given back, because Redis is unreachable or the client has
// been closed, stays pending for the reconciliation scan, as for a consumer that died.
func (lr *lbsReader) handBack(streams []redis.XStream) {
	ctx, cancel := context.WithTimeout(context.Background(), handBackTimeout)
	defer cancel()

	for _, stream := range streams {
		for _, message := range stream.Messages {
			if err := lr.handBackMessage(ctx, message); err != nil {
				lr.logger.Warn("could not give back an unprocessed LBS message; the reconciliation scan will recover it",
					"error", err, "id_in_lbs", message.ID)
			}
		}
	}
}

// handBackMessage re-adds one unprocessed LBS message for redistribution.
func (lr *lbsReader) handBackMessage(ctx context.Context, message redis.XMessage) error {
	// XACK first, as in reQueue: if it removes nothing, another consumer has already recovered the
	// message and re-adding it would duplicate it.
	acked, err := lr.client.XAck(ctx, lr.stream, lr.group, message.ID).Result()
	if err != nil {
		return err
	}
	if acked == 0 {
		return nil
	}

	entry := lbsEntry{id: message.ID, values: message.Values}
	dataStreamName, err := entry.dataStreamName()
	if err != nil {
		dataStreamName = unknownDataStream
	}

	err = lr.client.XAdd(ctx, &redis.XAddArgs{Stream: lr.stream, Values: entry.cloneValues()}).Err()
	if err != nil {
		lr.metrics.RecordAckAddGap(dataStreamName)
		lr.logger.Error("XADD failed after XACK; unprocessed LBS message dropped (atomicity gap)",
			"error", err, "data_stream", dataStreamName, "id_in_lbs", message.ID)
		return err
	}

	if delErr := lr.client.XDel(ctx, lr.stream, message.ID).Err(); delErr != nil {
		lr.logger.Warn("error deleting given-back LBS entry", "error", delErr, "id_in_lbs", message.ID)
	}

	lr.logger.Info("gave back an unprocessed LBS message on shutdown",
		"data_stream", dataStreamName, "id_in_lbs", message.ID)
	return nil
}
