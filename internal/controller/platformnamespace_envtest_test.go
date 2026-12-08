package controller_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

// The platform namespace's chart source, created by agent-manager with the
// first agent there (labelled as agent-manager's, or with no label by an
// older release), is adopted in place by the operator as the chart's RBAC
// lets it act: the same object, so the agent's HelmRelease keeps resolving
// its chartRef, with the operator's labels and the configured spec.
func TestPlatformChartSourceAdoptionEnvtest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
	}{
		{name: "no labels"},
		{name: "managed by agent-manager", labels: map[string]string{managedByLabel: "agent-manager"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startEnvtest(t)
			ctx := t.Context()
			existing := newObject(ociGVK, platformNS, agentChart, tc.labels, map[string]any{
				intervalField: "10m",
				urlField:      "oci://gsoci.azurecr.io/charts/giantswarm/agent",
				"ref":         map[string]any{semverField: "2.6.x"},
			})
			require.NoError(t, c.admin.Create(ctx, existing))
			require.NoError(t, c.admin.Create(ctx, newObject(helmReleaseGVK, platformNS, "sre", nil, helmReleaseSpec)))

			asOperator := rest.CopyConfig(c.rest)
			asOperator.Impersonate = rest.ImpersonationConfig{UserName: c.operator}
			op, err := client.New(asOperator, client.Options{Scheme: c.admin.Scheme()})
			require.NoError(t, err)
			r := &controller.PlatformNamespaceReconciler{Client: op, APIReader: op, Config: c.config, Recorder: events.NewFakeRecorder(10), SyncPeriod: time.Hour}

			res, err := r.Reconcile(ctx, reconcile.Request{})
			require.NoError(t, err)
			assert.Equal(t, time.Hour, res.RequeueAfter, "Ready: looked at again after the sync period only")

			got := newObject(ociGVK, platformNS, agentChart, nil, nil)
			require.NoError(t, c.admin.Get(ctx, client.ObjectKeyFromObject(got), got))
			assert.Equal(t, existing.GetUID(), got.GetUID(), "adopted in place, not recreated")
			assert.Equal(t, "namespace", got.GetLabels()["agent-platform.giantswarm.io/organization-object"])
			assert.Equal(t, operatorName, got.GetLabels()[managedByLabel])
			spec, _, _ := unstructured.NestedMap(got.Object, "spec")
			assert.Equal(t, chartInterval, spec[intervalField])
			assert.Equal(t, map[string]any{semverField: "2.x"}, spec["ref"])
		})
	}
}
