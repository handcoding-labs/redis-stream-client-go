package impl

import (
	"context"
	"errors"
	"testing"

	"github.com/redis/go-redis/v9"

	"github.com/handcoding-labs/redis-stream-client-go/configs"
	"github.com/handcoding-labs/redis-stream-client-go/types/errs"
)

// TestOutputChannelBufferedByDefault checks that without WithOutputChanSize the output channel
// keeps the default buffer instead of silently becoming unbuffered.
func TestOutputChannelBufferedByDefault(t *testing.T) {
	t.Setenv(configs.PodName, "default-buffer")

	rc := redis.NewClient(&redis.Options{Addr: "localhost:0"})
	defer func() { _ = rc.Close() }()

	c, err := NewRedisStreamClient(rc, "default-buffer")
	if err != nil {
		t.Fatal(err)
	}

	r, ok := c.(*RecoverableRedisStreamClient)
	if !ok {
		t.Fatalf("NewRedisStreamClient returned %T, want *RecoverableRedisStreamClient", c)
	}
	defer r.notificationBroker.Close()

	if got := cap(r.notificationBroker.Output()); got != configs.DefaultOutputChanSize {
		t.Fatalf("output channel capacity = %d, want %d", got, configs.DefaultOutputChanSize)
	}
}

// TestInitRejectsUnsupportedClientType checks that Init refuses a client that cannot pin the LBS
// read to one node, before it touches the server.
func TestInitRejectsUnsupportedClientType(t *testing.T) {
	t.Setenv(configs.PodName, "ring-client")

	rc := redis.NewRing(&redis.RingOptions{Addrs: map[string]string{"shard": "localhost:0"}})
	defer func() { _ = rc.Close() }()

	c, err := NewRedisStreamClient(rc, "ring-client")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Init(context.Background()); !errors.Is(err, errs.ErrUnsupportedClientType) {
		t.Fatalf("Init error = %v, want %v", err, errs.ErrUnsupportedClientType)
	}
}
