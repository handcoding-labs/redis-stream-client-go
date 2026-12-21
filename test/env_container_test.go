//go:build !nocontainers

package test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go/modules/redis"
)

// startRedisContainer starts a standalone Redis container for a test.
func startRedisContainer(t *testing.T) *testRedis {
	redisContainer, err := runRedisContainer(context.Background())
	if err != nil {
		t.Fatalf("failed to start redis container: %v", err)
	}
	require.True(t, redisContainer != nil)
	require.True(t, redisContainer.IsRunning())

	connString, err := redisContainer.ConnectionString(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, connString)

	return &testRedis{addr: connString[len("redis://"):]}
}

// runRedisContainer starts a Redis container, retrying when testcontainers could not set up its
// reaper (Ryuk).
//
// go test runs this package and the impl package at the same time, and testcontainers names the
// reaper after the go test process, so both test binaries try to create the same reaper container.
// The loser looks the winner's reaper up for 5s and fails ("look up reaper container returned nil
// although creation failed due to name conflict") when the winner's reaper takes longer to start, as
// it can on a busy CI runner. testcontainers does not keep that failure, so a later attempt finds the
// winner's reaper running and reuses it.
func runRedisContainer(ctx context.Context) (*redis.RedisContainer, error) {
	const attempts = 3
	var err error
	for i := 0; i < attempts; i++ {
		var c *redis.RedisContainer
		c, err = redis.Run(ctx, "redis:7.2.3")
		if err == nil {
			return c, nil
		}
		if !strings.Contains(err.Error(), "creating reaper failed") {
			return nil, err
		}
		time.Sleep(2 * time.Second)
	}
	return nil, err
}
