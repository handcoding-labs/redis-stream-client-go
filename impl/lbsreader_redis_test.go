package impl

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/handcoding-labs/redis-stream-client-go/configs"
)

// envRedisAddr names a standalone Redis (host:port) to use instead of starting a container. It is
// not the test suite's REDIS_ADDR: the suite wipes its server between tests, and go test runs the two
// packages at the same time.
const envRedisAddr = "IMPL_REDIS_ADDR"

// redisTestClient returns a library client on a standalone Redis, from REDIS_ADDR or a container,
// together with a plain client for assertions. The service name is unique to the run, so a shared
// server is left usable by other tests, and the test's keys are removed afterwards.
func redisTestClient(t *testing.T, name string) (*RecoverableRedisStreamClient, *redis.Client) {
	t.Helper()

	addr := strings.TrimSpace(os.Getenv(envRedisAddr))
	if addr == "" {
		addr = startTestRedis(t)
	}
	rc := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rc.Close() })

	service := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	t.Setenv(configs.PodName, service)
	c, err := NewRedisStreamClient(rc, service, WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	r, ok := c.(*RecoverableRedisStreamClient)
	if !ok {
		t.Fatalf("NewRedisStreamClient returned %T", c)
	}
	t.Cleanup(r.notificationBroker.Close)
	t.Cleanup(func() {
		if err := rc.Del(context.Background(), r.lbsName()).Err(); err != nil {
			t.Logf("could not remove the test's LBS stream: %v", err)
		}
	})
	return r, rc
}

// pendingCount returns the number of messages pending in the LBS group.
func pendingCount(t *testing.T, r *RecoverableRedisStreamClient, rc *redis.Client) int64 {
	t.Helper()
	p, err := rc.XPending(context.Background(), r.lbsName(), r.lbsGroupName()).Result()
	if err != nil {
		t.Fatalf("XPENDING failed: %v", err)
	}
	return p.Count
}

// A reader that has just read messages when the client stops must not strand them in its pending
// list: no lock was taken for them, so no lock expiry would ever announce them. It gives them back
// as new messages, with their payload unchanged, for a live consumer to read.
func TestReadLBSGivesBackMessagesReadWhileStopping(t *testing.T) {
	r, rc := redisTestClient(t, "hand-back")
	ctx := context.Background()

	if err := rc.XGroupCreateMkStream(ctx, r.lbsName(), r.lbsGroupName(), configs.StartFromNow).Err(); err != nil {
		t.Fatal(err)
	}
	payload := `{"DataStreamName":"session-hand-back"}`
	if err := rc.XAdd(ctx, &redis.XAddArgs{
		Stream: r.lbsName(), Values: map[string]any{configs.LBSInput: payload},
	}).Err(); err != nil {
		t.Fatal(err)
	}

	// Nobody receives from reads, so the reader reads the message and then waits to hand it over,
	// as when the processor has already exited on shutdown.
	readerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	reads := make(chan lbsRead)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		r.readLBS(readerCtx, reads, make(chan struct{}))
	}()

	waitFor(t, "the reader to read the message", func() bool {
		return pendingCount(t, r, rc) == 1
	})

	cancel()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("reader did not exit")
	}

	if n := pendingCount(t, r, rc); n != 0 {
		t.Fatalf("%d messages left pending for the stopped reader, want them given back", n)
	}

	got, err := rc.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: r.lbsGroupName(), Consumer: "live", Streams: []string{r.lbsName(), configs.PendingMsgID},
		Count: 10, Block: -1,
	}).Result()
	if err != nil {
		t.Fatalf("a live consumer could not read the given-back message: %v", err)
	}
	if len(got) != 1 || len(got[0].Messages) != 1 {
		t.Fatalf("live consumer read %+v, want exactly the one given-back message", got)
	}
	if v := got[0].Messages[0].Values[configs.LBSInput]; v != payload {
		t.Fatalf("given-back payload = %v, want %v", v, payload)
	}
	if n := rc.XLen(ctx, r.lbsName()).Val(); n != 1 {
		t.Fatalf("LBS stream has %d entries, want the original removed and one re-added", n)
	}
}

// waitFor polls cond until it holds, failing the test after a few seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
