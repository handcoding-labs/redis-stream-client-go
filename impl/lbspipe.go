package impl

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// lbsRead is one result handed from the reader to the processor: a batch of messages, or the error
// the reader gave up on (after maxRetries consecutive errors, or after failoverTimeout of connection
// and failover errors).
type lbsRead struct {
	streams []redis.XStream
	err     error
}

// lbsPipe carries results from the LBS reader to the processor, one at a time: the reader hands a
// batch over and waits until the processor has finished with it before it reads again.
//
// The wait is deliberate. XREADGROUP puts every message it returns in this consumer's pending list,
// so a reader that read ahead would claim messages that this consumer has not yet locked:
//   - other consumers, idle or not, could not get them, so work would not be spread across consumers;
//   - if the process died, no lock expiry would announce them, and they would wait for the
//     reconciliation scan (MinIdleTime) instead of being re-queued by keyspace notifications;
//   - a caller that stops reading notifications would no longer slow the reader down: the broker's
//     buffer fills, the processor blocks sending StreamAdded, and with the wait the reader stops
//     claiming work it cannot hand out.
//
// Each read returns every message waiting, and the processor's cost per message is one lock and one
// notification, so the wait does not limit throughput in practice. v0.5.0 read and processed in one
// loop, with the same one-batch-at-a-time behavior.
//
// Only the reader closes reads, when it exits. Every method also returns when ctx is done, so neither
// side can block the other on shutdown.
type lbsPipe struct {
	reads     chan lbsRead
	processed chan struct{}
}

func newLBSPipe() *lbsPipe {
	return &lbsPipe{reads: make(chan lbsRead), processed: make(chan struct{})}
}

// handoff hands a result to the processor. It reports false if ctx is done before the processor
// takes it; for a batch, the messages are then still the reader's to deal with.
func (p *lbsPipe) handoff(ctx context.Context, read lbsRead) bool {
	select {
	case p.reads <- read:
		return true
	case <-ctx.Done():
		return false
	}
}

// awaitProcessed waits until the processor has finished with the batch last handed off. It reports
// false if ctx is done first.
func (p *lbsPipe) awaitProcessed(ctx context.Context) bool {
	select {
	case <-p.processed:
		return true
	case <-ctx.Done():
		return false
	}
}

// next waits for the reader's next result. It reports false when the processor should stop because
// ctx is done or the reader has exited; the reader only exits without handing over an error when ctx
// is done.
func (p *lbsPipe) next(ctx context.Context) (lbsRead, bool) {
	select {
	case read, ok := <-p.reads:
		return read, ok
	case <-ctx.Done():
		return lbsRead{}, false
	}
}

// markProcessed tells the reader that the processor has finished with the current batch. It reports
// false if ctx is done first.
func (p *lbsPipe) markProcessed(ctx context.Context) bool {
	select {
	case p.processed <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// sleepUnlessDone waits for d. It reports false if ctx is done first.
func sleepUnlessDone(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
