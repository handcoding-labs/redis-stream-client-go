package impl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/handcoding-labs/redis-stream-client-go/configs"
	"github.com/handcoding-labs/redis-stream-client-go/notifs"
	"github.com/handcoding-labs/redis-stream-client-go/types/errs"
)

// The LBS stream is read by two goroutines. The reader only runs the blocking XREADGROUP and hands
// each result to the processor; the processor acquires locks and is the only one that sends
// notifications. Splitting them lets Done interrupt the read instead of waiting for it.
//
// go-redis does not interrupt a blocking read when its context is canceled, and Go cannot kill a
// goroutine, so the reader is interrupted through the resource it is blocked on: it reads on a
// dedicated connection, and when the context is canceled CLIENT UNBLOCK is sent for that connection
// from the shared pool. The read returns at once as if its block had timed out. A reader that were
// simply abandoned would stay parked in XREADGROUP and be handed the next LBS message, which nothing
// would process until the reconciliation scan recovered it.

// lbsRead is one result handed from the reader to the processor.
type lbsRead struct {
	streams []redis.XStream
	// err is set when the reader has given up: after maxRetries consecutive errors, or after
	// failoverTimeout of connection and failover errors.
	err error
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

// lbsNodeClient returns a client for the node that serves the LBS stream. Init rejects client
// types that cannot pin one (for example *redis.Ring), so the default case is not reached there.
func (r *RecoverableRedisStreamClient) lbsNodeClient(ctx context.Context) (*redis.Client, error) {
	switch c := r.redisClient.(type) {
	case *redis.Client:
		return c, nil
	case *redis.ClusterClient:
		return c.MasterForKey(ctx, r.lbsName())
	default:
		return nil, errs.ErrUnsupportedClientType
	}
}

// checkClientUnblock verifies at Init that the Redis user may run CLIENT UNBLOCK, which shutdown
// needs to interrupt the reader. CLIENT UNBLOCK on a connection that is not blocked returns 0.
func (r *RecoverableRedisStreamClient) checkClientUnblock(ctx context.Context) error {
	node, err := r.lbsNodeClient(ctx)
	if err != nil {
		return err
	}

	conn := node.Conn()
	defer func() { _ = conn.Close() }()

	id, err := conn.ClientID(ctx).Result()
	if err != nil {
		return errs.NewRedisError(errs.OpCheckClientUnblock, err)
	}

	if err := conn.ClientUnblock(ctx, id).Err(); err != nil {
		// a reply from the server (NOPERM, or an unknown command where it is renamed or disabled)
		// means the command cannot be used; anything else is a connection problem
		var redisErr redis.Error
		if errors.As(err, &redisErr) {
			return fmt.Errorf("%w: %w", errs.ErrClientUnblockNotPermitted, err)
		}
		return errs.NewRedisError(errs.OpCheckClientUnblock, err)
	}

	return nil
}

// openLBSConn opens a dedicated connection to the node serving the LBS stream and arranges for
// CLIENT UNBLOCK to be sent for it when ctx is canceled.
func (r *RecoverableRedisStreamClient) openLBSConn(ctx context.Context) (_ *lbsConn, err error) {
	node, err := r.lbsNodeClient(ctx)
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
	// finds nothing to unblock, and the read then ends when its block (hbInterval) runs out.
	unblocked := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(unblocked)
		if err := node.ClientUnblock(context.Background(), id).Err(); err != nil {
			r.logger.Warn("CLIENT UNBLOCK for the LBS reader failed; its read ends within the heartbeat interval",
				"error", err)
		}
	})

	return &lbsConn{conn: conn, stop: stop, unblocked: unblocked}, nil
}

// readLBS runs the blocking read on the LBS stream and hands every result to the processor,
// waiting for the processor to finish with it before reading again, so a consumer only claims new
// work once it has taken the locks for the previous batch. It never sends notifications, and it
// closes reads when it exits.
func (r *RecoverableRedisStreamClient) readLBS(ctx context.Context, reads chan<- lbsRead, processed <-chan struct{}) {
	defer close(reads)

	var conn *lbsConn
	defer func() {
		if conn != nil {
			conn.close()
		}
	}()

	backoff := lbsBackoff{delay: r.initialRetryDelay}

	for {
		if r.isContextDone(ctx) {
			return
		}

		res, err := r.readLBSOnce(ctx, &conn)

		// redis.Nil means the block timed out or was interrupted by CLIENT UNBLOCK.
		idle := errors.Is(err, redis.Nil)

		if err != nil && !idle {
			if r.isContextDone(ctx) {
				return
			}
			// Drop the connection: after a failover or a slot move the LBS stream may now live on
			// another node, so the next attempt pins a fresh one.
			if conn != nil {
				conn.close()
				conn = nil
			}
			if r.retryLBSRead(ctx, err, reads, &backoff) {
				continue
			}
			return
		}

		// successful read, possibly an empty one - reset error tracking, so that a later error starts
		// a new run even when the stream has been idle since the recovery
		if backoff.attempts > 0 {
			r.logger.Info("LBS stream read recovered after errors",
				"consecutive_errors", backoff.attempts,
				"erroring_for", time.Since(backoff.since).Round(time.Millisecond))
			backoff = lbsBackoff{delay: r.initialRetryDelay}
		}

		if idle {
			continue
		}

		if !r.handOverLBSRead(ctx, res, reads, processed) {
			return
		}
	}
}

// handOverLBSRead hands one non-empty read to the processor and waits until the processor has
// finished with it. It reports false when the client is stopping.
//
// The read can return messages even though the client is stopping: they arrived just as CLIENT
// UNBLOCK was sent, or the read reached the server after the cancellation. If the processor has not
// taken them, nothing will process them, so they are given back rather than stranded in this
// consumer's pending list.
func (r *RecoverableRedisStreamClient) handOverLBSRead(ctx context.Context, res []redis.XStream,
	reads chan<- lbsRead, processed <-chan struct{}) bool {
	if r.isContextDone(ctx) {
		r.handBackLBSMessages(res)
		return false
	}

	select {
	case reads <- lbsRead{streams: res}:
	case <-ctx.Done():
		r.handBackLBSMessages(res)
		return false
	}

	select {
	case <-processed:
		return true
	case <-ctx.Done():
		return false
	}
}

// handBackTimeout bounds how long a stopping reader spends giving back messages it read but will
// not process. Done waits for the reader, so this also bounds how much longer Done can take.
const handBackTimeout = 5 * time.Second

// handBackLBSMessages gives back messages the reader took off the LBS stream but that will not be
// processed because the client is stopping.
//
// XREADGROUP has already put them in this consumer's pending list, but no lock was taken for them,
// so no lock expiry announces them to the other consumers. Left there, only the reconciliation scan
// could recover them, after MinIdleTime, and only once the entries ahead of them in the group's
// pending list fit in its batch. Each one is re-added as a new message (XACK, XADD, XDEL, as reQueue
// does) so that a live consumer reads it at once. The retry count is kept: the message was never
// processed. A message that cannot be given back, because Redis is unreachable or the client has
// been closed, stays pending for the reconciliation scan, as for a consumer that died.
func (r *RecoverableRedisStreamClient) handBackLBSMessages(streams []redis.XStream) {
	ctx, cancel := context.WithTimeout(context.Background(), handBackTimeout)
	defer cancel()

	for _, stream := range streams {
		for _, message := range stream.Messages {
			if err := r.handBackLBSMessage(ctx, message); err != nil {
				r.logger.Warn("could not give back an unprocessed LBS message; the reconciliation scan will recover it",
					"error", err, "id_in_lbs", message.ID)
			}
		}
	}
}

// handBackLBSMessage re-adds one unprocessed LBS message for redistribution.
func (r *RecoverableRedisStreamClient) handBackLBSMessage(ctx context.Context, message redis.XMessage) error {
	// XACK first, as in reQueue: if it removes nothing, another consumer has already recovered the
	// message and re-adding it would duplicate it.
	acked, err := r.redisClient.XAck(ctx, r.lbsName(), r.lbsGroupName(), message.ID).Result()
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

	err = r.redisClient.XAdd(ctx, &redis.XAddArgs{Stream: r.lbsName(), Values: entry.cloneValues()}).Err()
	if err != nil {
		r.metricsRecorder.RecordAckAddGap(dataStreamName)
		r.logger.Error("XADD failed after XACK; unprocessed LBS message dropped (atomicity gap)",
			"error", err, "data_stream", dataStreamName, "id_in_lbs", message.ID)
		return err
	}

	if delErr := r.redisClient.XDel(ctx, r.lbsName(), message.ID).Err(); delErr != nil {
		r.logger.Warn("error deleting given-back LBS entry", "error", delErr, "id_in_lbs", message.ID)
	}

	r.logger.Info("gave back an unprocessed LBS message on shutdown",
		"data_stream", dataStreamName, "id_in_lbs", message.ID)
	return nil
}

// readLBSOnce opens the dedicated connection if there is none, then runs one blocking XREADGROUP
// on it, blocking for at most hbInterval.
func (r *RecoverableRedisStreamClient) readLBSOnce(ctx context.Context, conn **lbsConn) ([]redis.XStream, error) {
	if *conn == nil {
		c, err := r.openLBSConn(ctx)
		if err != nil {
			return nil, err
		}
		*conn = c
	}

	return (*conn).conn.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    r.lbsGroupName(),
		Consumer: r.consumerID,
		Streams:  []string{r.lbsName(), configs.PendingMsgID},
		Block:    r.hbInterval,
	}).Result()
}

// maxFailoverRetryDelay caps the delay between attempts while the LBS node is unreachable or
// changing role, so that the reader finds the promoted replica soon after a failover completes
// instead of sleeping through it on a long exponential backoff. An attempt against a dead node
// fails fast (connection refused), so polling at this rate is cheap.
const maxFailoverRetryDelay = time.Second

// lbsBackoff tracks the current run of LBS read errors and the delay before the next attempt.
type lbsBackoff struct {
	// errors counts the errors in the run that are charged against maxRetries.
	errors int
	// attempts counts every error in the run, for logging.
	attempts int
	// since is when the run started; zero while there is none.
	since time.Time
	delay time.Duration
}

// failoverErrorPrefixes are the server replies that mean the LBS node is changing role or the cluster
// is reconfiguring, so the read should succeed once a master serves the slot again.
var failoverErrorPrefixes = []string{"CLUSTERDOWN", "TRYAGAIN", "MOVED", "ASK", "LOADING", "READONLY", "MASTERDOWN"}

// isFailoverError reports whether err means the node serving the LBS stream cannot be reached or is
// changing role, as during a failover, rather than that the read itself is wrong. Any error that is
// not a reply from the server is a connection problem (refused, reset, EOF, timeout, no node for the
// slot), except for the client having been closed.
func isFailoverError(err error) bool {
	if errors.Is(err, redis.ErrClosed) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	var redisErr redis.Error
	if !errors.As(err, &redisErr) {
		return true
	}
	for _, prefix := range failoverErrorPrefixes {
		if redis.HasErrorPrefix(redisErr, prefix) {
			return true
		}
	}
	return false
}

// retryLBSRead handles a failed LBS read. It reports whether the reader should try again; when it
// returns false the reader exits, after handing the error to the processor if retries ran out.
//
// Errors from an unreachable node or a failover in progress (see isFailoverError) are retried until
// they have lasted failoverTimeout, polling at least every maxFailoverRetryDelay. A hard-killed
// master is only replaced once the cluster has noticed (cluster-node-timeout) and promoted a
// replica, which takes far longer than a handful of quick retries. Other errors count against
// maxRetries.
func (r *RecoverableRedisStreamClient) retryLBSRead(ctx context.Context, err error, reads chan<- lbsRead,
	backoff *lbsBackoff) bool {
	// A dedicated connection bypasses the cluster client's own MOVED handling, so ask it to refresh
	// the topology now; the reload runs in the background and finishes well within the retry delay.
	if cluster, ok := r.redisClient.(*redis.ClusterClient); ok {
		cluster.ReloadState(ctx)
	}

	now := time.Now()
	if backoff.since.IsZero() {
		backoff.since = now
	}
	backoff.attempts++
	outage := now.Sub(backoff.since)

	failover := r.failoverTimeout >= 0 && isFailoverError(err)
	delay := backoff.delay
	if failover {
		delay = min(delay, maxFailoverRetryDelay)
	} else {
		backoff.errors++
	}

	logArgs := []any{
		"error", err,
		"consecutive_errors", backoff.attempts,
		"erroring_for", outage.Round(time.Millisecond),
		"retry_delay", delay,
	}

	giveUp := false
	switch {
	case failover && outage >= r.failoverTimeout:
		r.logger.Error("LBS node unreachable for longer than the failover timeout, terminating stream",
			append(logArgs, "failover_timeout", r.failoverTimeout)...)
		giveUp = true
	case failover:
		r.logger.Warn("LBS node unreachable or failing over, retrying", logArgs...)
	case r.maxRetries >= 0 && backoff.errors > r.maxRetries:
		r.logger.Error("max retries exceeded, terminating stream",
			append(logArgs, "max_retries", r.maxRetries)...)
		giveUp = true
	default:
		r.logger.Error("error while reading from LBS", logArgs...)
	}

	if giveUp {
		select {
		case reads <- lbsRead{err: err}:
		case <-ctx.Done():
		}
		return false
	}

	// sleep before retrying, with exponential backoff
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		backoff.delay = min(backoff.delay*2, r.maxRetryDelay)
		return true
	}
}

// processLBSStream takes each batch from the reader, acquires locks and notifies the caller. It is
// the only LBS goroutine that sends notifications.
func (r *RecoverableRedisStreamClient) processLBSStream(ctx context.Context, reads <-chan lbsRead,
	processed chan<- struct{}) {
	for {
		select {
		case <-ctx.Done():
			r.notificationBroker.Send(ctx, notifs.MakeStreamTerminatedNotif("context done"))
			return
		case read, ok := <-reads:
			if !ok {
				// the reader only exits without an error when the context is done
				r.notificationBroker.Send(ctx, notifs.MakeStreamTerminatedNotif("context done"))
				return
			}
			if read.err != nil {
				r.notificationBroker.Send(ctx, notifs.MakeStreamTerminatedNotif(read.err.Error()))
				return
			}
			if err := r.processLBSMessages(ctx, read.streams, r.rs); err != nil {
				r.logger.Error("fatal error while processing lbs messages", "error", err)
				r.notificationBroker.Send(ctx, notifs.MakeStreamTerminatedNotif(err.Error()))
				return
			}
			select {
			case processed <- struct{}{}:
			case <-ctx.Done():
				r.notificationBroker.Send(ctx, notifs.MakeStreamTerminatedNotif("context done"))
				return
			}
		}
	}
}
