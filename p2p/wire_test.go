package p2p

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/celestiaorg/go-libp2p-messenger/serde"

	p2p_pb "github.com/celestiaorg/go-header/p2p/pb"
)

// The tests in this file pin the wire format of the header exchange protocol. Each message is a
// protobuf message with an unsigned varint length prefix, and a message may be at most 1 MiB. The
// framing comes from go-libp2p-messenger/serde and the encoding from gogo/protobuf. If a bump or
// replacement of either dependency changes the bytes on the wire or the limits, these tests fail.

const maxWireMessageSize = 1 << 20

func TestWireFormat_Golden(t *testing.T) {
	tests := []struct {
		name string
		msg  serde.Message
		want []byte
	}{
		{
			name: "request by height",
			msg: &p2p_pb.HeaderRequest{
				Data:   &p2p_pb.HeaderRequest_Origin{Origin: 300},
				Amount: 64,
			},
			// len=5 | field 1 varint 300 | field 3 varint 64
			want: []byte{0x05, 0x08, 0xac, 0x02, 0x18, 0x40},
		},
		{
			name: "request by hash",
			msg: &p2p_pb.HeaderRequest{
				Data:   &p2p_pb.HeaderRequest_Hash{Hash: []byte{0xde, 0xad, 0xbe, 0xef}},
				Amount: 1,
			},
			// len=8 | field 2 bytes(4) | field 3 varint 1
			want: []byte{0x08, 0x12, 0x04, 0xde, 0xad, 0xbe, 0xef, 0x18, 0x01},
		},
		{
			name: "response ok",
			msg:  &p2p_pb.HeaderResponse{Body: []byte("hdr"), StatusCode: p2p_pb.StatusCode_OK},
			// len=7 | field 1 bytes(3) | field 2 varint 1
			want: []byte{0x07, 0x0a, 0x03, 'h', 'd', 'r', 0x10, 0x01},
		},
		{
			name: "response not found",
			msg:  &p2p_pb.HeaderResponse{StatusCode: p2p_pb.StatusCode_NOT_FOUND},
			// len=2 | field 2 varint 2
			want: []byte{0x02, 0x10, 0x02},
		},
		{
			name: "empty response",
			msg:  &p2p_pb.HeaderResponse{},
			want: []byte{0x00},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			n, err := serde.Write(&buf, tc.msg)
			require.NoError(t, err)
			require.Equal(t, len(tc.want), n)
			require.Equal(t, tc.want, buf.Bytes())
		})
	}
}

func TestWireFormat_RoundTrip(t *testing.T) {
	req := &p2p_pb.HeaderRequest{Data: &p2p_pb.HeaderRequest_Origin{Origin: 1 << 40}, Amount: 512}
	resp := &p2p_pb.HeaderResponse{
		Body:       bytes.Repeat([]byte{0x42}, 1000),
		StatusCode: p2p_pb.StatusCode_OK,
	}

	var stream bytes.Buffer
	_, err := serde.Write(&stream, req)
	require.NoError(t, err)
	_, err = serde.Write(&stream, resp)
	require.NoError(t, err)
	_, err = serde.Write(&stream, resp)
	require.NoError(t, err)
	total := stream.Len()

	// Read must consume exactly one frame, because the client reads several responses from
	// one stream.
	gotReq := new(p2p_pb.HeaderRequest)
	n1, err := serde.Read(&stream, gotReq)
	require.NoError(t, err)
	require.Equal(t, req, gotReq)

	read := make([]int, 0, 2)
	for range 2 {
		gotResp := new(p2p_pb.HeaderResponse)
		n, err := serde.Read(&stream, gotResp)
		require.NoError(t, err)
		require.Equal(t, resp, gotResp)
		read = append(read, n)
	}
	require.Equal(t, total, n1+read[0]+read[1], "Read must report the bytes it consumed")

	_, err = serde.Read(&stream, new(p2p_pb.HeaderResponse))
	require.ErrorIs(t, err, io.EOF)
}

func TestWireFormat_SizeLimit(t *testing.T) {
	t.Run("write rejects a message over 1 MiB", func(t *testing.T) {
		resp := &p2p_pb.HeaderResponse{Body: make([]byte, maxWireMessageSize)}
		require.Greater(t, resp.Size(), maxWireMessageSize)
		var buf bytes.Buffer
		_, err := serde.Write(&buf, resp)
		require.ErrorIs(t, err, serde.ErrMsgTooBig)
		require.Zero(t, buf.Len(), "nothing may be written for a rejected message")
	})

	t.Run("write accepts a message of exactly 1 MiB", func(t *testing.T) {
		// field 1 tag (1 byte) + length varint (3 bytes) + body = 1 MiB
		resp := &p2p_pb.HeaderResponse{Body: make([]byte, maxWireMessageSize-4)}
		require.Equal(t, maxWireMessageSize, resp.Size())
		var buf bytes.Buffer
		_, err := serde.Write(&buf, resp)
		require.NoError(t, err)
		got := new(p2p_pb.HeaderResponse)
		_, err = serde.Read(&buf, got)
		require.NoError(t, err)
		require.Equal(t, resp.Body, got.Body)
	})

	t.Run("read rejects a length prefix over 1 MiB before reading the body", func(t *testing.T) {
		for _, size := range []uint64{maxWireMessageSize + 1, 1 << 32, 1<<64 - 1} {
			prefix := binary.AppendUvarint(nil, size)
			// No body follows. The size check must fail first, without allocating or reading.
			r := &countingReader{r: bytes.NewReader(prefix)}
			_, err := serde.Read(r, new(p2p_pb.HeaderResponse))
			require.ErrorIs(t, err, serde.ErrMsgTooBig, "size %d", size)
			require.Equal(t, len(prefix), r.n, "size %d", size)
		}
	})

	t.Run("read accepts a length prefix of exactly 1 MiB", func(t *testing.T) {
		prefix := binary.AppendUvarint(nil, maxWireMessageSize)
		// The body is short, so Read fails with EOF instead of ErrMsgTooBig.
		_, err := serde.Read(bytes.NewReader(prefix), new(p2p_pb.HeaderResponse))
		require.Error(t, err)
		require.NotErrorIs(t, err, serde.ErrMsgTooBig)
	})
}

func TestWireFormat_MalformedInput(t *testing.T) {
	tests := []struct {
		name  string
		input []byte
	}{
		{name: "empty stream", input: nil},
		{name: "truncated length prefix", input: []byte{0x80}},
		{name: "length prefix over 10 bytes", input: bytes.Repeat([]byte{0xff}, 11)},
		{name: "truncated body", input: []byte{0x05, 0x08, 0xac}},
		{name: "invalid wire type", input: []byte{0x02, 0x0f, 0x00}},
		{name: "field length past the end", input: []byte{0x02, 0x0a, 0x7f}},
		{name: "truncated varint field", input: []byte{0x02, 0x10, 0x80}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				_, err := serde.Read(bytes.NewReader(tc.input), new(p2p_pb.HeaderResponse))
				require.Error(t, err)
				_, err = serde.Read(bytes.NewReader(tc.input), new(p2p_pb.HeaderRequest))
				require.Error(t, err)
			})
		})
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}
