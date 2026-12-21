package test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	redisgo "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/handcoding-labs/redis-stream-client-go/impl"
	"github.com/handcoding-labs/redis-stream-client-go/notifs"
	"github.com/handcoding-labs/redis-stream-client-go/types/errs"
)

// TestDoneInterruptsBlockedRead checks that Done interrupts the reader parked in XREADGROUP with
// CLIENT UNBLOCK instead of waiting for its block to end. The test servers allow CLIENT UNBLOCK.
func TestDoneInterruptsBlockedRead(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	consumer, _ := createConsumer("done-interrupt", redisContainer)
	opChan, err := consumer.Init(ctx)
	require.NoError(t, err)

	// let the reader park in XREADGROUP
	time.Sleep(500 * time.Millisecond)

	start := time.Now()
	require.NoError(t, consumer.Done(ctx))
	elapsed := time.Since(start)
	require.Less(t, elapsed, time.Second, "Done must interrupt the blocked read, not wait for it (took %v)", elapsed)

	_, ok := <-opChan
	require.False(t, ok)
}

// TestStoppedConsumerDoesNotSwallowNextMessage checks that once Done returns, the stopped consumer
// no longer has a read parked on the server: a message added afterwards goes to a live consumer
// instead of into the stopped one's pending list.
func TestStoppedConsumerDoesNotSwallowNextMessage(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	stopped, _ := createConsumer("swallow-stopped", redisContainer)
	stoppedChan, err := stopped.Init(ctx)
	require.NoError(t, err)
	time.Sleep(500 * time.Millisecond)
	require.NoError(t, stopped.Done(ctx))
	for range stoppedChan {
	}

	live, _ := createConsumer("swallow-live", redisContainer)
	liveChan, err := live.Init(ctx)
	require.NoError(t, err)
	time.Sleep(500 * time.Millisecond)

	addNStreamsToLBS(t, redisContainer, 1)

	select {
	case n := <-liveChan:
		require.Equal(t, notifs.StreamAdded, n.Type)
	case <-time.After(5 * time.Second):
		t.Fatal("the live consumer did not receive the message; the stopped consumer may have swallowed it")
	}

	require.NoError(t, live.Done(ctx))
}

// TestDoneWhenClientUnblockIsDenied checks what a Redis user that may not run CLIENT UNBLOCK gets:
// Init still succeeds, and Done, which cannot interrupt the read, returns once the read's block
// (the heartbeat interval) ends, after logging why.
// TestInitFailsWhenClientCommandIsDenied checks that Init fails, before it changes any server
// config, when the Redis user may not run a command the LBS reader needs. Without CLIENT ID the
// reader cannot open its connection, and CLIENT ID is only in @connection, so passing the
// keyspace-notification check (CONFIG SET, in @admin) does not imply it.
func TestInitFailsWhenClientCommandIsDenied(t *testing.T) {
	redisContainer := setupSuite(t)
	if redisContainer.isCluster() {
		t.Skip("ACL users are per node; the check is the same in cluster mode")
	}

	for _, denied := range []string{"client|id", "client|unblock"} {
		t.Run(denied, func(t *testing.T) {
			ctx := context.TODO()
			admin := newRedisClient(redisContainer)
			// close admin after the cleanup below has deleted the user (cleanups run last-in, first-out)
			t.Cleanup(func() { _ = admin.Close() })
			// go-redis only authenticates when a password is set, so the user needs one
			user := "rsc-no-" + strings.ReplaceAll(denied, "|", "-")
			password := user + "-pass"
			require.NoError(t, admin.Do(ctx, "ACL", "SETUSER", user, "reset", "on", ">"+password,
				"~*", "&*", "+@all", "-"+denied).Err())
			t.Cleanup(func() {
				if err := admin.Do(context.Background(), "ACL", "DELUSER", user).Err(); err != nil {
					t.Logf("deleting ACL user %s: %v", user, err)
				}
			})
			require.NoError(t, admin.ConfigSet(ctx, "notify-keyspace-events", "").Err())

			_ = os.Setenv("POD_NAME", user)
			rc := redisgo.NewClient(&redisgo.Options{Addr: redisContainer.addr, Username: user, Password: password})
			defer func() { _ = rc.Close() }()

			consumer, err := impl.NewRedisStreamClient(rc, "consumer", impl.WithForceConfigOverride())
			require.NoError(t, err)

			_, err = consumer.Init(ctx)
			require.ErrorIs(t, err, errs.ErrClientCommandNotPermitted)

			cfg, err := admin.ConfigGet(ctx, "notify-keyspace-events").Result()
			require.NoError(t, err)
			require.Empty(t, cfg["notify-keyspace-events"], "Init changed the server config before failing")
		})
	}
}
