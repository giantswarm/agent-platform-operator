package substrate_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/giantswarm/agent-platform-operator/internal/grpcwire/grpcwiretest"
	"github.com/giantswarm/agent-platform-operator/internal/substrate"
)

// The messages are encoded with the field numbers of Substrate's
// api/ateapi/v1/ateapi.proto, independently of the client's encoder:
// ListActorsRequest{atespace = 1, options = 2 ListOptions{page_size = 1,
// page_token = 2}}, ListActorsResponse{actors = 1, next_page_token = 2}.

func bytesField(b []byte, num protowire.Number, v []byte) []byte {
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

func TestCountFollowsEveryPageOfTheAtespace(t *testing.T) {
	actor := bytesField(nil, 1, bytesField(nil, 2, []byte("actor"))) // Actor{metadata = 1{name = 2}}
	srv, conn := grpcwiretest.Start(t, "operator-token", func(c grpcwiretest.Call) ([]byte, error) {
		if options := field(c.Request, 2); options != nil && field(options, 2) != nil {
			return bytesField(nil, 1, actor), nil
		}
		// A page may be empty even with more to come.
		return bytesField(nil, 2, []byte("page-2")), nil
	})

	n, err := substrate.New(conn).Count(t.Context(), "agents-acme-x7k2q")
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	calls := srv.Calls()
	require.Len(t, calls, 2)
	assert.Equal(t, "/substrate.ateapi.v1.Control/ListActors", calls[0].Method)
	assert.Equal(t, "Bearer operator-token", calls[0].Authorization)
	atespace := bytesField(nil, 1, []byte("agents-acme-x7k2q"))
	pageSize := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1000)
	assert.Equal(t, bytesField(atespace, 2, pageSize), calls[0].Request)
	assert.Equal(t, bytesField(atespace, 2, bytesField(pageSize, 2, []byte("page-2"))), calls[1].Request)
}

// field is the value of the first length-delimited field want of b, nil when
// b has none.
func field(b []byte, want protowire.Number) []byte {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil
		}
		b = b[n:]
		if num == want && typ == protowire.BytesType {
			v, _ := protowire.ConsumeBytes(b)
			return v
		}
		b = b[protowire.ConsumeFieldValue(num, typ, b):]
	}
	return nil
}
