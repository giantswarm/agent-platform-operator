package kagent_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/giantswarm/agent-platform-operator/internal/kagent"
	apiv1 "github.com/giantswarm/agent-platform-operator/internal/kagent/gen/kagent/api/v1"
	"github.com/giantswarm/agent-platform-operator/internal/kagent/kagenttest"
)

const (
	acme  = "agents-acme-x7k2q"
	other = "agents-other-abcde"

	page2 = "page-2"

	// agentName and agentUID are the Agent of every session the fake lists.
	agentName = "triage"
	agentUID  = "8b0c2f4e-uid"
)

// fakeSessions answers ListSessions with the page its token names and
// DeleteSession with deleteErr, and records the requests.
type fakeSessions struct {
	apiv1.UnimplementedSessionServiceServer
	pages     map[string]*apiv1.ListSessionsResponse
	deleteErr error
	lists     []*apiv1.ListSessionsRequest
	deletes   []*apiv1.DeleteSessionRequest
}

func (f *fakeSessions) ListSessions(_ context.Context, req *apiv1.ListSessionsRequest) (*apiv1.ListSessionsResponse, error) {
	f.lists = append(f.lists, req)
	return f.pages[req.GetPage().GetPageToken()], nil
}

func (f *fakeSessions) DeleteSession(_ context.Context, req *apiv1.DeleteSessionRequest) (*apiv1.DeleteSessionResponse, error) {
	f.deletes = append(f.deletes, req)
	return &apiv1.DeleteSessionResponse{}, f.deleteErr
}

func sessionsOf(t *testing.T, f *fakeSessions) *kagent.Sessions {
	t.Helper()
	return kagent.NewSessions(kagenttest.Serve(t, func(r grpc.ServiceRegistrar) { apiv1.RegisterSessionServiceServer(r, f) }))
}

func session(id, namespace string) *apiv1.Session {
	return kagenttest.Session(id, namespace, agentName, agentUID)
}

func listPage(next string, sessions ...*apiv1.Session) *apiv1.ListSessionsResponse {
	return &apiv1.ListSessionsResponse{Sessions: sessions, Page: &apiv1.PageResponse{NextPageToken: next}}
}

func TestListReadsEveryCreatorsSessionsOfTheNamespaceOnEveryPage(t *testing.T) {
	f := &fakeSessions{pages: map[string]*apiv1.ListSessionsResponse{
		"":    listPage(page2, session("a", acme), session("b", other)),
		page2: listPage("", session("c", acme)),
	}}

	ids, err := sessionsOf(t, f).List(t.Context(), acme)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "c"}, ids)

	require.Len(t, f.lists, 2)
	for i, wantToken := range []string{"", page2} {
		assert.True(t, f.lists[i].GetAllCreators(), "the listing is not every creator's")
		assert.Nil(t, f.lists[i].GetAgent())
		assert.EqualValues(t, 100, f.lists[i].GetPage().GetLimit())
		assert.Equal(t, wantToken, f.lists[i].GetPage().GetPageToken())
	}
}

func TestListFailsOnAControllerWithoutKagentAPIV1(t *testing.T) {
	conn := kagenttest.Serve(t, func(grpc.ServiceRegistrar) {})
	_, err := kagent.NewSessions(conn).List(t.Context(), acme)
	require.Error(t, err)
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

// A listing reads every namespace's sessions, so Any stops at the first page
// that holds one of the namespace, and reads on while none does.
func TestAnyStopsAtThePageOfTheFirstSession(t *testing.T) {
	f := &fakeSessions{pages: map[string]*apiv1.ListSessionsResponse{
		"":       listPage(page2, session("x", other)),
		page2:    listPage("page-3", session("a", acme)),
		"page-3": listPage("", session("b", acme)),
	}}
	sessions := sessionsOf(t, f)

	held, err := sessions.Any(t.Context(), acme)
	require.NoError(t, err)
	assert.True(t, held)
	assert.Len(t, f.lists, 2, "Any read past the page of the first session")

	held, err = sessions.Any(t.Context(), "agents-none-zzzzz")
	require.NoError(t, err)
	assert.False(t, held)
	assert.Len(t, f.lists, 5, "Any did not read every page of a namespace without a session")
}

func TestDeleteKeepsKagentsStatus(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	for name, tc := range map[string]struct {
		code codes.Code
		busy bool
	}{
		"deleted":                           {code: codes.OK},
		"listed but not found":              {code: codes.NotFound},
		"refused":                           {code: codes.PermissionDenied},
		"a running turn":                    {code: codes.FailedPrecondition, busy: true},
		"a conflicting lifecycle operation": {code: codes.Aborted, busy: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeSessions{deleteErr: status.Error(tc.code, "kagent's reason")}
			err := sessionsOf(t, f).Delete(t.Context(), id)
			assert.Equal(t, tc.code, status.Code(err))
			assert.Equal(t, tc.busy, kagent.IsBusy(err))
			require.Len(t, f.deletes, 1)
			assert.Equal(t, id, f.deletes[0].GetSessionId())
			assert.False(t, f.deletes[0].GetForce(), "the delete ends a running turn")
		})
	}
}

func TestListAllReadsEveryCreatorsSessionsWithTheirAgentOnEveryPage(t *testing.T) {
	f := &fakeSessions{pages: map[string]*apiv1.ListSessionsResponse{
		"":    listPage(page2, session("a", acme), session("b", other)),
		page2: listPage("", session("c", acme), &apiv1.Session{Id: "d"}),
	}}

	sessions, err := sessionsOf(t, f).ListAll(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []kagent.Session{
		{ID: "a", Namespace: acme, Agent: agentName, AgentUID: agentUID},
		{ID: "b", Namespace: other, Agent: agentName, AgentUID: agentUID},
		{ID: "c", Namespace: acme, Agent: agentName, AgentUID: agentUID},
		{ID: "d"},
	}, sessions)
	require.Len(t, f.lists, 2)
	for _, req := range f.lists {
		assert.True(t, req.GetAllCreators(), "the listing is not every creator's")
	}
}

func TestListAllStopsAtAControllerThatPagesForever(t *testing.T) {
	f := &fakeSessions{pages: map[string]*apiv1.ListSessionsResponse{"": listPage("again"), "again": listPage("again")}}
	_, err := sessionsOf(t, f).ListAll(t.Context())
	require.ErrorIs(t, err, kagent.ErrPageLimit)
}
