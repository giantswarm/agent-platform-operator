package controller_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// With no chart source in the platform namespace the operator creates it as
// the chart's RBAC lets it act; a write the API server refuses (an admission
// policy, as the agent-platform chart's before it admits this source) is
// reported as ChartSourceRefused and looked at again after the poll.
func TestPlatformChartSourceEnvtest(t *testing.T) {
	reconciler := func(t *testing.T, c *cluster) *controller.PlatformNamespaceReconciler {
		t.Helper()
		asOperator := rest.CopyConfig(c.rest)
		asOperator.Impersonate = rest.ImpersonationConfig{UserName: c.operator}
		op, err := client.New(asOperator, client.Options{Scheme: c.admin.Scheme()})
		require.NoError(t, err)
		return &controller.PlatformNamespaceReconciler{Client: op, APIReader: op, Config: c.config, Recorder: events.NewFakeRecorder(10), SyncPeriod: time.Hour}
	}

	t.Run("created", func(t *testing.T) {
		c := startEnvtest(t)
		r := reconciler(t, c)

		res, err := r.Reconcile(t.Context(), reconcile.Request{})
		require.NoError(t, err)
		assert.Equal(t, time.Hour, res.RequeueAfter)

		got := newObject(ociGVK, platformNS, agentChart, nil, nil)
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKeyFromObject(got), got))
		assert.Equal(t, "namespace", got.GetLabels()["agent-platform.giantswarm.io/organization-object"])
		assert.Equal(t, operatorName, got.GetLabels()[managedByLabel])
		spec, _, _ := unstructured.NestedMap(got.Object, "spec")
		assert.Equal(t, map[string]any{semverField: c.config.Chart.Semver}, spec["ref"])
	})

	t.Run("refused", func(t *testing.T) {
		c := startEnvtest(t)
		ctx := t.Context()
		const policy = "refuse-chart-source"
		fail, forbidden := admissionregistrationv1.Fail, metav1.StatusReasonForbidden
		require.NoError(t, c.admin.Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policy},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
				FailurePolicy: &fail,
				MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{ociGVK.Group}, APIVersions: []string{"*"}, Resources: []string{"ocirepositories"}},
					},
				}}},
				// As the agent-platform chart's policy refuses: Forbidden.
				Validations: []admissionregistrationv1.Validation{{Expression: "false", Message: "not admitted in the platform namespace", Reason: &forbidden}},
			},
		}))
		require.NoError(t, c.admin.Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: policy},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        policy,
				ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
				MatchResources: &admissionregistrationv1.MatchResources{NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{corev1.LabelMetadataName: platformNS},
				}},
			},
		}))
		// The API server enforces a new policy after a moment.
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			probe := newObject(ociGVK, platformNS, "probe", nil, map[string]any{intervalField: "10m", urlField: "oci://example.com/probe"})
			assert.True(ct, apierrors.IsForbidden(c.admin.Create(ctx, probe, client.DryRunAll)))
		}, timeout, tick)
		r := reconciler(t, c)

		res, err := r.Reconcile(ctx, reconcile.Request{})
		require.NoError(t, err)
		assert.Equal(t, controller.DefaultPublicNamespacePoll, res.RequeueAfter)
		assert.Contains(t, <-r.Recorder.(*events.FakeRecorder).Events, "Warning ChartSourceRefused")
		err = c.admin.Get(ctx, client.ObjectKey{Namespace: platformNS, Name: agentChart}, newObject(ociGVK, "", "", nil, nil))
		assert.True(t, apierrors.IsNotFound(err), "the refused source exists: %v", err)
	})
}
