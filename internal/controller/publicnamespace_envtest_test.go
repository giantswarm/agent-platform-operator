package controller_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

const (
	// publicNS is the platform public namespace.
	publicNS = "public-agents"
	// publicWorkers is its worker count.
	publicWorkers = 3
	// codingHarness is a Harness it copies that the platform namespace does
	// not hold at the start.
	codingHarness = "claude"
	// readyMetric is the operator's metric of its state.
	readyMetric = "agent_platform_operator_public_namespace_ready"
)

// TestPublicNamespaceEnvtest runs the operator with the platform public
// namespace configured. The cases run in order on its one namespace.
func TestPublicNamespaceEnvtest(t *testing.T) {
	c := startEnvtest(t, func(cfg *controller.Config) {
		cfg.PublicNamespace = controller.PublicNamespaceConfig{
			Name: publicNS, Harnesses: []string{curatedHarness, codingHarness},
			Workers: publicWorkers, Poll: 200 * time.Millisecond,
		}
	})

	t.Run("the operator does not create the namespace, and its metric says it is missing", func(t *testing.T) {
		c.publicState(t, "NamespaceMissing", 0)
		err := c.admin.Get(t.Context(), client.ObjectKey{Name: publicNS}, &corev1.Namespace{})
		assert.True(t, apierrors.IsNotFound(err), "the operator created the namespace: %v", err)
	})

	t.Run("the namespace gets the copies and the chart source, and no Agent copy, binding or Helm ServiceAccount", func(t *testing.T) {
		createNamespace(t, c.admin, publicNS)

		harness := c.eventually(t, harnessGVK, publicNS, curatedHarness, func(ct *assert.CollectT, h *unstructured.Unstructured) {
			assert.Equal(ct, curatedPool, str(h, "spec", "substrate", "workerPoolRef", "name"))
		})
		assert.Equal(t, "s3://"+snapshotBucket+"/"+publicNS+"/"+curatedHarness, str(harness, "spec", "substrate", "snapshotPolicy", "location"))
		assert.Equal(t, harnessImage, str(harness, "spec", "workload", "image"))
		_, memory, _ := unstructured.NestedMap(harness.Object, "spec", "kagent", "memory")
		assert.False(t, memory, "kagent memory is on in the Harness copy")
		assert.Equal(t, controller.ScopeCurated, harness.GetLabels()[controller.ObjectLabel])
		assert.Equal(t, platformNS+"/"+curatedHarness, harness.GetAnnotations()[controller.CopiedFromAnnotation])

		pool := c.eventually(t, poolGVK, publicNS, curatedPool, nil)
		assert.Equal(t, workerImage, str(pool, "spec", "workerImage"))
		assert.Equal(t, poolSA, str(pool, "spec", "template", "serviceAccountName"))
		assert.Equal(t, publicNS, pool.GetLabels()["kagent.dev/worker-pool-namespace"])
		sa := &corev1.ServiceAccount{}
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: publicNS, Name: poolSA}, sa))
		assert.Equal(t, controller.ScopeCurated, sa.Labels[controller.ObjectLabel])
		c.eventually(t, npGVK, publicNS, workerPolicy, nil)
		oci := c.eventually(t, ociGVK, publicNS, agentChart, nil)
		assert.Equal(t, "oci://gsoci.azurecr.io/charts/giantswarm/agent", str(oci, "spec", "url"))
		// No ModelConfig yet: no worker.
		c.replicas(t, publicNS, 0)

		// The Harness codingHarness is missing from the platform namespace.
		event := c.publicEvent(t, corev1.EventTypeWarning, "SourceMissing")
		assert.Contains(t, event.Note, platformNS+"/"+codingHarness)
		assert.Equal(t, metav1.NamespaceDefault, event.Namespace, "an Event regarding a cluster-scoped object")
		assert.Equal(t, "agent-platform-operator", event.ReportingController)
		c.publicState(t, "SourceMissing", 0)

		require.Never(t, func() bool { return c.writtenInPublic() != "" }, 2*time.Second, tick,
			"the operator wrote an Agent, AgentTemplate or RemoteMCPServer copy, a binding, a quota or the Helm ServiceAccount in %s", publicNS)
	})

	t.Run("a Harness added to the platform namespace is copied, and the state turns Ready", func(t *testing.T) {
		// A Harness like the curated one, with its own snapshot location.
		spec, _, _ := unstructured.NestedMap(c.read(t, harnessGVK, platformNS, curatedHarness).Object, "spec")
		require.NoError(t, unstructured.SetNestedField(spec, "s3://platform-snapshots/"+codingHarness, "substrate", "snapshotPolicy", "location"))
		require.NoError(t, c.admin.Create(t.Context(), newObject(harnessGVK, platformNS, codingHarness, nil, spec)))
		c.eventually(t, harnessGVK, publicNS, codingHarness, func(ct *assert.CollectT, h *unstructured.Unstructured) {
			assert.Equal(ct, "s3://"+snapshotBucket+"/"+publicNS+"/"+codingHarness, str(h, "spec", "substrate", "snapshotPolicy", "location"))
		})
		c.publicEvent(t, corev1.EventTypeNormal, "Reconciled")
		c.publicState(t, "Reconciled", 1)
	})

	t.Run("a change of a curated source reaches the copy", func(t *testing.T) {
		c.editSource(t.Context(), t, harnessGVK, curatedHarness, func(h *unstructured.Unstructured) error {
			return unstructured.SetNestedField(h.Object, harnessImageNext, "spec", "workload", "image")
		})
		c.eventually(t, harnessGVK, publicNS, curatedHarness, func(ct *assert.CollectT, h *unstructured.Unstructured) {
			assert.Equal(ct, harnessImageNext, str(h, "spec", "workload", "image"))
		})
	})

	t.Run("an edit of a copy is reverted", func(t *testing.T) {
		harness := c.read(t, harnessGVK, publicNS, curatedHarness)
		require.NoError(t, unstructured.SetNestedField(harness.Object, "s3://elsewhere/x", "spec", "substrate", "snapshotPolicy", "location"))
		require.NoError(t, c.admin.Update(t.Context(), harness))
		c.eventually(t, harnessGVK, publicNS, curatedHarness, func(ct *assert.CollectT, h *unstructured.Unstructured) {
			assert.Equal(ct, "s3://"+snapshotBucket+"/"+publicNS+"/"+curatedHarness, str(h, "spec", "substrate", "snapshotPolicy", "location"))
		})

		pool := c.read(t, poolGVK, publicNS, curatedPool)
		require.NoError(t, unstructured.SetNestedField(pool.Object, "gsoci.azurecr.io/giantswarm/substrate-worker:0.9.0", "spec", "workerImage"))
		require.NoError(t, c.admin.Update(t.Context(), pool))
		c.eventually(t, poolGVK, publicNS, curatedPool, func(ct *assert.CollectT, p *unstructured.Unstructured) {
			assert.Equal(ct, workerImage, str(p, "spec", "workerImage"))
		})
	})

	t.Run("the pool runs its workers while the namespace holds a ModelConfig and an Agent or a session", func(t *testing.T) {
		// An Agent and no ModelConfig: no worker.
		agent := newObject(agentGVK, publicNS, "shared", nil, agentSpec("Shared.", nil))
		require.NoError(t, c.admin.Create(t.Context(), agent))
		c.stays(t, publicNS, 0)

		c.modelConfig(t, publicNS, "anthropic", false)
		c.replicas(t, publicNS, publicWorkers)

		// The last Agent goes while a session of it is open: the workers
		// stay, so kagent can suspend the session's actor.
		const session = "b1b1b1b1-b1b1-b1b1-b1b1-b1b1b1b1b1b1"
		c.sessions.addOf(publicNS, "shared", "alice@example.com", session)
		require.NoError(t, c.admin.Delete(t.Context(), agent))
		c.eventuallyAbsent(t, agentGVK, publicNS, "shared")
		c.stays(t, publicNS, publicWorkers)

		// The session goes: so do the workers, at the next reconcile.
		c.sessions.delete(session)
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			c.pokePublic(t)
			got, _, _ := unstructured.NestedInt64(c.read(t, poolGVK, publicNS, curatedPool).Object, "spec", "replicas")
			assert.Zero(ct, got)
		}, timeout, tick)
	})
}

// publicState waits until the operator's metric gives the platform public
// namespace reason and value.
func (c *cluster) publicState(t *testing.T, reason string, value float64) {
	t.Helper()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		families, err := metrics.Registry.Gather()
		if !assert.NoError(ct, err) {
			return
		}
		var series []string
		for _, f := range families {
			if f.GetName() != readyMetric {
				continue
			}
			for _, m := range f.GetMetric() {
				labels := map[string]string{}
				for _, l := range m.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				if labels["namespace"] != publicNS {
					continue
				}
				series = append(series, labels["reason"])
				assert.Equal(ct, reason, labels["reason"])
				assert.Equal(ct, value, m.GetGauge().GetValue())
			}
		}
		assert.Len(ct, series, 1, "the series of %s for %s", readyMetric, publicNS)
	}, timeout, tick)
}

// publicEvent waits until an Event of eventType with reason regards the
// platform public namespace, and returns it.
func (c *cluster) publicEvent(t *testing.T, eventType, reason string) *eventsv1.Event {
	t.Helper()
	var got *eventsv1.Event
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		list := &eventsv1.EventList{}
		if !assert.NoError(ct, c.admin.List(t.Context(), list)) {
			return
		}
		for i := range list.Items {
			e := &list.Items[i]
			if e.Regarding.Kind == "Namespace" && e.Regarding.Name == publicNS && e.Type == eventType && e.Reason == reason {
				got = e
				return
			}
		}
		assert.Fail(ct, "no Event", "no %s Event %s regards the Namespace %s", eventType, reason, publicNS)
	}, timeout, tick)
	return got
}

// pokePublic reconciles the platform public namespace: a label on its pool
// copy is an event of its own. It stands for the sync period.
func (c *cluster) pokePublic(t require.TestingT) {
	patch := []byte(`{"metadata":{"labels":{"test.giantswarm.io/poke":"` + time.Now().Format("150405.000000") + `"}}}`)
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(poolGVK)
	pool.SetNamespace(publicNS)
	pool.SetName(curatedPool)
	require.NoError(t, c.admin.Patch(context.Background(), pool, client.RawPatch(types.MergePatchType, patch)))
}

// writtenInPublic names what the operator must not write in the platform
// public namespace and finds there: an Agent, AgentTemplate or
// RemoteMCPServer, a RoleBinding, a ResourceQuota or the Helm
// ServiceAccount; "" when it finds none. A failed read names itself.
func (c *cluster) writtenInPublic() string {
	ctx := context.Background()
	for _, gvk := range []schema.GroupVersionKind{agentGVK, templateGVK, serverGVK} {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := c.admin.List(ctx, list, client.InNamespace(publicNS)); err != nil {
			return "list " + gvk.Kind + ": " + err.Error()
		}
		if len(list.Items) > 0 {
			return gvk.Kind + " " + list.Items[0].Name
		}
	}
	bindings := &rbacv1.RoleBindingList{}
	if err := c.admin.List(ctx, bindings, client.InNamespace(publicNS)); err != nil || len(bindings.Items) > 0 {
		return "a RoleBinding"
	}
	quotas := &corev1.ResourceQuotaList{}
	if err := c.admin.List(ctx, quotas, client.InNamespace(publicNS)); err != nil || len(quotas.Items) > 0 {
		return "a ResourceQuota"
	}
	if err := c.admin.Get(ctx, client.ObjectKey{Namespace: publicNS, Name: helmSA}, &corev1.ServiceAccount{}); !apierrors.IsNotFound(err) {
		return "the Helm ServiceAccount"
	}
	return ""
}
