package tracer

import (
	"time"

	"github.com/streamingfast/dummy-blockchain/types"
)

type Tracer interface {
	Initialize(version string) error

	// OnBlockStart is called when the execution of a block starts. firstSeenAt is the moment the
	// node first had the block (here, when it was received from the block producer), before any
	// processing.
	OnBlockStart(header *types.BlockHeader, firstSeenAt time.Time)

	// OnFlashBlockStart is OnBlockStart for a flash block (partial block).
	OnFlashBlockStart(header *types.BlockHeader, firstSeenAt time.Time)

	OnCommitmentSignal(sig *types.Signal)

	OnTrxStart(trx *types.Transaction)

	OnTrxEvent(trxHash string, event *types.Event)

	OnTrxEnd(trx *types.Transaction)

	OnBlockEnd(blk *types.Block, finalBlockHeader *types.BlockHeader)

	OnFlashBlockEnd(blk *types.Block, finalBlockHeader *types.BlockHeader, idx int32)
}
