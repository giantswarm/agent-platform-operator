package kagent

import (
	"context"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiv1 "github.com/giantswarm/agent-platform-operator/internal/kagent/gen/kagent/api/v1"
)

// Sessions is the controller's SessionService.
type Sessions struct{ client apiv1.SessionServiceClient }

// NewSessions calls the SessionService on conn.
func NewSessions(conn grpc.ClientConnInterface) *Sessions {
	return &Sessions{client: apiv1.NewSessionServiceClient(conn)}
}

// Session is a session and the Agent its pinned revision is of.
type Session struct {
	ID string
	// Namespace, Agent and AgentUID identify the Agent: its namespace, name
	// and metadata.uid when the revision was pinned. AgentUID is empty for a
	// session kagent records no Agent UID of.
	Namespace, Agent, AgentUID string
}

// List returns the IDs of every creator's sessions of the Agents in
// namespace, Agents that are gone included. ListSessions has no namespace
// filter: it lists every namespace's sessions, and those whose Agent
// reference is in namespace are kept.
func (s *Sessions) List(ctx context.Context, namespace string) ([]string, error) {
	var ids []string
	err := s.each(ctx, func(session Session) bool {
		if session.Namespace == namespace {
			ids = append(ids, session.ID)
		}
		return false
	})
	return ids, err
}

// Any reports whether a creator holds a session of the Agents in namespace,
// Agents that are gone included, as List finds them. It stops at the page
// that holds the first one.
func (s *Sessions) Any(ctx context.Context, namespace string) (bool, error) {
	held := false
	err := s.each(ctx, func(session Session) bool {
		held = held || session.Namespace == namespace
		return held
	})
	return held, err
}

// ListAll returns every creator's sessions of every namespace, with the
// Agent each one's pinned revision is of, Agents that are gone included.
func (s *Sessions) ListAll(ctx context.Context) ([]Session, error) {
	var sessions []Session
	err := s.each(ctx, func(session Session) bool {
		sessions = append(sessions, session)
		return false
	})
	return sessions, err
}

// each calls visit with every creator's sessions, page by page, and stops
// after the page on which visit returned true.
func (s *Sessions) each(ctx context.Context, visit func(Session) bool) error {
	err := eachPage(func(page *apiv1.PageRequest) (*apiv1.PageResponse, bool, error) {
		resp, err := s.client.ListSessions(ctx, &apiv1.ListSessionsRequest{AllCreators: true, Page: page})
		if err != nil {
			return nil, false, err
		}
		done := false
		for _, session := range resp.GetSessions() {
			agent := session.GetAgent()
			done = visit(Session{
				ID:        session.GetId(),
				Namespace: agent.GetRef().GetNamespace(),
				Agent:     agent.GetRef().GetName(),
				AgentUID:  agent.GetUid(),
			}) || done
		}
		return resp.GetPage(), done, nil
	})
	if err != nil {
		return fmt.Errorf("kagent ListSessions: %w", err)
	}
	return nil
}

// Delete deletes one session without force: kagent refuses a session that is
// busy (IsBusy). The controller ends its runtime asynchronously.
//
// NotFound is an error, not "already gone": the session was just listed, and
// kagent answers NotFound both for a session that is gone and for another
// creator's session when it refuses this caller the cluster-wide `delete`
// on sessions (giantswarm/kagent-extensions#27). The returned error keeps
// kagent's gRPC status.
func (s *Sessions) Delete(ctx context.Context, id string) error {
	_, err := s.client.DeleteSession(ctx, &apiv1.DeleteSessionRequest{SessionId: id})
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("kagent DeleteSession %s: listed but not found: deleted meanwhile, or kagent refuses another creator's session to this caller: %w", id, err)
	}
	if err != nil {
		return fmt.Errorf("kagent DeleteSession %s: %w", id, err)
	}
	return nil
}

// IsBusy reports whether err is kagent refusing to delete a session for now:
// it has a running turn (FailedPrecondition) or a conflicting lifecycle
// operation (Aborted). A later delete can succeed.
func IsBusy(err error) bool {
	code := status.Code(err)
	return code == codes.FailedPrecondition || code == codes.Aborted
}
