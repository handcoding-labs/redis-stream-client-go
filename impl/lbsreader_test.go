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
	"github.com/handcoding-labs/redis-stream-client-go/types/errs"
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

func retryTestClient(maxRetries int, failoverTimeout time.Duration) *RecoverableRedisStreamClient {
	return &RecoverableRedisStreamClient{
		logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		maxRetries:        maxRetries,
		initialRetryDelay: 10 * time.Millisecond,
		maxRetryDelay:     time.Minute,
		failoverTimeout:   failoverTimeout,
	}
}

// retryUntilGiveUp calls retryLBSRead with err until it gives up, and returns how many errors it
// took and how long. It fails the test if the reader is not handed the error when it gives up.
func retryUntilGiveUp(t *testing.T, r *RecoverableRedisStreamClient, err error, limit time.Duration) (int, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	reads := make(chan lbsRead, 1)
	backoff := lbsBackoff{delay: r.initialRetryDelay}
	start := time.Now()
	for n := 1; ; n++ {
		if !r.retryLBSRead(ctx, err, reads, &backoff) {
			if ctx.Err() != nil {
				t.Fatalf("still retrying after %v (%d errors)", limit, n)
			}
			select {
			case read := <-reads:
				if !errors.Is(read.err, err) {
					t.Fatalf("reader was handed %v, want %v", read.err, err)
				}
			default:
				t.Fatal("the reader gave up without handing the error to the processor")
			}
			return n, time.Since(start)
		}
	}
}

// A hard-killed master is replaced only after the cluster notices and promotes a replica, which
// takes longer than MaxRetries quick retries. Connection errors must be retried for FailoverTimeout.
func TestRetryLBSReadOutlastsFailoverForConnectionErrors(t *testing.T) {
	r := retryTestClient(1, 400*time.Millisecond)

	n, elapsed := retryUntilGiveUp(t, r, connRefused, 10*time.Second)
	if elapsed < 400*time.Millisecond {
		t.Fatalf("gave up after %v, before the failover timeout of 400ms", elapsed)
	}
	if n <= 2 {
		t.Fatalf("gave up after %d errors; connection errors must not count against MaxRetries", n)
	}
}

func TestRetryLBSReadCountsOtherErrorsAgainstMaxRetries(t *testing.T) {
	r := retryTestClient(2, time.Hour)

	n, _ := retryUntilGiveUp(t, r, replyError("NOGROUP no such group"), 10*time.Second)
	if n != 3 {
		t.Fatalf("gave up on error %d, want 3 (MaxRetries 2 plus the first error)", n)
	}
}

func TestRetryLBSReadNegativeFailoverTimeoutCountsConnectionErrors(t *testing.T) {
	r := retryTestClient(2, -1)

	n, _ := retryUntilGiveUp(t, r, connRefused, 10*time.Second)
	if n != 3 {
		t.Fatalf("gave up on error %d, want 3 (MaxRetries 2 plus the first error)", n)
	}
}

// Once the backoff has grown, a failover error must still be retried within maxFailoverRetryDelay,
// so the reader finds the promoted replica soon after the failover.
func TestRetryLBSReadCapsDelayDuringFailover(t *testing.T) {
	r := retryTestClient(-1, time.Hour)
	backoff := lbsBackoff{delay: 30 * time.Second}

	start := time.Now()
	if !r.retryLBSRead(context.Background(), connRefused, make(chan lbsRead, 1), &backoff) {
		t.Fatal("retryLBSRead gave up")
	}
	if elapsed := time.Since(start); elapsed > maxFailoverRetryDelay+500*time.Millisecond {
		t.Fatalf("waited %v before retrying, want at most %v", elapsed, maxFailoverRetryDelay)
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

// A connection error during the Init check must not be reported as CLIENT UNBLOCK being denied:
// the caller would then go and change ACLs for an outage.
func TestCheckClientUnblockReportsConnectionErrorsAsRedisErrors(t *testing.T) {
	r := unreachableClient(t)

	err := r.checkClientUnblock(context.Background())
	if errors.Is(err, errs.ErrClientUnblockNotPermitted) {
		t.Fatalf("connection error reported as ErrClientUnblockNotPermitted: %v", err)
	}
	var redisErr *errs.RedisErr
	if !errors.As(err, &redisErr) || redisErr.Op != errs.OpCheckClientUnblock {
		t.Fatalf("checkClientUnblock error = %v, want a RedisErr for %q", err, errs.OpCheckClientUnblock)
	}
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

	node, err := r.lbsNodeClient(context.Background())
	if err == nil {
		t.Fatalf("lbsNodeClient returned %v with no error for an unreachable cluster", node)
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
	reads := make(chan lbsRead)
	start := time.Now()
	go r.readLBS(ctx, reads, make(chan struct{}))

	select {
	case read := <-reads:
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
	case _, ok := <-reads:
		if ok {
			t.Fatal("reader sent another result after giving up")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not close reads after giving up")
	}
}

func TestProcessLBSStreamTerminatesOnReaderExit(t *testing.T) {
	for _, tt := range []struct {
		name     string
		send     func(chan<- lbsRead)
		wantInfo string
	}{
		{"reader gave up", func(reads chan<- lbsRead) { reads <- lbsRead{err: errors.New("boom")} }, "boom"},
		{"reader exited", func(reads chan<- lbsRead) { close(reads) }, "context done"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := unreachableClient(t)
			reads := make(chan lbsRead)
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.processLBSStream(context.Background(), reads, make(chan struct{}, 1))
			}()

			tt.send(reads)

			select {
			case n := <-r.notificationBroker.Output():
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
