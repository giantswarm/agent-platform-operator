// Package kagent lists and deletes an organization's sessions through the
// kagent controller's SessionService, as the operator's ServiceAccount.
//
// The controller authenticates the ServiceAccount's projected token (its
// machine audience) and reviews a listing of every creator's sessions as a
// cluster-wide `list` on sessions.api.kagent.dev; the agent-platform chart
// grants the operator `list` and `delete` there. The messages are those of
// kagent's proto/kagent/api/v1/{sessions,common}.proto.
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
	// Session: id = 1, agent = 15; AgentProvenance: ref = 1;
	// ResourceReference: namespace = 1.
	fieldSessionID    protowire.Number = 1
	fieldSessionAgent protowire.Number = 15
	fieldAgentRef     protowire.Number = 1
	fieldNamespace    protowire.Number = 1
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

// List returns the IDs of every creator's sessions of the Agents in
// namespace, Agents that are gone included. ListSessions has no namespace
// filter: it lists every namespace's sessions, and those whose Agent
// reference is in namespace are kept.
func (s *Sessions) List(ctx context.Context, namespace string) ([]string, error) {
	return s.list(ctx, namespace, 0)
}

// Any reports whether a creator holds a session of the Agents in namespace,
// Agents that are gone included, as List finds them. It stops at the page
// that holds the first one.
func (s *Sessions) Any(ctx context.Context, namespace string) (bool, error) {
	ids, err := s.list(ctx, namespace, 1)
	return len(ids) > 0, err
}

// list lists as List does, and stops after the page on which it holds enough
// IDs (0: every page).
func (s *Sessions) list(ctx context.Context, namespace string, enough int) ([]string, error) {
	var ids []string
	token := ""
	for range maxPages {
		page := grpcwire.Message(nil).Uint(fieldLimit, pageSize).String(fieldPageToken, token)
		req := grpcwire.Message(nil).Bool(fieldAllCreators, true).Message(fieldPage, page)
		resp, err := s.conn.Invoke(ctx, methodListSessions, req)
		if err != nil {
			return nil, fmt.Errorf("kagent ListSessions: %w", err)
		}
		fields, err := grpcwire.Fields(resp)
		if err != nil {
			return nil, fmt.Errorf("kagent ListSessions: %w", err)
		}
		for _, raw := range fields[fieldSessions] {
			id, of, err := sessionOf(raw)
			if err != nil {
				return nil, fmt.Errorf("kagent ListSessions: %w", err)
			}
			if of == namespace {
				ids = append(ids, id)
			}
		}
		next, err := grpcwire.Fields(grpcwire.First(fields, fieldResponsePage))
		if err != nil {
			return nil, fmt.Errorf("kagent ListSessions: %w", err)
		}
		if token = string(grpcwire.First(next, fieldNextPageToken)); token == "" || (enough > 0 && len(ids) >= enough) {
			return ids, nil
		}
	}
	return nil, fmt.Errorf("kagent ListSessions: %w", grpcwire.ErrPageLimit)
}

// sessionOf reads a Session's ID and its Agent's namespace.
func sessionOf(raw []byte) (id, namespace string, err error) {
	session, err := grpcwire.Fields(raw)
	if err != nil {
		return "", "", err
	}
	provenance, err := grpcwire.Fields(grpcwire.First(session, fieldSessionAgent))
	if err != nil {
		return "", "", err
	}
	fields, err := grpcwire.Fields(grpcwire.First(provenance, fieldAgentRef))
	if err != nil {
		return "", "", err
	}
	return string(grpcwire.First(session, fieldSessionID)), string(grpcwire.First(fields, fieldNamespace)), nil
}

// Delete deletes one session; the controller ends its runtime
// asynchronously.
//
// NotFound is an error, not "already gone": the session was just listed, and
// kagent's session service reads a session to delete as the caller's own
// (WHERE user_id = caller) unless the caller is its control plane, so it
// answers NotFound for another creator's session. Until kagent authorizes a
// delete of any creator's session for a machine caller with cluster-wide
// `delete` on sessions (giantswarm/kagent-extensions#27, in the kagent line),
// the erasure stops at its Sessions step and says so.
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
