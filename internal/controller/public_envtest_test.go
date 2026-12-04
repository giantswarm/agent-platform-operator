package controller_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgv1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

// platformUserCR is the ClusterRole every person holds in a public
// namespace.
const platformUserCR = "agent-platform:platform-user"

// publicCases are the cases of an organization's public namespace, run in
// TestOrganizationEnvtest.
func publicCases(t *testing.T, c *cluster) {
	t.Run("an enabled organization gets both namespaces with their labels, both in its status with AgentPlatformReady", func(t *testing.T) {
		org := c.organization(t, "shared")
		ns := c.readyNamespace(t, org)
		public := c.publicNamespace(t, org)
		org = c.get(t, org)

		assert.Equal(t, "public-agents-shared", public.Name)
		// Exactly these: never the KaaS label giantswarm.io/organization, on
		// which rbac-operator binds cluster-admin.
		assert.Equal(t, map[string]string{
			v1alpha1.OrganizationLabel:    "shared",
			v1alpha1.OrganizationUIDLabel: string(org.UID),
			v1alpha1.AgentsLabel:          v1alpha1.AgentsTrue,
			v1alpha1.SpaceLabel:           v1alpha1.SpacePublic,
			managedByLabel:                operatorName,
			"kubernetes.io/metadata.name": public.Name,
		}, public.Labels)
		assert.Empty(t, public.OwnerReferences)
		assert.NotContains(t, ns.Labels, v1alpha1.SpaceLabel, "the organization namespace is labelled public")
		assert.Equal(t, v1alpha1.AgentsTrue, ns.Labels[v1alpha1.AgentsLabel], "the organization namespace is no Agent namespace")

		assert.Equal(t, ns.Name, agentsNamespace(org))
		assert.Equal(t, public.Name, ap(org).PublicNamespace)
		assert.True(t, meta.IsStatusConditionTrue(org.Status.Conditions, orgv1.AgentPlatformReady), "conditions: %+v", org.Status.Conditions)
		assert.NotContains(t, org.Status.Namespaces, orgv1.OrganizationNamespace{Name: public.Name, Capability: orgv1.CapabilityAgentPlatform},
			"the public namespace is an entry of status.namespaces")
	})

	t.Run("a public namespace that lost space: public and an organization namespace that got it get the organization's labels back, and other labels stay", func(t *testing.T) {
		org := c.organization(t, "relabelled")
		ns := c.readyNamespace(t, org)
		public := c.publicNamespace(t, org)
		org = c.get(t, org)

		// As another writer would: the public namespace loses space: public;
		// the organization namespace gets it, and another organization's
		// name. Each gets a label of that writer's own.
		const note, noted = "example.com/note", "kept"
		c.relabel(t, public, func(l map[string]string) {
			delete(l, v1alpha1.SpaceLabel)
			delete(l, v1alpha1.AgentsLabel)
			l[note] = noted
		})
		c.relabel(t, ns, func(l map[string]string) {
			l[v1alpha1.SpaceLabel] = v1alpha1.SpacePublic
			l[v1alpha1.OrganizationLabel] = "someone-else"
			l[note] = noted
		})

		// The edits themselves reconcile the organization: no poke.
		for name, isPublic := range map[string]bool{public.Name: true, ns.Name: false} {
			want := map[string]string{
				v1alpha1.OrganizationLabel:    org.Name,
				v1alpha1.OrganizationUIDLabel: string(org.UID),
				v1alpha1.AgentsLabel:          v1alpha1.AgentsTrue,
				managedByLabel:                operatorName,
				"kubernetes.io/metadata.name": name,
				note:                          noted,
			}
			if isPublic {
				want[v1alpha1.SpaceLabel] = v1alpha1.SpacePublic
			}
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				got := &corev1.Namespace{}
				if assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKey{Name: name}, got)) {
					assert.Equal(ct, want, got.Labels)
				}
			}, timeout, tick, name)
		}
	})

	t.Run("a public namespace of that name from another writer is not taken over, and the organization is not Ready", func(t *testing.T) {
		squatted := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controller.PublicNamespacePrefix + "public-squatted"}}
		c.create(t, squatted)
		org := c.organization(t, "public-squatted")
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			got := c.get(ct, org)
			ready := meta.FindStatusCondition(got.Status.Conditions, orgv1.AgentPlatformReady)
			if assert.NotNil(ct, ready) {
				assert.Equal(ct, metav1.ConditionFalse, ready.Status)
				assert.Equal(ct, "NameTaken", ready.Reason)
				assert.Contains(ct, ready.Message, squatted.Name)
			}
			assert.Equal(ct, controller.NamespacePrefix+org.Name, agentsNamespace(got))
			assert.Empty(ct, ap(got).PublicNamespace)
		}, timeout, tick)
		// The organization namespace holds its objects all the same.
		c.eventually(t, poolGVK, controller.NamespacePrefix+org.Name, curatedPool, nil)

		ns := &corev1.Namespace{}
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKeyFromObject(squatted), ns))
		assert.NotContains(t, ns.Labels, v1alpha1.OrganizationUIDLabel, "the operator took the namespace over")
		c.absent(t, corev1.SchemeGroupVersion.WithKind("ServiceAccount"), ns.Name, helmSA)
	})

	t.Run("the public namespace binds exactly the admins and the configured everyone, and a hand edit of either is reverted", func(t *testing.T) {
		org := c.organizationWithAdmins(t, "public-bindings", orgv1.OrganizationAdmin{Kind: orgv1.OrganizationAdminGroup, Name: adminGroup})
		ns := c.readyNamespace(t, org).Name
		public := c.publicNamespace(t, org).Name
		// A member binding, as an organization's admin writes one: it is
		// never copied, so only the admins publish.
		const memberGroup = "acme-members"
		c.create(t, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "members", Namespace: ns},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: "agent-platform:user"},
			Subjects:   []rbacv1.Subject{group(memberGroup)},
		})

		// The configured everyone, apiGroup or not (chartEveryone).
		everyone := []rbacv1.Subject{group(everyoneGroup), user(everyoneUser)}
		want := map[string]boundTo{
			controller.AdminsBinding:   {role: adminClusterRole, subjects: []rbacv1.Subject{group(adminGroup)}},
			controller.EveryoneBinding: {role: platformUserCR, subjects: everyone},
		}
		c.peopleBound(t, public, want)
		require.Never(t, func() bool {
			return !equalBindings(c.bindingsOfPeople(t, public), want)
		}, 2*time.Second, tick, "the public namespace binds other people than the admins and everyone")
		// The other bindings are of ServiceAccounts: the Helm, credential
		// provider and Flux ones, as in the organization namespace.
		assert.ElementsMatch(t, []string{controller.AdminsBinding, controller.EveryoneBinding, helmSA, bindingClusterRole, controller.FluxRoleBinding}, c.bindingNames(t, public))

		// Every person reaches the public namespace with platform-user, and
		// the organization namespace stays its members'.
		assert.True(t, c.canGetSecretAs(t, "visitor@example.com", []string{everyoneGroup}, public), "everyone does not hold %s in %s", platformUserCR, public)
		assert.False(t, c.canGetSecretAs(t, "visitor@example.com", []string{everyoneGroup}, ns), "everyone holds a role in the organization namespace %s", ns)

		for _, name := range []string{controller.EveryoneBinding, controller.AdminsBinding} {
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				rb := &rbacv1.RoleBinding{}
				if assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKey{Namespace: public, Name: name}, rb)) {
					rb.Subjects = append(rb.Subjects, group("intruders"))
					assert.NoError(ct, c.admin.Update(t.Context(), rb))
				}
			}, timeout, tick)
		}
		c.peopleBound(t, public, want)
	})

	t.Run("the public namespace holds the organization namespace's objects, the curated Harnesses and WorkerPool and no curated Agent", func(t *testing.T) {
		org := c.organization(t, "public-objects")
		ns := c.readyNamespace(t, org).Name
		public := c.publicNamespace(t, org).Name
		prefix := ap(c.get(t, org)).SnapshotPrefix
		require.NotEmpty(t, prefix)

		policy := &networkingv1.NetworkPolicy{}
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: public, Name: workerPolicy}, policy))
		assert.Equal(t, platformNS+"/"+workerPolicy, policy.Annotations[controller.CopiedFromAnnotation])
		c.eventually(t, ociGVK, public, agentChart, nil)
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: public, Name: helmSA}, &corev1.ServiceAccount{}))
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: public, Name: controller.ObjectQuotaName}, &corev1.ResourceQuota{}))

		// The snapshots of the public namespace's Harness are under the
		// organization's prefix, which the erasure deletes.
		harness := c.eventually(t, harnessGVK, public, curatedHarness, nil)
		assert.Equal(t, prefix+"/public/"+curatedHarness, str(harness, "spec", "substrate", "snapshotPolicy", "location"))
		assert.Equal(t, curatedPool, str(harness, "spec", "substrate", "workerPoolRef", "name"))
		pool := c.eventually(t, poolGVK, public, curatedPool, nil)
		assert.Equal(t, public, pool.GetLabels()["kagent.dev/worker-pool-namespace"])
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: public, Name: poolSA}, &corev1.ServiceAccount{}))

		// The organization namespace has the curated Agent; the public one
		// has no curated Agent, AgentTemplate or RemoteMCPServer.
		c.eventually(t, agentGVK, ns, curatedAgent, nil)
		c.absent(t, agentGVK, public, curatedAgent)
		c.absent(t, templateGVK, public, curatedTemplate)
		c.absent(t, serverGVK, public, musterServer)
	})

	t.Run("each namespace's pool follows its own use, so an empty public namespace runs no worker", func(t *testing.T) {
		org := c.organizationWith(t, "public-workers", orgv1.AgentPlatformSpec{Harnesses: []string{curatedHarness}, Workers: withReplicas(2)})
		ns := c.readyNamespace(t, org).Name
		public := c.publicNamespace(t, org).Name
		// The organization namespace's model and its curated Agent's copy.
		c.modelConfig(t, ns, "anthropic", false)
		c.replicas(t, ns, 2)
		c.replicas(t, public, 0)
		c.stays(t, public, 0)

		// The public namespace's own model and Agent.
		c.modelConfig(t, public, "anthropic", false)
		c.create(t, newObject(agentGVK, public, "shared", nil, agentSpec("Shared.", nil)))
		c.replicas(t, public, 2)
	})

	t.Run("a name of 50 characters gets no public namespace and NamespaceNameInvalid", func(t *testing.T) {
		org := c.organization(t, strings.Repeat("b", 50))
		ns := controller.NamespacePrefix + org.Name
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			got := c.get(ct, org)
			ready := meta.FindStatusCondition(got.Status.Conditions, orgv1.AgentPlatformReady)
			if assert.NotNil(ct, ready) {
				assert.Equal(ct, metav1.ConditionFalse, ready.Status)
				assert.Equal(ct, "NamespaceNameInvalid", ready.Reason)
				assert.Contains(ct, ready.Message, controller.PublicNamespacePrefix+org.Name)
			}
			assert.Equal(ct, ns, agentsNamespace(got))
			assert.Empty(ct, ap(got).PublicNamespace)
		}, timeout, tick)
		// The organization namespace holds its objects all the same.
		c.eventually(t, poolGVK, ns, curatedPool, nil)
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: helmSA}, &corev1.ServiceAccount{}))
		namespaces := c.namespacesOf(t, org)
		require.Len(t, namespaces, 1)
		assert.Equal(t, ns, namespaces[0].Name)
	})

	t.Run("commit mode applies the organization's public path into the public namespace with a Kustomization and Flux ServiceAccount of its own", func(t *testing.T) {
		org := c.organization(t, "public-git")
		ns := c.readyNamespace(t, org).Name
		public := c.publicNamespace(t, org).Name
		org = c.get(t, org)

		labels := fluxObjectLabels(org)
		k := c.eventually(t, kustomizationGVK, fluxNS, public, nil)
		assert.Equal(t, labels, k.GetLabels())
		assert.Equal(t, kustomizationSpec("./agent-platform/organizations/public-git/public", public), k.Object["spec"])
		sa := &corev1.ServiceAccount{}
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: fluxNS, Name: public}, sa))
		assert.Equal(t, labels, sa.Labels)
		rb := &rbacv1.RoleBinding{}
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: public, Name: controller.FluxRoleBinding}, rb))
		assert.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: organizationFluxCR}, rb.RoleRef)
		assert.Equal(t, []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: public, Namespace: fluxNS}}, rb.Subjects)

		// Each Flux identity writes its own namespace only.
		secret := func(namespace string) *corev1.Secret {
			return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "merged", Namespace: namespace}}
		}
		asPublic := c.as(t, "system:serviceaccount:"+fluxNS+":"+public)
		require.NoError(t, asPublic.Create(t.Context(), secret(public)))
		assert.True(t, apierrors.IsForbidden(asPublic.Create(t.Context(), secret(ns))), "the public Flux identity writes the organization namespace")
		asPrivate := c.as(t, "system:serviceaccount:"+fluxNS+":"+ns)
		assert.True(t, apierrors.IsForbidden(asPrivate.Create(t.Context(), secret(public))), "the organization's Flux identity writes the public namespace")
	})

	t.Run("an erasure removes the sessions of both namespaces, then both namespaces, in order", func(t *testing.T) {
		org := c.organizationWith(t, "public-erase", orgv1.AgentPlatformSpec{Harnesses: []string{curatedHarness}, Workers: withReplicas(2)})
		ns := c.readyNamespace(t, org).Name
		public := c.publicNamespace(t, org).Name
		org = c.get(t, org)
		prefix := ap(org).SnapshotPrefix

		kustomization, serviceAccount := c.holdFluxObjects(t, ns)
		publicKustomization, publicServiceAccount := c.holdFluxObjects(t, public)
		c.create(t, newObject(helmReleaseGVK, public, "shared", nil, helmReleaseSpec))
		c.create(t, newObject(agentGVK, public, "shared", nil, agentSpec("Shared.", nil)))
		c.sessions.add(ns, "alice@example.com", "c1c1c1c1-c1c1-c1c1-c1c1-c1c1c1c1c1c1")
		// A person who is not a member, on the public agent.
		c.sessions.addOf(public, "shared", "visitor@example.com", "c2c2c2c2-c2c2-c2c2-c2c2-c2c2c2c2c2c2")
		c.actors.linger[public] = 2
		c.bucket.objects[prefix] = 3

		observed := c.observeErasure(t, org, ns, kustomization, serviceAccount, publicKustomization, publicServiceAccount)
		require.NoError(t, c.admin.Delete(t.Context(), org))
		c.gone(t, org)
		events := c.log.of(ns, public, prefix)
		t.Logf("erasure: %v", events)

		assert.Empty(t, c.sessions.left(ns))
		assert.Empty(t, c.sessions.left(public))
		assert.Zero(t, c.bucket.objects[prefix])
		assert.Empty(t, c.namespacesOf(t, org))
		assert.Equal(t, 0, *observed.workloadsAtSessions, "Kustomizations, HelmReleases or Agents of either namespace were left when the sessions were listed")

		// Each step over both namespaces before the next one starts.
		at := func(what, key string) int {
			i := slices.IndexFunc(events, func(e event) bool { return e.what == what && e.key == key })
			require.GreaterOrEqual(t, i, 0, "no %q of %s in the erasure", what, key)
			return i
		}
		sessions := firstIndex(events, evSessionsListed)
		snapshots := firstIndex(events, evSnapshotsDeleted)
		namespaces := min(at(evNamespaceDeleted, ns), at(evNamespaceDeleted, public))
		outside := min(at(evFluxSADeleted, ns), at(evFluxSADeleted, public))
		for _, key := range []string{ns, public} {
			assert.Less(t, at(evKustomizationDeleted, key), sessions, "the Kustomization of %s went after the sessions were listed", key)
			assert.Less(t, at(evSessionsListed, key), snapshots, "the sessions of %s were listed after the snapshots went", key)
			assert.Less(t, at(evNoActor, key), snapshots, "the snapshots went while %s had actors", key)
			assert.Greater(t, at(evNamespaceDeleted, key), lastIndex(events, evSnapshotsDeleted), "%s went before the snapshots", key)
			assert.Less(t, at(evNamespaceDeleted, key), outside, "%s went after a Flux ServiceAccount", key)
		}
		assert.Less(t, lastIndex(events, evSessionDeleted), snapshots)
		c.deletedTwice(t, events[:namespaces])
	})
}

// publicNamespace waits until org's status records its public namespace and
// returns it.
func (c *cluster) publicNamespace(t *testing.T, org *orgv1.Organization) *corev1.Namespace {
	t.Helper()
	ns := &corev1.Namespace{}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		name := ap(c.get(ct, org)).PublicNamespace
		if assert.NotEmpty(ct, name) {
			assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKey{Name: name}, ns))
		}
	}, timeout, tick)
	return ns
}

// relabel changes the labels of ns with edit, as the admin, by a merge patch
// of what edit changed.
func (c *cluster) relabel(t *testing.T, ns *corev1.Namespace, edit func(map[string]string)) {
	t.Helper()
	got := &corev1.Namespace{}
	require.NoError(t, c.admin.Get(t.Context(), client.ObjectKeyFromObject(ns), got))
	before := got.DeepCopy()
	edit(got.Labels)
	require.NoError(t, c.admin.Patch(t.Context(), got, client.MergeFrom(before)))
}

// boundTo is what a RoleBinding binds: a ClusterRole to subjects.
type boundTo struct {
	role     string
	subjects []rbacv1.Subject
}

// bindingsOfPeople are the RoleBindings of ns that bind a User or a Group.
func (c *cluster) bindingsOfPeople(t *testing.T, ns string) map[string]boundTo {
	t.Helper()
	list := &rbacv1.RoleBindingList{}
	require.NoError(t, c.admin.List(t.Context(), list, client.InNamespace(ns)))
	out := map[string]boundTo{}
	for _, rb := range list.Items {
		if slices.ContainsFunc(rb.Subjects, func(s rbacv1.Subject) bool { return s.Kind != rbacv1.ServiceAccountKind }) {
			out[rb.Name] = boundTo{role: rb.RoleRef.Name, subjects: rb.Subjects}
		}
	}
	return out
}

// bindingNames are the names of the RoleBindings of ns.
func (c *cluster) bindingNames(t *testing.T, ns string) []string {
	t.Helper()
	list := &rbacv1.RoleBindingList{}
	require.NoError(t, c.admin.List(t.Context(), list, client.InNamespace(ns)))
	names := make([]string, 0, len(list.Items))
	for _, rb := range list.Items {
		names = append(names, rb.Name)
	}
	return names
}

// peopleBound waits until the RoleBindings of ns that bind people are want.
func (c *cluster) peopleBound(t *testing.T, ns string, want map[string]boundTo) {
	t.Helper()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		got := c.bindingsOfPeople(t, ns)
		assert.True(ct, equalBindings(got, want), "the people bound in %s: %+v", ns, got)
	}, timeout, tick)
}

func equalBindings(got, want map[string]boundTo) bool {
	if len(got) != len(want) {
		return false
	}
	for name, w := range want {
		g, ok := got[name]
		if !ok || g.role != w.role || !slices.Equal(g.subjects, w.subjects) {
			return false
		}
	}
	return true
}

// With no "everyone" subjects, the chart's default, a public namespace binds
// nobody but the admins: the operator deletes its own agent-platform:everyone
// binding, as a configuration that bound everyone before left it.
func TestNoEveryoneEnvtest(t *testing.T) {
	c := startEnvtest(t, func(cfg *controller.Config) { cfg.Everyone = nil })
	org := c.organization(t, "no-everyone")
	c.readyNamespace(t, org)
	public := c.publicNamespace(t, org).Name
	bindingGVK := rbacv1.SchemeGroupVersion.WithKind("RoleBinding")
	c.absent(t, bindingGVK, public, controller.EveryoneBinding)

	c.create(t, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: controller.EveryoneBinding, Namespace: public, Labels: map[string]string{controller.ObjectLabel: controller.ScopeEveryone}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: platformUserCR},
		Subjects:   []rbacv1.Subject{group(everyoneGroup)},
	})
	c.eventuallyAbsent(t, bindingGVK, public, controller.EveryoneBinding)
	assert.False(t, c.canGetSecretAs(t, "visitor@example.com", []string{everyoneGroup}, public), "everyone keeps %s in %s", platformUserCR, public)
}
