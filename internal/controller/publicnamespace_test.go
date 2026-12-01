package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// publicAgents is the platform public namespace.
const publicAgents = "public-agents"

// TestPublicNamespaceConfigValidate is the check of --platform-public-namespace
// and --platform-public-namespace-workers at the operator's start.
func TestPublicNamespaceConfigValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     PublicNamespaceConfig
		refused string
	}{
		{name: "the platform public namespace", cfg: PublicNamespaceConfig{Name: publicAgents, Workers: 4}},
		{name: "no workers", cfg: PublicNamespaceConfig{Name: publicAgents}},
		{name: "the platform namespace", cfg: PublicNamespaceConfig{Name: "kagent"}, refused: "is the platform namespace"},
		{name: "an organization namespace's name", cfg: PublicNamespaceConfig{Name: "agents-public"}, refused: "the prefix of an organization's namespaces"},
		{name: "an organization's public namespace's name", cfg: PublicNamespaceConfig{Name: "public-agents-shared"}, refused: "the prefix of an organization's namespaces"},
		{name: "not a namespace name", cfg: PublicNamespaceConfig{Name: "Public_Agents"}, refused: "is not a valid namespace name"},
		{name: "a negative worker count", cfg: PublicNamespaceConfig{Name: publicAgents, Workers: -1}, refused: "is negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate("kagent")
			if tc.refused == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.refused)
		})
	}
}
