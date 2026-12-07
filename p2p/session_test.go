package p2p

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/celestiaorg/go-header/headertest"
	p2p_pb "github.com/celestiaorg/go-header/p2p/pb"
)

func Test_PrepareRequests(t *testing.T) {
	// from : 1, amount: 10, headersPerPeer: 5
	// result -> {{1, 2, 3, 4, 5}, {6, 7, 8, 9, 10}}
	requests := prepareRequests(1, 10, 5)
	require.Len(t, requests, 2)
	require.Equal(t, requests[0].GetOrigin(), uint64(1))
	require.Equal(t, requests[1].GetOrigin(), uint64(6))
}

// TestSession_ProcessResponses_MoreThanRequested ensures a response with more headers than
// requested is rejected, as the remaining amount computed from it would underflow.
func TestSession_ProcessResponses_MoreThanRequested(t *testing.T) {
	hdrs := headertest.NewTestSuite(t).GenDummyHeaders(3)
	resps := make([]*p2p_pb.HeaderResponse, len(hdrs))
	for i, h := range hdrs {
		body, err := h.MarshalBinary()
		require.NoError(t, err)
		resps[i] = &p2p_pb.HeaderResponse{Body: body, StatusCode: p2p_pb.StatusCode_OK}
	}
	req := &p2p_pb.HeaderRequest{
		Data:   &p2p_pb.HeaderRequest_Origin{Origin: hdrs[0].Height()},
		Amount: uint64(len(hdrs) - 1),
	}

	ses := &session[*headertest.DummyHeader]{}
	_, err := ses.processResponses(req, resps)
	require.ErrorIs(t, err, errTooManyHeaders)
}
