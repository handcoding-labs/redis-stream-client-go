package impl

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// maxFailoverRetryDelay caps the delay between attempts while the LBS node is unreachable or
// changing role, so that the reader finds the promoted replica soon after a failover completes
// instead of sleeping through it on a long exponential backoff. An attempt against a dead node
// fails fast (connection refused), so polling at this rate is cheap.
const maxFailoverRetryDelay = time.Second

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

// retryHandler decides, for each failed LBS read, whether the reader tries again and after how long.
// It only keeps the state of the current run of errors and logs; it does not sleep or touch the
// reader's connection.
//
// Errors from an unreachable node or a failover in progress (see isFailoverError) are retried until
// they have lasted failoverTimeout, at least every maxFailoverRetryDelay. A hard-killed master is
// only replaced once the cluster has noticed (cluster-node-timeout) and promoted a replica, which
// takes far longer than a handful of quick retries. Other errors count against maxRetries. A negative
// failoverTimeout counts every error against maxRetries, and a negative maxRetries retries forever.
type retryHandler struct {
	maxRetries      int
	initialDelay    time.Duration
	maxDelay        time.Duration
	failoverTimeout time.Duration
	logger          *slog.Logger

	// The current run of errors; succeeded resets it.

	// errors counts the errors in the run that are charged against maxRetries.
	errors int
	// attempts counts every error in the run, for logging.
	attempts int
	// since is when the run started; zero while there is none.
	since time.Time
	// delay is the backoff before the next attempt, before the failover cap is applied.
	delay time.Duration
}

func newRetryHandler(maxRetries int, initialDelay, maxDelay, failoverTimeout time.Duration,
	logger *slog.Logger) *retryHandler {
	return &retryHandler{
		maxRetries:      maxRetries,
		initialDelay:    initialDelay,
		maxDelay:        maxDelay,
		failoverTimeout: failoverTimeout,
		logger:          logger,
		delay:           initialDelay,
	}
}

// failed records a failed read. It returns how long to wait before the next attempt, or giveUp when
// the reader should stop and hand err to the processor.
func (h *retryHandler) failed(err error) (delay time.Duration, giveUp bool) {
	now := time.Now()
	if h.since.IsZero() {
		h.since = now
	}
	h.attempts++
	outage := now.Sub(h.since)

	failover := h.failoverTimeout >= 0 && isFailoverError(err)
	delay = h.delay
	if failover {
		delay = min(delay, maxFailoverRetryDelay)
	} else {
		h.errors++
	}
	h.delay = min(h.delay*2, h.maxDelay)

	logArgs := []any{
		"error", err,
		"consecutive_errors", h.attempts,
		"erroring_for", outage.Round(time.Millisecond),
		"retry_delay", delay,
	}

	switch {
	case failover && outage >= h.failoverTimeout:
		h.logger.Error("LBS node unreachable for longer than the failover timeout, terminating stream",
			append(logArgs, "failover_timeout", h.failoverTimeout)...)
		return 0, true
	case failover:
		h.logger.Warn("LBS node unreachable or failing over, retrying", logArgs...)
	case h.maxRetries >= 0 && h.errors > h.maxRetries:
		h.logger.Error("max retries exceeded, terminating stream",
			append(logArgs, "max_retries", h.maxRetries)...)
		return 0, true
	default:
		h.logger.Error("error while reading from LBS", logArgs...)
	}
	return delay, false
}

// succeeded records a successful read, possibly an empty one, and ends the current run of errors, so
// that a later error starts a new run even when the stream has been idle since the recovery.
func (h *retryHandler) succeeded() {
	if h.attempts == 0 {
		return
	}
	h.logger.Info("LBS stream read recovered after errors",
		"consecutive_errors", h.attempts,
		"erroring_for", time.Since(h.since).Round(time.Millisecond))
	h.errors, h.attempts, h.since, h.delay = 0, 0, time.Time{}, h.initialDelay
}
