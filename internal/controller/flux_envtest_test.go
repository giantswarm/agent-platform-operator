package controller_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgv1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

// fluxCases are the cases of commit mode, run in TestOrganizationEnvtest: the
// organization's Flux Kustomization and ServiceAccount, and the
// AgentPlatformOrphaned condition.
func fluxCases(t *testing.T, c *cluster) {
	t.Run("an organization gets a Kustomization that applies its path as a ServiceAccount bound in its namespace only", func(t *testing.T) {
		org := c.organization(t, "git")
		ns := c.readyNamespace(t, org).Name
		org = c.get(t, org)

		// Both named after the organization namespace, with the label the
		// erasure selects them by.
		labels := fluxObjectLabels(org)
		k := c.eventually(t, kustomizationGVK, fluxNS, ns, nil)
		assert.Equal(t, labels, k.GetLabels())
		assert.Equal(t, kustomizationSpec("./agent-platform/organizations/git", ns), k.Object["spec"])
		sa := &corev1.ServiceAccount{}
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: fluxNS, Name: ns}, sa))
		assert.Equal(t, labels, sa.Labels)

		// One binding of the ServiceAccount, in the organization namespace.
		subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: ns, Namespace: fluxNS}
		bindings := &rbacv1.RoleBindingList{}
		require.NoError(t, c.admin.List(t.Context(), bindings))
		var bound []string
		for _, rb := range bindings.Items {
			for _, s := range rb.Subjects {
				if s == subject {
					bound = append(bound, rb.Namespace+"/"+rb.Name+" -> "+rb.RoleRef.Name)
				}
			}
		}
		assert.Equal(t, []string{ns + "/" + controller.FluxRoleBinding + " -> " + organizationFluxCR}, bound)
		crbs := &rbacv1.ClusterRoleBindingList{}
		require.NoError(t, c.admin.List(t.Context(), crbs))
		for _, crb := range crbs.Items {
			assert.NotContains(t, crb.Subjects, subject, "ClusterRoleBinding %s binds the organization's Flux ServiceAccount", crb.Name)
		}

		// What kustomize-controller does with a merged file: apply it as
		// spec.serviceAccountName. Into the organization namespace it lands;
		// into another organization's namespace, the platform namespace or
		// the Flux namespace it is refused.
		other := c.readyNamespace(t, c.organization(t, "git-other")).Name
		asFlux := c.as(t, "system:serviceaccount:"+fluxNS+":"+ns)
		secret := func(namespace string) *corev1.Secret {
			return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tenant-credential-merged", Namespace: namespace}}
		}
		require.NoError(t, asFlux.Create(t.Context(), secret(ns)))
		for _, elsewhere := range []string{other, platformNS, fluxNS} {
			err := asFlux.Create(t.Context(), secret(elsewhere))
			assert.True(t, apierrors.IsForbidden(err), "a merged file was applied into %s: %v", elsewhere, err)
		}

		// A change of the Kustomization is reverted.
		edit := func(fields ...string) func(*unstructured.Unstructured, any) {
			return func(got *unstructured.Unstructured, v any) {
				require.NoError(t, unstructured.SetNestedField(got.Object, v, fields...))
			}
		}
		c.editKustomization(t, ns, edit("spec", "targetNamespace"), other)
		c.editKustomization(t, ns, edit("spec", "serviceAccountName"), "kustomize-controller")
		c.eventually(t, kustomizationGVK, fluxNS, ns, func(ct *assert.CollectT, got *unstructured.Unstructured) {
			assert.Equal(ct, ns, str(got, "spec", "targetNamespace"))
			assert.Equal(ct, ns, str(got, "spec", "serviceAccountName"))
		})
		// An added field alone, which applies elsewhere, is reverted too.
		c.editKustomization(t, ns, edit("spec", "kubeConfig"), map[string]any{"secretRef": nameRef("other-kubeconfig")})
		c.eventually(t, kustomizationGVK, fluxNS, ns, func(ct *assert.CollectT, got *unstructured.Unstructured) {
			_, added, _ := unstructured.NestedMap(got.Object, "spec", "kubeConfig")
			assert.False(ct, added, "an added spec.kubeConfig stayed")
		})
		// And one added below a field the operator sets.
		c.editKustomization(t, ns, edit("spec", "decryption", "serviceAccountName"), "kustomize-controller")
		c.eventually(t, kustomizationGVK, fluxNS, ns, func(ct *assert.CollectT, got *unstructured.Unstructured) {
			assert.Empty(ct, str(got, "spec", "decryption", "serviceAccountName"), "an added spec.decryption.serviceAccountName stayed")
		})

		// The Flux ServiceAccount's labels come back: without them the cache
		// and the watch lose it.
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			got := &corev1.ServiceAccount{}
			if assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKey{Namespace: fluxNS, Name: ns}, got)) {
				delete(got.Labels, controller.ObjectLabel)
				assert.NoError(ct, c.admin.Update(t.Context(), got))
			}
		}, timeout, tick)
		// A spec change reconciles the organization: the stripped
		// ServiceAccount no longer does.
		org = c.get(t, org)
		org.Spec.Capabilities.AgentPlatform.Workers = withReplicas(2)
		require.NoError(t, c.admin.Update(t.Context(), org))
		c.readyAt(t, org, org.Generation)
		require.NoError(t, c.admin.Get(t.Context(), client.ObjectKey{Namespace: fluxNS, Name: ns}, sa))
		assert.Equal(t, labels, sa.Labels)
	})

	t.Run("Flux objects that lost the organization's UID label are not taken over and hold the erasure before the namespace", func(t *testing.T) {
		org := c.organization(t, "git-stripped")
		ns := c.readyNamespace(t, org).Name
		org = c.get(t, org)
		c.eventually(t, kustomizationGVK, fluxNS, ns, nil)
		// Out of the cache too (no organization-object label): the operator
		// confirms the miss from the API server.
		strip := func(got *unstructured.Unstructured, _ any) {
			l := got.GetLabels()
			delete(l, v1alpha1.OrganizationUIDLabel)
			delete(l, controller.ObjectLabel)
			got.SetLabels(l)
		}
		c.editKustomization(t, ns, strip, nil)
		saKey := client.ObjectKey{Namespace: fluxNS, Name: ns}
		editSA := func(edit func(map[string]string)) {
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				sa := &corev1.ServiceAccount{}
				if assert.NoError(ct, c.admin.Get(t.Context(), saKey, sa)) {
					edit(sa.Labels)
					assert.NoError(ct, c.admin.Update(t.Context(), sa))
				}
			}, timeout, tick)
		}
		editSA(func(l map[string]string) { delete(l, v1alpha1.OrganizationUIDLabel); delete(l, controller.ObjectLabel) })
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			ready := meta.FindStatusCondition(c.get(ct, org).Status.Conditions, orgv1.AgentPlatformReady)
			if assert.NotNil(ct, ready) {
				assert.Equal(ct, metav1.ConditionFalse, ready.Status)
				assert.Equal(ct, "NameTaken", ready.Reason)
			}
		}, timeout, tick)
		got := c.read(t, kustomizationGVK, fluxNS, ns)
		assert.NotContains(t, got.GetLabels(), v1alpha1.OrganizationUIDLabel, "the operator took over a Kustomization without the organization's UID")
		sa := &corev1.ServiceAccount{}
		require.NoError(t, c.admin.Get(t.Context(), saKey, sa))
		assert.NotContains(t, sa.Labels, v1alpha1.OrganizationUIDLabel, "the operator took over a ServiceAccount without the organization's UID")

		// The erasure does not find them by the label: it stops in its first
		// step, before the namespace goes, naming each and both labels.
		stopsAt := func(kind string) {
			t.Helper()
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				got := c.get(ct, org)
				ready := meta.FindStatusCondition(got.Status.Conditions, orgv1.AgentPlatformReady)
				if assert.NotNil(ct, ready) {
					assert.Equal(ct, "Deleting", ready.Reason)
					assert.Contains(ct, ready.Message, "the "+kind+" "+fluxNS+"/"+ns+", named after the organization namespace, does not carry "+v1alpha1.OrganizationUIDLabel)
					assert.Contains(ct, ready.Message, controller.ObjectLabel+"="+controller.ScopeFlux)
				}
				assert.Equal(ct, orgv1.AgentPlatformErasingWorkloads, erasureStep(got))
			}, timeout, tick)
			require.Len(t, c.namespacesOf(t, org), 2, "a namespace went while the %s was unlabelled", kind)
		}
		restore := func(l map[string]string) {
			l[v1alpha1.OrganizationUIDLabel] = string(org.UID)
			l[controller.ObjectLabel] = controller.ScopeFlux
		}
		require.NoError(t, c.admin.Delete(t.Context(), org))
		stopsAt("Kustomization")

		// The Kustomization's labels back: the ServiceAccount still holds it.
		c.editKustomization(t, ns, func(got *unstructured.Unstructured, _ any) {
			l := got.GetLabels()
			restore(l)
			got.SetLabels(l)
		}, nil)
		c.eventuallyAbsent(t, kustomizationGVK, fluxNS, ns)
		stopsAt("ServiceAccount")

		// Both labels back, the erasure ends.
		editSA(restore)
		c.finalizeNamespaceWhenDeleted(t, ns)
		c.finalizeNamespaceWhenDeleted(t, controller.PublicNamespacePrefix+org.Name)
		c.gone(t, org)
		err := c.admin.Get(t.Context(), saKey, &corev1.ServiceAccount{})
		assert.True(t, apierrors.IsNotFound(err), "the Flux ServiceAccount outlived the organization: %v", err)
	})

	t.Run("an unlabelled Flux object deleted by hand holds the erasure until a finalizer lets it go", func(t *testing.T) {
		org := c.organization(t, "git-terminating")
		ns := c.readyNamespace(t, org).Name
		org = c.get(t, org)
		kustomization, serviceAccount := c.holdFluxObjects(t, ns)
		t.Cleanup(func() {
			c.release(context.Background(), kustomization)
			c.release(context.Background(), serviceAccount)
		})
		c.editKustomization(t, ns, func(got *unstructured.Unstructured, _ any) {
			l := got.GetLabels()
			delete(l, v1alpha1.OrganizationUIDLabel)
			delete(l, controller.ObjectLabel)
			got.SetLabels(l)
		}, nil)
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			sa := &corev1.ServiceAccount{}
			if assert.NoError(ct, c.admin.Get(t.Context(), client.ObjectKeyFromObject(serviceAccount), sa)) {
				delete(sa.Labels, v1alpha1.OrganizationUIDLabel)
				delete(sa.Labels, controller.ObjectLabel)
				assert.NoError(ct, c.admin.Update(t.Context(), sa))
			}
		}, timeout, tick)
		require.NoError(t, c.admin.Delete(t.Context(), kustomization))
		require.NoError(t, c.admin.Delete(t.Context(), serviceAccount))

		waitsFor := func(kind, step string, namespaces int) {
			t.Helper()
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				got := c.get(ct, org)
				ready := meta.FindStatusCondition(got.Status.Conditions, orgv1.AgentPlatformReady)
				if assert.NotNil(ct, ready) {
					assert.Equal(ct, "Deleting", ready.Reason)
					assert.Contains(ct, ready.Message, "waiting until these are gone: ")
					assert.Contains(ct, ready.Message, kind+" "+fluxNS+"/"+ns)
				}
				assert.Equal(ct, step, erasureStep(got))
			}, timeout, tick)
			require.Never(t, func() bool {
				got := &orgv1.Organization{}
				err := c.admin.Get(context.Background(), client.ObjectKeyFromObject(org), got)
				return err != nil || erasureStep(got) != step
			}, time.Second, tick, "the erasure left the %s step while the %s was terminating", step, kind)
			require.Len(t, c.namespacesOf(t, org), namespaces)
		}
		require.NoError(t, c.admin.Delete(t.Context(), org))
		waitsFor("Kustomization", orgv1.AgentPlatformErasingWorkloads, 2)

		c.finalizeNamespaceWhenDeleted(t, ns)
		c.finalizeNamespaceWhenDeleted(t, controller.PublicNamespacePrefix+org.Name)
		c.release(t.Context(), kustomization)
		waitsFor("ServiceAccount", orgv1.AgentPlatformErasingOutsideObjects, 0)

		c.release(t.Context(), serviceAccount)
		c.gone(t, org)
		require.Empty(t, c.namespacesOf(t, org))
	})

	t.Run("an organization missing from the installation Kustomization's inventory is Orphaned until it is back", func(t *testing.T) {
		c.create(t, appliedKustomization(fluxNS, installationKS))
		// revision is the lastAppliedRevision the next status records.
		revision := "main@sha1:1111111111111111111111111111111111111111"
		setStatus := func(settled bool, entries ...any) {
			c.kustomizationStatus(t, fluxNS, installationKS, settled, revision, entries...)
		}
		setInventory := func(entries ...any) { setStatus(true, entries...) }
		setInventory(organizationEntry("treasury"))

		// Applied by the installation Kustomization, as Flux labels it.
		fromGit := map[string]string{v1alpha1.FluxNameLabel: installationKS, v1alpha1.FluxNamespaceLabel: fluxNS}
		org := &orgv1.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "treasury", Labels: fromGit, Annotations: pruneDisabled()},
			Spec: orgv1.OrganizationSpec{Capabilities: orgv1.OrganizationCapabilities{AgentPlatform: &orgv1.AgentPlatformSpec{
				Enabled: true, Harnesses: []string{curatedHarness}, Workers: withReplicas(3),
			}}},
		}
		c.create(t, org)
		ns := c.readyNamespace(t, org).Name
		c.modelConfig(t, ns, "anthropic", false)
		c.orphaned(t, org, metav1.ConditionFalse, orgv1.AgentPlatformOrphanedInInventory)
		c.lastAppliedRevision(t, org, revision)
		c.replicas(t, ns, 3)

		// A new revision with the same inventory is recorded.
		revision = "main@sha1:4444444444444444444444444444444444444444"
		setInventory(organizationEntry("treasury"))
		c.lastAppliedRevision(t, org, revision)
		held := revision

		// A settled status without an applied revision keeps the last one.
		revision = ""
		setInventory(organizationEntry("treasury"))
		assert.Never(t, func() bool {
			return ap(c.get(t, org)).LastAppliedRevision != held
		}, 2*time.Second, tick, "a status without lastAppliedRevision changed the organization's last applied revision")

		// While Flux reconciles, an organization it labelled may not be in the
		// inventory yet: it is not Orphaned for that.
		setStatus(false)
		assert.Never(t, func() bool {
			cond := meta.FindStatusCondition(c.get(t, org).Status.Conditions, orgv1.AgentPlatformOrphaned)
			return cond == nil || cond.Status != metav1.ConditionFalse
		}, 2*time.Second, tick, "AgentPlatformOrphaned changed while the installation Kustomization reconciled")

		// The file is gone from git: Orphaned, and the workers stop. The
		// last revision that held it stays.
		revision = "main@sha1:2222222222222222222222222222222222222222"
		setInventory()
		c.orphaned(t, org, metav1.ConditionTrue, orgv1.AgentPlatformOrphanedMissingFromGit)
		c.lastAppliedRevision(t, org, held)
		c.replicas(t, ns, 0)

		// agent-manager's delete pull request marked it: the delete merged.
		c.markDeletePullRequest(t, org, "https://github.com/giantswarm/test-configs/pull/7")
		c.orphaned(t, org, metav1.ConditionTrue, orgv1.AgentPlatformOrphanedDeleteMerged)
		c.replicas(t, ns, 0)

		// The file is back: no longer Orphaned, and the workers run again.
		revision = "main@sha1:3333333333333333333333333333333333333333"
		setInventory(organizationEntry("treasury"))
		c.orphaned(t, org, metav1.ConditionFalse, orgv1.AgentPlatformOrphanedInInventory)
		c.lastAppliedRevision(t, org, revision)
		c.replicas(t, ns, 3)

		// Without the ownership labels it was not applied from git: no
		// AgentPlatformOrphaned condition and no last applied revision, until
		// they are back.
		setLabels := func(labels map[string]string) {
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				got := c.get(ct, org)
				got.Labels = labels
				assert.NoError(ct, c.admin.Update(t.Context(), got))
			}, timeout, tick)
		}
		setLabels(nil)
		c.lastAppliedRevision(t, org, "")
		assert.Nil(t, meta.FindStatusCondition(c.get(t, org).Status.Conditions, orgv1.AgentPlatformOrphaned))
		setLabels(fromGit)
		c.orphaned(t, org, metav1.ConditionFalse, orgv1.AgentPlatformOrphanedInInventory)
		c.lastAppliedRevision(t, org, revision)

		// The two-step delete: the delete pull request merged (DeleteMerged,
		// no workers), then the organization is deleted. Its workers run
		// again until its sessions are gone, so kagent can suspend its
		// actors; its Kustomization goes first, its Flux ServiceAccount last.
		setInventory()
		c.orphaned(t, org, metav1.ConditionTrue, orgv1.AgentPlatformOrphanedDeleteMerged)
		c.replicas(t, ns, 0)
		c.sessions.add(ns, "alice@example.com", "44444444-4444-4444-4444-444444444444")
		kustomization, serviceAccount := c.holdFluxObjects(t, ns)
		org = c.get(t, org)
		c.observeErasure(t, org, ns, kustomization, serviceAccount)
		require.NoError(t, c.admin.Delete(t.Context(), org))
		c.gone(t, org)
		events := c.log.of(ns, ap(org).SnapshotPrefix)
		t.Logf("erasure: %v", events)
		workers := all(events, evWorkers)
		require.Len(t, workers, 3, "the pool's replicas: %v", workers)
		assert.Equal(t, []string{"0", "3", "0"}, []string{workers[0].detail, workers[1].detail, workers[2].detail})
		assert.Less(t, slices.Index(events, workers[1]), firstIndex(events, evSessionsListed), "the workers did not run before the sessions were listed")
		assert.Greater(t, slices.Index(events, workers[2]), firstIndex(events, evNoActor))
		for _, e := range events[:max(firstIndex(events, evKustomizationDeleted), 0)] {
			assert.Equal(t, evWorkers, e.what, "%s came before the Kustomization was deleted", e)
		}
		assert.Equal(t, len(events)-1, lastIndex(events, evFluxSADeleted), "the Flux ServiceAccount was not the last object deleted")

		// An organization applied without git, missing from the same
		// inventory, is never Orphaned.
		applied := c.organizationWith(t, "applied", orgv1.AgentPlatformSpec{Harnesses: []string{curatedHarness}, Workers: withReplicas(3)})
		appliedNS := c.readyNamespace(t, applied).Name
		c.modelConfig(t, appliedNS, "anthropic", false)
		c.replicas(t, appliedNS, 3)
		assert.Nil(t, meta.FindStatusCondition(c.get(t, applied).Status.Conditions, orgv1.AgentPlatformOrphaned))
		assert.Empty(t, ap(c.get(t, applied)).LastAppliedRevision)
	})

	t.Run("an organization that another namespace's Kustomization applied is Orphaned once it leaves that Kustomization's inventory", func(t *testing.T) {
		// Not the installation's Kustomization: one of the installation's
		// own GitOps, in another namespace, read with the chart's RBAC.
		const gitopsNS, gitopsKS = "flux-system", "organizations"
		createNamespace(t, c.admin, gitopsNS)
		c.create(t, appliedKustomization(gitopsNS, gitopsKS))
		// It applies other objects too, which stay when the organization's
		// file goes.
		other := map[string]any{"id": "default_settings__ConfigMap", "v": "v1"}
		revision := "main@sha1:5555555555555555555555555555555555555555"
		c.kustomizationStatus(t, gitopsNS, gitopsKS, true, revision, other, organizationEntry("ledger"))

		org := &orgv1.Organization{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ledger",
				Labels:      map[string]string{v1alpha1.FluxNameLabel: gitopsKS, v1alpha1.FluxNamespaceLabel: gitopsNS},
				Annotations: pruneDisabled(),
			},
			Spec: orgv1.OrganizationSpec{Capabilities: orgv1.OrganizationCapabilities{AgentPlatform: &orgv1.AgentPlatformSpec{
				Enabled: true, Harnesses: []string{curatedHarness}, Workers: withReplicas(2),
			}}},
		}
		c.create(t, org)
		ns := c.readyNamespace(t, org).Name
		c.modelConfig(t, ns, "anthropic", false)
		c.orphaned(t, org, metav1.ConditionFalse, orgv1.AgentPlatformOrphanedInInventory)
		c.lastAppliedRevision(t, org, revision)
		c.replicas(t, ns, 2)

		// Its file is gone from that Kustomization's path: Orphaned, and the
		// workers stop. The last revision that held it stays.
		c.kustomizationStatus(t, gitopsNS, gitopsKS, true, "main@sha1:6666666666666666666666666666666666666666", other)
		c.orphaned(t, org, metav1.ConditionTrue, orgv1.AgentPlatformOrphanedMissingFromGit)
		c.lastAppliedRevision(t, org, revision)
		c.replicas(t, ns, 0)

		// It carries the delete pull request's URL: the delete merged.
		c.markDeletePullRequest(t, org, "https://github.com/giantswarm/test-configs/pull/8")
		c.orphaned(t, org, metav1.ConditionTrue, orgv1.AgentPlatformOrphanedDeleteMerged)
		c.replicas(t, ns, 0)
	})
}

// fluxObjectLabels are the labels of org's Kustomizations and Flux
// ServiceAccounts in the Flux namespace.
func fluxObjectLabels(org *orgv1.Organization) map[string]string {
	return map[string]string{
		v1alpha1.OrganizationUIDLabel: string(org.UID),
		v1alpha1.OrganizationLabel:    org.Name,
		controller.ObjectLabel:        controller.ScopeFlux,
		managedByLabel:                operatorName,
	}
}

// kustomizationSpec is the spec of an organization's Kustomization that
// applies path into ns as the Flux ServiceAccount named ns, as the API server
// keeps it.
func kustomizationSpec(path, ns string) map[string]any {
	return map[string]any{
		intervalField:        fluxInterval,
		"path":               path,
		"prune":              true,
		"deletionPolicy":     "WaitForTermination",
		"suspend":            false,
		"force":              false,
		"sourceRef":          map[string]any{kindField: fluxSourceKind, nameField: fluxSource, "namespace": fluxNS},
		"decryption":         map[string]any{"provider": "sops", "secretRef": nameRef(sopsSecret)},
		"serviceAccountName": ns,
		"targetNamespace":    ns,
	}
}

// organizationEntry is Flux's inventory entry of the Organization name: the
// ID of a cluster-scoped object has an empty namespace.
func organizationEntry(name string) any {
	return map[string]any{"id": "_" + name + "_security.giantswarm.io_Organization", "v": "v1alpha1"}
}

// pruneDisabled are the annotations of an Organization in git: Flux leaves
// the object in place when its file goes, though its Kustomization prunes.
func pruneDisabled() map[string]string {
	return map[string]string{"kustomize.toolkit.fluxcd.io/prune": "disabled"}
}

// markDeletePullRequest adds to org's annotations the URL of the delete pull
// request that removes its file, as agent-manager does.
func (c *cluster) markDeletePullRequest(t *testing.T, org *orgv1.Organization, url string) {
	t.Helper()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		got := c.get(ct, org)
		if got.Annotations == nil {
			got.Annotations = map[string]string{}
		}
		got.Annotations[v1alpha1.DeletePullRequestAnnotation] = url
		assert.NoError(ct, c.admin.Update(t.Context(), got))
	}, timeout, tick)
}

// appliedKustomization is a Kustomization ns/name that applies Organizations
// from the installation's source and prunes what leaves it, but for the
// objects that carry pruneDisabled; it leaves them in place when it goes.
func appliedKustomization(ns, name string) *unstructured.Unstructured {
	return newObject(kustomizationGVK, ns, name, nil, map[string]any{
		intervalField: fluxInterval, "path": "./management-clusters/test", "prune": true, "deletionPolicy": "Orphan",
		"sourceRef": map[string]any{kindField: fluxSourceKind, nameField: fluxSource, "namespace": fluxNS},
	})
}

// kustomizationStatus records on the Kustomization ns/name the status
// kustomize-controller writes: settled (Ready for its generation) or
// reconciling, with the inventory of the last apply and revision as its last
// applied revision.
func (c *cluster) kustomizationStatus(t *testing.T, ns, name string, settled bool, revision string, entries ...any) {
	t.Helper()
	if entries == nil {
		entries = []any{}
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		got := c.read(t, kustomizationGVK, ns, name)
		condition := map[string]any{"type": "Ready", "status": "True", "reason": "ReconciliationSucceeded", "message": "Applied revision"}
		if !settled {
			condition = map[string]any{"type": "Reconciling", "status": "True", "reason": "Progressing", "message": "Reconciliation in progress"}
		}
		condition["lastTransitionTime"] = metav1.Now().UTC().Format(time.RFC3339)
		got.Object["status"] = map[string]any{
			"observedGeneration":  got.GetGeneration(),
			"conditions":          []any{condition},
			"inventory":           map[string]any{"entries": entries},
			"lastAppliedRevision": revision,
		}
		assert.NoError(ct, c.admin.Status().Update(t.Context(), got))
	}, timeout, tick)
}

// editKustomization sets one value of the organization Kustomization fluxNS/name, as the admin.
func (c *cluster) editKustomization(t *testing.T, name string, set func(*unstructured.Unstructured, any), v any) {
	t.Helper()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		got := c.read(t, kustomizationGVK, fluxNS, name)
		set(got, v)
		assert.NoError(ct, c.admin.Update(t.Context(), got))
	}, timeout, tick)
}

// finalizeNamespaceWhenDeleted stands in for the namespace controller until
// the test ends: once ns is terminating, it ends it.
func (c *cluster) finalizeNamespaceWhenDeleted(t *testing.T, name string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			ns := &corev1.Namespace{}
			if err := c.admin.Get(ctx, client.ObjectKey{Name: name}, ns); err == nil && ns.DeletionTimestamp != nil {
				ns.Spec.Finalizers = nil
				_ = c.admin.SubResource("finalize").Update(ctx, ns)
			}
		}
	}()
}

// orphaned waits until org's AgentPlatformOrphaned condition has status and
// reason.
func (c *cluster) orphaned(t *testing.T, org *orgv1.Organization, status metav1.ConditionStatus, reason string) {
	t.Helper()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		cond := meta.FindStatusCondition(c.get(ct, org).Status.Conditions, orgv1.AgentPlatformOrphaned)
		if assert.NotNil(ct, cond) {
			assert.Equal(ct, status, cond.Status)
			assert.Equal(ct, reason, cond.Reason)
		}
	}, timeout, tick)
}

// lastAppliedRevision waits until org's status records revision as the last
// revision that held its file.
func (c *cluster) lastAppliedRevision(t *testing.T, org *orgv1.Organization, revision string) {
	t.Helper()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		assert.Equal(ct, revision, ap(c.get(ct, org)).LastAppliedRevision)
	}, timeout, tick)
}

// as is a client of the API server as user.
func (c *cluster) as(t *testing.T, user string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(c.rest)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	cl, err := client.New(cfg, client.Options{Scheme: c.admin.Scheme()})
	require.NoError(t, err)
	return cl
}
