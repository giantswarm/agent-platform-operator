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
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// platformNS is the platform namespace the tests configure: any name, so
// the reconciler is seen to take it from Config.PlatformNamespace.
const platformNS = "platform-components"

// v3Line is a configured range of chart major 3.
const v3Line = ">=3.0.0 <4.0.0"

// refTag is the OCIRepository spec.ref field that pins a tag.
const refTag = "tag"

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

// platformRelease is a HelmRelease in platformNS on the chart source.
func platformRelease() *unstructured.Unstructured {
	hr := chartRelease(triageRelease, chart.Name())
	hr.SetNamespace(platformNS)
	return hr
}

// agentManagerSource is agent-manager's chart source in platformNS on ref
// (and another registry), as migrate leaves it.
func agentManagerSource(rng string) *unstructured.Unstructured {
	return platformSource(map[string]string{managedByLabel: agentManager},
		chartSpec(map[string]any{fieldURL: "oci://old.example.com/agent", fieldRef: map[string]any{fieldSemver: rng}}))
}

// agent-manager's migrate moves the platform namespace's chart source across
// a major itself and writes no ready mark there, so the operator never moves
// its spec.ref across a major, in either direction, and waits for no mark:
// a source on a lower major (migrate has not run the hop yet; a ready mark
// there changes nothing) or on a higher one (migrate ran the hop before the
// operator's configuration caught up) keeps its ref, with a HelmRelease on
// it. The labels and the url are taken over at once, and the state is
// reported (ChartSourceHeld, naming migrate).
func TestPlatformNamespaceLeavesTheMajorToMigrate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		have, want string
		objects    []client.Object
	}{
		{name: "source on a lower major", have: v2Line, want: v3Line},
		{name: "source on a lower major, a ready mark there", have: v2Line, want: v3Line, objects: []client.Object{
			func() client.Object { cm := migrateReport("3", triageRelease); cm.Namespace = platformNS; return cm }(),
		}},
		{name: "source on a higher major", have: v3Line, want: chartRange},
		{name: "source on a range across majors", have: ">=2.6.0 <4.0.0", want: v3Line},
		{name: "source on the configured major and beyond the probed majors", have: beyondProbedRange, want: lastProbedLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, c, writes := platformReconciler(t, append(tc.objects, agentManagerSource(tc.have), platformRelease())...)
			r.Config.Chart.Semver = tc.want

			res, err := r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err, "a held source is not a failure to retry")
			assert.Equal(t, DefaultMigrationPoll, res.RequeueAfter)
			assert.Equal(t, 1, *writes, "the labels and url only")

			got := getPlatformSource(t, c)
			assert.Equal(t, ownLabels(ScopeNamespace), got.GetLabels())
			ref, _, _ := unstructured.NestedMap(got.Object, "spec", fieldRef)
			assert.Equal(t, map[string]any{fieldSemver: tc.have}, ref, "the ref stays on its major")
			url, _, _ := unstructured.NestedString(got.Object, "spec", fieldURL)
			assert.Equal(t, chart.URL, url)

			event := <-r.Recorder.(*events.FakeRecorder).Events
			assert.Contains(t, event, "Warning "+reasonChartSourceHeld)
			assert.Contains(t, event, "migrate moves the platform namespace's chart source across a chart major")

			*writes = 0
			_, err = r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err)
			assert.Zero(t, *writes, "the held ref was written again")
		})
	}
}

// Within the configured major the platform namespace's source follows the
// configured range at once, with a HelmRelease on it and no mark.
func TestPlatformNamespaceMovesTheRangeWithinAMajor(t *testing.T) {
	r, c, _ := platformReconciler(t, agentManagerSource("2.6.x"), platformRelease())

	res, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, res.RequeueAfter)

	got := getPlatformSource(t, c)
	assert.Equal(t, chartSpec(nil), got.Object["spec"])
	assert.Equal(t, ownLabels(ScopeNamespace), got.GetLabels())
}

// A source of that name another writer keeps is left as it is: one Flux
// applies from git (the operator's write would flap with Flux's, and the
// file's removal would prune it), another manager's, or another scope of the
// operator's own. The reconcile is not a failure to retry; it looks again
// at the sync period, since only a person can change that.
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
			assert.Equal(t, 10*time.Minute, res.RequeueAfter, "NameTaken needs a person: looked at again at the sync period")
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

// With the sync period off, NameTaken is looked at again after the poll, not
// never.
func TestPlatformNamespaceNameTakenWithoutASyncPeriod(t *testing.T) {
	r, _, _ := platformReconciler(t, platformSource(map[string]string{managedByLabel: "Helm"}, oldSpec()))
	r.SyncPeriod = 0

	res, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Equal(t, DefaultPublicNamespacePoll, res.RequeueAfter)
	assert.Contains(t, <-r.Recorder.(*events.FakeRecorder).Events, "Warning "+reasonNameTaken)
}

// Without a sync period a Ready source is looked at again after the poll:
// there is no watch on it, so a deleted source would never return.
func TestPlatformNamespaceReadyWithoutASyncPeriod(t *testing.T) {
	r, c, _ := platformReconciler(t)
	r.SyncPeriod = 0

	res, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Equal(t, DefaultPublicNamespacePoll, res.RequeueAfter)

	require.NoError(t, c.Delete(t.Context(), getPlatformSource(t, c)))
	res, err = r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Equal(t, DefaultPublicNamespacePoll, res.RequeueAfter)
	getPlatformSource(t, c)
}

// A write the API server refuses (the agent-platform chart's admission
// policy, before it admits the operator's chart source in the platform
// namespace) is a state to report and look at again after the poll, not a
// failure to retry at once: a Create of a missing source, and an Update that
// adopts agent-manager's.
func TestPlatformNamespaceRefusedWrite(t *testing.T) {
	forbidden := func(name string) error {
		return apierrors.NewForbidden(schema.GroupResource{Group: "source.toolkit.fluxcd.io", Resource: "ocirepositories"}, name, assert.AnError)
	}
	for _, tc := range []struct {
		name    string
		objects []client.Object
		refuse  interceptor.Funcs
	}{
		{name: "create", refuse: interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
				return forbidden(obj.GetName())
			},
		}},
		{name: "update on adoption", objects: []client.Object{agentManagerSource(chartRange)}, refuse: interceptor.Funcs{
			Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
				return forbidden(obj.GetName())
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _ := platformReconciler(t)
			objects := append(tc.objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNS}})
			refusing := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(objects...).WithInterceptorFuncs(tc.refuse).Build()
			r.Client, r.APIReader = refusing, refusing

			res, err := r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err)
			assert.Equal(t, DefaultPublicNamespacePoll, res.RequeueAfter)
			assert.Contains(t, <-r.Recorder.(*events.FakeRecorder).Events, "Warning "+reasonChartSourceRefused)
			assert.Equal(t, map[string]float64{reasonChartSourceRefused: 0}, platformState(t))
		})
	}
}

// A platform namespace that does not exist (an installation without kagent)
// or is terminating gets no chart source; it is looked at again after the
// poll. A missing one has no Namespace to regard with an Event.
func TestPlatformNamespaceMissingOrTerminating(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ns     *corev1.Namespace
		reason string
		event  bool
	}{
		{name: "missing", reason: reasonNamespaceMissing},
		{name: "terminating", ns: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNS}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating}},
			reason: reasonNamespaceTerminating, event: true},
		{name: "deleted, not terminating yet", ns: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: platformNS, DeletionTimestamp: &metav1.Time{Time: time.Now()}, Finalizers: []string{"kubernetes"},
		}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}},
			reason: reasonNamespaceTerminating, event: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _ := platformReconciler(t)
			b := fake.NewClientBuilder().WithScheme(gateScheme(t))
			if tc.ns != nil {
				b = b.WithObjects(tc.ns)
			}
			c := b.Build()
			r.Client, r.APIReader = c, c

			res, err := r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err)
			assert.Equal(t, DefaultPublicNamespacePoll, res.RequeueAfter)
			got := platformSource(nil, nil)
			assert.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(got), got)), "a chart source was written")
			assert.Equal(t, map[string]float64{tc.reason: 0}, platformState(t))

			recorded := r.Recorder.(*events.FakeRecorder).Events
			if tc.event {
				assert.Contains(t, <-recorded, "Warning "+tc.reason)
			}
			assert.Empty(t, recorded)
		})
	}
}

// platformState is the series of agent_platform_operator_platform_namespace_ready
// for platformNS: reason to value.
func platformState(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "agent_platform_operator_platform_namespace_ready" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels[fieldNamespace] == platformNS {
				got[labels["reason"]] = m.GetGauge().GetValue()
			}
		}
	}
	return got
}

// The metric carries the chart source's state, one series per namespace: 1
// with reason Reconciled while it is kept, 0 with the reason while it is
// not. An Event is recorded at a change only, not at each reconcile while a
// state lasts.
func TestPlatformNamespaceReportsItsState(t *testing.T) {
	r, c, _ := platformReconciler(t)
	recorded := r.Recorder.(*events.FakeRecorder).Events

	_, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{reasonReconciled: 1}, platformState(t))
	assert.Contains(t, <-recorded, "Normal "+reasonReconciled)

	// The configuration moves a major: the source is held.
	r.Config.Chart.Semver = v3Line
	require.NoError(t, c.Create(t.Context(), platformRelease()))
	for range 3 {
		_, err = r.Reconcile(t.Context(), reconcile.Request{})
		require.NoError(t, err)
	}
	assert.Equal(t, map[string]float64{reasonChartSourceHeld: 0}, platformState(t))
	assert.Contains(t, <-recorded, "Warning "+reasonChartSourceHeld)
	assert.Empty(t, recorded, "a lasting state recorded an Event at each reconcile")

	r.Config.Chart.Semver = chartRange
	_, err = r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{reasonReconciled: 1}, platformState(t))
	assert.Contains(t, <-recorded, "Normal "+reasonReconciled)
}

// A missing platform namespace source is not created on the configured
// major while releases there deployed from another major, lower or higher,
// render from it, and no mark is waited for. Migrate skips a release whose
// source is missing, so the report says a person has to recreate it.
func TestPlatformNamespaceDoesNotRecreateTheSourceAcrossAMajor(t *testing.T) {
	for _, tc := range []struct {
		name, deployedFrom, want, major string
	}{
		{name: "releases deployed from a lower major", deployedFrom: "2.7.1", want: v3Line, major: "2.x"},
		{name: "releases deployed from a higher major", deployedFrom: "3.1.0", want: chartRange, major: "3.x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := migrateReport("3", triageRelease)
			cm.Namespace = platformNS
			r, _, writes := platformReconciler(t, deployed(platformRelease(), tc.deployedFrom), cm)
			r.Config.Chart.Semver = tc.want

			res, err := r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err)
			assert.Equal(t, DefaultMigrationPoll, res.RequeueAfter)
			assert.Zero(t, *writes)
			event := <-r.Recorder.(*events.FakeRecorder).Events
			assert.Contains(t, event, "Warning "+reasonChartSourceHeld)
			assert.Contains(t, event, "deployed from chart "+tc.major)
			assert.Contains(t, event, "a person has to act: recreate the source")
		})
	}
}

// Within the configured major a missing platform namespace source is
// created, with releases deployed from that major on it.
func TestPlatformNamespaceRecreatesTheSourceWithinAMajor(t *testing.T) {
	r, c, _ := platformReconciler(t, deployed(platformRelease(), "2.7.1"))

	_, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	got := getPlatformSource(t, c)
	ref, _, _ := unstructured.NestedMap(got.Object, "spec", fieldRef)
	assert.Equal(t, map[string]any{fieldSemver: chartRange}, ref)
}

// A source with no semver range (pinned by tag or digest, or no spec.ref)
// keeps its ref; migrate does not move it either, so the report asks a
// person to set a range and does not point at migrate.
func TestPlatformNamespaceHoldsASourceWithoutARange(t *testing.T) {
	for _, tc := range []struct {
		name string
		ref  map[string]any
	}{
		{name: "pinned by tag", ref: map[string]any{refTag: "2.7.1"}},
		{name: "pinned by digest", ref: map[string]any{"digest": "sha256:0000000000000000000000000000000000000000000000000000000000000000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := platformSource(map[string]string{managedByLabel: agentManager}, chartSpec(map[string]any{fieldRef: tc.ref}))
			r, c, _ := platformReconciler(t, src, platformRelease())

			res, err := r.Reconcile(t.Context(), reconcile.Request{})
			require.NoError(t, err)
			assert.Equal(t, DefaultMigrationPoll, res.RequeueAfter)
			ref, _, _ := unstructured.NestedMap(getPlatformSource(t, c).Object, "spec", fieldRef)
			assert.Equal(t, tc.ref, ref, "the pinned ref stays")

			event := <-r.Recorder.(*events.FakeRecorder).Events
			assert.Contains(t, event, "Warning "+reasonChartSourceHeld)
			assert.Contains(t, event, "carries no semver range")
			assert.Contains(t, event, "set spec.ref.semver to a range")
			assert.NotContains(t, event, "run migrate")
			assert.NotContains(t, event, `range ""`)
		})
	}
}

// A state whose message changes under the same reason (another release
// joins those a missing source is held for) records a new Event.
func TestPlatformNamespaceReportsAChangedMessage(t *testing.T) {
	r, c, _ := platformReconciler(t, deployed(platformRelease(), "2.7.1"))
	r.Config.Chart.Semver = v3Line
	recorded := r.Recorder.(*events.FakeRecorder).Events

	_, err := r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	assert.Contains(t, <-recorded, "Warning "+reasonChartSourceHeld)

	other := deployed(chartRelease("other", chart.Name()), "2.7.1")
	other.SetNamespace(platformNS)
	require.NoError(t, c.Create(t.Context(), other))
	_, err = r.Reconcile(t.Context(), reconcile.Request{})
	require.NoError(t, err)
	require.Len(t, recorded, 1, "no Event for the changed message")
	event := <-recorded
	assert.Contains(t, event, "Warning "+reasonChartSourceHeld)
	assert.Contains(t, event, "[other "+triageRelease+"]")
}
