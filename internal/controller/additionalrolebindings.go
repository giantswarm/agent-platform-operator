package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// ScopeAdditionalRoleBinding marks, as the value of ObjectLabel, a
// RoleBinding of an AdditionalRoleBinding's ClusterRole in an organization
// namespace. One whose ClusterRole is no longer configured is deleted. The
// value differs from the type's name on purpose: the operator writes only a
// RoleBinding that carries its own value, so another value would refuse every
// binding already in place.
const ScopeAdditionalRoleBinding = "service-account-binding"

// AdditionalRoleBinding is a ClusterRole bound to subjects of another
// namespace in every organization namespace, as Capsule's Tenant
// additionalRoleBindings: the subjects hold the ClusterRole's rules there and
// in no namespace they are not bound in. Substrate's credential providers read
// the Secret an actor's credential names in the organization namespace this
// way. The subjects are ServiceAccounts. Entries of one ClusterRole share its
// RoleBinding, named after it.
type AdditionalRoleBinding struct {
	ClusterRoleName string           `json:"clusterRoleName"`
	Subjects        []rbacv1.Subject `json:"subjects"`
}

// ParseAdditionalRoleBindings reads a JSON list of
// {"clusterRoleName": ..., "subjects": [{"kind": "ServiceAccount",
// "namespace": ..., "name": ...}]}; empty is none. A ClusterRole may be
// listed in several entries, a subject once per ClusterRole.
func ParseAdditionalRoleBindings(s string) ([]AdditionalRoleBinding, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []AdditionalRoleBinding
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("not a JSON list of {clusterRoleName, subjects}: %w", err)
	}
	if dec.More() {
		return nil, errors.New("not a JSON list of {clusterRoleName, subjects}: data after the list")
	}
	type grant struct{ clusterRole, namespace, name string }
	seen := map[grant]bool{}
	for _, b := range out {
		// RBAC object names are path segments: a ClusterRole name is a valid
		// RoleBinding name.
		if b.ClusterRoleName == "" {
			return nil, errors.New("an entry names no clusterRoleName")
		}
		if msgs := content.IsPathSegmentName(b.ClusterRoleName); len(msgs) > 0 {
			return nil, fmt.Errorf("clusterRoleName %q: %s", b.ClusterRoleName, strings.Join(msgs, "; "))
		}
		if len(b.Subjects) == 0 {
			return nil, fmt.Errorf("ClusterRole %q binds no subject", b.ClusterRoleName)
		}
		for _, sub := range b.Subjects {
			if sub.Kind != rbacv1.ServiceAccountKind || sub.APIGroup != "" {
				return nil, fmt.Errorf("ClusterRole %q: the subject %q is of kind %q: only ServiceAccount subjects, without apiGroup", b.ClusterRoleName, sub.Name, sub.Kind)
			}
			if msgs := validation.IsDNS1123Label(sub.Namespace); len(msgs) > 0 {
				return nil, fmt.Errorf("ClusterRole %q: ServiceAccount %q: namespace %q: %s", b.ClusterRoleName, sub.Name, sub.Namespace, strings.Join(msgs, "; "))
			}
			if msgs := validation.IsDNS1123Subdomain(sub.Name); len(msgs) > 0 {
				return nil, fmt.Errorf("ClusterRole %q: ServiceAccount %q: %s", b.ClusterRoleName, sub.Name, strings.Join(msgs, "; "))
			}
			g := grant{b.ClusterRoleName, sub.Namespace, sub.Name}
			if seen[g] {
				return nil, fmt.Errorf("ClusterRole %q is listed twice for ServiceAccount %s/%s", b.ClusterRoleName, sub.Namespace, sub.Name)
			}
			seen[g] = true
		}
	}
	return out, nil
}

// boundClusterRole reports whether name is the RoleBinding name of a
// configured AdditionalRoleBinding.
func (r *OrganizationReconciler) boundClusterRole(name string) bool {
	for _, b := range r.Config.AdditionalRoleBindings {
		if b.ClusterRoleName == name {
			return true
		}
	}
	return false
}

// keepAdditionalRoleBindings keeps in ns one RoleBinding per configured
// ClusterRole, named after it, with the subjects of its entries in the
// configured order, and deletes the reconciler's bindings of a ClusterRole no
// longer configured.
func (r *OrganizationReconciler) keepAdditionalRoleBindings(ctx context.Context, ns string) error {
	var errs []error
	var order []string
	subjects := map[string][]rbacv1.Subject{}
	for _, b := range r.Config.AdditionalRoleBindings {
		if _, listed := subjects[b.ClusterRoleName]; !listed {
			order = append(order, b.ClusterRoleName)
		}
		subjects[b.ClusterRoleName] = append(subjects[b.ClusterRoleName], b.Subjects...)
	}
	for _, clusterRole := range order {
		errs = append(errs, r.ensureRoleBinding(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: clusterRole, Namespace: ns, Labels: ownLabels(ScopeAdditionalRoleBinding)},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: clusterRole},
			Subjects:   subjects[clusterRole],
		}))
	}
	have := &rbacv1.RoleBindingList{}
	if err := r.Client.List(ctx, have, client.InNamespace(ns), client.MatchingLabels{ObjectLabel: ScopeAdditionalRoleBinding}); err != nil {
		return errors.Join(append(errs, fmt.Errorf("list RoleBindings in %s: %w", ns, err))...)
	}
	for i := range have.Items {
		rb := &have.Items[i]
		if r.boundClusterRole(rb.Name) {
			continue
		}
		if err := r.Client.Delete(ctx, rb); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("delete RoleBinding %s/%s: %w", ns, rb.Name, err))
			continue
		}
		logf.FromContext(ctx).Info("organization object deleted", "namespace", ns, "kind", "RoleBinding", "name", rb.Name)
	}
	return errors.Join(errs...)
}
