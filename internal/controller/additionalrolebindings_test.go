package controller_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

// serviceAccount is the RBAC subject of ServiceAccount name in bindingNS.
func serviceAccount(name string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: bindingNS, Name: name}
}

func TestParseAdditionalRoleBindings(t *testing.T) {
	const manager = "manager"
	tests := []struct {
		name    string
		in      string
		want    []controller.AdditionalRoleBinding
		wantErr string
	}{
		{name: "empty", in: ""},
		{name: "an empty list", in: "[]", want: []controller.AdditionalRoleBinding{}},
		{
			name: "two ClusterRoles",
			in:   `[{"clusterRoleName":"k8s-credential-provider-secret-reader","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"k8s-credential-provider"}]},{"clusterRoleName":"google-reader","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"google"}]}]`,
			want: []controller.AdditionalRoleBinding{
				{ClusterRoleName: "k8s-credential-provider-secret-reader", Subjects: []rbacv1.Subject{serviceAccount("k8s-credential-provider")}},
				{ClusterRoleName: "google-reader", Subjects: []rbacv1.Subject{serviceAccount("google")}},
			},
		},
		{
			name: "a ClusterRole name with a colon, a comma and an equals sign",
			in:   `[{"clusterRoleName":"substrate:reader,a=b","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"reader"}]}]`,
			want: []controller.AdditionalRoleBinding{{ClusterRoleName: "substrate:reader,a=b", Subjects: []rbacv1.Subject{serviceAccount("reader")}}},
		},
		{
			name: "a ClusterRole with two subjects, and listed again",
			in:   `[{"clusterRoleName":"manager","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"a"},{"kind":"ServiceAccount","namespace":"ate-system","name":"b"}]},{"clusterRoleName":"manager","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"c"}]}]`,
			want: []controller.AdditionalRoleBinding{
				{ClusterRoleName: manager, Subjects: []rbacv1.Subject{serviceAccount("a"), serviceAccount("b")}},
				{ClusterRoleName: manager, Subjects: []rbacv1.Subject{serviceAccount("c")}},
			},
		},
		{name: "not JSON", in: "reader=ate-system/provider", wantErr: "not a JSON list"},
		{name: "an unknown field", in: `[{"clusterRoleName":"reader","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"p"}],"role":"x"}]`, wantErr: `unknown field "role"`},
		{name: "the former shape", in: `[{"clusterRole":"reader","serviceAccount":{"namespace":"ate-system","name":"p"}}]`, wantErr: `unknown field "clusterRole"`},
		{name: "data after the list", in: `[] []`, wantErr: "data after the list"},
		{name: "no ClusterRole", in: `[{"subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"p"}]}]`, wantErr: "names no clusterRoleName"},
		{name: "a ClusterRole that is no RBAC name", in: `[{"clusterRoleName":"a/b","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"p"}]}]`, wantErr: `clusterRoleName "a/b"`},
		{name: "no subject", in: `[{"clusterRoleName":"reader","subjects":[]}]`, wantErr: "binds no subject"},
		{name: "a Group subject", in: `[{"clusterRoleName":"reader","subjects":[{"kind":"Group","apiGroup":"rbac.authorization.k8s.io","name":"system:authenticated"}]}]`, wantErr: `of kind "Group": only ServiceAccount`},
		{name: "a ServiceAccount with an apiGroup", in: `[{"clusterRoleName":"reader","subjects":[{"kind":"ServiceAccount","apiGroup":"rbac.authorization.k8s.io","namespace":"ate-system","name":"p"}]}]`, wantErr: "without apiGroup"},
		{name: "an invalid namespace", in: `[{"clusterRoleName":"reader","subjects":[{"kind":"ServiceAccount","namespace":"ATE","name":"p"}]}]`, wantErr: `namespace "ATE"`},
		{name: "no ServiceAccount name", in: `[{"clusterRoleName":"reader","subjects":[{"kind":"ServiceAccount","namespace":"ate-system"}]}]`, wantErr: `ServiceAccount ""`},
		{
			name:    "a ClusterRole listed twice for one ServiceAccount",
			in:      `[{"clusterRoleName":"manager","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"a"}]},{"clusterRoleName":"manager","subjects":[{"kind":"ServiceAccount","namespace":"ate-system","name":"a"}]}]`,
			wantErr: `ClusterRole "manager" is listed twice for ServiceAccount ate-system/a`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := controller.ParseAdditionalRoleBindings(tt.in)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
