package interop

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Block is a block as the Engine API has it: the execution payload and what goes with it.
type Block struct {
	Hash             common.Hash
	Number           uint64
	Time             uint64
	ParentBeaconRoot common.Hash
	Payload          json.RawMessage // the execution payload
	Requests         json.RawMessage // the execution requests of Prague
}

// ForkchoiceState is the head, safe and finalized block the consensus client tells a node.
type ForkchoiceState struct {
	Head      common.Hash `json:"headBlockHash"`
	Safe      common.Hash `json:"safeBlockHash"`
	Finalized common.Hash `json:"finalizedBlockHash"`
}

// PayloadStatus is the answer of newPayload and forkchoiceUpdated.
type PayloadStatus struct {
	Status          string       `json:"status"`
	LatestValidHash *common.Hash `json:"latestValidHash"`
	ValidationError *string      `json:"validationError"`
}

func (s PayloadStatus) String() string {
	if s.ValidationError != nil {
		return s.Status + " (" + *s.ValidationError + ")"
	}
	return s.Status
}

// BuildBlock makes the node build a block on top of parent (a payload of Prague, with the transactions of its
// pool, after the wait), imports it into the node and makes it the head: what a consensus client does when it is the proposer.
func (r *RPC) BuildBlock(ctx context.Context, parent common.Hash, timestamp uint64, feeRecipient common.Address, wait time.Duration) (*Block, error) {
	var root common.Hash // the beacon block root of the parent: any value does for a chain without a beacon chain
	attrs := map[string]interface{}{
		"timestamp":             hexutil.Uint64(timestamp),
		"prevRandao":            common.Hash{},
		"suggestedFeeRecipient": feeRecipient,
		"withdrawals":           []interface{}{},
		"parentBeaconBlockRoot": root,
	}
	var fcu struct {
		PayloadStatus PayloadStatus  `json:"payloadStatus"`
		PayloadID     *hexutil.Bytes `json:"payloadId"`
	}
	state := ForkchoiceState{Head: parent, Safe: parent, Finalized: parent}
	if err := r.Call(ctx, &fcu, "engine_forkchoiceUpdatedV3", state, attrs); err != nil {
		return nil, err
	}
	if fcu.PayloadStatus.Status != "VALID" || fcu.PayloadID == nil {
		return nil, fmt.Errorf("forkchoiceUpdated with attributes: %s", fcu.PayloadStatus)
	}
	// the node fills the payload with the transactions of its pool while it is built: a payload asked for at once
	// may be empty. A consensus client waits for the slot, which is the wait here: a second for a block which has to
	// have its transactions, much less for one which may be empty.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(wait):
	}
	var built struct {
		Payload  json.RawMessage `json:"executionPayload"`
		Requests json.RawMessage `json:"executionRequests"`
	}
	if err := r.Call(ctx, &built, "engine_getPayloadV4", fcu.PayloadID); err != nil {
		return nil, err
	}
	blk, err := decodeBlock(built.Payload, built.Requests, root)
	if err != nil {
		return nil, err
	}
	status, err := r.NewPayload(ctx, blk)
	if err != nil {
		return nil, err
	}
	if status.Status != "VALID" {
		return nil, fmt.Errorf("newPayload of the block it built: %s", status)
	}
	if status, err = r.SetHead(ctx, blk.Hash); err != nil || status.Status != "VALID" {
		return nil, fmt.Errorf("forkchoiceUpdated to the new block: %s %v", status, err)
	}
	return blk, nil
}

func decodeBlock(payload, requests json.RawMessage, root common.Hash) (*Block, error) {
	var head struct {
		Hash   common.Hash    `json:"blockHash"`
		Number hexutil.Uint64 `json:"blockNumber"`
		Time   hexutil.Uint64 `json:"timestamp"`
	}
	if err := json.Unmarshal(payload, &head); err != nil {
		return nil, err
	}
	return &Block{Hash: head.Hash, Number: uint64(head.Number), Time: uint64(head.Time), ParentBeaconRoot: root, Payload: payload, Requests: requests}, nil
}

// NewPayload gives a block to the node (newPayloadV4).
func (r *RPC) NewPayload(ctx context.Context, b *Block) (PayloadStatus, error) {
	var status PayloadStatus
	err := r.Call(ctx, &status, "engine_newPayloadV4", b.Payload, []common.Hash{}, b.ParentBeaconRoot, b.Requests)
	return status, err
}

// SetHead makes the block the head, safe and finalized of the node (forkchoiceUpdatedV3 without attributes). A node
// which does not have the block yet starts to fetch it from its peers and answers SYNCING.
func (r *RPC) SetHead(ctx context.Context, hash common.Hash) (PayloadStatus, error) {
	var fcu struct {
		PayloadStatus PayloadStatus `json:"payloadStatus"`
	}
	err := r.Call(ctx, &fcu, "engine_forkchoiceUpdatedV3", ForkchoiceState{Head: hash, Safe: hash, Finalized: hash}, nil)
	return fcu.PayloadStatus, err
}

// BlockByNumber returns the block of the node as the Engine API has it ("latest" for the head).
func (r *RPC) BlockByNumber(ctx context.Context, number string) (*Block, error) {
	var raw struct {
		Hash   common.Hash    `json:"hash"`
		Number hexutil.Uint64 `json:"number"`
		Time   hexutil.Uint64 `json:"timestamp"`
	}
	if err := r.Call(ctx, &raw, "eth_getBlockByNumber", number, false); err != nil {
		return nil, err
	}
	return &Block{Hash: raw.Hash, Number: uint64(raw.Number), Time: uint64(raw.Time)}, nil
}

// HeadNumber is the number of the head block of the node.
func (r *RPC) HeadNumber(ctx context.Context) (uint64, error) {
	var n hexutil.Uint64
	err := r.Call(ctx, &n, "eth_blockNumber")
	return uint64(n), err
}

// WaitHead waits until the head of the node is at least the number, and returns the head.
func (r *RPC) WaitHead(ctx context.Context, number uint64, timeout time.Duration) (*Block, error) {
	deadline := time.Now().Add(timeout)
	for {
		if n, err := r.HeadNumber(ctx); err == nil && n >= number {
			return r.BlockByNumber(ctx, "latest")
		}
		if time.Now().After(deadline) {
			n, _ := r.HeadNumber(ctx)
			return nil, fmt.Errorf("the head is block %d after %v, want %d", n, timeout, number)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
