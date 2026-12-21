//go:build nocontainers

package impl

import "testing"

// startTestRedis is the Docker-free build (-tags nocontainers): there is no container to start, so
// tests that need Redis are skipped unless REDIS_ADDR is set.
func startTestRedis(t *testing.T) string {
	t.Skipf("built with -tags nocontainers: set %s to run this test", envRedisAddr)
	return ""
}
