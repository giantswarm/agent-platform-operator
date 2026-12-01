package controller_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

func TestParseSubjects(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    []rbacv1.Subject
		wantErr string
	}{
		{name: "an empty value", in: ""},
		{name: "an empty list", in: "[]", want: []rbacv1.Subject{}},
		{
			// tenants.platform.users of the agent-platform chart, by default.
			name: "system:authenticated with its apiGroup",
			in:   `[{"apiGroup":"rbac.authorization.k8s.io","kind":"Group","name":"system:authenticated"}]`,
			want: []rbacv1.Subject{group("system:authenticated")},
		},
		{
			// The API server's default for a User or a Group: without it the
			// binding read back differs from the one written.
			name: "a User and a Group without an apiGroup get the API server's default",
			in:   `[{"kind":"Group","name":"oidc:everyone"},{"kind":"User","name":"guest@example.com"}]`,
			want: []rbacv1.Subject{group("oidc:everyone"), user("guest@example.com")},
		},
		{
			name: "a ServiceAccount",
			in:   `[{"kind":"ServiceAccount","namespace":"monitoring","name":"prober"}]`,
			want: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: "monitoring", Name: "prober"}},
		},
		{name: "not JSON", in: "system:authenticated", wantErr: "not a JSON list of RBAC subjects"},
		{name: "an unknown field", in: `[{"kind":"Group","name":"a","role":"x"}]`, wantErr: `unknown field "role"`},
		{name: "two lists", in: `[] []`, wantErr: "after the list"},
		{name: "no name", in: `[{"kind":"Group"}]`, wantErr: "has no name"},
		{name: "another kind", in: `[{"kind":"Role","name":"a"}]`, wantErr: `of kind "Role"`},
		{name: "a Group of another apiGroup", in: `[{"apiGroup":"example.com","kind":"Group","name":"a"}]`, wantErr: `apiGroup "example.com"`},
		{name: "a User with a namespace", in: `[{"kind":"User","name":"a","namespace":"b"}]`, wantErr: "has no namespace"},
		{name: "a ServiceAccount without a namespace", in: `[{"kind":"ServiceAccount","name":"prober"}]`, wantErr: `namespace ""`},
		{name: "a ServiceAccount with an apiGroup", in: `[{"apiGroup":"rbac.authorization.k8s.io","kind":"ServiceAccount","namespace":"monitoring","name":"prober"}]`, wantErr: "not empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := controller.ParseSubjects(tt.in)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
