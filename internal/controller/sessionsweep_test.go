package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/giantswarm/agent-platform-operator/internal/grpcwire"
	"github.com/giantswarm/agent-platform-operator/internal/grpcwire/grpcwiretest"
	"github.com/giantswarm/agent-platform-operator/internal/kagent"
)

// The namespace of the Agents, and an Agent that no longer exists.
const (
	sweepNS   = "agents-acme"
	goneAgent = "gone"
	goneUID   = "uid-gone"
	reviewer  = "reviewer"
)

var sweepAgentGVK = schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

// sweepSession is a session of the Agent namespace/name with UID uid.
type sweepSession struct{ id, namespace, name, uid string }

// sweepKagent serves kagent.api.v1 ListSessions on one page and
// DeleteSession, answering a delete with refuse[id] when set; a deleted
// session is no longer listed.
type sweepKagent struct {
	mu       sync.Mutex
	sessions []sweepSession
	refuse   map[string]error
	listErr  error
	deleted  []string
}

func (k *sweepKagent) handle(call grpcwiretest.Call) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch call.Method {
	case "/kagent.api.v1.SessionService/ListSessions":
		if k.listErr != nil {
			return nil, k.listErr
		}
		resp := grpcwire.Message(nil)
		for _, s := range k.sessions {
			// Session{id = 1, agent = 15 AgentProvenance{ref = 1
			// ResourceReference{namespace = 1, name = 2}, uid = 2}}.
			ref := grpcwire.Message(nil).String(1, s.namespace).String(2, s.name)
			agent := grpcwire.Message(nil).Message(1, ref).String(2, s.uid)
			resp = resp.Message(1, grpcwire.Message(nil).String(1, s.id).Message(15, agent))
		}
		return resp, nil
	case "/kagent.api.v1.SessionService/DeleteSession":
		fields, err := grpcwire.Fields(call.Request)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		id := string(grpcwire.First(fields, 1))
		if err := k.refuse[id]; err != nil {
			return nil, err
		}
		k.deleted = append(k.deleted, id)
		for i, s := range k.sessions {
			if s.id == id {
				k.sessions = append(k.sessions[:i], k.sessions[i+1:]...)
				break
			}
		}
		return nil, nil
	}
	return nil, status.Errorf(codes.Unimplemented, "%s", call.Method)
}

func (k *sweepKagent) deletedIDs() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.deleted...)
}

func sweepAgent(namespace, name, uid string) *metav1.PartialObjectMetadata {
	agent := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(uid)}}
	agent.SetGroupVersionKind(sweepAgentGVK)
	return agent
}

func newSweeper(t *testing.T, k *sweepKagent, reader client.Reader, maxDeletes int) *SessionSweeper {
	t.Helper()
	_, conn := grpcwiretest.Start(t, "operator-token", k.handle)
	return &SessionSweeper{Reader: reader, Sessions: kagent.New(conn), Agent: sweepAgentGVK, Interval: time.Hour, MaxDeletesPerPass: maxDeletes}
}

func agentsReader(objs ...client.Object) client.WithWatch {
	return fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(objs...).Build()
}

// A session whose Agent UID matches no Agent is deleted: its Agent was
// deleted, or deleted and re-created under the same name. The sessions of
// live Agents, of every creator and namespace, and a session kagent records
// no Agent UID of stay.
func TestSweepDeletesTheSessionsOfDeletedAgents(t *testing.T) {
	k := &sweepKagent{sessions: []sweepSession{
		{"s-live", sweepNS, reviewer, "uid-reviewer-2"},
		{"s-recreated", sweepNS, reviewer, "uid-reviewer-1"},
		{"s-deleted", "agents-other", "coder", "uid-coder"},
		{"s-public", "public-agents", "helper", "uid-helper"},
		{"s-no-uid", sweepNS, "old", ""},
	}}
	reader := agentsReader(
		sweepAgent(sweepNS, reviewer, "uid-reviewer-2"),
		sweepAgent("public-agents", "helper", "uid-helper"),
	)
	s := newSweeper(t, k, reader, 10)

	result, err := s.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{Found: 2, Deleted: 2}, result)
	assert.Equal(t, []string{"s-deleted", "s-recreated"}, k.deletedIDs())

	result, err = s.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{}, result, "a second pass found sessions to delete")
}

// A pass deletes at most MaxDeletesPerPass sessions; the next pass deletes the
// rest.
func TestSweepBoundsTheDeletesOfAPass(t *testing.T) {
	ids := []string{"s-c", "s-a", "s-b"}
	k := &sweepKagent{}
	for _, id := range ids {
		k.sessions = append(k.sessions, sweepSession{id, sweepNS, goneAgent, goneUID})
	}
	s := newSweeper(t, k, agentsReader(), 2)

	result, err := s.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{Found: 3, Deleted: 2}, result)
	assert.Equal(t, []string{ids[1], ids[2]}, k.deletedIDs(), "the pass did not delete the first sessions by ID")

	result, err = s.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{Found: 1, Deleted: 1}, result)
	assert.Equal(t, []string{ids[1], ids[2], ids[0]}, k.deletedIDs())
}

// Sessions that stay busy do not hold up the others: each pass goes on after
// the last session the one before tried, and starts over at the end.
func TestSweepGoesOnAfterTheLastSessionTried(t *testing.T) {
	busy := status.Error(codes.FailedPrecondition, "session has an active turn")
	k := &sweepKagent{refuse: map[string]error{"s-1": busy, "s-2": busy}}
	for _, id := range []string{"s-1", "s-2", "s-3"} {
		k.sessions = append(k.sessions, sweepSession{id, sweepNS, goneAgent, goneUID})
	}
	s := newSweeper(t, k, agentsReader(), 2)

	result, err := s.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{Found: 3, Busy: 2}, result)

	result, err = s.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{Found: 3, Deleted: 1, Busy: 1}, result)
	assert.Equal(t, []string{"s-3"}, k.deletedIDs())
}

// One NotFound can be a session deleted meanwhile; a second for a session
// still listed is kagent refusing the delete, and fails the pass.
func TestSweepFailsWhenAListedSessionIsNotFoundAgain(t *testing.T) {
	k := &sweepKagent{
		sessions: []sweepSession{{"s-refused", sweepNS, goneAgent, goneUID}},
		refuse:   map[string]error{"s-refused": status.Error(codes.NotFound, "Session not found")},
	}
	s := newSweeper(t, k, agentsReader(), 10)

	result, err := s.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{Found: 1, NotFound: 1}, result)

	result, err = s.Sweep(t.Context())
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
	assert.Equal(t, SweepResult{Found: 1, NotFound: 1}, result)

	k.mu.Lock()
	k.refuse = nil
	k.mu.Unlock()
	result, err = s.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{Found: 1, Deleted: 1}, result)
}

// A session with a running turn (FailedPrecondition) or a conflicting
// lifecycle operation (Aborted) waits for the next pass, a NotFound is
// counted apart, and any other refusal fails the pass after the other
// deletes ran.
func TestSweepSortsTheOutcomesOfItsDeletes(t *testing.T) {
	k := &sweepKagent{
		sessions: []sweepSession{
			{"s-1-running", sweepNS, goneAgent, goneUID},
			{"s-2-reverting", sweepNS, goneAgent, goneUID},
			{"s-3-missing", sweepNS, goneAgent, goneUID},
			{"s-4-denied", sweepNS, goneAgent, goneUID},
			{"s-5", sweepNS, goneAgent, goneUID},
		},
		refuse: map[string]error{
			"s-1-running":   status.Error(codes.FailedPrecondition, "session has an active turn"),
			"s-2-reverting": status.Error(codes.Aborted, "conflicting operation"),
			"s-3-missing":   status.Error(codes.NotFound, "Session not found"),
			"s-4-denied":    status.Error(codes.PermissionDenied, "denied"),
		},
	}
	s := newSweeper(t, k, agentsReader(), 10)
	before := sweepDeletes(t)

	result, err := s.Sweep(t.Context())
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Equal(t, SweepResult{Found: 5, Deleted: 1, Busy: 2, NotFound: 1, Failed: 1}, result)
	assert.Equal(t, []string{"s-5"}, k.deletedIDs())

	after := sweepDeletes(t)
	for outcome, want := range map[string]float64{sweepDeleted: 1, sweepBusy: 2, sweepNotFound: 1, sweepFailed: 1} {
		assert.Equal(t, want, after[outcome]-before[outcome], outcome)
	}
}

// A listing that fails deletes nothing.
func TestSweepDeletesNothingWhenAListingFails(t *testing.T) {
	t.Run("sessions", func(t *testing.T) {
		k := &sweepKagent{listErr: status.Error(codes.Unavailable, "kagent is down")}
		_, err := newSweeper(t, k, agentsReader(), 10).Sweep(t.Context())
		require.Error(t, err)
		assert.Equal(t, codes.Unavailable, status.Code(err))
		assert.Empty(t, k.deletedIDs())
	})
	t.Run("agents", func(t *testing.T) {
		k := &sweepKagent{sessions: []sweepSession{{"s-live", sweepNS, reviewer, "uid-reviewer"}}}
		reader := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return assert.AnError
			},
		}).Build()
		_, err := newSweeper(t, k, reader, 10).Sweep(t.Context())
		require.ErrorIs(t, err, assert.AnError)
		assert.Empty(t, k.deletedIDs())
	})
}

// The Agents are listed page by page; an Agent on a later page keeps its
// sessions.
func TestSweepReadsEveryPageOfAgents(t *testing.T) {
	k := &sweepKagent{sessions: []sweepSession{
		{"s-first", sweepNS, "first", "uid-first"},
		{"s-b", sweepNS, "second", "uid-second"},
	}}
	pages := map[string]struct {
		uid, next string
	}{"": {"uid-first", "page-2"}, "page-2": {"uid-second", ""}}
	var limits []int64
	reader := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			o := (&client.ListOptions{}).ApplyOptions(opts)
			limits = append(limits, o.Limit)
			page := pages[o.Continue]
			agents, ok := list.(*metav1.PartialObjectMetadataList)
			require.True(t, ok, "the Agents are listed as %T", list)
			agents.Items = []metav1.PartialObjectMetadata{{ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: page.uid, UID: types.UID(page.uid)}}}
			agents.SetContinue(page.next)
			return nil
		},
	}).Build()

	result, err := newSweeper(t, k, reader, 10).Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SweepResult{}, result)
	assert.Equal(t, []int64{agentListPage, agentListPage}, limits)
}

// The pass runs at Start and records its result.
func TestSweepStartRunsAPassAndRecordsIt(t *testing.T) {
	k := &sweepKagent{sessions: []sweepSession{{"s-gone", sweepNS, goneAgent, goneUID}}}
	s := newSweeper(t, k, agentsReader(), 10)
	before := sweepRuns(t)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	require.Eventually(t, func() bool { return len(k.deletedIDs()) == 1 }, 10*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return sweepRuns(t)["success"] > before["success"] }, 10*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	assert.True(t, s.NeedLeaderElection())
}

// sweepDeletes is agent_platform_operator_session_sweep_deletes_total by
// result.
func sweepDeletes(t *testing.T) map[string]float64 {
	return counterByLabel(t, "agent_platform_operator_session_sweep_deletes_total", "result")
}

// sweepRuns is agent_platform_operator_session_sweep_runs_total by result.
func sweepRuns(t *testing.T) map[string]float64 {
	return counterByLabel(t, "agent_platform_operator_session_sweep_runs_total", "result")
}

func counterByLabel(t *testing.T, name, label string) map[string]float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == label {
					got[l.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}
	return got
}
