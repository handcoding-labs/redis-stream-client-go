//go:build !nocontainers

package impl

import (
	"context"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go/modules/redis"
)

// startTestRedis starts a standalone Redis container and returns its address (host:port).
//
// It starts the container without testcontainers' reaper (Ryuk). go test runs this package and the
// test package at the same time, both named after the same go test process, so they would both try
// to create the same reaper container; on a slow runner the loser cannot find the winner's reaper
// within testcontainers' 5s and fails ("look up reaper container returned nil although creation
// failed due to name conflict"). The container is removed by the cleanup below instead.
func startTestRedis(t *testing.T) string {
	t.Helper()
	// read once, at the first container start in this test binary
	t.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")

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
