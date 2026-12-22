package impl

import (
	"context"
	"log/slog"

	"github.com/redis/go-redis/v9"

	"github.com/handcoding-labs/redis-stream-client-go/notifs"
)

// lbsProcessor takes each batch the LBS reader hands over, acquires the locks for its streams and
// notifies the caller. Of the two LBS goroutines it is the only one that sends notifications.
type lbsProcessor struct {
	// process acquires the locks for a batch and sends a StreamAdded notification for each stream.
	process func(context.Context, []redis.XStream) error
	// notify sends a notification to the caller.
	notify func(context.Context, notifs.RecoverableRedisNotification) bool
	logger *slog.Logger
}

func (r *RecoverableRedisStreamClient) newLBSProcessor() *lbsProcessor {
	return &lbsProcessor{
		process: func(ctx context.Context, streams []redis.XStream) error {
			return r.processLBSMessages(ctx, streams, r.rs)
		},
		notify: r.notificationBroker.Send,
		logger: r.logger,
	}
}

// run processes batches from pipe until ctx is done or the reader stops, then sends
// StreamTerminated with the reason.
func (p *lbsProcessor) run(ctx context.Context, pipe *lbsPipe) {
	// every exit sends StreamTerminated; only the reason differs
	reason := "context done"
	defer func() { p.notify(ctx, notifs.MakeStreamTerminatedNotif(reason)) }()

	for {
		read, ok := pipe.next(ctx)
		if !ok {
			return
		}
		if read.err != nil {
			reason = read.err.Error()
			return
		}
		if err := p.process(ctx, read.streams); err != nil {
			p.logger.Error("fatal error while processing lbs messages", "error", err)
			reason = err.Error()
			return
		}
		if !pipe.markProcessed(ctx) {
			return
		}
	}
}
