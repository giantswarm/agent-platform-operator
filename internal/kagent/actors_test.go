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
	ateapi "github.com/giantswarm/agent-platform-operator/internal/kagent/gen/api/ateapi/v1"
	apiv1 "github.com/giantswarm/agent-platform-operator/internal/kagent/gen/kagent/api/v1"
	"github.com/giantswarm/agent-platform-operator/internal/kagent/kagenttest"
)

// fakeSystem answers ListSubstrateActors with the page its token names and
// records the requests.
type fakeSystem struct {
	apiv1.UnimplementedSystemServiceServer
	pages    map[string]*apiv1.ListSubstrateActorsResponse
	err      error
	requests []*apiv1.ListSubstrateActorsRequest
}

func (f *fakeSystem) ListSubstrateActors(_ context.Context, req *apiv1.ListSubstrateActorsRequest) (*apiv1.ListSubstrateActorsResponse, error) {
	f.requests = append(f.requests, req)
	return f.pages[req.GetPage().GetPageToken()], f.err
}

func actorsOf(t *testing.T, f *fakeSystem) *kagent.Actors {
	t.Helper()
	return kagent.NewActors(kagenttest.Serve(t, func(r grpc.ServiceRegistrar) { apiv1.RegisterSystemServiceServer(r, f) }))
}

func TestCountFollowsEveryPageOfTheAtespace(t *testing.T) {
	f := &fakeSystem{pages: map[string]*apiv1.ListSubstrateActorsResponse{
		// A page may be empty even with more to come.
		"":    {Page: &apiv1.PageResponse{NextPageToken: page2}},
		page2: {Actors: []*ateapi.Actor{{}, {}}},
	}}

	n, err := actorsOf(t, f).Count(t.Context(), acme)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	require.Len(t, f.requests, 2)
	for i, wantToken := range []string{"", page2} {
		assert.Equal(t, acme, f.requests[i].GetAtespace())
		assert.EqualValues(t, 100, f.requests[i].GetPage().GetLimit())
		assert.Equal(t, wantToken, f.requests[i].GetPage().GetPageToken())
	}
}

func TestCountFailsWhenTheActorsAreUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		reply *apiv1.ListSubstrateActorsResponse
		err   error
		want  string
	}{
		"Substrate failed behind an OK answer": {
			reply: &apiv1.ListSubstrateActorsResponse{AteApiError: "ate-api could not list actors: Unavailable"},
			want:  "ate-api could not list actors: Unavailable",
		},
		"the caller may list no actors": {
			err:  status.Error(codes.PermissionDenied, "Actor inventory access denied"),
			want: "Actor inventory access denied",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeSystem{pages: map[string]*apiv1.ListSubstrateActorsResponse{"": tc.reply}, err: tc.err}
			_, err := actorsOf(t, f).Count(t.Context(), acme)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
