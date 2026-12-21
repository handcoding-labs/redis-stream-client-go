//go:build !nocontainers

package impl

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go/modules/redis"
)

// startTestRedis starts a standalone Redis container and returns its address (host:port).
func startTestRedis(t *testing.T) string {
	t.Helper()
	ctx := context.Background()

	c, err := runRedisContainer(ctx)
	if err != nil {
		t.Fatalf("failed to start redis container: %v", err)
	}
	t.Cleanup(func() {
		if termErr := c.Terminate(context.Background()); termErr != nil {
			t.Logf("failed to stop redis container: %v", termErr)
		}
	})

	connString, err := c.ConnectionString(ctx)
	if err != nil {
		t.Fatalf("failed to get the redis container address: %v", err)
	}
	return strings.TrimPrefix(connString, "redis://")
}

// runRedisContainer starts a Redis container, retrying when testcontainers could not set up its
// reaper (Ryuk).
//
// go test runs this package and the test package at the same time, and testcontainers names the
// reaper after the go test process, so both test binaries try to create the same reaper container.
// The loser looks the winner's reaper up for 5s and fails ("look up reaper container returned nil
// although creation failed due to name conflict") when the winner's reaper takes longer to start, as
// it can on a busy CI runner. testcontainers does not keep that failure, so a later attempt finds the
// winner's reaper running and reuses it. Setting TESTCONTAINERS_RYUK_DISABLED from a test is too late:
// testcontainers reads its config when its package is initialized. The test package does the same.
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
