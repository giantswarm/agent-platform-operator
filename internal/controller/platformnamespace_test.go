package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// platformNS is the platform namespace the tests configure: any name, so
// the reconciler is seen to take it from Config.PlatformNamespace.
const platformNS = "platform-components"

// platformSource is an OCIRepository named after the chart in platformNS.
func platformSource(labels map[string]string, spec map[string]any) *unstructured.Unstructured {
	u := chartCopy(labels, spec)
	u.SetNamespace(platformNS)
	u.SetUID(types.UID("uid-platform-source"))
	return u
}

// platformReconciler is a PlatformNamespaceReconciler of platformNS with
// objects on a fake API server, and a count of the writes it makes.
func platformReconciler(t *testing.T, objects ...client.Object) (*PlatformNamespaceReconciler, client.Client, *int) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNS}}
	writes := 0
	c := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(append(objects, ns)...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			writes++
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	r := &PlatformNamespaceReconciler{
		Client: c, APIReader: c, SyncPeriod: 10 * time.Minute, Recorder: events.NewFakeRecorder(10),
		Config: Config{PlatformNamespace: platformNS, Chart: chart, Erasure: ErasureConfig{HelmRelease: testHelmReleaseGVK}},
	}
	return r, c, &writes
}

func getPlatformSource(t *testing.T, c client.Client) *unstructured.Unstructured {
	t.Helper()
	got := platformSource(nil, nil)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(got), got))
	return got
}

// The platform namespace gets the agent chart's OCIRepository, as an
// organization namespace does: a platform editor may only read
// OCIRepositories, so the first agent there needs the operator's.
func TestPlatformNamespaceKeepsTheChartSource(t *testing.T) {
	r, c, writes := platformReconciler(t)

	res, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, res.RequeueAfter)

	got := getPlatformSource(t, c)
	assert.Equal(t, chartSpec(nil), got.Object["spec"])
	assert.Equal(t, ownLabels(ScopeNamespace), got.GetLabels())

	*writes = 0
	_, err = r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Zero(t, *writes, "the second reconcile wrote the source again")
}

// The platform namespace's existing chart source, which agent-manager
// created with the first agent there (labelled as agent-manager's, or by an
// older agent-manager with no label at all), is adopted in place: the same
// object (its UID), so every HelmRelease whose chartRef names it keeps
// resolving, with the operator's labels and the configured spec. Every
// other label and spec field stays.
func TestPlatformNamespaceAdoptsTheChartSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   map[string]string
	}{
		{
			name: "no labels",
			want: ownLabels(ScopeNamespace),
		},
		{
			name:   "labelled managed-by agent-manager",
			labels: map[string]string{managedByLabel: agentManager, noteLabel: noteValue},
			want:   map[string]string{ObjectLabel: ScopeNamespace, managedByLabel: managedByValue, noteLabel: noteValue},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := platformSource(tc.labels, oldSpec())
			r, c, writes := platformReconciler(t, existing, chartRelease(triageRelease, chart.Name()))

			_, err := r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err)

			got := getPlatformSource(t, c)
			assert.Equal(t, existing.GetUID(), got.GetUID(), "adopted in place, not recreated")
			assert.Equal(t, tc.want, got.GetLabels())
			assert.Equal(t, chartSpec(map[string]any{fieldInsecure: true, fieldProvider: providerValue}), got.Object["spec"])

			*writes = 0
			_, err = r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err)
			assert.Zero(t, *writes, "the second reconcile wrote the source again")
		})
	}
}

// An adopted source on a lower major than the configured range keeps its
// ref until agent-manager migrate marks the namespace's releases ready, as
// an organization's does: the labels and the url are taken over at once.
func TestPlatformNamespaceAdoptionWaitsForMigrateAcrossAMajor(t *testing.T) {
	v2 := map[string]any{fieldSemver: v2Line}
	existing := platformSource(map[string]string{managedByLabel: agentManager}, chartSpec(map[string]any{fieldURL: "oci://old.example.com/agent", fieldRef: v2}))
	hr := chartRelease(triageRelease, chart.Name())
	hr.SetNamespace(platformNS)
	r, c, _ := platformReconciler(t, existing, hr)
	r.Config.Chart.Semver = ">=3.0.0 <4.0.0"

	res, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err, "a held source is not a failure to retry")
	assert.Equal(t, DefaultMigrationPoll, res.RequeueAfter)

	got := getPlatformSource(t, c)
	assert.Equal(t, ownLabels(ScopeNamespace), got.GetLabels())
	ref, _, _ := unstructured.NestedMap(got.Object, "spec", fieldRef)
	assert.Equal(t, v2, ref, "the ref stays on the old major")
	url, _, _ := unstructured.NestedString(got.Object, "spec", fieldURL)
	assert.Equal(t, chart.URL, url)
}

// A source of that name another writer keeps is left as it is: one Flux
// applies from git (the operator's write would flap with Flux's, and the
// file's removal would prune it), another manager's, or another scope of the
// operator's own. The reconcile is not a failure to retry; it looks again
// after the poll.
func TestPlatformNamespaceLeavesAnotherWritersChartSource(t *testing.T) {
	for _, tc := range []struct {
		name     string
		labels   map[string]string
		mentions string
	}{
		{name: "applied by a Flux Kustomization", labels: map[string]string{managedByLabel: agentManager, "kustomize.toolkit.fluxcd.io/name": "flux", "kustomize.toolkit.fluxcd.io/namespace": "flux-giantswarm"},
			mentions: "kustomize.toolkit.fluxcd.io/name"},
		{name: "rendered by a HelmRelease", labels: map[string]string{"helm.toolkit.fluxcd.io/name": "agent-platform"}, mentions: "helm.toolkit.fluxcd.io/name"},
		{name: "managed by another writer", labels: map[string]string{managedByLabel: "Helm"}, mentions: managedByLabel + "=Helm"},
		{name: "another scope of the operator's", labels: map[string]string{ObjectLabel: ScopeCurated}, mentions: ObjectLabel + "=" + ScopeCurated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := platformSource(tc.labels, oldSpec())
			r, c, writes := platformReconciler(t, existing)

			res, err := r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err)
			assert.Equal(t, DefaultPublicNamespacePoll, res.RequeueAfter)
			assert.Zero(t, *writes)
			got := getPlatformSource(t, c)
			assert.Equal(t, tc.labels, got.GetLabels())
			assert.Equal(t, oldSpec(), got.Object["spec"])

			event := <-r.Recorder.(*events.FakeRecorder).Events
			assert.Contains(t, event, "Warning "+reasonNameTaken)
			assert.Contains(t, event, tc.mentions)
		})
	}
}

// A write the API server refuses (the agent-platform chart's admission
// policy, before it admits the operator's chart source in the platform
// namespace) is a state to report and look at again after the poll, not a
// failure to retry at once.
func TestPlatformNamespaceRefusedWrite(t *testing.T) {
	r, _, _ := platformReconciler(t)
	refusing := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNS}}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Group: "source.toolkit.fluxcd.io", Resource: "ocirepositories"}, obj.GetName(), assert.AnError)
			},
		}).Build()
	r.Client, r.APIReader = refusing, refusing

	res, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Equal(t, DefaultPublicNamespacePoll, res.RequeueAfter)

	assert.Contains(t, <-r.Recorder.(*events.FakeRecorder).Events, "Warning "+reasonChartSourceRefused)
}
