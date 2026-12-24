package controller_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

// TestSessionSweepEnvtest runs the deleted-Agent session sweep as the chart's
// ServiceAccount against Agents of the kagent CRD the agent-platform chart
// ships: the session of an Agent deleted, and of one deleted and re-created
// under the same name, go; the sessions of live Agents, in any namespace and
// of any creator, stay.
func TestSessionSweepEnvtest(t *testing.T) {
	c := startEnvtest(t)
	ctx := t.Context()
	const ns = "agents-sweep"
	createNamespace(t, c.admin, ns)

	agent := func(name string) string {
		t.Helper()
		a := newObject(agentGVK, ns, name, nil, agentSpec("Sweep.", nil))
		require.NoError(t, c.admin.Create(ctx, a), "create Agent %s", name)
		return string(a.GetUID())
	}
	remove := func(name string) {
		t.Helper()
		require.NoError(t, c.admin.Delete(ctx, newObject(agentGVK, ns, name, nil, nil)), "delete Agent %s", name)
	}

	live := agent("live")
	oldTriage := agent("triage")
	remove("triage")
	newTriage := agent("triage")
	gone := agent("gone")
	remove("gone")
	require.NotEqual(t, oldTriage, newTriage)

	c.sessions.addPinned(ns, "live", live, "alice", "s-live-alice")
	c.sessions.addPinned(ns, "live", live, "bob", "s-live-bob")
	c.sessions.addPinned(ns, "triage", oldTriage, "alice", "s-triage-old")
	c.sessions.addPinned(ns, "triage", newTriage, "bob", "s-triage-new")
	c.sessions.addPinned(ns, "gone", gone, "carol", "s-gone")
	c.sessions.addPinned(platformNS, curatedAgent, curatedAgentUID(t, c), "dave", "s-platform")

	asOperator := rest.CopyConfig(c.rest)
	asOperator.Impersonate = rest.ImpersonationConfig{UserName: c.operator}
	reader, err := client.New(asOperator, client.Options{})
	require.NoError(t, err)
	sessions, ok := c.config.Erasure.Sessions.(controller.AgentSessions)
	require.True(t, ok, "the operator's kagent client lists sessions with their Agent")
	sweeper := &controller.SessionSweeper{Reader: reader, Sessions: sessions, Agent: agentGVK, Interval: time.Hour, MaxDeletesPerPass: 1}

	result, err := sweeper.Sweep(ctx)
	require.NoError(t, err)
	assert.Equal(t, controller.SweepResult{Found: 2, Deleted: 1}, result)
	// kagent deletes a session asynchronously: the next listing may still
	// hold the one just deleted, and deleting it again is harmless.
	sweeper.MaxDeletesPerPass = 10
	_, err = sweeper.Sweep(ctx)
	require.NoError(t, err)

	assert.Equal(t, []string{"s-live-alice", "s-live-bob", "s-triage-new"}, c.sessions.left(ns))
	assert.Equal(t, []string{"s-platform"}, c.sessions.left(platformNS))
}

// curatedAgentUID is the UID of the platform namespace's curated Agent.
func curatedAgentUID(t *testing.T, c *cluster) string {
	t.Helper()
	a := newObject(agentGVK, platformNS, curatedAgent, nil, nil)
	require.NoError(t, c.admin.Get(t.Context(), client.ObjectKeyFromObject(a), a))
	return string(a.GetUID())
}
