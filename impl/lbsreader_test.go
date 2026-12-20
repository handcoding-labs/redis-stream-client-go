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
