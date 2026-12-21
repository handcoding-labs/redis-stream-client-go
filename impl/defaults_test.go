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

// TestInitRejectsPoolTooSmall checks that Init refuses a client whose connection pool has a single
// connection, before it touches the server: the LBS reader would hold it for as long as it runs and
// leave none for locks, acknowledgements or the reconciliation scan.
func TestInitRejectsPoolTooSmall(t *testing.T) {
	t.Setenv(configs.PodName, "small-pool")

	for _, tt := range []struct {
		name   string
		client redis.UniversalClient
	}{
		{"standalone", redis.NewClient(&redis.Options{Addr: "localhost:0", PoolSize: 1})},
		{"cluster", redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{"localhost:0"}, PoolSize: 1})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			defer func() { _ = tt.client.Close() }()

			opts := []RecoverableRedisOption{}
			if tt.name == "cluster" {
				opts = append(opts, WithClusterMode(ClusterModeOSS))
			}
			c, err := NewRedisStreamClient(tt.client, "small-pool", opts...)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := c.Init(context.Background()); !errors.Is(err, errs.ErrPoolTooSmall) {
				t.Fatalf("Init error = %v, want %v", err, errs.ErrPoolTooSmall)
			}
		})
	}
}

// TestCheckClientTypeAcceptsPoolOfTwo checks the smallest pool Init accepts.
func TestCheckClientTypeAcceptsPoolOfTwo(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "localhost:0", PoolSize: 2})
	defer func() { _ = rc.Close() }()

	if err := (&lbsReader{client: rc}).checkClientType(); err != nil {
		t.Fatalf("checkClientType with PoolSize 2 = %v, want nil", err)
	}
}
