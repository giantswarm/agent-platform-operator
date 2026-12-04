package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/credential-api/destinations"
)

// This file seeds the credential-destinations list of an Agent namespace:
// for each credential Secret, the destinations it may be sent to, which the
// agent-platform chart's admission policy takes as its parameter and
// credential-api edits after a person confirms on its page.

const (
	// ScopeDestinations marks, as the value of ObjectLabel, the
	// credential-destinations list the operator created. The operator never
	// changes or deletes it: the namespace's deletion does.
	ScopeDestinations = "credential-destinations"

	// reasonDestinationsRefused: the API server refused the creation of a
	// namespace's credential-destinations list.
	reasonDestinationsRefused = "DestinationsRefused"
)

// seedDestinations creates the credential-destinations list of ns when ns
// has none: each credential Secret that the namespace's consumers (muster's
// MCPServers, kagent's ModelConfigs and EgressPolicies) send, with the
// destinations they send it to. An existing list holds a person's decisions:
// it is never read past its existence, changed or expanded, and a list that
// another writer creates first wins. A consumer kind the API server does not
// serve sends nothing. A failed read of a consumer kind creates no list: a
// list created short would never be expanded.
//
// The list carries no ownerReference: it goes with the namespace.
func (r *OrganizationReconciler) seedDestinations(ctx context.Context, ns string) error {
	existing := &metav1.PartialObjectMetadata{}
	existing.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: ns, Name: destinations.ConfigMapName}, existing)
	switch {
	case err == nil:
		return nil
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("get the %s list of %s: %w", destinations.ConfigMapName, ns, err)
	}
	consumers, err := r.consumers(ctx, ns)
	if err != nil {
		return err
	}
	list := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: destinations.ConfigMapName, Namespace: ns, Labels: ownLabels(ScopeDestinations)},
		Data:       destinations.ListOf(consumers),
	}
	err = r.create(ctx, list, "ConfigMap")
	if apierrors.IsForbidden(err) {
		return &notReadyError{reason: reasonDestinationsRefused, message: fmt.Sprintf("the namespace %s has no %s list, and the API server refused its creation: %v; the agent-platform chart's agent-platform-credential-destinations-writers policy must admit the operator's create", ns, destinations.ConfigMapName, err)}
	}
	return err
}

// consumers are the objects in ns of every consumer kind the API server
// serves, at its preferred version, read from the API server.
func (r *OrganizationReconciler) consumers(ctx context.Context, ns string) ([]map[string]any, error) {
	var objects []map[string]any
	for _, kind := range destinations.ConsumerKinds() {
		mapping, err := r.Client.RESTMapper().RESTMapping(schema.GroupKind{Group: kind.Group, Kind: kind.Kind})
		if meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("discover %s.%s: %w", kind.Kind, kind.Group, err)
		}
		gvk := mapping.GroupVersionKind
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := r.APIReader.List(ctx, list, client.InNamespace(ns)); err != nil {
			// The kind's CRD went after the discovery.
			if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("list %s in %s: %w", gvk.Kind, ns, err)
		}
		for i := range list.Items {
			list.Items[i].SetGroupVersionKind(gvk)
			objects = append(objects, list.Items[i].Object)
		}
	}
	return objects, nil
}
