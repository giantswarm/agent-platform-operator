package kagent_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/giantswarm/agent-platform-operator/internal/grpcwire/grpcwiretest"
	"github.com/giantswarm/agent-platform-operator/internal/kagent"
)

// The messages are encoded with the field numbers of kagent's system.proto,
// independently of the client's encoder: ListSubstrateActorsRequest{page = 2,
// atespace = 6}, ListSubstrateActorsResponse{ate_api_error = 2, actors = 3,
// page = 4}.

func actorsRequest(atespace, token string) []byte {
	page := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 100)
	if token != "" {
		page = bytesField(page, 2, []byte(token))
	}
	return bytesField(bytesField(nil, 2, page), 6, []byte(atespace))
}

func TestCountFollowsEveryPageOfTheAtespace(t *testing.T) {
	const atespace = "agents-acme-x7k2q"
	actor := bytesField(nil, 1, bytesField(nil, 2, []byte("actor"))) // Actor{metadata = 1{name = 2}}
	replies := [][]byte{
		// A page may be empty even with more to come.
		bytesField(nil, 4, bytesField(nil, 1, []byte("page-2"))),
		bytesField(bytesField(nil, 3, actor), 3, actor),
	}
	srv, conn := grpcwiretest.Start(t, "operator-token", func(grpcwiretest.Call) ([]byte, error) {
		reply := replies[0]
		replies = replies[1:]
		return reply, nil
	})

	n, err := kagent.NewActors(conn).Count(t.Context(), atespace)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	calls := srv.Calls()
	require.Len(t, calls, 2)
	assert.Equal(t, "/kagent.api.v1.SystemService/ListSubstrateActors", calls[0].Method)
	assert.Equal(t, "Bearer operator-token", calls[0].Authorization)
	assert.Equal(t, actorsRequest(atespace, ""), calls[0].Request)
	assert.Equal(t, actorsRequest(atespace, "page-2"), calls[1].Request)
}

func TestCountFailsWhenTheActorsAreUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		reply []byte
		err   error
		want  string
	}{
		"Substrate failed behind an OK answer": {
			reply: bytesField(nil, 2, []byte("ate-api could not list actors: Unavailable")),
			want:  "ate-api could not list actors: Unavailable",
		},
		"the caller may list no actors": {
			err:  status.Error(codes.PermissionDenied, "Actor inventory access denied"),
			want: "Actor inventory access denied",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, conn := grpcwiretest.Start(t, "operator-token", func(grpcwiretest.Call) ([]byte, error) {
				return tc.reply, tc.err
			})
			_, err := kagent.NewActors(conn).Count(t.Context(), "agents-acme-x7k2q")
			require.ErrorContains(t, err, tc.want)
		})
	}
}
