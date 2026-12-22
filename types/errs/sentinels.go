package errs

import "errors"

// Config validation
var (
	ErrInvalidIdleTime       = errors.New("invalid heartbeat interval value: must be >0 and <2*heartbeat interval")
	ErrInvalidRecoveryCount  = errors.New("invalid recovery count: must be non-zero positive integer")
	ErrInvalidKspChanSize    = errors.New("invalid ksp chan size: must be non-zero positive integer")
	ErrInvalidKspChanTimeout = errors.New("invalid ksp chan timeout: must be >= 1 min")
	ErrInvalidOutputChanSize = errors.New("invalid output chan size: must be non-zero positive integer")
	ErrPodConfigMissing      = errors.New("pod name or pod IP is missing")
	ErrInvalidRecoveryConfig = errors.New("invalid recovery config")
	ErrClusterClientRequired = errors.New("ClusterModeOSS requires a *redis.ClusterClient")
	// ErrUnsupportedClientType is returned by Init for a Redis client that is neither a *redis.Client
	// nor a *redis.ClusterClient (for example *redis.Ring): the LBS read needs a connection pinned to
	// the node that serves the LBS stream.
	ErrUnsupportedClientType = errors.New("redis client must be a *redis.Client or a *redis.ClusterClient")
	// ErrClientCommandNotPermitted is returned by Init when the Redis user may not run CLIENT ID or
	// CLIENT UNBLOCK on the node that serves the LBS stream. The LBS reader needs both: CLIENT ID to
	// identify its dedicated connection, and CLIENT UNBLOCK to interrupt its blocking read on
	// shutdown. CLIENT ID is in the @connection ACL category, CLIENT UNBLOCK in @admin and
	// @connection.
	ErrClientCommandNotPermitted = errors.New("redis user may not run CLIENT ID or CLIENT UNBLOCK")
	// ErrPoolTooSmall is returned by Init when the Redis client's connection pool (per node, for a
	// *redis.ClusterClient) holds fewer than two connections. The LBS reader keeps one connection for
	// its blocking read until the client stops, so a pool of one leaves none for taking locks,
	// acknowledging messages or the reconciliation scan.
	ErrPoolTooSmall = errors.New("redis client's PoolSize must be at least 2: the LBS reader keeps one connection")

	ErrKeyspaceNotifsAllMastersFailed = errors.New("failed to enable keyspace notifications on every master")
)

// Input validation
var (
	ErrInvalidKeyForLBSMessage  = errors.New("invalid key for LBS; must be `lbs-input`")
	ErrInvalidLBSMessage        = errors.New("invalid or malformed LBS message")
	ErrNoDatastreamInLBSMessage = errors.New("lbs message does not have data stream name")
)

// Internal state
var (
	ErrAlreadyClaimed                = errors.New("already claimed")
	ErrDataStreamNotFound            = errors.New("data stream not found")
	ErrExistingConfigWithoutOverride = errors.New("existing configuration detected without force override option")
	// ErrClusterNotSettled is returned by ReinitTopology when the cluster's nodes do not yet agree on
	// the topology (or a node reports cluster_state other than ok). The client has changed nothing; wait
	// for the cluster to settle and call ReinitTopology again.
	ErrClusterNotSettled = errors.New("redis cluster is not settled")
)
