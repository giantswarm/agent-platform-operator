// Package kagent lists and deletes an organization's sessions, and lists its
// Substrate actors, through the kagent controller, as the operator's
// ServiceAccount.
//
// The controller authenticates the ServiceAccount's projected token (its
// machine audience) and reviews each call against RBAC: a listing of every
// creator's sessions as a cluster-wide `list` on sessions.api.kagent.dev, a
// delete of another creator's session as a cluster-wide `delete` there, and a
// listing of actors as `list` on substrateactors.api.kagent.dev. The
// agent-platform chart grants the operator all three. The messages are those
// of kagent's proto/kagent/api/v1/{sessions,system,common}.proto.
package kagent

import (
	"context"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/giantswarm/agent-platform-operator/internal/grpcwire"
)

const (
	methodListSessions  = "/kagent.api.v1.SessionService/ListSessions"
	methodDeleteSession = "/kagent.api.v1.SessionService/DeleteSession"

	// ListSessionsRequest: all_creators = 2, page = 3.
	fieldAllCreators protowire.Number = 2
	fieldPage        protowire.Number = 3
	// PageRequest: limit = 1, page_token = 2.
	fieldLimit     protowire.Number = 1
	fieldPageToken protowire.Number = 2
	// ListSessionsResponse: sessions = 1, page = 2; PageResponse:
	// next_page_token = 1.
	fieldSessions      protowire.Number = 1
	fieldResponsePage  protowire.Number = 2
	fieldNextPageToken protowire.Number = 1
	// Session: id = 1, agent = 15; AgentProvenance: ref = 1, uid = 2;
	// ResourceReference: namespace = 1, name = 2.
	fieldSessionID    protowire.Number = 1
	fieldSessionAgent protowire.Number = 15
	fieldAgentRef     protowire.Number = 1
	fieldAgentUID     protowire.Number = 2
	fieldNamespace    protowire.Number = 1
	fieldName         protowire.Number = 2
	// DeleteSessionRequest: session_id = 1.
	fieldDeleteID protowire.Number = 1

	// pageSize is the controller's cap for ListSessions.
	pageSize = 100
	// maxPages bounds how far a listing is followed, so a misbehaving
	// next_page_token cannot loop forever.
	maxPages = 1000
)

// Sessions is the controller's SessionService.
type Sessions struct{ conn *grpcwire.Conn }

// New calls the SessionService on conn.
func New(conn *grpcwire.Conn) *Sessions { return &Sessions{conn: conn} }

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
	token := ""
	for range maxPages {
		page := grpcwire.Message(nil).Uint(fieldLimit, pageSize).String(fieldPageToken, token)
		req := grpcwire.Message(nil).Bool(fieldAllCreators, true).Message(fieldPage, page)
		resp, err := s.conn.Invoke(ctx, methodListSessions, req)
		if err != nil {
			return fmt.Errorf("kagent ListSessions: %w", err)
		}
		fields, err := grpcwire.Fields(resp)
		if err != nil {
			return fmt.Errorf("kagent ListSessions: %w", err)
		}
		done := false
		for _, raw := range fields[fieldSessions] {
			session, err := sessionOf(raw)
			if err != nil {
				return fmt.Errorf("kagent ListSessions: %w", err)
			}
			done = visit(session) || done
		}
		next, err := grpcwire.Fields(grpcwire.First(fields, fieldResponsePage))
		if err != nil {
			return fmt.Errorf("kagent ListSessions: %w", err)
		}
		if token = string(grpcwire.First(next, fieldNextPageToken)); token == "" || done {
			return nil
		}
	}
	return fmt.Errorf("kagent ListSessions: %w", grpcwire.ErrPageLimit)
}

// sessionOf reads a Session's ID and its Agent.
func sessionOf(raw []byte) (Session, error) {
	session, err := grpcwire.Fields(raw)
	if err != nil {
		return Session{}, err
	}
	provenance, err := grpcwire.Fields(grpcwire.First(session, fieldSessionAgent))
	if err != nil {
		return Session{}, err
	}
	ref, err := grpcwire.Fields(grpcwire.First(provenance, fieldAgentRef))
	if err != nil {
		return Session{}, err
	}
	return Session{
		ID:        string(grpcwire.First(session, fieldSessionID)),
		Namespace: string(grpcwire.First(ref, fieldNamespace)),
		Agent:     string(grpcwire.First(ref, fieldName)),
		AgentUID:  string(grpcwire.First(provenance, fieldAgentUID)),
	}, nil
}

// Delete deletes one session without force: kagent refuses a session with a
// running turn (FailedPrecondition) or a conflicting lifecycle operation
// (Aborted). The controller ends its runtime asynchronously.
//
// NotFound is an error, not "already gone": the session was just listed, and
// kagent answers NotFound both for a session that is gone and for another
// creator's session when it refuses this caller the cluster-wide `delete`
// on sessions (giantswarm/kagent-extensions#27). The returned error keeps
// kagent's gRPC status.
func (s *Sessions) Delete(ctx context.Context, id string) error {
	_, err := s.conn.Invoke(ctx, methodDeleteSession, grpcwire.Message(nil).String(fieldDeleteID, id))
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("kagent DeleteSession %s: listed but not found: deleted meanwhile, or kagent refuses another creator's session to this caller: %w", id, err)
	}
	if err != nil {
		return fmt.Errorf("kagent DeleteSession %s: %w", id, err)
	}
	return nil
}
