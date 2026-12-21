package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	redisgo "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/handcoding-labs/redis-stream-client-go/configs"
	"github.com/handcoding-labs/redis-stream-client-go/notifs"
)

// restartableNode captures what is needed to start a cluster node again after it has been killed:
// the server binary and the settings it was started with. Only a node on this machine (as started
// by test/scripts/redis-cluster.sh) can be restarted.
type restartableNode struct {
	addr       string
	executable string
	args       []string
}

// captureRestartableNode reads node's binary and settings, or skips the test if the node cannot be
// restarted from here.
func captureRestartableNode(t *testing.T, node *redisgo.Client) restartableNode {
	t.Helper()
	ctx := context.Background()
	addr := node.Options().Addr

	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		t.Skipf("%s is not on this machine, so it cannot be restarted after the hard kill", addr)
	}

	info, err := node.Info(ctx, "server").Result()
	require.NoError(t, err)
	var executable string
	for _, line := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "executable:"); ok {
			executable = v
		}
	}
	if _, serr := os.Stat(executable); serr != nil {
		found, lerr := exec.LookPath(filepath.Base(executable))
		if lerr != nil {
			t.Skipf("redis-server binary of %s (%q) not found here, so it cannot be restarted", addr, executable)
		}
		executable = found
	}

	args := []string{"--port", port, "--daemonize", "yes", "--cluster-enabled", "yes"}
	for _, key := range []string{"bind", "dir", "logfile", "pidfile", "cluster-config-file",
		"cluster-node-timeout", "appendonly", "save", "protected-mode"} {
		vals, gerr := node.ConfigGet(ctx, key).Result()
		require.NoError(t, gerr)
		v, ok := vals[key]
		require.True(t, ok, "CONFIG GET %s", key)
		if key == "bind" {
			// may list several addresses separated by spaces
			args = append(args, "--bind")
			args = append(args, strings.Fields(v)...)
			continue
		}
		args = append(args, "--"+key, v)
	}
	return restartableNode{addr: addr, executable: executable, args: args}
}

func (n restartableNode) start(t *testing.T) {
	t.Helper()
	out, err := exec.Command(n.executable, n.args...).CombinedOutput()
	require.NoError(t, err, "restart %s: %s", n.addr, out)
	c := redisgo.NewClient(&redisgo.Options{Addr: n.addr})
	defer func() { _ = c.Close() }()
	waitUntil(t, 30*time.Second, 100*time.Millisecond, func() (bool, string) {
		if err := c.Ping(context.Background()).Err(); err != nil {
			return false, err.Error()
		}
		return true, ""
	}, "restarted node "+n.addr+" did not answer")
}

// addLBSStream adds one LBS message for dataStream, retrying while the cluster is still converging.
func addLBSStream(t *testing.T, cl *testRedis, dataStream string) {
	t.Helper()
	producer := newRedisClient(cl)
	defer func() { _ = producer.Close() }()

	msg, err := json.Marshal(notifs.LBSInputMessage{DataStreamName: dataStream, Info: map[string]any{"k": "v"}})
	require.NoError(t, err)
	waitUntil(t, 30*time.Second, 200*time.Millisecond, func() (bool, string) {
		err := producer.XAdd(context.Background(), &redisgo.XAddArgs{
			Stream: "consumer-input",
			Values: map[string]any{configs.LBSInput: string(msg)},
		}).Err()
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, "XADD to the LBS stream")
}

// notifRecorder keeps every notification received, in order.
type notifRecorder struct {
	mu   sync.Mutex
	msgs []notifs.RecoverableRedisNotification
}

func recordNotifs(ch <-chan notifs.RecoverableRedisNotification) *notifRecorder {
	r := &notifRecorder{}
	go func() {
		for msg := range ch {
			r.mu.Lock()
			r.msgs = append(r.msgs, msg)
			r.mu.Unlock()
		}
	}()
	return r
}

func (r *notifRecorder) find(typ notifs.NotificationType, dataStream string) (notifs.RecoverableRedisNotification, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.msgs {
		if m.Type == typ && (dataStream == "" || m.Payload.DataStreamName == dataStream) {
			return m, true
		}
	}
	return notifs.RecoverableRedisNotification{}, false
}

// readerBlockedOn reports whether a client is parked in XREADGROUP on node.
func readerBlockedOn(node *redisgo.Client) (bool, string) {
	list, err := node.ClientList(context.Background()).Result()
	if err != nil {
		return false, err.Error()
	}
	for _, line := range strings.Split(list, "\n") {
		if strings.Contains(line, "cmd=xreadgroup") && strings.Contains(line, "flags=b") {
			return true, ""
		}
	}
	return false, "no client is blocked in XREADGROUP on " + node.Options().Addr
}

// TestOSSClusterLBSReaderSurvivesHardKillOfMaster hard-kills (SHUTDOWN NOSAVE) the master serving the
// LBS stream while the consumer is blocked reading it. The cluster promotes the replica only after
// cluster-node-timeout plus an election, which takes longer than the consumer's MaxRetries quick
// retries. The reader must keep retrying through the failover, re-pin to the promoted master and
// deliver the next LBS message, without terminating the stream.
//
// The killed node is restarted afterwards (it rejoins as a replica), so the test only runs against
// a cluster whose nodes run on this machine, such as test/scripts/redis-cluster.sh starts.
func TestOSSClusterLBSReaderSurvivesHardKillOfMaster(t *testing.T) {
	cl := requireCluster(t)
	ctx := context.Background()

	cluster := cl.newClusterClient(t)
	t.Cleanup(func() { _ = cluster.Close() })

	nodes := clusterNodeClients(t, cluster)
	waitUntil(t, 60*time.Second, 200*time.Millisecond, func() (bool, string) { return clusterSettled(nodes) },
		"the cluster did not settle before the test")
	cluster.ReloadState(ctx)

	const lbsKey = "consumer-input"
	slot, err := cluster.ClusterKeySlot(ctx, lbsKey).Result()
	require.NoError(t, err)
	// Right after the cluster is created, the node asked may not list the shard's replica yet, so
	// wait for it rather than checking once.
	var shard clusterShard
	waitUntil(t, 30*time.Second, 200*time.Millisecond, func() (bool, string) {
		shard = clusterShard{}
		for _, s := range clusterShards(t, cluster) {
			if int(slot) >= s.start && int(slot) <= s.end {
				shard = s
			}
		}
		if shard.master == "" {
			return false, fmt.Sprintf("no shard serves slot %d", slot)
		}
		return len(shard.replicas) > 0, "the LBS shard has no replica to fail over to"
	}, "the LBS shard and its replica")
	master, replica := nodeClient(t, shard.master), nodeClient(t, shard.replicas[0])
	victim := captureRestartableNode(t, master)

	client, _ := createConsumer("111", cl)
	opChan, err := client.Init(ctx)
	require.NoError(t, err)
	got := recordNotifs(opChan)

	// the reader works before the kill
	addLBSStream(t, cl, "before-kill")
	waitUntil(t, 15*time.Second, 50*time.Millisecond, func() (bool, string) {
		_, ok := got.find(notifs.StreamAdded, "before-kill")
		return ok, "StreamAdded for before-kill not received"
	}, "the first LBS message was not delivered")

	waitUntil(t, 15*time.Second, 50*time.Millisecond, func() (bool, string) { return readerBlockedOn(master) },
		"the reader did not block on the LBS master")

	// Restart the killed node however the test ends, and wait for it to rejoin, so that the tests
	// that follow find a complete cluster. It comes back as a replica of the promoted node.
	killed := false
	t.Cleanup(func() {
		if !killed {
			return
		}
		victim.start(t)
		waitUntil(t, 120*time.Second, 200*time.Millisecond, func() (bool, string) { return clusterSettled(nodes) },
			"the cluster did not settle after the killed master was restarted")
	})

	killedAt := time.Now()
	killed = true
	_ = master.Do(ctx, "SHUTDOWN", "NOSAVE").Err() //nolint:errcheck // the server closes the connection without replying
	noteElection(replica.Options().Addr)

	waitUntil(t, 90*time.Second, 100*time.Millisecond, func() (bool, string) {
		if isMaster(replica) {
			return true, ""
		}
		return false, replica.Options().Addr + " has not been promoted yet"
	}, "the replica was not promoted after the master was killed")
	promotedAfter := time.Since(killedAt)
	t.Logf("replica promoted %v after the kill", promotedAfter.Round(time.Millisecond))

	addLBSStream(t, cl, "after-kill")
	waitUntil(t, 30*time.Second, 50*time.Millisecond, func() (bool, string) {
		if m, ok := got.find(notifs.StreamTerminated, ""); ok {
			t.Fatalf("the stream was terminated during the failover: %+v", m.Payload)
		}
		_, ok := got.find(notifs.StreamAdded, "after-kill")
		return ok, "StreamAdded for after-kill not received"
	}, "the LBS message added after the failover was not delivered")
	t.Logf("first LBS message after the kill delivered %v after the kill", time.Since(killedAt).Round(time.Millisecond))

	waitUntil(t, 15*time.Second, 50*time.Millisecond, func() (bool, string) { return readerBlockedOn(replica) },
		"the reader did not re-pin to the promoted master")

	require.NoError(t, client.Done(ctx))
}
