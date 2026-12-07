package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/credential-api/destinations"
)

const listNamespace = "agents-acme"

var modelConfigGVK = schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "ModelConfig"}

// destinationsClient is a fake API server that serves the ModelConfig kind
// alone, of the consumer kinds, and holds objs.
func destinationsClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{modelConfigGVK.GroupVersion()})
	mapper.Add(modelConfigGVK, meta.RESTScopeNamespace)
	return fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
}

func model(name, secret string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{fieldSpec: map[string]any{"provider": "Anthropic", "model": "claude", "apiKeySecret": secret}}}
	u.SetGroupVersionKind(modelConfigGVK)
	u.SetNamespace(listNamespace)
	u.SetName(name)
	return u
}

func readList(t *testing.T, c client.Client) (*corev1.ConfigMap, error) {
	t.Helper()
	list := &corev1.ConfigMap{}
	return list, c.Get(t.Context(), client.ObjectKey{Namespace: listNamespace, Name: destinations.ConfigMapName}, list)
}

// A missing list is created from the consumers of the kinds the API server
// serves; the kinds it does not serve (MCPServer, EgressPolicy here) send
// nothing.
func TestSeedDestinationsSkipsUnservedKinds(t *testing.T) {
	c := destinationsClient(t, interceptor.Funcs{}, model("a", "model-key"), model("b", "model-key"))
	r := &OrganizationReconciler{Client: c, APIReader: c}

	require.NoError(t, r.seedDestinations(t.Context(), listNamespace))

	list, err := readList(t, c)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"model-key": "provider:Anthropic"}, list.Data)
	require.Empty(t, list.Labels, "the list is not an operator copy: credential-api edits it, which the copies policy would refuse")
	require.Empty(t, list.OwnerReferences)
}

// An existing list is not read past its existence and never written.
func TestSeedDestinationsKeepsAnExistingList(t *testing.T) {
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: listNamespace, Name: destinations.ConfigMapName},
		Data:       map[string]string{"model-key": "provider:OpenAI"},
	}
	writes := 0
	c := destinationsClient(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			writes++
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			writes++
			return c.Patch(ctx, obj, patch, opts...)
		},
	}, existing, model("a", "model-key"), model("b", "other-key"))
	r := &OrganizationReconciler{Client: c, APIReader: c}

	require.NoError(t, r.seedDestinations(t.Context(), listNamespace))

	require.Zero(t, writes)
	list, err := readList(t, c)
	require.NoError(t, err)
	require.Equal(t, existing.Data, list.Data)
}

// A failed read of a consumer kind creates no list: a list created short
// would never be expanded.
func TestSeedDestinationsCreatesNoListOnAFailedRead(t *testing.T) {
	c := destinationsClient(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return apierrors.NewServiceUnavailable("etcd is away")
		},
	}, model("a", "model-key"))
	r := &OrganizationReconciler{Client: c, APIReader: c}

	err := r.seedDestinations(t.Context(), listNamespace)
	require.Error(t, err)
	var notReady *notReadyError
	require.False(t, errors.As(err, &notReady), "a failed read is a failure to retry")
	_, err = readList(t, c)
	require.True(t, apierrors.IsNotFound(err), "a list was created: %v", err)
}

// A list another writer created between the lookup and the create wins.
func TestSeedDestinationsLosesTheRace(t *testing.T) {
	c := destinationsClient(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return apierrors.NewAlreadyExists(corev1.Resource("configmaps"), obj.GetName())
		},
	})
	r := &OrganizationReconciler{Client: c, APIReader: c}

	require.NoError(t, r.seedDestinations(t.Context(), listNamespace))
}

// A create the API server refuses is a cause of not Ready, not a failure to
// retry.
func TestSeedDestinationsRefused(t *testing.T) {
	c := destinationsClient(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return apierrors.NewForbidden(corev1.Resource("configmaps"), obj.GetName(), errors.New("denied"))
		},
	})
	r := &OrganizationReconciler{Client: c, APIReader: c}

	err := r.seedDestinations(t.Context(), listNamespace)
	var notReady *notReadyError
	require.ErrorAs(t, err, &notReady)
	require.Equal(t, reasonDestinationsRefused, notReady.reason)
}
