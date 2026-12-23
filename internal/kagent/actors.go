package kagent

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/giantswarm/agent-platform-operator/internal/grpcwire"
)

const (
	methodListSubstrateActors = "/kagent.api.v1.SystemService/ListSubstrateActors"

	// ListSubstrateActorsRequest: page = 2, atespace = 6.
	fieldActorsPage protowire.Number = 2
	fieldAtespace   protowire.Number = 6
	// ListSubstrateActorsResponse: ate_api_error = 2, actors = 3, page = 4.
	fieldATEAPIError        protowire.Number = 2
	fieldActors             protowire.Number = 3
	fieldActorsResponsePage protowire.Number = 4
)

// Actors lists Substrate's actors through the controller's SystemService.
//
// The controller leaves out the actors of an atespace the caller may not list
// instead of refusing the call, so the caller needs `list` on
// substrateactors.api.kagent.dev cluster-wide: with less, an atespace that
// still has actors can look empty.
type Actors struct{ conn *grpcwire.Conn }

// NewActors calls the SystemService on conn.
func NewActors(conn *grpcwire.Conn) *Actors { return &Actors{conn: conn} }

// Count is the number of actors in atespace, whatever their state: an actor
// that exists can still upload a snapshot. kagent names an actor's atespace
// after its Agent's namespace.
func (a *Actors) Count(ctx context.Context, atespace string) (int, error) {
	n := 0
	token := ""
	for range maxPages {
		page := grpcwire.Message(nil).Uint(fieldLimit, pageSize).String(fieldPageToken, token)
		req := grpcwire.Message(nil).Message(fieldActorsPage, page).String(fieldAtespace, atespace)
		resp, err := a.conn.Invoke(ctx, methodListSubstrateActors, req)
		if err != nil {
			return 0, fmt.Errorf("kagent ListSubstrateActors %s: %w", atespace, err)
		}
		fields, err := grpcwire.Fields(resp)
		if err != nil {
			return 0, fmt.Errorf("kagent ListSubstrateActors %s: %w", atespace, err)
		}
		// The controller answers OK with no actors when Substrate fails.
		if detail := string(grpcwire.First(fields, fieldATEAPIError)); detail != "" {
			return 0, fmt.Errorf("kagent ListSubstrateActors %s: %w", atespace, errors.New(detail))
		}
		n += len(fields[fieldActors])
		next, err := grpcwire.Fields(grpcwire.First(fields, fieldActorsResponsePage))
		if err != nil {
			return 0, fmt.Errorf("kagent ListSubstrateActors %s: %w", atespace, err)
		}
		if token = string(grpcwire.First(next, fieldNextPageToken)); token == "" {
			return n, nil
		}
	}
	return 0, fmt.Errorf("kagent ListSubstrateActors %s: %w", atespace, grpcwire.ErrPageLimit)
}
