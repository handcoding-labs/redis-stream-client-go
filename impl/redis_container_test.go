//go:build !nocontainers

package impl

import (
	"context"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go/modules/redis"
)

// startTestRedis starts a standalone Redis container and returns its address (host:port).
func startTestRedis(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := redis.Run(ctx, "redis:7.2.3")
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
