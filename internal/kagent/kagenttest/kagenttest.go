// Package kagenttest serves kagent.api.v1 services in process, for the tests
// of what calls the kagent controller.
package kagenttest

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	apiv1 "github.com/giantswarm/agent-platform-operator/internal/kagent/gen/kagent/api/v1"
)

// Serve serves the services register registers until the test ends and
// returns a connection to them.
func Serve(t *testing.T, register func(grpc.ServiceRegistrar)) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	register(srv)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///kagent",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// Session is a session whose revision was pinned from the Agent
// namespace/agent with UID agentUID.
func Session(id, namespace, agent, agentUID string) *apiv1.Session {
	return &apiv1.Session{Id: id, Agent: &apiv1.AgentProvenance{
		Ref: &apiv1.ResourceReference{Namespace: namespace, Name: agent}, Uid: agentUID,
	}}
}
