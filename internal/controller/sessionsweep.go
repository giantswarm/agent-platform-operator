package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/giantswarm/agent-platform-operator/internal/kagent"
)

// This file ends the sessions of deleted Agents. kagent retires a deleted
// Agent's definition and keeps its sessions on their pinned revisions, and
// sets no finalizer on an Agent. The sweep compares the Agent UID each
// session's revision was pinned from with the UIDs of the Agents that exist,
// so an Agent re-created under the same name does not keep the sessions of
// the one it replaced, and deletes a session whose Agent is gone through
// kagent's SessionService, as the erasure does.

const (
	// agentListPage is the page size of the Agent listing.
	agentListPage = 500

	sweepDeleted  = "deleted"
	sweepBusy     = "busy"
	sweepNotFound = "not_found"
	sweepFailed   = "failed"
)

var (
	sessionSweepRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "agent_platform_operator_session_sweep_runs_total",
		Help: "Passes of the deleted-Agent session sweep; result is success, or error when the sessions or the Agents could not be listed a delete failed, or a session was not found a second time.",
	}, []string{"result"})
	sessionSweepFound = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "agent_platform_operator_session_sweep_sessions_found",
		Help: "Sessions of deleted Agents the last completed listing of the deleted-Agent session sweep found.",
	})
	sessionSweepDeletes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "agent_platform_operator_session_sweep_deletes_total",
		Help: "Deletes of sessions of deleted Agents; result is deleted, busy (a running turn or a lifecycle operation, retried next pass), not_found (gone, or kagent refuses the operator another creator's session) or failed.",
	}, []string{"result"})
	sessionSweepLastSuccess = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "agent_platform_operator_session_sweep_last_success_timestamp_seconds",
		Help: "Unix time of the last pass of the deleted-Agent session sweep that ended with result success.",
	})
)

func init() {
	metrics.Registry.MustRegister(sessionSweepRuns, sessionSweepFound, sessionSweepDeletes, sessionSweepLastSuccess)
}

// AgentSessions is kagent's session API as the sweep needs it.
type AgentSessions interface {
	// ListAll returns every creator's sessions with the Agent each one's
	// pinned revision is of.
	ListAll(ctx context.Context) ([]kagent.Session, error)
	// Delete deletes one session without force; the error keeps kagent's
	// gRPC status.
	Delete(ctx context.Context, id string) error
}

// SessionSweeper deletes, at every Interval, the sessions whose Agent no
// longer exists, at most MaxDeletesPerPass a pass. It runs on the elected leader.
type SessionSweeper struct {
	// Reader lists the Agents; it reads the API server, not a cache, so an
	// Agent created after the sessions were listed is found.
	Reader   client.Reader
	Sessions AgentSessions
	// Agent is the kind of kagent's Agents.
	Agent             schema.GroupVersionKind
	Interval          time.Duration
	MaxDeletesPerPass int

	// last is the ID of the last session a pass tried to delete: the next
	// pass goes on after it, so sessions that cannot be deleted do not hold
	// up the others.
	last string
	// notFound are the listed sessions whose last delete kagent answered
	// NotFound.
	notFound map[string]bool
}

// SweepResult is what one pass did.
type SweepResult struct {
	// Found is the number of sessions of deleted Agents listed.
	Found int
	// Deleted, Busy, NotFound and Failed count the deletes by outcome; the
	// sessions past MaxDeletesPerPass wait for the next pass.
	Deleted, Busy, NotFound, Failed int
}

// NeedLeaderElection runs the sweep on the leader only.
func (s *SessionSweeper) NeedLeaderElection() bool { return true }

// Start runs a pass at once and then every Interval until ctx ends.
func (s *SessionSweeper) Start(ctx context.Context) error {
	ctx = logf.IntoContext(ctx, logf.FromContext(ctx).WithName("session-sweep"))
	ticker := time.NewTicker(s.Interval)
	defer ticker.Stop()
	for {
		s.run(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *SessionSweeper) run(ctx context.Context) {
	log := logf.FromContext(ctx)
	result, err := s.Sweep(ctx)
	if ctx.Err() != nil {
		return
	}
	keys := []any{"found", result.Found, "deleted", result.Deleted, "busy", result.Busy, "notFound", result.NotFound, "failed", result.Failed}
	if err != nil {
		sessionSweepRuns.WithLabelValues("error").Inc()
		log.Error(err, "session sweep pass failed", keys...)
		return
	}
	sessionSweepRuns.WithLabelValues("success").Inc()
	sessionSweepLastSuccess.SetToCurrentTime()
	if result.Found > 0 {
		log.Info("session sweep pass done", keys...)
	} else {
		log.V(1).Info("session sweep pass done", keys...)
	}
}

// Sweep lists every creator's sessions, then the Agents, and deletes up to
// MaxDeletesPerPass sessions whose Agent UID matches no Agent. The sessions are
// listed first: a session listed is of an Agent created before the listing,
// so the Agent listing after it holds that Agent unless it was deleted. A
// session without an Agent UID is left alone. A listing that fails deletes
// nothing. A listed session kagent does not find a second time fails the pass:
// it is not gone, kagent refuses the operator its delete.
func (s *SessionSweeper) Sweep(ctx context.Context) (SweepResult, error) {
	log := logf.FromContext(ctx)
	var result SweepResult
	sessions, err := s.Sessions.ListAll(ctx)
	if err != nil {
		return result, err
	}
	live, err := s.agentUIDs(ctx)
	if err != nil {
		return result, err
	}
	var orphans []kagent.Session
	for _, session := range sessions {
		if session.AgentUID != "" && !live[session.AgentUID] {
			orphans = append(orphans, session)
		}
	}
	result.Found = len(orphans)
	sessionSweepFound.Set(float64(result.Found))
	slices.SortFunc(orphans, func(a, b kagent.Session) int { return strings.Compare(a.ID, b.ID) })
	next := slices.IndexFunc(orphans, func(o kagent.Session) bool { return o.ID > s.last })
	if next > 0 {
		orphans = slices.Concat(orphans[next:], orphans[:next])
	}
	seen := s.notFound
	s.notFound = map[string]bool{}
	for _, session := range orphans {
		if seen[session.ID] {
			s.notFound[session.ID] = true
		}
	}

	var errs []error
	batch := orphans[:min(len(orphans), s.MaxDeletesPerPass)]
	for _, session := range batch {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		keys := []any{"session", session.ID, "namespace", session.Namespace, "agent", session.Agent, "agentUID", session.AgentUID}
		outcome := sweepDeleted
		err := s.Sessions.Delete(ctx, session.ID)
		s.last = session.ID
		refused := s.notFound[session.ID]
		delete(s.notFound, session.ID)
		switch status.Code(err) {
		case codes.OK:
			result.Deleted++
			log.Info("session of a deleted Agent deleted", keys...)
		case codes.FailedPrecondition, codes.Aborted:
			outcome = sweepBusy
			result.Busy++
			log.Info("session of a deleted Agent is busy; retried next pass", append(keys, "reason", err.Error())...)
		case codes.NotFound:
			outcome = sweepNotFound
			result.NotFound++
			s.notFound[session.ID] = true
			if refused {
				errs = append(errs, err)
			}
			log.Info("session of a deleted Agent not found: gone, or kagent refuses the operator another creator's session", append(keys, "reason", err.Error())...)
		default:
			outcome = sweepFailed
			result.Failed++
			errs = append(errs, err)
			log.Error(err, "deleting a session of a deleted Agent failed", keys...)
		}
		sessionSweepDeletes.WithLabelValues(outcome).Inc()
	}
	if len(errs) > 0 {
		return result, fmt.Errorf("%d of %d deletes failed: %w", len(errs), len(batch), errors.Join(errs...))
	}
	return result, nil
}

// agentUIDs are the UIDs of the Agents of every namespace.
func (s *SessionSweeper) agentUIDs(ctx context.Context) (map[string]bool, error) {
	uids := map[string]bool{}
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(s.Agent.GroupVersion().WithKind(s.Agent.Kind + "List"))
	for {
		if err := s.Reader.List(ctx, list, client.Limit(agentListPage), client.Continue(list.GetContinue())); err != nil {
			return nil, fmt.Errorf("listing %s: %w", s.Agent.Kind, err)
		}
		for _, agent := range list.Items {
			uids[string(agent.UID)] = true
		}
		if list.GetContinue() == "" {
			return uids, nil
		}
	}
}
