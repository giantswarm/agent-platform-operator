package controller_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

const (
	destinationsList = "credential-destinations"
	musterVersion    = "v1alpha1"
	specField        = "spec"
	keyField         = "key"
	typeField        = "type"
	providerField    = "provider"
)

var (
	egressGVK    = kagentGV.WithKind("EgressPolicy")
	mcpServerGVK = schema.GroupVersionKind{Group: "muster.giantswarm.io", Version: musterVersion, Kind: "MCPServer"}
)

// TestDestinationsEnvtest runs the operator on a cluster that serves no
// MCPServer kind at the start. The cases run in order.
func TestDestinationsEnvtest(t *testing.T) {
	c := startEnvtest(t, func(cfg *controller.Config) {
		cfg.PublicNamespace = controller.PublicNamespaceConfig{
			Name: publicNS, Harnesses: []string{curatedHarness}, Workers: publicWorkers, Poll: 200 * time.Millisecond,
		}
	})
	createNamespace(t, c.admin, publicNS)
	org := c.organization(t, "lists")
	private := c.readyNamespace(t, org)
	public := c.publicNamespace(t, org)

	t.Run("every Agent namespace is labelled and gets an empty list, with no MCPServer kind served", func(t *testing.T) {
		for _, ns := range []string{private.Name, public.Name, publicNS} {
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				got := &corev1.Namespace{}
				if assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKey{Name: ns}, got)) {
					assert.Equal(ct, v1alpha1.AgentsTrue, got.Labels[v1alpha1.AgentsLabel])
				}
			}, timeout, tick, "the label of %s", ns)
			list := c.destinations(t, ns)
			assert.Empty(t, list.Data, ns)
			assert.Equal(t, controller.ScopeDestinations, list.Labels[controller.ObjectLabel], ns)
			assert.Equal(t, operatorName, list.Labels[managedByLabel], ns)
			assert.Empty(t, list.OwnerReferences, ns)
		}
	})

	t.Run("an existing list is never changed", func(t *testing.T) {
		c.consumers(t, private.Name)
		before := c.destinations(t, private.Name)
		c.poke(t, org)
		require.Never(t, func() bool {
			got := &corev1.ConfigMap{}
			err := c.admin.Get(t.Context(), client.ObjectKey{Namespace: private.Name, Name: destinationsList}, got)
			return err != nil || got.ResourceVersion != before.ResourceVersion
		}, 2*time.Second, tick, "the operator wrote an existing list")
	})

	t.Run("a missing list is created from the namespace's consumers", func(t *testing.T) {
		require.NoError(t, c.admin.Delete(t.Context(), &corev1.ConfigMap{ObjectMeta: c.destinations(t, private.Name).ObjectMeta}))
		c.poke(t, org)
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			got := &corev1.ConfigMap{}
			if assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKey{Namespace: private.Name, Name: destinationsList}, got)) {
				assert.Equal(ct, map[string]string{
					"model-key":  "provider:Anthropic",
					"github-key": "https://api.github.com",
					"jira-key":   "https://jira.example.com",
				}, got.Data)
			}
		}, timeout, tick)
	})

	t.Run("the Agent namespace label is brought back", func(t *testing.T) {
		c.relabel(t, private, func(l map[string]string) { delete(l, v1alpha1.AgentsLabel) })
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			got := &corev1.Namespace{}
			if assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKeyFromObject(private), got)) {
				assert.Equal(ct, v1alpha1.AgentsTrue, got.Labels[v1alpha1.AgentsLabel])
			}
		}, timeout, tick)
	})
}

// destinations waits for the credential-destinations list of ns and returns
// it.
func (c *cluster) destinations(t *testing.T, ns string) *corev1.ConfigMap {
	t.Helper()
	list := &corev1.ConfigMap{}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: destinationsList}, list))
	}, timeout, tick, "the list of %s", ns)
	return list
}

// consumers installs muster's MCPServer kind and creates in ns a ModelConfig,
// an EgressPolicy and an MCPServer that each send a credential Secret.
func (c *cluster) consumers(t *testing.T, ns string) {
	t.Helper()
	c.installMCPServerKind(t)
	require.NoError(t, c.admin.Create(t.Context(), newObject(modelGVK, ns, "claude", nil, map[string]any{
		providerField: "Anthropic", "model": "claude-sonnet", "apiKeySecret": "model-key", "apiKeySecretKey": keyField,
	})))
	require.NoError(t, c.admin.Create(t.Context(), newObject(egressGVK, ns, "github", nil, map[string]any{
		"destinations": []any{map[string]any{
			"origin":         "https://api.github.com",
			"authentication": map[string]any{"header": "Authorization", "secretKeyRef": map[string]any{nameField: "github-key", keyField: "token"}},
		}},
	})))
	require.NoError(t, c.admin.Create(t.Context(), newObject(mcpServerGVK, ns, "jira", nil, map[string]any{
		"url":         "https://jira.example.com/mcp",
		"headersFrom": []any{map[string]any{nameField: "Authorization", "valueFrom": map[string]any{nameField: "jira-key"}}},
	})))
}

// installMCPServerKind installs a CRD of muster's MCPServer kind, with a spec
// of any shape, and waits until the API server serves it.
func (c *cluster) installMCPServerKind(t *testing.T) {
	t.Helper()
	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{nameField: "mcpservers.muster.giantswarm.io"},
		specField: map[string]any{
			"group": mcpServerGVK.Group,
			"names": map[string]any{"kind": "MCPServer", "listKind": "MCPServerList", "plural": "mcpservers", "singular": "mcpserver"},
			"scope": "Namespaced",
			"versions": []any{map[string]any{
				nameField: mcpServerGVK.Version, "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{
					typeField:    "object",
					"properties": map[string]any{specField: map[string]any{typeField: "object", "x-kubernetes-preserve-unknown-fields": true}},
				}},
			}},
		},
	}}
	require.NoError(t, c.admin.Create(t.Context(), crd))
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(mcpServerGVK.GroupVersion().WithKind("MCPServerList"))
		assert.NoError(ct, c.admin.List(t.Context(), list))
	}, timeout, tick)
}
