package impl

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// lbsRead is one result handed from the reader to the processor.
type lbsRead struct {
	streams []redis.XStream
	// err is set when the reader has given up: after maxRetries consecutive errors, or after
	// failoverTimeout of connection and failover errors.
	err error
}

// lbsPipe carries batches from the LBS reader to the processor, one at a time: the reader hands a
// batch over and waits until the processor has finished with it before it reads again, so a consumer
// only claims new work once it has taken the locks for the previous batch.
//
// Every method also returns when ctx is done, so neither side can block the other on shutdown.
type lbsPipe struct {
	reads     chan lbsRead
	processed chan struct{}
}

func newLBSPipe() *lbsPipe {
	return &lbsPipe{reads: make(chan lbsRead), processed: make(chan struct{})}
}

// offer hands a batch to the processor. It reports false if ctx is done before the processor takes
// it, in which case the batch is still the reader's to deal with.
func (p *lbsPipe) offer(ctx context.Context, streams []redis.XStream) bool {
	select {
	case p.reads <- lbsRead{streams: streams}:
		return true
	case <-ctx.Done():
		return false
	}
}

// awaitProcessed waits until the processor has finished with the batch last offered. It reports
// false if ctx is done first.
func (p *lbsPipe) awaitProcessed(ctx context.Context) bool {
	select {
	case <-p.processed:
		return true
	case <-ctx.Done():
		return false
	}
}

// fail hands the error the reader gave up on to the processor, unless ctx is done first.
func (p *lbsPipe) fail(ctx context.Context, err error) {
	select {
	case p.reads <- lbsRead{err: err}:
	case <-ctx.Done():
	}
}

// closeReads tells the processor that the reader has exited. Only the reader calls it, once.
func (p *lbsPipe) closeReads() {
	close(p.reads)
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
