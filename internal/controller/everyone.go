package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// ScopeEveryone marks, as the value of ObjectLabel, the RoleBinding that
	// binds the installation's "everyone" subjects (Config.Everyone) in a
	// public namespace.
	ScopeEveryone = "everyone"
	// EveryoneBinding is the name of that RoleBinding.
	EveryoneBinding = "agent-platform:everyone"
	// PlatformUserClusterRole is the ClusterRole every person holds in a
	// public namespace: run its agents and use its MCP servers, no write.
	PlatformUserClusterRole = "agent-platform:platform-user"
)

// ParseSubjects reads the "everyone" subjects: a JSON list of RBAC subjects
// {"apiGroup": ..., "kind": ..., "name": ..., "namespace": ...}, the shape of
// the agent-platform chart's tenants.platform.users; empty is none. A User or
// a Group gets the apiGroup rbac.authorization.k8s.io, the API server's
// default, so the binding read back is the one written.
func ParseSubjects(s string) ([]rbacv1.Subject, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []rbacv1.Subject
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("not a JSON list of RBAC subjects {apiGroup, kind, name, namespace}: %w", err)
	}
	if dec.More() {
		return nil, errors.New("not a JSON list of RBAC subjects {apiGroup, kind, name, namespace}: data after the list")
	}
	for i := range out {
		sub := &out[i]
		if sub.Name == "" {
			return nil, fmt.Errorf("the %s subject at %d has no name", sub.Kind, i)
		}
		switch sub.Kind {
		case rbacv1.UserKind, rbacv1.GroupKind:
			if sub.APIGroup != "" && sub.APIGroup != rbacv1.GroupName {
				return nil, fmt.Errorf("%s %q: apiGroup %q, not %s", sub.Kind, sub.Name, sub.APIGroup, rbacv1.GroupName)
			}
			if sub.Namespace != "" {
				return nil, fmt.Errorf("%s %q: a %s has no namespace", sub.Kind, sub.Name, sub.Kind)
			}
			sub.APIGroup = rbacv1.GroupName
		case rbacv1.ServiceAccountKind:
			if sub.APIGroup != "" {
				return nil, fmt.Errorf("ServiceAccount %q: apiGroup %q, not empty", sub.Name, sub.APIGroup)
			}
			if msgs := validation.IsDNS1123Label(sub.Namespace); len(msgs) > 0 {
				return nil, fmt.Errorf("ServiceAccount %q: namespace %q: %s", sub.Name, sub.Namespace, strings.Join(msgs, "; "))
			}
			if msgs := validation.IsDNS1123Subdomain(sub.Name); len(msgs) > 0 {
				return nil, fmt.Errorf("ServiceAccount %q: %s", sub.Name, strings.Join(msgs, "; "))
			}
		default:
			return nil, fmt.Errorf("the subject %q is of kind %q: User, Group or ServiceAccount", sub.Name, sub.Kind)
		}
	}
	return out, nil
}

// keepEveryone keeps the RoleBinding EveryoneBinding in the public namespace
// ns, which binds PlatformUserClusterRole to the configured "everyone"
// subjects, in their order, so every person on the installation runs the
// public namespace's agents and uses its MCP servers. With none configured,
// the reconciler's binding is emptied and deleted. A binding of that name
// that another writer holds is left as it is, and the organization is
// AgentPlatformReady=False.
func (r *OrganizationReconciler) keepEveryone(ctx context.Context, ns string) error {
	if len(r.Config.Everyone) == 0 {
		return r.deleteBinding(ctx, ns, EveryoneBinding, ScopeEveryone)
	}
	return r.ensureRoleBinding(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: EveryoneBinding, Namespace: ns, Labels: ownLabels(ScopeEveryone)},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: PlatformUserClusterRole},
		Subjects:   slices.Clone(r.Config.Everyone),
	})
}
