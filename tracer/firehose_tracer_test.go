package tracer

import (
	"bytes"
	"encoding/base64"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	pbacme "github.com/streamingfast/dummy-blockchain/pb/sf/acme/type/v1"
	"github.com/streamingfast/dummy-blockchain/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestFirehoseTracer_Protocol4_Init(t *testing.T) {
	tests := []struct {
		name        string
		nodeVersion string
		expected    string
	}{
		{"with node version", "v1.2.3", `FIRE INIT 4.0 {"info":{"node":{"name":"dummy-blockchain","version":"v1.2.3"}}}` + "\n"},
		{"without node version", "", "FIRE INIT 4.0 {}\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &bytes.Buffer{}
			tracer := &FirehoseTracer{NodeVersion: tt.nodeVersion, Output: out}
			require.NoError(t, tracer.Initialize(Protocol4_0))

			assert.Equal(t, tt.expected, out.String())

			init := &pbbstream.ProtocolInit{}
			require.NoError(t, protojson.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(out.String(), "FIRE INIT 4.0 "), "\n")), init))
			require.NoError(t, init.Validate())
		})
	}
}

func TestFirehoseTracer_Protocol4_Block(t *testing.T) {
	blockTime := time.Unix(1_700_000_000, 123_000_000)
	firstSeenAt := time.Unix(1_800_000_000, 0)

	tests := []struct {
		name            string
		flashBlockIndex *int32
		firstSeenAt     time.Time
		expectedPartial int32
		expectedLast    bool
		expectFirstSeen bool
	}{
		{name: "full block", firstSeenAt: firstSeenAt, expectFirstSeen: true},
		{name: "full block without first seen"},
		{name: "partial flash block", flashBlockIndex: new(int32(2)), firstSeenAt: firstSeenAt, expectedPartial: 2, expectFirstSeen: true},
		{name: "last flash block", flashBlockIndex: new(int32(1004)), firstSeenAt: firstSeenAt, expectedPartial: 4, expectedLast: true, expectFirstSeen: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &bytes.Buffer{}
			tracer := &FirehoseTracer{Output: out}
			require.NoError(t, tracer.Initialize(Protocol4_0))
			out.Reset()

			header := &types.BlockHeader{
				Height:    10,
				Hash:      "block",
				PrevNum:   new(uint64(9)),
				PrevHash:  new("parent"),
				FinalNum:  8,
				FinalHash: "final",
				Timestamp: blockTime,
			}

			before := time.Now()
			if tt.flashBlockIndex != nil {
				tracer.OnFlashBlockStart(header, tt.firstSeenAt)
			} else {
				tracer.OnBlockStart(header, tt.firstSeenAt)
			}
			traceTransaction(tracer)
			if tt.flashBlockIndex != nil {
				tracer.OnFlashBlockEnd(nil, nil, *tt.flashBlockIndex)
			} else {
				tracer.OnBlockEnd(nil, nil)
			}
			after := time.Now()

			envelope := decodeBlock4Line(t, out.String())
			require.NoError(t, envelope.Validate())

			assert.Equal(t, uint64(10), envelope.Number)
			assert.Equal(t, "block", envelope.Id)
			assert.Equal(t, "parent", envelope.ParentId)
			assert.Equal(t, uint64(9), envelope.ParentNum)
			assert.Equal(t, uint64(8), envelope.LibNum)
			assert.True(t, blockTime.Equal(envelope.Timestamp.AsTime()))
			assert.Equal(t, tt.expectedPartial, envelope.PartialIndex)
			assert.Equal(t, tt.expectedLast, envelope.LastPartial)

			block := &pbacme.Block{}
			require.NoError(t, envelope.Payload.UnmarshalTo(block))
			assert.Equal(t, uint64(10), block.Header.Height)
			assert.Equal(t, blockTime.UnixNano(), block.Header.Timestamp)
			require.Len(t, block.Transactions, 1)
			assert.Equal(t, "trx", block.Transactions[0].Hash)
			assert.Equal(t, uint64(21_000), block.Transactions[0].GasUsed)
			require.Len(t, block.Transactions[0].Events, 1)

			timings := envelope.GetTrailer().GetTimings()
			require.NotNil(t, timings)
			assert.Nil(t, timings.ReceivedAt)

			startedAt, emittedAt := timings.StartedAt.AsTime(), timings.EmittedAt.AsTime()
			assert.WithinRange(t, startedAt, before, after)
			assert.WithinRange(t, emittedAt, startedAt, after)

			if tt.expectFirstSeen {
				assert.True(t, tt.firstSeenAt.Equal(timings.FirstSeenAt.AsTime()))
			} else {
				assert.True(t, startedAt.Equal(timings.FirstSeenAt.AsTime()))
			}
		})
	}
}

func TestFirehoseTracer_Protocol3_Unchanged(t *testing.T) {
	out := &bytes.Buffer{}
	tracer := &FirehoseTracer{Output: out}
	require.NoError(t, tracer.Initialize("3.1"))
	assert.Equal(t, "FIRE INIT 3.1 sf.acme.type.v1.Block\n", out.String())
	out.Reset()

	tracer.OnFlashBlockStart(&types.BlockHeader{Height: 10, Hash: "block", PrevNum: new(uint64(9)), PrevHash: new("parent"), FinalNum: 8}, time.Now())
	tracer.OnFlashBlockEnd(nil, nil, 1004)

	fields := strings.Fields(out.String())
	require.Len(t, fields, 10)
	assert.Equal(t, []string{"FIRE", "BLOCK", "10", "1004", "block", "9", "parent", "8"}, fields[:8])
}

func traceTransaction(tracer *FirehoseTracer) {
	trx := &types.Transaction{Type: "transfer", Hash: "trx", Amount: big.NewInt(1), Fee: big.NewInt(2), Success: true, GasUsed: 21_000}
	tracer.OnTrxStart(trx)
	tracer.OnTrxEvent(trx.Hash, &types.Event{Type: "event", Attributes: []types.Attribute{{Key: "k", Value: "v"}}})
	tracer.OnTrxEnd(trx)
}

// decodeBlock4Line decodes a "FIRE BLOCK <envelope_len> <base64(envelope)>" line.
func decodeBlock4Line(t *testing.T, line string) *pbbstream.Block {
	t.Helper()

	rest, found := strings.CutPrefix(line, "FIRE BLOCK ")
	require.True(t, found, "line %q is not a FIRE BLOCK line", line)
	rest, found = strings.CutSuffix(rest, "\n")
	require.True(t, found, "line %q does not end with a newline", line)

	lengthField, encoded, found := strings.Cut(rest, " ")
	require.True(t, found, "line %q has no payload", line)

	data, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)

	length, err := strconv.Atoi(lengthField)
	require.NoError(t, err)
	assert.Equal(t, len(data), length)

	envelope := &pbbstream.Block{}
	require.NoError(t, proto.Unmarshal(data, envelope))
	return envelope
}
