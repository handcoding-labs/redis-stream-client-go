package errs

import "fmt"

type RedisOp string

const (
	OpEnableKeyspaceNotification RedisOp = "enabling keyspace notifications"
	OpGetUnackedMessages         RedisOp = "getting unacked messages from LBS"
	OpProcessLBSMessages         RedisOp = "processing LBS messages"
	OpCreateLBSStream            RedisOp = "creating LBS stream"
	OpClaimStream                RedisOp = "claiming stream"
	OpReadClaimedStream          RedisOp = "reading result from claimed stream"
	OpAckStream                  RedisOp = "acknowledging stream"
	OpDelStream                  RedisOp = "deleting stream"
	OpClosePubSub                RedisOp = "closing redis pubsub"
	OpReconcile                  RedisOp = "reconciling pending LBS messages"
	OpXPending                   RedisOp = "reading pending LBS messages"
	OpReQueue                    RedisOp = "re-queuing LBS message"
	OpRouteDLQ                   RedisOp = "routing message to DLQ"
	OpReinitTopology             RedisOp = "reinitializing for cluster topology"
	OpCheckClientCommands        RedisOp = "checking that CLIENT ID and CLIENT UNBLOCK are permitted"
)

func (op RedisOp) String() string {
	return string(op)
}

type RedisErr struct {
	Op  RedisOp
	Err error
}

func NewRedisError(op RedisOp, err error) error {
	return &RedisErr{Op: op, Err: err}
}

func (e *RedisErr) Error() string {
	return fmt.Sprintf("redis error during operation [%s]: %v", e.Op.String(), e.Err)
}

func (e *RedisErr) Unwrap() error {
	return e.Err
}
