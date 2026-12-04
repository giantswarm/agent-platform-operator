package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	orgv1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
)

// An organization namespace whose labels the API server refuses to bring
// back (the agent-platform chart's policy refuses the operator's write to a
// namespace that lost the organization label) is reported and not retried:
// Reconcile returns no error and asks for no requeue, so the controller does
// not try again until a change of the organization or its namespaces, or the
// sync period. A namespace whose labels are the organization's is not
// written, and the public namespace is kept all the same.
func TestNamespaceLabelsRefused(t *testing.T) {
	const name = "refused"
	org := &orgv1.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-refused", Finalizers: []string{v1alpha1.Finalizer}},
		Spec:       orgv1.OrganizationSpec{Capabilities: orgv1.OrganizationCapabilities{AgentPlatform: &orgv1.AgentPlatformSpec{Enabled: true}}},
	}
	// Lost the organization label and got space: public.
	lost := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: NamespacePrefix + name, Labels: map[string]string{
		v1alpha1.OrganizationUIDLabel: string(org.UID),
		v1alpha1.SpaceLabel:           v1alpha1.SpacePublic,
	}}}
	public := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: PublicNamespacePrefix + name, Labels: map[string]string{
		v1alpha1.OrganizationLabel:    name,
		v1alpha1.OrganizationUIDLabel: string(org.UID),
		v1alpha1.AgentsLabel:          v1alpha1.AgentsTrue,
		v1alpha1.SpaceLabel:           v1alpha1.SpacePublic,
	}}}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, orgv1.AddToScheme(scheme))
	const denial = "ValidatingAdmissionPolicy 'agent-platform-organization-operator-namespaces' with binding 'agent-platform-organization-operator-namespaces' denied request: the agent-platform-operator writes only organization namespaces"
	patches := map[string]int{}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(org, lost, public).
		WithStatusSubresource(&orgv1.Organization{}).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				patches[obj.GetName()]++
				return apierrors.NewForbidden(corev1.Resource("namespaces"), obj.GetName(), errors.New(denial))
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}).
		Build()
	r := &OrganizationReconciler{Client: c, APIReader: c}

	result, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(org)})
	require.NoError(t, err, "a refused write is retried")
	assert.Equal(t, reconcile.Result{}, result, "a refused write is requeued")
	assert.Equal(t, map[string]int{lost.Name: 1}, patches, "the namespaces written")

	got := &orgv1.Organization{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(org), got))
	ready := meta.FindStatusCondition(got.Status.Conditions, orgv1.AgentPlatformReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, reasonNamespaceLabelsRefused, ready.Reason)
	assert.Contains(t, ready.Message, lost.Name)
	assert.Contains(t, ready.Message, denial)
	// The refused namespace is still the organization's, and the public
	// namespace is recorded too.
	assert.Equal(t, lost.Name, organizationNamespace(got))
	assert.Equal(t, public.Name, platformStatus(got).PublicNamespace)
}
