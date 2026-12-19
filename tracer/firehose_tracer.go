package tracer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/sirupsen/logrus"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	pbacme "github.com/streamingfast/dummy-blockchain/pb/sf/acme/type/v1"
	"github.com/streamingfast/dummy-blockchain/types"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Protocol4_0 is the Firehose protocol version where each block is sent as a `sf.bstream.v1.Block`
// envelope wrapping the chain block, see [FirehoseTracer.printBlock4].
const Protocol4_0 = "4.0"

// NodeName is the node name advertised in the protocol 4.0 "FIRE INIT" line.
const NodeName = "dummy-blockchain"

// finalFlashBlockOffset is added to the flash block index by the engine to flag the last flash
// block of a block (e.g. 1004 is the final flash block with index 4).
const finalFlashBlockOffset = 1000

var _ Tracer = &FirehoseTracer{}

type FirehoseTracer struct {
	// NodeVersion is the node version advertised in the protocol 4.0 "FIRE INIT" line, optional.
	NodeVersion string

	// Output is where the Firehose lines are written, standard output when nil.
	Output io.Writer

	protocol             string
	activeBlock          *pbacme.Block
	activeTrx            *pbacme.Transaction
	activeBlockStartedAt time.Time
	activeBlockFirstSeen time.Time
	withFlashBlocks      bool
}

func (t *FirehoseTracer) output() io.Writer {
	if t.Output == nil {
		return os.Stdout
	}
	return t.Output
}

// Initialize implements Tracer.
func (t *FirehoseTracer) Initialize(version string) error {
	t.protocol = version

	if version == Protocol4_0 {
		line, err := protocolInitLine(NodeName, t.NodeVersion)
		if err != nil {
			return err
		}

		fmt.Fprint(t.output(), line)
		return nil
	}

	if version == "3.1" {
		t.withFlashBlocks = true
	}
	fmt.Fprintf(t.output(), "FIRE INIT %s %s\n", version, new(pbacme.Block).ProtoReflect().Descriptor().FullName())
	return nil
}

// protocolInitLine renders the protocol 4.0 "FIRE INIT" line. The features are left to their
// defaults (inline transport on standard output, BASE64 encoding, no compression), only the node
// info is set, when both its name and version are known.
func protocolInitLine(nodeName, nodeVersion string) (string, error) {
	init := &pbbstream.ProtocolInit{}
	if nodeName != "" && nodeVersion != "" {
		init.Info = &pbbstream.Info{Node: &pbbstream.NodeInfo{Name: nodeName, Version: nodeVersion}}
	}

	if err := init.Validate(); err != nil {
		return "", fmt.Errorf("invalid protocol init: %w", err)
	}

	encoded, err := protojson.Marshal(init)
	if err != nil {
		return "", fmt.Errorf("marshal protocol init: %w", err)
	}

	// protojson output is deliberately unstable (random spaces), compact it to a single stable line.
	var compact bytes.Buffer
	if err := json.Compact(&compact, encoded); err != nil {
		return "", fmt.Errorf("compact protocol init: %w", err)
	}

	return fmt.Sprintf("FIRE INIT %s %s\n", Protocol4_0, compact.String()), nil
}

// OnBlockEnd implements Tracer.
func (t *FirehoseTracer) OnBlockEnd(blk *types.Block, finalBlockHeader *types.BlockHeader) {
	t.endBlock(0)
}

// OnFlashBlockEnd implements Tracer.
func (t *FirehoseTracer) OnFlashBlockEnd(blk *types.Block, finalBlockHeader *types.BlockHeader, flashBlockIndex int32) {
	t.endBlock(flashBlockIndex)
}

// endBlock prints the active block, a flash block when flashBlockIndex is not 0, and resets the
// active block state.
func (t *FirehoseTracer) endBlock(flashBlockIndex int32) {
	if t.activeBlock == nil {
		panic(fmt.Errorf("no active block, something is wrong in the tracer call order"))
	}

	if t.protocol == Protocol4_0 {
		t.printBlock4(flashBlockIndex)
	} else {
		header := t.activeBlock.Header

		blockPayload, err := proto.Marshal(t.activeBlock)
		if err != nil {
			panic(fmt.Errorf("unable to marshal block: %w", err))
		}

		logrus.WithField("proto_size", len(blockPayload)).Debug("marshalled block to proto")

		t.printBlock(header, header.GetPreviousNum(), header.GetPreviousHash(), base64.StdEncoding.EncodeToString(blockPayload), flashBlockIndex)
	}

	t.activeBlock = nil
	t.activeTrx = nil
	t.activeBlockStartedAt = time.Time{}
	t.activeBlockFirstSeen = time.Time{}
}

// printBlock4 prints the active block as a protocol 4.0 line:
//
//	FIRE BLOCK <envelope_len> <base64(envelope)>
//
// The envelope is a `sf.bstream.v1.Block` carrying the block metadata, the chain block as its
// `payload` and the tracer timings in its trailer. Flash blocks use `partial_index` and
// `last_partial` instead of the `+1000` index of protocol 3.1.
func (t *FirehoseTracer) printBlock4(flashBlockIndex int32) {
	emittedAt := time.Now()
	header := t.activeBlock.Header

	payload, err := anypb.New(t.activeBlock)
	if err != nil {
		panic(fmt.Errorf("unable to wrap block in Any: %w", err))
	}

	partialIndex, lastPartial := flashBlockIndex, false
	if flashBlockIndex >= finalFlashBlockOffset {
		partialIndex, lastPartial = flashBlockIndex-finalFlashBlockOffset, true
	}

	envelope := &pbbstream.Block{
		Number:       header.Height,
		Id:           header.Hash,
		ParentId:     header.GetPreviousHash(),
		ParentNum:    header.GetPreviousNum(),
		Timestamp:    timestamppb.New(time.Unix(0, header.Timestamp)),
		LibNum:       header.FinalNum,
		Payload:      payload,
		PartialIndex: partialIndex,
		LastPartial:  lastPartial,
		Trailer: &pbbstream.BlockTrailer{
			Timings: &pbbstream.BlockTimings{
				FirstSeenAt: timestamppb.New(t.activeBlockFirstSeen),
				StartedAt:   timestamppb.New(t.activeBlockStartedAt),
				EmittedAt:   timestamppb.New(emittedAt),
			},
		},
	}

	if err := envelope.Validate(); err != nil {
		panic(fmt.Errorf("invalid block envelope: %w", err))
	}

	data, err := proto.Marshal(envelope)
	if err != nil {
		panic(fmt.Errorf("unable to marshal block envelope: %w", err))
	}

	logrus.WithField("proto_size", len(data)).Debug("marshalled block envelope to proto")

	fmt.Fprintf(t.output(), "FIRE BLOCK %d %s\n", len(data), base64.StdEncoding.EncodeToString(data))
}

func (t *FirehoseTracer) printBlock(header *pbacme.BlockHeader, prevNum uint64, prevHash string, blockPayload string, flashBlockIndex int32) {
	now := time.Now()
	if t.withFlashBlocks {
		fmt.Fprintf(t.output(), "FIRE BLOCK %d %d %s %d %s %d %d %s\n",
			header.Height,
			flashBlockIndex,
			header.Hash,
			prevNum,
			prevHash,
			header.FinalNum,
			now.UnixNano(), //override timestamp so we can see the real time of block propagation through substreams stack
			blockPayload,
		)
	} else {
		fmt.Fprintf(t.output(), "FIRE BLOCK %d %s %d %s %d %d %s\n",
			header.Height,
			header.Hash,
			prevNum,
			prevHash,
			header.FinalNum,
			now.UnixNano(), //override timestamp so we can see the real time of block propagation through substreams stack
			blockPayload,
		)
	}
}

// OnFlashBlockStart implements Tracer.
func (t *FirehoseTracer) OnFlashBlockStart(header *types.BlockHeader, firstSeenAt time.Time) {
	t.OnBlockStart(header, firstSeenAt)
}

// OnBlockStart implements Tracer.
func (t *FirehoseTracer) OnBlockStart(header *types.BlockHeader, firstSeenAt time.Time) {
	if t.activeBlock != nil {
		panic(fmt.Errorf("block already started, something is wrong in the tracer call order"))
	}

	t.activeBlockStartedAt = time.Now()
	t.activeBlockFirstSeen = firstSeenAt
	if firstSeenAt.IsZero() {
		// Accepted by the protocol when the node cannot observe anything earlier
		t.activeBlockFirstSeen = t.activeBlockStartedAt
	}

	t.activeBlock = &pbacme.Block{
		Header: &pbacme.BlockHeader{
			Height:    header.Height,
			Hash:      header.Hash,
			FinalNum:  header.FinalNum,
			FinalHash: header.FinalHash,
			Timestamp: header.Timestamp.UnixNano(),
		},
	}

	if header.PrevHash != nil && header.PrevNum != nil {
		t.activeBlock.Header.PreviousNum = header.PrevNum
		t.activeBlock.Header.PreviousHash = header.PrevHash
	}
}

func (t *FirehoseTracer) OnCommitmentSignal(sig *types.Signal) {
	fmt.Fprintf(t.output(), "FIRE SIGNAL 1 %d %s %d\n",
		sig.BlockNumber,
		sig.BlockID,
		sig.CommitmentLevel,
	)
}

// OnTrxStart implements Tracer.
func (t *FirehoseTracer) OnTrxStart(trx *types.Transaction) {
	if t.activeTrx != nil {
		panic(fmt.Errorf("transaction already started, something is wrong in the tracer call order"))
	}

	t.activeTrx = &pbacme.Transaction{
		Type:     trx.Type,
		Hash:     trx.Hash,
		Sender:   trx.Sender,
		Receiver: trx.Receiver,
		Data:     trx.Data,
		GasUsed:  trx.GasUsed,
		Amount:   &pbacme.BigInt{Bytes: trx.Amount.Bytes()},
		Fee:      &pbacme.BigInt{Bytes: trx.Fee.Bytes()},
	}
}

// OnTrxEvent implements Tracer.
func (t *FirehoseTracer) OnTrxEvent(trxHash string, event *types.Event) {
	if t.activeTrx == nil {
		panic(fmt.Errorf("no active transaction, something is wrong in the tracer call order"))
	}

	pbEvent := &pbacme.Event{
		Type: event.Type,
	}

	if len(event.Attributes) > 0 {
		pbEvent.Attributes = make([]*pbacme.Attribute, len(event.Attributes))
		for i, attr := range event.Attributes {
			pbEvent.Attributes[i] = &pbacme.Attribute{
				Key:   attr.Key,
				Value: attr.Value,
			}
		}
	}

	t.activeTrx.Events = append(t.activeTrx.Events, pbEvent)
}

// OnTrxEnd implements Tracer.
func (t *FirehoseTracer) OnTrxEnd(trx *types.Transaction) {
	if t.activeTrx == nil {
		panic(fmt.Errorf("no active transaction, something is wrong in the tracer call order"))
	}

	t.activeTrx.Success = trx.Success

	t.activeBlock.Transactions = append(t.activeBlock.Transactions, t.activeTrx)
	t.activeTrx = nil
}
