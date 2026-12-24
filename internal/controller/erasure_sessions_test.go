package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// deletableSessions lists its sessions and answers a delete with the status
// the session has.
type deletableSessions map[string]codes.Code

func (s deletableSessions) List(context.Context, string) ([]string, error) {
	ids := make([]string, 0, len(s))
	for id := range s {
		ids = append(ids, id)
	}
	return ids, nil
}

func (s deletableSessions) Any(context.Context, string) (bool, error) { return len(s) > 0, nil }

func (s deletableSessions) Delete(_ context.Context, id string) error {
	return status.Error(s[id], "kagent's reason")
}

// A session with a running turn, or one the session sweep is deleting, is not
// a failed cleanup step: the step looks again after the poll interval.
func TestEraseSessionsWaitsForABusySession(t *testing.T) {
	r := &OrganizationReconciler{Config: Config{Erasure: ErasureConfig{
		Poll:     10 * time.Second,
		Sessions: deletableSessions{"s-idle": codes.OK, "s-turn": codes.FailedPrecondition, "s-sweep": codes.Aborted},
	}}}

	wait, err := r.eraseSessions(t.Context(), []string{"agents-acme", ""})
	require.NoError(t, err)
	require.NotNil(t, wait)
	assert.Equal(t, 10*time.Second, wait.after)
	assert.Contains(t, wait.message, "1 sessions of agents-acme deleted")
	assert.Contains(t, wait.message, "2 sessions of agents-acme busy")
}

func TestEraseSessionsFailsOnARefusedDelete(t *testing.T) {
	r := &OrganizationReconciler{Config: Config{Erasure: ErasureConfig{
		Sessions: deletableSessions{"s-turn": codes.Aborted, "s-missing": codes.NotFound},
	}}}

	_, err := r.eraseSessions(t.Context(), []string{"agents-acme"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}
