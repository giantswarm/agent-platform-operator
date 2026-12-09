package controller_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

func additionalRoleBindingCases(t *testing.T, c *cluster) {
	t.Run("an additional RoleBinding grants its ClusterRole to the subjects of all its entries in the organization namespace and nowhere else", func(t *testing.T) {
		org := c.organization(t, "bindings")
		ns := c.readyNamespace(t, org)

		rb := &rbacv1.RoleBinding{}
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: ns.Name, Name: bindingClusterRole}, rb))
		assert.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: bindingClusterRole}, rb.RoleRef)
		assert.Equal(t, boundSubjects, rb.Subjects)
		assert.Equal(t, controller.ScopeAdditionalRoleBinding, rb.Labels[controller.ObjectLabel])

		assert.True(t, c.canGetSecret(t, ns.Name), "the ServiceAccount cannot read Secrets in its organization namespace %s", ns.Name)
		assert.False(t, c.canGetSecret(t, platformNS), "the ServiceAccount reads Secrets in the platform namespace %s", platformNS)
		assert.False(t, c.canGetSecret(t, bindingNS), "the ServiceAccount reads Secrets in its own namespace %s", bindingNS)
		assert.True(t, c.canGetSecretAs(t, "system:serviceaccount:"+bindingNS+":"+bindingSecondSA,
			[]string{"system:serviceaccounts", "system:serviceaccounts:" + bindingNS}, ns.Name), "the second ServiceAccount of the ClusterRole cannot read Secrets in %s", ns.Name)
	})

	t.Run("an additional RoleBinding with changed subjects gets the configured subjects back", func(t *testing.T) {
		org := c.organization(t, "bindings-drift")
		ns := c.readyNamespace(t, org)
		rb := &rbacv1.RoleBinding{}
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: ns.Name, Name: bindingClusterRole}, rb))
		rb.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "someone-else", Namespace: bindingNS}}
		require.NoError(t, c.admin.Update(t.Context(), rb))

		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			got := &rbacv1.RoleBinding{}
			if assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKey{Namespace: ns.Name, Name: bindingClusterRole}, got)) {
				assert.Equal(ct, boundSubjects, got.Subjects)
			}
		}, timeout, tick)
	})

	t.Run("an additional RoleBinding of a ClusterRole no longer configured is deleted", func(t *testing.T) {
		org := c.organization(t, "bindings-gone")
		ns := c.readyNamespace(t, org)
		stale := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "removed-secret-reader", Namespace: ns.Name, Labels: map[string]string{controller.ObjectLabel: controller.ScopeAdditionalRoleBinding}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: "removed-secret-reader"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "removed", Namespace: bindingNS}},
		}
		// Another writer's binding is never the reconciler's to delete.
		other := stale.DeepCopy()
		other.Name, other.Labels = "another-writers-binding", nil
		require.NoError(t, c.admin.Create(t.Context(), stale))
		require.NoError(t, c.admin.Create(t.Context(), other))

		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			err := c.admin.Get(t.Context(), client.ObjectKeyFromObject(stale), &rbacv1.RoleBinding{})
			assert.True(ct, apierrors.IsNotFound(err), "the stale binding is still there: %v", err)
		}, timeout, tick)
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKeyFromObject(other), &rbacv1.RoleBinding{}))
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: ns.Name, Name: bindingClusterRole}, &rbacv1.RoleBinding{}))
	})
}

// boundSubjects are the subjects of bindingClusterRole's RoleBinding: both
// ServiceAccounts configured for it, in the configured order.
var boundSubjects = []rbacv1.Subject{
	{Kind: rbacv1.ServiceAccountKind, Name: bindingSA, Namespace: bindingNS},
	{Kind: rbacv1.ServiceAccountKind, Name: bindingSecondSA, Namespace: bindingNS},
}

// canGetSecret asks the API server's authorizer whether the bound
// ServiceAccount may get a Secret in ns.
func (c *cluster) canGetSecret(t *testing.T, ns string) bool {
	t.Helper()
	return c.canGetSecretAs(t, "system:serviceaccount:"+bindingNS+":"+bindingSA,
		[]string{"system:serviceaccounts", "system:serviceaccounts:" + bindingNS}, ns)
}

// canGetSecretAs asks the API server's authorizer whether user, a member of
// groups and authenticated, may get a Secret in ns.
func (c *cluster) canGetSecretAs(t *testing.T, user string, groups []string, ns string) bool {
	t.Helper()
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:               user,
		Groups:             append(groups, "system:authenticated"),
		ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: ns, Verb: "get", Resource: "secrets", Name: "acme-kubeconfig"},
	}}
	require.NoError(t, c.admin.Create(t.Context(), review))
	return review.Status.Allowed
}
