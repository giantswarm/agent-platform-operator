package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	orgv1 "github.com/giantswarm/organization-operator/api/v1alpha1"
)

// target is a namespace the curated copies are kept in (keepCurated), with
// what decides them there. Each namespace of an organization is a target
// (organizationTarget).
type target interface {
	// namespace is the namespace the copies are kept in.
	namespace() string
	// harnesses are the names of the platform namespace's Harnesses copied
	// into it.
	harnesses() []string
	// snapshotPrefix is the s3://<bucket>/<prefix> under which each Harness
	// copy keeps its snapshots, at <prefix>/<harness>; "" when the operator
	// has no snapshot bucket.
	snapshotPrefix() string
	// workersOff reports that the worker replica rule gives 0 whatever the
	// namespace holds, so what it holds is not read.
	workersOff() bool
	// workers is the worker count of the WorkerPool copy: the target's count
	// by the worker replica rule, for what the namespace holds.
	workers(use usage) int64
	// copiesAgents switches the copies of the curated Agents, AgentTemplates
	// and RemoteMCPServers, and the default ModelConfig they run on.
	copiesAgents() bool
	// setCondition is the target's state sink: it records cond.
	setCondition(cond metav1.Condition)
}

// organizationTarget is a namespace of an organization, of space: its
// Harnesses and worker count come from the Organization, and its conditions
// go to the organization's status. The organization namespace gets the Agent
// copies; the organization's public namespace does not, and keeps its
// snapshots in its own part of the organization's prefix.
type organizationTarget struct {
	org    *orgv1.Organization
	status *orgState
	ns     string
	space  space
	// orgPrefix is the organization's snapshot prefix, s3://<bucket>/<uid>.
	orgPrefix string
}

func (t *organizationTarget) namespace() string   { return t.ns }
func (t *organizationTarget) harnesses() []string { return platformSpec(t.org).Harnesses }
func (t *organizationTarget) copiesAgents() bool  { return t.space.copiesAgents() }

func (t *organizationTarget) snapshotPrefix() string {
	return t.space.snapshotPrefix(t.orgPrefix)
}

// workersOff: an orphaned organization runs no workers. The rule reads the
// AgentPlatformOrphaned condition this reconcile set.
func (t *organizationTarget) workersOff() bool { return orphaned(t.current()) }

func (t *organizationTarget) workers(use usage) int64 { return workerReplicas(t.current(), use) }

// setCondition sets cond, at the organization's generation, in the status
// this reconcile writes.
func (t *organizationTarget) setCondition(cond metav1.Condition) {
	cond.ObservedGeneration = t.org.Generation
	meta.SetStatusCondition(&t.status.Conditions, cond)
}

// current is the organization with the status this reconcile set so far.
func (t *organizationTarget) current() *orgv1.Organization {
	current := t.org.DeepCopy()
	t.status.applyTo(current)
	return current
}
