package kagent_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/giantswarm/agent-platform-operator/internal/kagent"
	apiv1 "github.com/giantswarm/agent-platform-operator/internal/kagent/gen/kagent/api/v1"
)

// callRecorder answers every listing empty and records each call's
// authorization and whether it had a deadline.
type callRecorder struct {
	apiv1.UnimplementedSessionServiceServer
	authorization []string
	deadline      []bool
}

func (r *callRecorder) ListSessions(ctx context.Context, _ *apiv1.ListSessionsRequest) (*apiv1.ListSessionsResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	r.authorization = append(r.authorization, md.Get("authorization")...)
	_, bounded := ctx.Deadline()
	r.deadline = append(r.deadline, bounded)
	return &apiv1.ListSessionsResponse{}, nil
}

// The kubelet rotates the projected token: each call sends the file's current
// one, and is bounded.
func TestDialSendsTheCurrentTokenAndBoundsEachCall(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	recorder := &callRecorder{}
	srv := grpc.NewServer()
	apiv1.RegisterSessionServiceServer(srv, recorder)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	tokenFile := filepath.Join(t.TempDir(), "token")
	conn, err := kagent.Dial("grpc://"+lis.Addr().String(), tokenFile)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	sessions := kagent.NewSessions(conn)

	_, err = sessions.ListAll(t.Context())
	require.ErrorContains(t, err, "read the ServiceAccount token")

	for _, token := range []string{"first\n", "rotated\n"} {
		require.NoError(t, os.WriteFile(tokenFile, []byte(token), 0o600))
		_, err = sessions.ListAll(t.Context())
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"Bearer first", "Bearer rotated"}, recorder.authorization)
	assert.Equal(t, []bool{true, true}, recorder.deadline)
}

func TestDialRefusesATargetItCannotCall(t *testing.T) {
	const tokenPath = "/var/run/secrets/token" //nolint:gosec // a path, not a token
	for name, tc := range map[string]struct{ target, tokenFile, want string }{
		"another scheme":           {"https://kagent:8083", tokenPath, "must use the grpc:// or grpcs:// scheme"},
		"a path":                   {"grpc://kagent:8083/api", tokenPath, "with no path"},
		"plaintext without a port": {"grpc://kagent", tokenPath, "must name a port"},
		"no token file":            {"grpcs://kagent", "", "no token file"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := kagent.Dial(tc.target, tc.tokenFile)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
