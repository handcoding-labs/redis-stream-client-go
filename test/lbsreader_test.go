package test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/handcoding-labs/redis-stream-client-go/impl"
	"github.com/handcoding-labs/redis-stream-client-go/notifs"
)

// blockedLBSReaders returns the ids of the clients blocked in XREADGROUP on a standalone server.
func blockedLBSReaders(t *testing.T, redisContainer *testRedis) []string {
	t.Helper()
	admin := newRedisClient(redisContainer)
	defer func() { _ = admin.Close() }()

	list, err := admin.ClientList(context.Background()).Result()
	require.NoError(t, err)

	var ids []string
	for _, line := range strings.Split(list, "\n") {
		if !strings.Contains(line, "cmd=xreadgroup") || !strings.Contains(line, "flags=b") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if id, ok := strings.CutPrefix(field, "id="); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// waitForBlockedLBSReader waits until exactly one client other than except is blocked in XREADGROUP,
// and returns its id.
func waitForBlockedLBSReader(t *testing.T, redisContainer *testRedis, except string) string {
	t.Helper()
	var id string
	require.Eventually(t, func() bool {
		ids := blockedLBSReaders(t, redisContainer)
		if len(ids) == 1 && ids[0] != except {
			id = ids[0]
			return true
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "no LBS reader blocked in XREADGROUP")
	return id
}

// TestLBSReaderReconnectsAfterConnectionKilled checks that when the reader's dedicated connection is
// dropped (here by CLIENT KILL, as a proxy or a network fault would), the reader opens a new one and
// keeps receiving work.
func TestLBSReaderReconnectsAfterConnectionKilled(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)
	if redisContainer.isCluster() {
		t.Skip("finds the reader's connection with CLIENT LIST on a single node")
	}

	consumer, _ := createConsumer("reconnect", redisContainer)
	opChan, err := consumer.Init(ctx)
	require.NoError(t, err)

	first := waitForBlockedLBSReader(t, redisContainer, "")

	admin := newRedisClient(redisContainer)
	defer func() { _ = admin.Close() }()
	require.NoError(t, admin.Do(ctx, "CLIENT", "KILL", "ID", first).Err())

	second := waitForBlockedLBSReader(t, redisContainer, first)
	require.NotEqual(t, first, second)

	addNStreamsToLBS(t, redisContainer, 1)
	select {
	case n := <-opChan:
		require.Equal(t, notifs.StreamAdded, n.Type)
	case <-time.After(5 * time.Second):
		t.Fatal("no message delivered after the reader reconnected")
	}

	require.NoError(t, consumer.Done(ctx))
}

// TestLBSReaderTerminatesOnPersistentError checks that an error that is not a connection or failover
// error (here NOGROUP, after the consumer group is destroyed) counts against MaxRetries, and that the
// caller is told with a StreamTerminated notification once they run out.
func TestLBSReaderTerminatesOnPersistentError(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)
	if redisContainer.isCluster() {
		t.Skip("finds the reader's connection with CLIENT LIST on a single node")
	}

	consumer, _ := createConsumer("persistent-error", redisContainer, impl.WithRetryConfig(impl.RetryConfig{
		MaxRetries:        2,
		InitialRetryDelay: 10 * time.Millisecond,
		MaxRetryDelay:     50 * time.Millisecond,
	}))
	opChan, err := consumer.Init(ctx)
	require.NoError(t, err)

	waitForBlockedLBSReader(t, redisContainer, "")

	admin := newRedisClient(redisContainer)
	defer func() { _ = admin.Close() }()
	require.NoError(t, admin.XGroupDestroy(ctx, "consumer-input", "consumer-group").Err())

	select {
	case n := <-opChan:
		require.Equal(t, notifs.StreamTerminated, n.Type)
		require.Contains(t, fmt.Sprint(n.AdditionalInfo["info"]), "NOGROUP")
	case <-time.After(5 * time.Second):
		t.Fatal("no StreamTerminated notification after the consumer group was destroyed")
	}

	require.NoError(t, consumer.Done(ctx))
}
