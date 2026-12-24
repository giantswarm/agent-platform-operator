package kagent

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc"

	apiv1 "github.com/giantswarm/agent-platform-operator/internal/kagent/gen/kagent/api/v1"
)

// Actors lists Substrate's actors through the controller's SystemService.
//
// The controller refuses a caller that may list actors nowhere, but leaves
// out the actors of an atespace the caller may not list, so the caller needs
// `list` on substrateactors.api.kagent.dev cluster-wide: with a grant in some
// namespaces only, an atespace that still has actors can look empty.
type Actors struct{ client apiv1.SystemServiceClient }

// NewActors calls the SystemService on conn.
func NewActors(conn grpc.ClientConnInterface) *Actors {
	return &Actors{client: apiv1.NewSystemServiceClient(conn)}
}

// Count is the number of actors in atespace, whatever their state: an actor
// that exists can still upload a snapshot. kagent names an actor's atespace
// after its Agent's namespace.
func (a *Actors) Count(ctx context.Context, atespace string) (int, error) {
	n := 0
	err := eachPage(func(page *apiv1.PageRequest) (*apiv1.PageResponse, bool, error) {
		resp, err := a.client.ListSubstrateActors(ctx, &apiv1.ListSubstrateActorsRequest{Atespace: atespace, Page: page})
		if err != nil {
			return nil, false, err
		}
		// The controller answers OK with no actors when Substrate fails.
		if detail := resp.GetAteApiError(); detail != "" {
			return nil, false, errors.New(detail)
		}
		n += len(resp.GetActors())
		return resp.GetPage(), false, nil
	})
	if err != nil {
		return 0, fmt.Errorf("kagent ListSubstrateActors %s: %w", atespace, err)
	}
	return n, nil
}
