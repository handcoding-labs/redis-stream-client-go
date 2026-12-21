package impl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/handcoding-labs/redis-stream-client-go/configs"
	"github.com/handcoding-labs/redis-stream-client-go/notifs"
)

// replyError is a reply from the server, as go-redis reports one.
type replyError string

func (e replyError) Error() string { return string(e) }
func (replyError) RedisError()     {}

var connRefused = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}

func TestIsFailoverError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{connRefused, true},
		{io.EOF, true},
		{fmt.Errorf("wrapped: %w", io.ErrUnexpectedEOF), true},
		{&net.OpError{Op: "read", Net: "tcp", Err: errors.New("i/o timeout")}, true},
		{replyError("CLUSTERDOWN The cluster is down"), true},
		{replyError("TRYAGAIN Multiple keys request during rehashing of slot"), true},
		{replyError("MOVED 3999 127.0.0.1:7101"), true},
		{replyError("ASK 3999 127.0.0.1:7101"), true},
		{replyError("LOADING Redis is loading the dataset in memory"), true},
		{replyError("READONLY You can't write against a read only replica."), true},
		{replyError("MASTERDOWN Link with MASTER is down"), true},

		{replyError("NOGROUP No such key 'svc-input' or consumer group 'svc-group'"), false},
		{replyError("WRONGTYPE Operation against a key holding the wrong kind of value"), false},
		{replyError("NOPERM this user has no permissions to run the 'xreadgroup' command"), false},
		{redis.ErrClosed, false},
		{context.Canceled, false},
		{context.DeadlineExceeded, false},
	}
	for _, tt := range tests {
		if got := isFailoverError(tt.err); got != tt.want {
			t.Errorf("isFailoverError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func testRetryHandler(maxRetries int, failoverTimeout time.Duration) *retryHandler {
	return newRetryHandler(maxRetries, 10*time.Millisecond, time.Minute, failoverTimeout,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// retryUntilGiveUp reports err to h, waiting each returned delay, until h gives up, and returns how
// many errors it took and how long.
func retryUntilGiveUp(t *testing.T, h *retryHandler, err error, limit time.Duration) (int, time.Duration) {
	t.Helper()
	start := time.Now()
	for n := 1; ; n++ {
		delay, giveUp := h.failed(err)
		if giveUp {
			return n, time.Since(start)
		}
		if time.Since(start) > limit {
			t.Fatalf("still retrying after %v (%d errors)", limit, n)
		}
		time.Sleep(delay)
	}
}

// A hard-killed master is replaced only after the cluster notices and promotes a replica, which
// takes longer than MaxRetries quick retries. Connection errors must be retried for FailoverTimeout.
func TestRetryHandlerOutlastsFailoverForConnectionErrors(t *testing.T) {
	h := testRetryHandler(1, 400*time.Millisecond)

	n, elapsed := retryUntilGiveUp(t, h, connRefused, 10*time.Second)
	if elapsed < 400*time.Millisecond {
		t.Fatalf("gave up after %v, before the failover timeout of 400ms", elapsed)
	}
	if n <= 2 {
		t.Fatalf("gave up after %d errors; connection errors must not count against MaxRetries", n)
	}
}

func TestRetryHandlerCountsOtherErrorsAgainstMaxRetries(t *testing.T) {
	h := testRetryHandler(2, time.Hour)

	n, _ := retryUntilGiveUp(t, h, replyError("NOGROUP no such group"), 10*time.Second)
	if n != 3 {
		t.Fatalf("gave up on error %d, want 3 (MaxRetries 2 plus the first error)", n)
	}
}

func TestRetryHandlerNegativeFailoverTimeoutCountsConnectionErrors(t *testing.T) {
	h := testRetryHandler(2, -1)

	n, _ := retryUntilGiveUp(t, h, connRefused, 10*time.Second)
	if n != 3 {
		t.Fatalf("gave up on error %d, want 3 (MaxRetries 2 plus the first error)", n)
	}
}

// Once the backoff has grown, a failover error must still be retried within maxFailoverRetryDelay,
// so the reader finds the promoted replica soon after the failover; other errors keep the backoff.
func TestRetryHandlerCapsDelayDuringFailover(t *testing.T) {
	h := testRetryHandler(-1, time.Hour)
	h.delay = 30 * time.Second

	if delay, giveUp := h.failed(connRefused); giveUp || delay != maxFailoverRetryDelay {
		t.Fatalf("failover error: delay %v, giveUp %v; want %v and a retry", delay, giveUp, maxFailoverRetryDelay)
	}
	if delay, giveUp := h.failed(replyError("NOGROUP no such group")); giveUp || delay != time.Minute {
		t.Fatalf("other error: delay %v, giveUp %v; want the backoff, capped at MaxRetryDelay", delay, giveUp)
	}
}

func TestRetryHandlerSucceededStartsANewRun(t *testing.T) {
	h := testRetryHandler(1, time.Hour)

	if _, giveUp := h.failed(replyError("NOGROUP no such group")); giveUp {
		t.Fatal("gave up on the first error")
	}
	h.succeeded()
	if delay, giveUp := h.failed(replyError("NOGROUP no such group")); giveUp || delay != h.initialDelay {
		t.Fatalf("after a success: delay %v, giveUp %v; want a new run starting at %v", delay, giveUp, h.initialDelay)
	}
}

func TestWithRetryConfigFailoverTimeout(t *testing.T) {
	for _, tt := range []struct {
		in, want time.Duration
	}{
		{0, configs.DefaultFailoverTimeout},
		{-1, -1},
		{5 * time.Second, 5 * time.Second},
	} {
		r := &RecoverableRedisStreamClient{}
		cfg := DefaultRetryConfig()
		cfg.FailoverTimeout = tt.in
		if err := WithRetryConfig(cfg)(r); err != nil {
			t.Fatal(err)
		}
		if r.failoverTimeout != tt.want {
			t.Errorf("FailoverTimeout %v: client uses %v, want %v", tt.in, r.failoverTimeout, tt.want)
		}
	}
}

// unreachableClient returns a client for an address nothing listens on, so every command fails with
// a connection error and no Redis server is needed.
func unreachableClient(t *testing.T, opts ...RecoverableRedisOption) *RecoverableRedisStreamClient {
	t.Helper()
	t.Setenv(configs.PodName, "unreachable")

	rc := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 200 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { _ = rc.Close() })

	opts = append(opts, WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	c, err := NewRedisStreamClient(rc, "unreachable", opts...)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := c.(*RecoverableRedisStreamClient)
	if !ok {
		t.Fatalf("NewRedisStreamClient returned %T", c)
	}
	t.Cleanup(r.notificationBroker.Close)
	return r
}

func TestLBSNodeClientReturnsClusterErrors(t *testing.T) {
	t.Setenv(configs.PodName, "cluster-unreachable")
	cc := redis.NewClusterClient(&redis.ClusterOptions{
		Addrs: []string{"127.0.0.1:1"}, DialTimeout: 200 * time.Millisecond, MaxRetries: -1,
	})
	defer func() { _ = cc.Close() }()

	c, err := NewRedisStreamClient(cc, "cluster-unreachable")
	if err != nil {
		t.Fatal(err)
	}
	r, ok := c.(*RecoverableRedisStreamClient)
	if !ok {
		t.Fatalf("NewRedisStreamClient returned %T", c)
	}
	defer r.notificationBroker.Close()

	node, err := r.newLBSReader().nodeClient(context.Background())
	if err == nil {
		t.Fatalf("nodeClient returned %v with no error for an unreachable cluster", node)
	}
}

// The reader's whole error path: the connection cannot be opened, the error is retried as a
// failover for FailoverTimeout, then handed to the processor, and the reads channel is closed.
func TestReadLBSHandsErrorToProcessorAfterFailoverTimeout(t *testing.T) {
	const failoverTimeout = 300 * time.Millisecond
	r := unreachableClient(t, WithRetryConfig(RetryConfig{
		MaxRetries: 1, InitialRetryDelay: 10 * time.Millisecond, MaxRetryDelay: 50 * time.Millisecond,
		FailoverTimeout: failoverTimeout,
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pipe := newLBSPipe()
	start := time.Now()
	go r.newLBSReader().run(ctx, pipe)

	select {
	case read := <-pipe.reads:
		if read.err == nil || !isFailoverError(read.err) {
			t.Fatalf("reader handed %+v, want its connection error", read)
		}
		if elapsed := time.Since(start); elapsed < failoverTimeout {
			t.Fatalf("reader gave up after %v, before the failover timeout of %v", elapsed, failoverTimeout)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reader did not give up")
	}

	select {
	case _, ok := <-pipe.reads:
		if ok {
			t.Fatal("reader sent another result after giving up")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not close reads after giving up")
	}
}

func TestLBSProcessorTerminatesOnReaderExit(t *testing.T) {
	for _, tt := range []struct {
		name     string
		send     func(chan<- lbsRead)
		wantInfo string
	}{
		{"reader gave up", func(reads chan<- lbsRead) { reads <- lbsRead{err: errors.New("boom")} }, "boom"},
		{"reader exited", func(reads chan<- lbsRead) { close(reads) }, "context done"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sent := make(chan notifs.RecoverableRedisNotification, 1)
			p := &lbsProcessor{
				process: func(context.Context, []redis.XStream) error {
					t.Error("processor processed a batch, but none was handed over")
					return nil
				},
				notify: func(_ context.Context, n notifs.RecoverableRedisNotification) bool {
					sent <- n
					return true
				},
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			pipe := newLBSPipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.run(context.Background(), pipe)
			}()

			tt.send(pipe.reads)

			select {
			case n := <-sent:
				if n.Type != notifs.StreamTerminated || n.AdditionalInfo["info"] != tt.wantInfo {
					t.Fatalf("notification = %+v, want StreamTerminated with info %q", n, tt.wantInfo)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no StreamTerminated notification")
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("processor did not exit")
			}
		})
	}
}

// The processor processes each batch and tells the reader when it is done, so the reader can read
// the next one.
func TestLBSProcessorMarksEachBatchProcessed(t *testing.T) {
	var processed int
	p := &lbsProcessor{
		process: func(_ context.Context, streams []redis.XStream) error {
			processed += len(streams)
			return nil
		},
		notify: func(context.Context, notifs.RecoverableRedisNotification) bool { return true },
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pipe := newLBSPipe()
	go p.run(ctx, pipe)

	for i := range 2 {
		if !pipe.handoff(ctx, lbsRead{streams: []redis.XStream{{Stream: "lbs"}}}) {
			t.Fatalf("batch %d not taken", i)
		}
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		ok := pipe.awaitProcessed(waitCtx)
		waitCancel()
		if !ok {
			t.Fatalf("batch %d not marked processed", i)
		}
	}
	if processed != 2 {
		t.Fatalf("processed %d batches, want 2", processed)
	}
}
