package test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	redisgo "github.com/redis/go-redis/v9"

	"github.com/handcoding-labs/redis-stream-client-go/configs"
	"github.com/handcoding-labs/redis-stream-client-go/impl"
	"github.com/handcoding-labs/redis-stream-client-go/notifs"
	"github.com/handcoding-labs/redis-stream-client-go/types"
	"github.com/handcoding-labs/redis-stream-client-go/types/errs"

	"github.com/stretchr/testify/require"
)

func newRedisClient(r *testRedis) redisgo.UniversalClient {
	return r.newClient()
}

func TestLBS(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)
	res := redisClient.ConfigSet(ctx, configs.NotifyKeyspaceEventsCmd, configs.KeyspacePatternForExpiredEvents)
	require.NoError(t, res.Err())

	// create consumer1 client
	consumer1, rec1 := createConsumer("111", redisContainer)
	require.NotNil(t, consumer1)
	opChan1, err := consumer1.Init(ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan1)

	// create consumer2 client
	consumer2, rec2 := createConsumer("222", redisContainer)
	require.NotNil(t, consumer2)
	opChan2, err := consumer2.Init(ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan2)

	waitForLBSReaders(t, redisContainer, 2)
	addNStreamsToLBS(t, redisContainer, 2)

	// load balanced stream distributes messages to different consumers in a load balanced way
	// so we keep track of which stream was given to consumer1 so that we can check if consumer2 gets another one
	var expectedMsgConsumer2 string
	var expectedMsgConsumer1 string

	for i := 0; i < 2; i++ {
		slog.Debug("iteration", "i", i)
		select {
		case msg, ok := <-opChan1:
			switch msg.Type {
			case notifs.StreamAdded:
				require.True(t, ok)
				require.NotNil(t, msg)
				require.NotNil(t, msg.Payload)

				if expectedMsgConsumer1 != "" {
					require.Equal(t, msg.Payload.DataStreamName, expectedMsgConsumer1)
				} else {
					if msg.Payload.DataStreamName == "session0" {
						expectedMsgConsumer2 = "session1"
						require.Equal(t, msg.AdditionalInfo["key0"], "value0")
					} else {
						expectedMsgConsumer2 = "session0"
						require.Equal(t, msg.AdditionalInfo["key1"], "value1")
					}
				}
			}
		case msg, ok := <-opChan2:
			switch msg.Type {
			case notifs.StreamAdded:
				require.True(t, ok)
				require.NotNil(t, msg)
				require.NotNil(t, msg.Payload)
				if expectedMsgConsumer2 != "" {
					require.Equal(t, msg.Payload.DataStreamName, expectedMsgConsumer2)
				} else {
					if msg.Payload.DataStreamName == "session0" {
						expectedMsgConsumer1 = "session1"
						require.Equal(t, msg.AdditionalInfo["key0"], "value0")
					} else {
						expectedMsgConsumer1 = "session0"
						require.Equal(t, msg.AdditionalInfo["key1"], "value1")
					}
				}
			}
		}
	}

	err = consumer1.Done(ctx)
	require.NoError(t, err)
	err = consumer2.Done(ctx)
	require.NoError(t, err)

	_, ok := <-opChan1
	require.False(t, ok)

	_, ok = <-opChan2
	require.False(t, ok)

	// verify metrics
	require.Equal(t, 1, rec1.StartupRecoveryCount(), "consumer1 startup recovery count")
	require.Equal(t, 0, rec1.ClaimCount(), "consumer1 claim count")
	require.Equal(t, 1, rec1.LockAcquisitionCount(), "consumer1 lock acquisitions")
	require.Equal(t, 1, rec1.LockReleaseCount(), "consumer1 lock releases")
	require.Equal(t, 1, rec1.StreamProcessingStartCount(), "consumer1 stream start count")
	require.Equal(t, 1, rec1.StreamProcessingEndCount(), "consumer1 stream end count")
	require.Equal(t, 1, rec2.StartupRecoveryCount(), "consumer2 startup recovery count")
	require.Equal(t, 0, rec2.ClaimCount(), "consumer2 claim count")
	require.Equal(t, 1, rec2.LockAcquisitionCount(), "consumer2 lock acquisitions")
	require.Equal(t, 1, rec2.LockReleaseCount(), "consumer2 lock releases")
	require.Equal(t, 1, rec2.StreamProcessingStartCount(), "consumer2 stream start count")
	require.Equal(t, 1, rec2.StreamProcessingEndCount(), "consumer2 stream end count")
}

func TestLBSRecovery(t *testing.T) {
	ctxWCancel, cancelFunc := context.WithCancel(context.Background())
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)
	res := redisClient.ConfigSet(ctx, configs.NotifyKeyspaceEventsCmd, configs.KeyspacePatternForExpiredEvents)
	require.NoError(t, res.Err())

	consumer, rec1 := createConsumer("111", redisContainer)
	opChan, err := consumer.Init(ctxWCancel)
	require.NoError(t, err)
	require.NotNil(t, opChan)

	addNStreamsToLBS(t, redisContainer, 1)

	time.Sleep(1 * time.Second)

	// kill consumer don't ack the message
	cancelFunc()

	// wait until all ksp notifications exhausted
	time.Sleep(5 * time.Second)

	// restart consumer (scan-based recovery re-queues its own stranded pending message)
	consumer, rec2 := createConsumerWithRecovery("111", redisContainer)
	opChan, err = consumer.Init(ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan)
	recovered := false
	timedout := false

	for !recovered && !timedout {
		select {
		case msg, ok := <-opChan:
			require.True(t, ok)
			// The recovering consumer is subscribed to keyspace events and may observe a
			// StreamExpired for the dead consumer's lock (its EXISTS check can trigger Redis lazy
			// expiry). Recovery is signaled by the re-queued stream coming back as StreamAdded.
			if ok && msg.Type == notifs.StreamAdded {
				require.Equal(t, "session0", msg.Payload.DataStreamName)
				recovered = true
			}
		case <-time.After(10 * time.Second):
			timedout = true
		}
	}

	require.False(t, timedout)
	require.True(t, recovered)

	err = consumer.Done(ctx)
	require.NoError(t, err)
	// drain any buffered notifications (e.g. a StreamExpired from lazy lock expiry) until closed
	for range opChan {
	}

	// metrics assertions. Recovery is at-least-once (the re-queued stream may be redelivered more
	// than once under load), so lock-acquisition counters are asserted as lower bounds.
	require.Equal(t, 1, rec1.StartupRecoveryCount(), "initial consumer startup count")
	require.GreaterOrEqual(t, rec1.LockAcquisitionCount(), 1, "initial consumer lock acquisitions")
	require.Equal(t, 0, rec1.ClaimCount(), "initial consumer claim count")

	require.Equal(t, 1, rec2.StartupRecoveryCount(), "restarted consumer startup count")
	require.GreaterOrEqual(t, rec2.LockAcquisitionCount(), 1, "restarted consumer lock acquisitions")
	require.Equal(t, 0, rec2.ClaimCount(), "restarted consumer claim count")
}

// See #issue 55 for more details
func TestLBSRecoveryOfDiscontinuousStreamMessages(t *testing.T) {
	ctxWCancel, cancelFunc := context.WithCancel(context.Background())
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)
	res := redisClient.ConfigSet(ctx, configs.NotifyKeyspaceEventsCmd, configs.KeyspacePatternForExpiredEvents)
	require.NoError(t, res.Err())

	consumer, rec1 := createConsumer("111", redisContainer)
	opChan, err := consumer.Init(ctxWCancel)
	require.NoError(t, err)
	require.NotNil(t, opChan)

	addNStreamsToLBS(t, redisContainer, 5)

	time.Sleep(1 * time.Second)

	// ack few streams
	require.NoError(t, consumer.DoneStream(ctx, "session1"))
	require.NoError(t, consumer.DoneStream(ctx, "session3"))

	// kill consumer don't ack other messages
	cancelFunc()

	// let idle time pass
	time.Sleep(6 * time.Second)

	// different consumer comes up (scan-based recovery re-queues the 3 stranded streams)
	consumer, rec2 := createConsumerWithRecovery("222", redisContainer)
	opChan, err = consumer.Init(ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan)

	expectedToBeRecovered := map[string]bool{
		"session0": true,
		"session2": true,
		"session4": true,
	}

	for len(expectedToBeRecovered) > 0 {
		select {
		case msg, ok := <-opChan:
			// Ignore non-StreamAdded notifications (e.g. StreamExpired emitted when the recovering
			// consumer's EXISTS check triggers lazy expiry of a dead consumer's lock). Recovery is
			// signaled by the re-queued streams arriving as StreamAdded.
			if ok && msg.Type == notifs.StreamAdded {
				require.Contains(t, expectedToBeRecovered, msg.Payload.DataStreamName)
				delete(expectedToBeRecovered, msg.Payload.DataStreamName)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for recovery, still expecting: %v", expectedToBeRecovered)
		}
	}

	require.Empty(t, expectedToBeRecovered)

	// verify metrics for first consumer. Recovery is at-least-once (re-queue may redeliver a stream
	// more than once), so the lock-acquisition counter is asserted as a lower bound; the per-stream
	// processing counts are map-based (distinct streams) and therefore exact.
	require.Equal(t, 1, rec1.StartupRecoveryCount(), "first consumer startup")
	require.GreaterOrEqual(t, rec1.LockAcquisitionCount(), 5, "first consumer lock acquisitions")
	require.Equal(t, 2, rec1.LockReleaseCount(), "first consumer lock releases (DoneStream)")
	require.Equal(t, 5, rec1.StreamProcessingStartCount(), "first consumer stream start count")
	require.Equal(t, 2, rec1.StreamProcessingEndCount(), "first consumer stream end count due to acked streams")

	// verify metrics for second consumer. Its startup scan records the startup-recovery metric only
	// after it has re-queued every stream, so the re-queued streams can reach this consumer, and the
	// loop above end, before the metric is recorded.
	require.Eventually(t, func() bool { return rec2.StartupRecoveryCount() == 1 },
		5*time.Second, 10*time.Millisecond, "second consumer startup")
	require.GreaterOrEqual(t, rec2.LockAcquisitionCount(), 3, "second consumer lock acquisitions for recovered streams")
	require.Equal(t, 0, rec2.LockReleaseCount(), "second consumer lock releases (none yet)")
	require.Equal(t, 3, rec2.StreamProcessingStartCount(), "second consumer stream start count")

	err = consumer.Done(ctx)
	require.NoError(t, err)
	// drain any buffered notifications (e.g. a StreamExpired from lazy lock expiry) until closed
	for range opChan {
	}
}

func TestClaimWorksOnlyOnce(t *testing.T) {
	ctxWCancel, cancelFunc := context.WithCancel(context.Background())
	ctxWOCancel := context.Background()

	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)
	res := redisClient.ConfigSet(ctxWOCancel, configs.NotifyKeyspaceEventsCmd, configs.KeyspacePatternForExpiredEvents)
	require.NoError(t, res.Err())

	// create consumer1 client
	consumer1, rec1 := createConsumer("111", redisContainer)
	require.NotNil(t, consumer1)
	opChan1, err := consumer1.Init(ctxWCancel)
	require.NoError(t, err)
	require.NotNil(t, opChan1)

	// create consumer2 client
	consumer2, rec2 := createConsumer("222", redisContainer)
	require.NotNil(t, consumer2)
	opChan2, err := consumer2.Init(ctxWOCancel)
	require.NoError(t, err)
	require.NotNil(t, opChan2)

	addNStreamsToLBS(t, redisContainer, 1)

	// create consumer3 client
	consumer3, rec3 := createConsumer("333", redisContainer)
	require.NotNil(t, consumer3)
	opChan3, err := consumer3.Init(ctxWOCancel)
	require.NoError(t, err)
	require.NotNil(t, opChan3)

	// kill consumer1
	cancelFunc()

	// print out who the xinfo for stream
	xinfoRes := redisClient.XInfoStreamFull(ctxWOCancel, "consumer-input", 1)
	require.NoError(t, xinfoRes.Err())
	streamRes := xinfoRes.Val()
	require.NotNil(t, streamRes)
	require.Len(t, streamRes.Groups, 1)
	grp := streamRes.Groups[0]
	for _, c := range grp.Consumers {
		slog.Debug("consumer info", "name", c.Name, "pel_count", c.PelCount, "pending_count", len(c.Pending))
		for _, m := range c.Pending {
			slog.Debug("pending message", "id", m.ID, "delivery_time", m.DeliveryTime)
		}
	}

	time.Sleep(3 * time.Second)

	// consumer2 and consumer3 try to claim at the same time
	// Get the actual message ID from the pending messages to claim
	var actualMutexKey string
	for _, c := range grp.Consumers {
		if c.Name == "redis-consumer-111" && len(c.Pending) > 0 {
			actualMutexKey = fmt.Sprintf("session0<MUTEX_KEY_SEP>%s", c.Pending[0].ID)
			break
		}
	}
	require.NotEmpty(t, actualMutexKey, "Could not find pending message for consumer1")

	mutexKey1, err := notifs.CreateByKspNotification(actualMutexKey, configs.ExpiredPayload)
	require.NoError(t, err)
	err = consumer2.Claim(ctxWOCancel, mutexKey1)
	require.NoError(t, err)
	mutexKey2, err := notifs.CreateByKspNotification(actualMutexKey, configs.ExpiredPayload)
	require.NoError(t, err)
	err = consumer3.Claim(ctxWOCancel, mutexKey2)
	require.Error(t, err)
	require.Equal(t, err, fmt.Errorf("already claimed"))

	// Done is not called on consumer1 as it's crashed
	err = consumer2.Done(ctxWOCancel)
	require.NoError(t, err)
	err = consumer3.Done(ctxWOCancel)
	require.NoError(t, err)

	// assertions
	require.Equal(t, 1, rec1.StartupRecoveryCount(), "consumer1 startup")
	require.Equal(t, 1, rec1.LockAcquisitionCount(), "consumer1 lock acquisition before crash")
	// Claim now re-queues via XACK + XADD. Only the consumer that wins the XACK race re-queues the
	// task; the other observes the entry already gone and returns ErrAlreadyClaimed.
	require.Equal(t, 1, rec2.ReQueueCount(), "consumer2 won the re-queue race")
	require.Equal(t, 0, rec3.ReQueueCount(), "consumer3 lost the re-queue race")
}

func TestBlockingRead(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)
	res := redisClient.ConfigSet(ctx, configs.NotifyKeyspaceEventsCmd, configs.KeyspacePatternForExpiredEvents)
	require.NoError(t, res.Err())

	consumer, rec := createConsumer("111", redisContainer)
	opChan, err := consumer.Init(ctx)
	require.NoError(t, err)

	select {
	case <-opChan:
		t.Fatalf("unexpected message before add")
	case <-time.After(500 * time.Millisecond):
	}

	addNStreamsToLBS(t, redisContainer, 1)

	var got bool
	select {
	case msg := <-opChan:
		require.Equal(t, notifs.StreamAdded, msg.Type)
		got = true
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive message")
	}

	require.True(t, got)
	err = consumer.Done(ctx)
	require.NoError(t, err)
	_, ok := <-opChan
	require.False(t, ok)

	// metrics
	require.Equal(t, 1, rec.StartupRecoveryCount(), "blocking read consumer startup")
	require.Equal(t, 1, rec.LockAcquisitionCount(), "blocking read lock acquisition when stream added")
	require.Equal(t, 0, rec.ClaimCount(), "blocking read claim count")
}

func TestKspNotifs(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)

	// start dummy consumer for metrics
	consumer, rec := createConsumer("111", redisContainer)
	opChan, err := consumer.Init(ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan)

	// 1. Verify ConfigSet
	res := redisClient.ConfigSet(ctx, configs.NotifyKeyspaceEventsCmd, configs.KeyspacePatternForExpiredEvents)
	require.NoError(t, res.Err())

	// 2. Verify config took effect
	cfg := redisClient.ConfigGet(ctx, "notify-keyspace-events")
	require.NoError(t, cfg.Err())

	keyName := "datastream" + configs.MutexKeySep + "1"

	// In an OSS cluster, keyspace events are published only by the master that owns the key's slot
	// (a ClusterClient.PSubscribe would attach to an arbitrary node), so subscribe on that master.
	var pubsub *redisgo.PubSub
	if cluster, ok := redisClient.(*redisgo.ClusterClient); ok {
		owner, ownerErr := cluster.MasterForKey(ctx, keyName)
		require.NoError(t, ownerErr)
		pubsub = owner.PSubscribe(ctx, configs.MutexKeySpacePattern)
	} else {
		pubsub = redisClient.PSubscribe(ctx, configs.MutexKeySpacePattern)
	}

	// 4. Verify subscription
	time.Sleep(time.Millisecond * 100)
	_, err = pubsub.Receive(ctx)
	require.NoError(t, err)

	kspChan := pubsub.Channel(redisgo.WithChannelHealthCheckInterval(1*time.Second), redisgo.WithChannelSendTimeout(10*time.Minute))

	time.Sleep(time.Millisecond * 100)

	// 5. Verify key set
	setRes := redisClient.Set(ctx, keyName, "value1", 2*time.Second)
	require.NoError(t, setRes.Err())

	// 6. Verify key exists with TTL
	redisClient.TTL(ctx, keyName)

	// 7. Verify active pubsub channels on server
	redisClient.PubSubChannels(ctx, "*")

	success := false
	deadline := time.After(30 * time.Second)

	for {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for the keyspace expiry notification for %q", keyName)
		case notif, ok := <-kspChan:
			require.True(t, ok)
			require.NotNil(t, notif)
			require.NotNil(t, notif.Payload)
			// filter key name from channel: __keyspace@0__:<keyName>
			keyNameInChannel, ok := strings.CutPrefix(notif.Channel, configs.KeySpacePrefix)
			require.True(t, ok)
			require.Equal(t, keyNameInChannel, keyName)
			success = true
		case <-time.After(5 * time.Second):
			// Check if key still exists
			redisClient.Exists(ctx, keyName)
		}

		if success {
			break
		}
	}

	require.True(t, success)
	require.NoError(t, pubsub.Close())
	_, ok := <-kspChan
	require.False(t, ok)
	require.NoError(t, redisClient.Close())

	// metrics
	require.Equal(t, 1, rec.StartupRecoveryCount(), "ksp notif test consumer startup")
	require.Equal(t, 0, rec.ClaimCount(), "ksp notif test consumer claim count")
	require.Equal(t, 0, rec.LockAcquisitionCount(), "ksp notif test consumer lock acquisitions")
}

func TestKspNotifsBulk(t *testing.T) {
	// this is kept 2000 because go test suite times out at 30s and this is the number of streams that we can process
	// to test higher numbers run locally by increasing timeout : go test -timeout=600s ...
	totalStreams := 2000
	totalConsumers := totalStreams / 200 // having low number of consumers will create lag

	redisContainer := setupSuite(t)
	// client for testing and assertion purposes
	rc := newRedisClient(redisContainer)

	consumers := make(map[int]types.RedisStreamClient)
	recs := make(map[int]*testMetricsRecorder)
	cancelFuncs := make(map[int]context.CancelFunc)
	var outputChans []<-chan notifs.RecoverableRedisNotification

	for i := 0; i < totalConsumers; i++ {
		ctx, cancel := context.WithCancel(context.TODO())

		// create consumer client
		consumer, rec := createConsumer(strconv.Itoa(i), redisContainer)
		opChan, err := consumer.Init(ctx)
		require.NoError(t, err)
		outputChans = append(outputChans, opChan)

		consumers[i] = consumer
		recs[i] = rec
		cancelFuncs[i] = cancel
	}

	addNStreamsToLBS(t, redisContainer, totalStreams)

	// start listening to kspChans and claim if we get a notification
	for i, ch := range outputChans {
		if i != 3 && i != 7 {
			go listenToKsp(t, ch, consumers, i)
		}
	}

	// kill 2 consumers randomly
	cancelFuncs[3]()
	cancelFuncs[7]()

	// check claims and distribution
	// some streams are disconnected but all stream count for all consumers must still total 1000
	totalExpected := int64(totalStreams)
	done := false

	slog.Debug("start checking", "time", time.Now())
	for {
		if done {
			break
		}

		res := rc.XInfoStreamFull(context.Background(), "consumer-input", totalStreams)
		require.NoError(t, res.Err())

		streamRes := res.Val()
		require.NotNil(t, streamRes)
		require.Len(t, streamRes.Groups, 1)

		grp := streamRes.Groups[0]
		totalActual := int64(0)
		for _, c := range grp.Consumers {
			if c.Name == consumers[3].ID() || c.Name == consumers[7].ID() {
				totalActual += c.PelCount
			}
		}

		slog.Debug("totalActual = ", "totalActual", totalActual)
		if totalActual == 0 {
			done = true
		}

		time.Sleep(time.Second)
	}

	slog.Debug("check complete", "time", time.Now())

	totalActual := int64(0)

	res := rc.XInfoStreamFull(context.Background(), "consumer-input", totalStreams)
	require.NoError(t, res.Err())

	streamRes := res.Val()
	require.NotNil(t, streamRes)
	require.Len(t, streamRes.Groups, 1)

	grp := streamRes.Groups[0]
	for _, c := range grp.Consumers {
		if c.Name != consumers[3].ID() && c.Name != consumers[7].ID() {
			totalActual += c.PelCount
		}
	}

	require.Equal(t, totalExpected, totalActual)

	// metrics: each consumer should have recorded exactly one startup recovery
	for i, rec := range recs {
		require.NotNil(t, rec)
		require.Equal(t, 1, rec.StartupRecoveryCount(), "consumer %d startup count", i)
	}
}

func TestXAckDelBehavior(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)
	res := redisClient.ConfigSet(ctx, configs.NotifyKeyspaceEventsCmd, configs.KeyspacePatternForExpiredEvents)
	require.NoError(t, res.Err())

	consumer, rec := createConsumer("111", redisContainer)
	opChan, err := consumer.Init(ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan)

	addNStreamsToLBS(t, redisContainer, 1)

	// Wait for the consumer to receive the stream
	var receivedStream string
	select {
	case msg := <-opChan:
		require.Equal(t, notifs.StreamAdded, msg.Type)
		receivedStream = msg.Payload.DataStreamName
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for stream notification")
	}

	// Get stream info before DoneStream
	streamInfoBefore := redisClient.XInfoStreamFull(ctx, "consumer-input", 100)
	require.Len(t, streamInfoBefore.Val().Entries, 1)

	// Get pending entries before DoneStream
	pendingBefore := redisClient.XPending(ctx, "consumer-input", "consumer-group")
	require.Equal(t, int64(1), pendingBefore.Val().Count)

	// Call DoneStream which will use XAckDel
	err = consumer.DoneStream(ctx, receivedStream)
	require.NoError(t, err)

	// Verify the message is deleted from the stream
	streamInfoAfter := redisClient.XInfoStreamFull(ctx, "consumer-input", 100)
	require.Len(t, streamInfoAfter.Val().Entries, 0, "Stream entry should be deleted")

	// Verify pending count is 0 (message was acknowledged)
	pendingAfter := redisClient.XPending(ctx, "consumer-input", "consumer-group")

	// metrics
	require.Equal(t, 1, rec.StartupRecoveryCount(), "xack behavior consumer startup")
	require.Equal(t, 1, rec.LockAcquisitionCount(), "xack behavior lock acquired")
	require.Equal(t, 1, rec.LockReleaseCount(), "xack behavior lock released (DoneStream)")
	require.Equal(t, int64(0), pendingAfter.Val().Count, "No pending messages should remain")

	// Verify the stream still exists (not deleted)
	streamLen := redisClient.XLen(ctx, "consumer-input")
	require.NoError(t, streamLen.Err())
	require.Equal(t, int64(0), streamLen.Val(), "Stream should be empty but still exist")

	// Cleanup
	err = consumer.Done(ctx)
	require.NoError(t, err)
	_, ok := <-opChan
	require.False(t, ok)
}

func TestXAckDelMultipleStreams(t *testing.T) {
	ctx := context.TODO()
	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)
	res := redisClient.ConfigSet(ctx, configs.NotifyKeyspaceEventsCmd, configs.KeyspacePatternForExpiredEvents)
	require.NoError(t, res.Err())

	consumer, rec := createConsumer("111", redisContainer)
	opChan, err := consumer.Init(ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan)

	// Add 3 streams
	addNStreamsToLBS(t, redisContainer, 3)

	// Wait for all 3 streams to be received
	receivedStreams := make([]string, 0, 3)
	for i := range 3 {
		select {
		case msg := <-opChan:
			require.Equal(t, notifs.StreamAdded, msg.Type)
			receivedStreams = append(receivedStreams, msg.Payload.DataStreamName)
		case <-time.After(5 * time.Second):
			t.Fatalf("timeout waiting for stream %d notification", i)
		}
	}

	// Verify we have 3 entries in the stream
	streamInfoBefore := redisClient.XInfoStreamFull(ctx, "consumer-input", 100)
	require.Len(t, streamInfoBefore.Val().Entries, 3)

	// Verify we have 3 pending messages
	pendingBefore := redisClient.XPending(ctx, "consumer-input", "consumer-group")
	require.Equal(t, int64(3), pendingBefore.Val().Count)

	// Mark first stream as done
	err = consumer.DoneStream(ctx, receivedStreams[0])
	require.NoError(t, err)

	// Verify we now have 2 entries (first stream was deleted)
	streamInfoAfter1 := redisClient.XInfoStreamFull(ctx, "consumer-input", 100)
	require.Len(t, streamInfoAfter1.Val().Entries, 2, "One entry should be deleted")

	// Verify we have 2 pending messages
	pendingAfter1 := redisClient.XPending(ctx, "consumer-input", "consumer-group")
	require.NoError(t, pendingAfter1.Err())
	require.Equal(t, int64(2), pendingAfter1.Val().Count)

	// Mark second stream as done
	err = consumer.DoneStream(ctx, receivedStreams[1])
	require.NoError(t, err)

	// Verify we now have 1 entry
	streamInfoAfter2 := redisClient.XInfoStreamFull(ctx, "consumer-input", 100)
	require.Len(t, streamInfoAfter2.Val().Entries, 1, "Two entries should be deleted")

	// Verify we have 1 pending message
	pendingAfter2 := redisClient.XPending(ctx, "consumer-input", "consumer-group")
	require.Equal(t, int64(1), pendingAfter2.Val().Count)

	// Cleanup - Done should handle the remaining stream
	err = consumer.Done(ctx)
	require.NoError(t, err)
	_, ok := <-opChan
	require.False(t, ok)

	// Verify all entries are now deleted
	streamInfoFinal := redisClient.XInfoStreamFull(ctx, "consumer-input", 100)
	require.NoError(t, streamInfoFinal.Err())
	require.NotNil(t, streamInfoFinal.Val())
	require.Len(t, streamInfoFinal.Val().Entries, 0, "All entries should be deleted")

	// metrics assertions
	require.Equal(t, 1, rec.StartupRecoveryCount(), "multiple streams consumer startup")
	require.Equal(t, 3, rec.LockAcquisitionCount(), "multiple streams lock acquisitions")
	require.Equal(t, 3, rec.LockReleaseCount(), "multiple streams lock releases (2 explicit + 1 Done())")
	require.Equal(t, 3, rec.StreamProcessingStartCount(), "multiple streams processing start entries")
	require.Equal(t, 3, rec.StreamProcessingEndCount(), "multiple streams processing end entries")
}

func TestMainFlow(t *testing.T) {
	// Main flow:
	// there is one producer and two consumers: consumer1 and consumer2
	// producer adds messages and consumers consume.
	// consumer1 crashes
	// consumer2 is notified via ksp and it claims the stream

	// redis container
	// defer goleak.VerifyNone(t)
	redisContainer := setupSuite(t)

	// context based flow
	ctxWithCancel := context.TODO()
	consumer1Ctx, consumer1CancelFunc := context.WithCancel(ctxWithCancel)

	ctxWithCancel = context.TODO()
	consumer2Ctx, consumer2CancelFunc := context.WithCancel(ctxWithCancel)

	// create consumer1 client
	consumer1, rec1 := createConsumer("111", redisContainer)
	require.NotNil(t, consumer1)
	opChan1, err := consumer1.Init(consumer1Ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan1)

	// create consumer2 client
	consumer2, rec2 := createConsumer("222", redisContainer)
	require.NotNil(t, consumer2)
	opChan2, err := consumer2.Init(consumer2Ctx)
	require.NoError(t, err)
	require.NotNil(t, opChan2)

	waitForLBSReaders(t, redisContainer, 2)
	addNStreamsToLBS(t, redisContainer, 2)

	simpleRedisClient := newRedisClient(redisContainer)

	// read from lbsChan
	streamsPickedup := 0
	consumer1Crashed := false
	gotNotification := false
	readingSuccess := false

	i := 0
	for {
		if streamsPickedup == 2 {
			readingSuccess = true
			break
		}

		if i == 10 {
			break
		}

		select {
		case msg, ok := <-opChan1:
			if ok {
				switch msg.Type {
				case notifs.StreamAdded:
					require.True(t, ok)
					require.NotNil(t, msg)
					require.NotNil(t, msg.Payload)
					require.Contains(t, msg.Payload.DataStreamName, "session")
					require.Contains(t, msg.AdditionalInfo["key0"], "value")
					streamsPickedup++
				}
			}
		case msg, ok := <-opChan2:
			if ok {
				switch msg.Type {
				case notifs.StreamAdded:
					require.True(t, ok)
					require.NotNil(t, msg)
					require.NotNil(t, msg.Payload)
					require.Contains(t, msg.Payload.DataStreamName, "session")
					require.Contains(t, msg.AdditionalInfo["key1"], "value")
					streamsPickedup++
				}
			}
		case <-time.After(time.Second):
		}

		i++
	}

	require.True(t, readingSuccess)

	// kill consumer1
	slog.Debug("killing consumer1")
	consumer1CancelFunc()
	consumer1Crashed = true

	// check that no StreamDisowned notification is emitted on normal shutdown
	streamDisowned := false
	select {
	case msg := <-opChan1:
		if msg.Type == notifs.StreamDisowned {
			streamDisowned = true
		}
	case <-time.After(time.Second):
	}

	require.False(t, streamDisowned)
	claimSuccess := false
	i = 0
	streamsPickedup = 0
	for {
		slog.Debug("iteration", "i", i)

		if i == 10 || claimSuccess {
			break
		}

		select {
		case notif, ok := <-opChan2:
			switch notif.Type {
			case notifs.StreamExpired:
				gotNotification = true
				require.True(t, consumer1Crashed)
				require.True(t, ok)
				require.NotNil(t, notif)
				require.Contains(t, notif.Payload.DataStreamName, "session")
				// Claim now recovers the stream by re-queuing it (XACK + XADD) rather than taking
				// direct ownership via XCLAIM. Tolerate the race where the periodic reconciliation
				// scan (or another consumer) already re-queued it.
				err = consumer2.Claim(consumer2Ctx, notif.Payload)
				if err != nil && !errors.Is(err, errs.ErrAlreadyClaimed) {
					require.NoError(t, err)
				}

				// the expired stream's pending entry should be cleared from the dead consumer's PEL
				res := simpleRedisClient.XInfoStreamFull(context.Background(), "consumer-input", 100)
				require.NotNil(t, res)
				require.NotNil(t, res.Val())
				grpInfo := res.Val().Groups
				require.NotEmpty(t, grpInfo)
				require.Len(t, grpInfo, 1)

				claimSuccess = true
			}
		case <-time.After(time.Second):
		}

		i++
	}

	// test if 10 seconds were not spent because we don't expect it to take 10 seconds to claim
	// so its a failure
	require.Less(t, i, 10)

	require.True(t, gotNotification)
	err = consumer2.Done(ctxWithCancel)
	require.NoError(t, err)
	// no Done is called on consumer1 because it crashed
	// either Done is called or context is canceled

	// cancel the context
	consumer2CancelFunc()
	// consumer1 cancel should have been called
	// calling here to shut up the ctx leak error message
	consumer1CancelFunc()

	// drain any buffered notifications (e.g. the re-queued StreamAdded) until the channel closes
	for range opChan2 {
	}

	// metrics assertions. The two streams are distributed across both consumers by the LBS, so
	// consumer1 may have locked one or both before crashing; assert a lower bound.
	require.Equal(t, 1, rec1.StartupRecoveryCount(), "consumer1 startup")
	require.GreaterOrEqual(t, rec1.LockAcquisitionCount(), 1, "consumer1 initial lock acquired")
	require.Equal(t, 0, rec1.ClaimCount(), "consumer1 did not claim")
	require.Equal(t, 1, rec2.StartupRecoveryCount(), "consumer2 startup")
	require.GreaterOrEqual(t, rec2.ReQueueCount(), 1, "consumer2 re-queued at least one expired stream")
}

func TestLoggerInjection(t *testing.T) {
	redisContainer := setupSuite(t)

	// create consumer client with custom logger
	var logOutput []string
	customHandler := &captureHandler{output: &logOutput}
	customLogger := slog.New(customHandler)

	consumer, rec := createConsumer("111", redisContainer, impl.WithLogger(customLogger))
	opChan, err := consumer.Init(context.TODO())
	require.NoError(t, err)
	require.NotNil(t, opChan)

	addNStreamsToLBS(t, redisContainer, 1)

	// wait for the message to be processed
	time.Sleep(1 * time.Second)

	// clean up
	err = consumer.Done(context.TODO())
	require.NoError(t, err)

	// wait for the output channel to be closed
	time.Sleep(time.Second)

	// metrics
	require.Equal(t, 1, rec.StartupRecoveryCount(), "logger injection consumer startup")

	// Read through the handler, which holds its lock: a goroutine of the client can still log after
	// Done, so logOutput itself must not be read or reassigned here.
	captured := customHandler.messages()
	require.NotEmpty(t, captured)
	found := false
	// we're just testing logging here so one deterministic message is enough to confirm the
	// injected logger is wired up. The startup reconciliation scan always logs once at Init.
	for _, msg := range captured {
		if strings.Contains(msg, "startup reconciliation scan complete") {
			found = true
			break
		}
	}

	require.True(t, found, "Expected log message not found in output")
}

func TestReconciliationToleratesMalformedPendingMessage(t *testing.T) {
	ctx := context.Background()
	redisContainer := setupSuite(t)

	redisClient := newRedisClient(redisContainer)

	// Prepare an existing group with a malformed pending LBS message owned by a (now absent)
	// bootstrap consumer. The reconciliation scan must tolerate it (ack + drop) rather than crash.
	groupRes := redisClient.XGroupCreateMkStream(ctx, "consumer-input", "consumer-group", "$")
	require.NoError(t, groupRes.Err())

	msgID, err := redisClient.XAdd(ctx, &redisgo.XAddArgs{
		Stream: "consumer-input",
		Values: map[string]any{
			configs.LBSInput: "not-json",
		},
	}).Result()
	require.NoError(t, err)
	require.NotEmpty(t, msgID)

	readRes := redisClient.XReadGroup(ctx, &redisgo.XReadGroupArgs{
		Group:    "consumer-group",
		Consumer: "bootstrap-consumer",
		Streams:  []string{"consumer-input", ">"},
		Count:    1,
		Block:    time.Second,
	})
	require.NoError(t, readRes.Err())
	require.Len(t, readRes.Val(), 1)
	require.Len(t, readRes.Val()[0].Messages, 1)

	// fast recovery so the malformed pending message becomes eligible and is processed by a scan
	consumer, _ := createConsumerWithRecovery("111", redisContainer)
	opChan, err := consumer.Init(ctx)
	require.NoError(t, err, "init should continue even when a pending message is malformed")
	require.NotNil(t, opChan)

	// Wait long enough for the malformed message to exceed MinIdleTime and be scanned.
	require.Eventually(t, func() bool {
		pending := redisClient.XPending(ctx, "consumer-input", "consumer-group")
		return pending.Err() == nil && pending.Val().Count == 0
	}, 10*time.Second, 250*time.Millisecond, "malformed pending message should be acked and dropped by the scan")

	// Verify startup continued by successfully processing a new valid stream.
	addNStreamsToLBS(t, redisContainer, 1)

	select {
	case notif, ok := <-opChan:
		require.True(t, ok)
		require.Equal(t, notifs.StreamAdded, notif.Type)
		require.Equal(t, "session0", notif.Payload.DataStreamName)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for stream added notification")
	}

	err = consumer.Done(ctx)
	require.NoError(t, err)
	_, ok := <-opChan
	require.False(t, ok)
}

// waitForLBSReaders waits until n clients are blocked in XREADGROUP on the node that serves the LBS
// stream. Redis hands each new LBS entry to a consumer that is already blocked, so a test that adds
// entries before every consumer is reading can see one consumer take all of them. Redis does not list
// a blocked consumer in XINFO CONSUMERS until it is served, so the check counts blocked clients.
func waitForLBSReaders(t *testing.T, redisContainer *testRedis, n int) {
	t.Helper()
	ctx := context.Background()
	client := newRedisClient(redisContainer)
	defer func() { _ = client.Close() }()

	var node *redisgo.Client
	switch c := client.(type) {
	case *redisgo.ClusterClient:
		var err error
		node, err = c.MasterForKey(ctx, "consumer"+configs.InputSuffix)
		require.NoError(t, err)
	case *redisgo.Client:
		node = c
	default:
		t.Fatalf("unexpected client type %T", client)
	}

	waitUntil(t, 10*time.Second, 10*time.Millisecond, func() (bool, string) {
		list, err := node.ClientList(ctx).Result()
		if err != nil {
			return false, err.Error()
		}
		blocked := 0
		for _, line := range strings.Split(list, "\n") {
			fields := strings.Fields(line)
			isBlocked, isRead := false, false
			for _, f := range fields {
				if v, ok := strings.CutPrefix(f, "flags="); ok && strings.Contains(v, "b") {
					isBlocked = true
				}
				if f == "cmd=xreadgroup" {
					isRead = true
				}
			}
			if isBlocked && isRead {
				blocked++
			}
		}
		if blocked < n {
			return false, fmt.Sprintf("%d of %d consumers blocked in XREADGROUP", blocked, n)
		}
		return true, ""
	}, "LBS readers ready")
}

func addNStreamsToLBS(t *testing.T, redisContainer *testRedis, n int) {
	stringify := func(name string, i int) string {
		return fmt.Sprintf("%s%d", name, i)
	}

	producer := newRedisClient(redisContainer)
	defer producer.Close()

	for i := 0; i < n; i++ {
		lbsMsg, err := json.Marshal(notifs.LBSInputMessage{
			DataStreamName: stringify("session", i),
			Info: map[string]interface{}{
				stringify("key", i): stringify("value", i),
			},
		})
		require.NoError(t, err)

		_, err = producer.XAdd(context.Background(), &redisgo.XAddArgs{
			Stream: "consumer-input",
			Values: map[string]any{
				configs.LBSInput: string(lbsMsg),
			},
		}).Result()
		require.NoError(t, err, "failed to add stream %d", i)
	}
}

func createConsumer(name string, redisContainer *testRedis, opts ...impl.RecoverableRedisOption) (types.RedisStreamClient, *testMetricsRecorder) {
	_ = os.Setenv("POD_NAME", name)
	// create a new redis client
	// always override config for tests
	rec := &testMetricsRecorder{}
	opts = append(opts, redisContainer.clientOptions()...)
	opts = append(opts, impl.WithForceConfigOverride(),
		impl.WithKspChanSize(500),
		impl.WithKspChanTimeout(2*time.Minute),
		impl.WithLBSRecoveryCount(500),
		impl.WithOutputChanSize(500),
		impl.WithMetricsRecorder(rec))
	rc := newRedisClient(redisContainer)
	relredis, err := impl.NewRedisStreamClient(rc, "consumer", opts...)
	if err != nil {
		return nil, rec
	}
	return &trackedClient{RedisStreamClient: relredis, env: redisContainer, rc: rc}, rec
}

// crash simulates the consumer's process dying: besides the lock heartbeat stopping (cancel the
// context passed to Init), its Redis connections are torn down. Canceling the context alone is not
// enough, because the consumer's blocked XREADGROUP stays parked on the server and would swallow the
// next message added to the LBS stream, such as the re-queue of its own dead work.
func crash(client types.RedisStreamClient) {
	if tc, ok := client.(*trackedClient); ok {
		_ = tc.rc.Close()
	}
}

// trackedClient makes sure the client is stopped when the test ends, even if the test never calls
// Done or cancels the context it passed to Init (see testRedis.cancels).
type trackedClient struct {
	types.RedisStreamClient
	env *testRedis
	rc  redisgo.UniversalClient
}

func (c *trackedClient) Init(ctx context.Context) (<-chan notifs.RecoverableRedisNotification, error) {
	ctx, cancel := context.WithCancel(ctx)
	c.env.trackCancel(cancel)
	return c.RedisStreamClient.Init(ctx)
}

// fastRecoveryConfig returns a RecoveryConfig with short timers so that the periodic reconciliation
// scan recovers dead-consumer work within test timeouts. MinIdleTime is kept comfortably larger than
// the heartbeat interval (2s) so a live consumer's lock is always present before a message becomes
// eligible for recovery, avoiding spurious re-queues of actively-processed streams.
func fastRecoveryConfig() impl.RecoveryConfig {
	cfg := impl.DefaultRecoveryConfig()
	cfg.ReconciliationInterval = 1 * time.Second
	cfg.MinIdleTime = 3 * time.Second
	cfg.BatchSize = 1000
	return cfg
}

// createConsumerWithRecovery is like createConsumer but enables the fast reconciliation scan. Use it
// for tests that exercise scan-based recovery of dead consumers.
func createConsumerWithRecovery(name string, redisContainer *testRedis, opts ...impl.RecoverableRedisOption) (types.RedisStreamClient, *testMetricsRecorder) {
	opts = append(opts, impl.WithRecoveryConfig(fastRecoveryConfig()))
	return createConsumer(name, redisContainer, opts...)
}

func listenToKsp(t *testing.T, outputChan <-chan notifs.RecoverableRedisNotification, consumers map[int]types.RedisStreamClient, i int) {
	for notif := range outputChan {
		switch notif.Type {
		case notifs.StreamExpired:
			require.NotNil(t, notif)
			streamThatExpired := notif.Payload.DataStreamName
			require.Contains(t, streamThatExpired, "session")
			err := consumers[i].Claim(context.Background(), notif.Payload)
			if err != nil {
				continue
			}
		}
	}
}
