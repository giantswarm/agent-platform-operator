package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	orgv1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
)

// This file keeps the curated copies: objects in a target namespace
// (target.go) that the operator keeps equal to a curated source of the
// platform namespace, apart from the rewrites for each target that
// keepCurated applies.

const (
	// ScopeCurated marks, as the value of ObjectLabel, a read-only copy of a
	// curated object of the platform namespace: a Harness, the WorkerPool and
	// its ServiceAccount, an Agent, an AgentTemplate, a RemoteMCPServer or an
	// EgressPolicy. The
	// copy is kept while its source is curated for the organization and is
	// brought back to its source on every reconcile.
	ScopeCurated = "curated"

	// The placement labels kagent reads from a WorkerPool: the actors of a
	// namespace select the workers of their own namespace's pool by them.
	workerPoolNameLabel      = "kagent.dev/worker-pool-name"
	workerPoolNamespaceLabel = "kagent.dev/worker-pool-namespace"

	// fieldName, fieldKind and fieldNamespace are the fields of an object's
	// metadata and of a reference.
	fieldName      = "name"
	fieldKind      = "kind"
	fieldNamespace = "namespace"
	// kindClusterRole is a RoleBinding's roleRef kind.
	kindClusterRole = "ClusterRole"
	// kagentLabelPrefix starts the labels kagent reads from an object's
	// metadata (kagent.dev/discovery on a RemoteMCPServer, say): a copy
	// carries its source's.
	kagentLabelPrefix = "kagent.dev/"

	reasonDefaultModelConfigMarked = "DefaultModelConfigMarked"
	reasonNoDefaultModelConfig     = "NoDefaultModelConfig"
	reasonSeveralDefaults          = "SeveralDefaultModelConfigs"
)

// CuratedConfig is what the reconciler copies from the platform namespace.
// The zero value copies nothing and watches none of the kinds.
type CuratedConfig struct {
	// WorkerPool is the name of the curated WorkerPool; empty copies nothing
	// curated.
	WorkerPool string
	// Kagent is the served version of api.kagent.dev: Agent, AgentTemplate,
	// EgressPolicy, Harness, ModelConfig, RemoteMCPServer.
	Kagent schema.GroupVersion
	// Substrate is the served version of ate.dev: WorkerPool.
	Substrate schema.GroupVersion
}

// Enabled reports whether the reconciler copies the curated objects.
func (c CuratedConfig) Enabled() bool { return c.WorkerPool != "" }

func (c CuratedConfig) agent() schema.GroupVersionKind    { return c.Kagent.WithKind("Agent") }
func (c CuratedConfig) template() schema.GroupVersionKind { return c.Kagent.WithKind("AgentTemplate") }
func (c CuratedConfig) harness() schema.GroupVersionKind  { return c.Kagent.WithKind("Harness") }
func (c CuratedConfig) modelConfig() schema.GroupVersionKind {
	return c.Kagent.WithKind("ModelConfig")
}
func (c CuratedConfig) server() schema.GroupVersionKind { return c.Kagent.WithKind("RemoteMCPServer") }
func (c CuratedConfig) egressPolicy() schema.GroupVersionKind {
	return c.Kagent.WithKind("EgressPolicy")
}
func (c CuratedConfig) pool() schema.GroupVersionKind { return c.Substrate.WithKind("WorkerPool") }

// copied are the kinds of the curated copies.
func (c CuratedConfig) copied() []schema.GroupVersionKind {
	return []schema.GroupVersionKind{c.harness(), c.pool(), c.agent(), c.template(), c.server(), c.egressPolicy()}
}

// Kinds are every kind the curated copies read, write or watch: the API
// server must serve them all.
func (c CuratedConfig) Kinds() []schema.GroupVersionKind {
	return append(c.copied(), c.modelConfig())
}

// curated is one reconcile's record of the copies it keeps, by kind and name,
// and of the kinds whose sources it read in full: only a copy of such a kind
// is pruned when it is not kept.
type curated struct {
	keep     map[schema.GroupVersionKind]map[string]bool
	complete map[schema.GroupVersionKind]bool
}

func (c *curated) kept(gvk schema.GroupVersionKind, name string) {
	if c.keep[gvk] == nil {
		c.keep[gvk] = map[string]bool{}
	}
	c.keep[gvk][name] = true
}

// keepCurated keeps the curated copies in t's namespace: the Harnesses t
// names, the WorkerPool, the curated EgressPolicies whose references are met,
// which the namespace's own Agents pick by name, and, when t copies them, the
// curated Agents and AgentTemplates whose references are all met, with the
// AgentTemplates and RemoteMCPServers they refer to (references.go). With those copies it gives
// t the AgentPlatformDefaultModelConfigured condition. It removes the copies
// whose source is no longer curated for t or whose references are no longer
// met.
func (r *OrganizationReconciler) keepCurated(ctx context.Context, t target) error {
	c := r.Config.Curated
	ns := t.namespace()
	copiesAgents := t.copiesAgents()
	models, err := r.modelConfigs(ctx, ns)
	if err != nil {
		// Unknown: no copy changes and the pool keeps its replicas.
		return err
	}
	var defaultModel string
	if copiesAgents {
		// The condition is of the curated Agents.
		var cond metav1.Condition
		defaultModel, cond = defaultModelConfig(models, ns)
		t.setCondition(cond)
	}

	prefix := t.snapshotPrefix()
	if prefix == "" {
		return errors.New("the curated Harnesses are not copied: the operator has no snapshot bucket")
	}
	k := &curated{keep: map[schema.GroupVersionKind]map[string]bool{}, complete: map[schema.GroupVersionKind]bool{}}
	var errs []error

	harnesses := map[string]verdict{}
	for _, name := range t.harnesses() {
		k.kept(c.harness(), name)
		err := r.copyCurated(ctx, ns, c.harness(), name, func(spec map[string]any) error {
			return rewriteHarness(spec, c.WorkerPool, prefix+"/"+name)
		})
		harnesses[name] = verdictOf(err, "the copy of the Harness "+name)
		errs = append(errs, err)
	}
	k.complete[c.harness()] = true

	// Without Agent copies the set holds the EgressPolicies alone.
	set := newCuratedSet(harnesses)
	policies, err := r.curatedSources(ctx, c.egressPolicy())
	set.add(kindEgressPolicy, policies, err)
	if copiesAgents {
		for _, kind := range []schema.GroupVersionKind{c.agent(), c.template(), c.server()} {
			items, err := r.curatedSources(ctx, kind)
			set.add(kind.Kind, items, err)
		}
	}
	set.write = func(ctx context.Context, kind string, src *unstructured.Unstructured) error {
		return r.ensureCurated(ctx, ns, src, func(spec map[string]any) error {
			switch kind {
			case kindTemplate:
				setModelConfig(spec, defaultModel)
			case kindAgent:
				if tmpl, ok := spec["template"].(map[string]any); ok {
					if inline, ok := tmpl["inline"].(map[string]any); ok {
						setModelConfig(inline, defaultModel)
					}
				}
			}
			return nil
		})
	}

	use := usage{models: len(models) > 0}
	if use.models && !t.workersOff() {
		// A curated Agent counts before its copy exists: this reconcile
		// writes it.
		var err error
		use.inUse, err = r.inUse(ctx, ns, set.copiesAgent(ctx))
		errs = append(errs, err)
	}
	errs = append(errs, r.copyWorkerPool(ctx, ns, t.workers(use), k))

	errs = append(errs, r.copyCuratedSet(ctx, set, k))
	errs = append(errs, r.pruneCurated(ctx, ns, copiesAgents, k))
	return errors.Join(errs...)
}

// usage is what one of the organization's namespaces holds that the worker
// replica rule reads: the pool of each namespace follows its own use, so an
// empty public namespace runs no worker.
type usage struct {
	// models: the namespace holds a ModelConfig.
	models bool
	// inUse: the namespace holds an Agent (a curated copy counts) or kagent
	// holds a session of it, or the operator could not tell.
	inUse bool
}

// workerReplicas is the worker replica rule: the organization's
// spec.capabilities.agentPlatform.workers.replicas (1 when it is not set)
// while its namespace holds a ModelConfig and an Agent or a session; 0 while
// it holds no ModelConfig (no agent can run without a model), while it holds
// no Agent and no session (nothing needs a worker), and while its
// AgentPlatformOrphaned condition is True. A deleted organization runs its
// replicas until its sessions are gone (the erasure step its
// AgentPlatformErasing condition records), whatever else holds, since kagent
// needs a worker to suspend an actor, and 0 after.
func workerReplicas(org *orgv1.Organization, use usage) int64 {
	replicas := int64(platformSpec(org).Workers.ReplicasOrDefault())
	if org.DeletionTimestamp != nil {
		if sessionsGone(erasureStep(org.Status.Conditions)) {
			return 0
		}
		return replicas
	}
	if orphaned(org) {
		return 0
	}
	return byRule(replicas, use)
}

// byRule is the worker replica rule for a target whose count is replicas:
// the count while its namespace holds a ModelConfig and an Agent or a
// session, else 0.
func byRule(replicas int64, use usage) int64 {
	if !use.models || !use.inUse {
		return 0
	}
	return replicas
}

func orphaned(org *orgv1.Organization) bool {
	return meta.IsStatusConditionTrue(org.Status.Conditions, orgv1.AgentPlatformOrphaned)
}

// inUse reports whether the organization namespace ns needs its workers: it
// holds an Agent (curated: a curated Agent is copied into it), or kagent
// holds a session of it, whose actor kagent needs a worker to suspend. The
// sessions are those the erasure deletes (Erasure.Sessions), Agents that are
// gone included; they are listed only when ns holds no Agent, up to the
// first one (Sessions.Any). When the
// operator cannot tell, the workers stay: inUse is true, with the error.
func (r *OrganizationReconciler) inUse(ctx context.Context, ns string, curated bool) (bool, error) {
	if curated {
		return true, nil
	}
	gvk := r.Config.Curated.agent()
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := r.APIReader.List(ctx, list, client.InNamespace(ns)); err != nil {
		return true, fmt.Errorf("list the Agents in %s: %w", ns, err)
	}
	for _, a := range list.Items {
		if a.DeletionTimestamp == nil {
			return true, nil
		}
	}
	sessions := r.Config.Erasure.Sessions
	if sessions == nil {
		return true, nil
	}
	held, err := sessions.Any(ctx, ns)
	if err != nil {
		return true, fmt.Errorf("list the sessions of %s: %w", ns, err)
	}
	return held, nil
}

// modelConfigs are the ModelConfigs of ns that are not going away.
func (r *OrganizationReconciler) modelConfigs(ctx context.Context, ns string) ([]metav1.PartialObjectMetadata, error) {
	gvk := r.Config.Curated.modelConfig()
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := r.Client.List(ctx, list, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("list ModelConfigs in %s: %w", ns, err)
	}
	out := make([]metav1.PartialObjectMetadata, 0, len(list.Items))
	for _, mc := range list.Items {
		if mc.DeletionTimestamp == nil {
			out = append(out, mc)
		}
	}
	return out, nil
}

// defaultModelConfig is the name of the one ModelConfig marked as the
// default ("" when none or several are) and the
// AgentPlatformDefaultModelConfigured condition that says which; the
// target's state sink sets its generation.
func defaultModelConfig(models []metav1.PartialObjectMetadata, ns string) (string, metav1.Condition) {
	var marked []string
	for _, mc := range models {
		if mc.Annotations[v1alpha1.DefaultModelConfigAnnotation] == "true" {
			marked = append(marked, mc.Name)
		}
	}
	slices.Sort(marked)
	cond := metav1.Condition{Type: orgv1.AgentPlatformDefaultModelConfigured, Status: metav1.ConditionFalse}
	switch len(marked) {
	case 0:
		cond.Reason = reasonNoDefaultModelConfig
		cond.Message = fmt.Sprintf("no ModelConfig in %s is annotated %s: \"true\", so the curated Agents have no model", ns, v1alpha1.DefaultModelConfigAnnotation)
		return "", cond
	case 1:
		cond.Status, cond.Reason = metav1.ConditionTrue, reasonDefaultModelConfigMarked
		cond.Message = fmt.Sprintf("the default ModelConfig is %s/%s", ns, marked[0])
		return marked[0], cond
	default:
		cond.Reason = reasonSeveralDefaults
		cond.Message = fmt.Sprintf("the ModelConfigs %s in %s are all annotated %s: \"true\"; mark one, so the curated Agents have a model", strings.Join(marked, ", "), ns, v1alpha1.DefaultModelConfigAnnotation)
		return "", cond
	}
}

// curatedSources are the objects of gvk in the platform namespace labelled
// CuratedLabel=true.
func (r *OrganizationReconciler) curatedSources(ctx context.Context, gvk schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := r.Client.List(ctx, list, client.InNamespace(r.Config.PlatformNamespace), client.MatchingLabels{v1alpha1.CuratedLabel: "true"}); err != nil {
		return nil, fmt.Errorf("list the curated %ss in %s: %w", gvk.Kind, r.Config.PlatformNamespace, err)
	}
	return list.Items, nil
}

// copyWorkerPool copies the curated WorkerPool with replicas and its own
// placement labels, and the ServiceAccount its workers run as. The copy's
// spec is the curated spec but replicas: admission
// (agent-platform-organization-workerpool-copy) refuses a WorkerPool copy
// with a field the curated one does not have.
func (r *OrganizationReconciler) copyWorkerPool(ctx context.Context, ns string, replicas int64, k *curated) error {
	c := r.Config.Curated
	k.kept(c.pool(), c.WorkerPool)
	k.complete[c.pool()] = true
	src, err := r.platformObject(ctx, c.pool(), c.WorkerPool)
	if err != nil {
		return err
	}
	pool := copyOf(src, ns)
	if err := unstructured.SetNestedField(pool.Object, replicas, "spec", "replicas"); err != nil {
		return err
	}
	pool.SetLabels(map[string]string{workerPoolNameLabel: c.WorkerPool, workerPoolNamespaceLabel: ns})
	// The pool names its ServiceAccount only once that exists and is the
	// operator's, and the previous one goes only once the pool no longer
	// names it.
	sa, _, _ := unstructured.NestedString(pool.Object, "spec", "template", "serviceAccountName")
	if sa != "" {
		if err := r.ensureServiceAccount(ctx, ns, sa, ScopeCurated); err != nil {
			if replicas == 0 {
				err = errors.Join(err, r.deletePoolCopy(ctx, ns, c.WorkerPool))
			}
			return err
		}
	}
	if err := r.ensureScoped(ctx, ns, ScopeCurated, pool, objectRef(src), equal); err != nil {
		return err
	}
	return r.pruneWorkerServiceAccounts(ctx, ns, sa)
}

// deletePoolCopy deletes the curated WorkerPool copy name in ns. It stands
// for scaling a copy to 0 that cannot be written: admission
// (agent-platform-organization-workerpool-copy) refuses a copy whose template
// is not the curated one's, so a copy left on its ServiceAccount cannot take
// new replicas.
func (r *OrganizationReconciler) deletePoolCopy(ctx context.Context, ns, name string) error {
	gvk := r.Config.Curated.pool()
	pool := object(gvk)
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, pool)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("get %s %s/%s: %w", gvk.Kind, ns, name, err)
	case pool.GetLabels()[ObjectLabel] != ScopeCurated:
		return nil
	}
	uid := pool.GetUID()
	if err := r.Client.Delete(ctx, pool, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete %s %s/%s: %w", gvk.Kind, ns, name, err)
	}
	logf.FromContext(ctx).Info("organization object deleted", "namespace", ns, "kind", gvk.Kind, "name", name)
	return nil
}

// pruneWorkerServiceAccounts deletes the curated ServiceAccounts in ns other
// than keep, the one the pool's workers run as now (empty: none).
func (r *OrganizationReconciler) pruneWorkerServiceAccounts(ctx context.Context, ns, keep string) error {
	list := &corev1.ServiceAccountList{}
	if err := r.Client.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{ObjectLabel: ScopeCurated}); err != nil {
		return fmt.Errorf("list the curated ServiceAccounts in %s: %w", ns, err)
	}
	var errs []error
	for i := range list.Items {
		sa := &list.Items[i]
		if sa.Name == keep {
			continue
		}
		if err := r.Client.Delete(ctx, sa); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("delete ServiceAccount %s/%s: %w", ns, sa.Name, err))
			continue
		}
		logf.FromContext(ctx).Info("organization object deleted", "namespace", ns, "kind", "ServiceAccount", "name", sa.Name)
	}
	return errors.Join(errs...)
}

// copyCurated copies the platform object of gvk named name into ns, its spec
// passed through rewrite (nil: unchanged).
func (r *OrganizationReconciler) copyCurated(ctx context.Context, ns string, gvk schema.GroupVersionKind, name string, rewrite func(spec map[string]any) error) error {
	src, err := r.platformObject(ctx, gvk, name)
	if err != nil {
		return err
	}
	return r.ensureCurated(ctx, ns, src, rewrite)
}

// ensureCurated keeps a read-only copy of src in ns: its spec passed through
// rewrite, exactly, so an edit of the copy is reverted.
func (r *OrganizationReconciler) ensureCurated(ctx context.Context, ns string, src *unstructured.Unstructured, rewrite func(spec map[string]any) error) error {
	obj := copyOf(src, ns)
	labels := map[string]string{}
	for k, v := range src.GetLabels() {
		if strings.HasPrefix(k, kagentLabelPrefix) {
			labels[k] = v
		}
	}
	obj.SetLabels(labels)
	if rewrite != nil {
		spec, _ := obj.Object["spec"].(map[string]any)
		if spec == nil {
			spec = map[string]any{}
			obj.Object["spec"] = spec
		}
		if err := rewrite(spec); err != nil {
			return fmt.Errorf("copy %s %s: %w", src.GetKind(), objectRef(src), err)
		}
	}
	return r.ensureScoped(ctx, ns, ScopeCurated, obj, objectRef(src), equal)
}

// platformObject reads the object of gvk named name in the platform namespace.
// A missing one makes the organization AgentPlatformReady=False; its creation
// reconciles the organization again.
func (r *OrganizationReconciler) platformObject(ctx context.Context, gvk schema.GroupVersionKind, name string) (*unstructured.Unstructured, error) {
	src := object(gvk)
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.Config.PlatformNamespace, Name: name}, src)
	if apierrors.IsNotFound(err) {
		return nil, &notReadyError{reason: reasonSourceMissing, message: fmt.Sprintf("the platform %s %s/%s to copy is missing", gvk.Kind, r.Config.PlatformNamespace, name)}
	}
	if err != nil {
		return nil, fmt.Errorf("get %s %s/%s: %w", gvk.Kind, r.Config.PlatformNamespace, name, err)
	}
	return src, nil
}

// pruneCurated deletes the curated copies in ns that k does not keep, of the
// kinds whose sources k read in full; without copiesAgents it never lists or
// deletes an Agent, AgentTemplate or RemoteMCPServer, only EgressPolicies,
// Harnesses and the WorkerPool. It deletes the copies that refer to others
// first: the Agents, then the AgentTemplates, then the RemoteMCPServers,
// EgressPolicies and Harnesses they refer to. A kind goes only once no copy
// of an earlier kind is left to go: when one is not read in full, a deletion
// fails, or a copy is still being deleted, the later kinds wait for the next
// reconcile. A curated Agent copy then never outlives what it refers to,
// whose name the organization could take. There is no order between
// AgentTemplate copies: only an Agent copy runs as a curated agent, and no
// kept Agent copy refers to a template copy that goes.
func (r *OrganizationReconciler) pruneCurated(ctx context.Context, ns string, copiesAgents bool, k *curated) error {
	c := r.Config.Curated
	kinds := []schema.GroupVersionKind{c.egressPolicy(), c.harness(), c.pool()}
	if copiesAgents {
		kinds = append([]schema.GroupVersionKind{c.agent(), c.template(), c.server()}, kinds...)
	}
	var errs []error
	pending := false
	for _, gvk := range kinds {
		if !k.complete[gvk] || (pending && gvk != c.pool()) {
			// The WorkerPool copy is always kept, so nothing waits for it.
			pending = true
			continue
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := r.Client.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{ObjectLabel: ScopeCurated}); err != nil {
			errs = append(errs, fmt.Errorf("list the %s copies in %s: %w", gvk.Kind, ns, err))
			pending = true
			continue
		}
		for i := range list.Items {
			cp := &list.Items[i]
			if k.keep[gvk][cp.GetName()] {
				continue
			}
			if cp.GetDeletionTimestamp() != nil {
				pending = true
				continue
			}
			if err := r.Client.Delete(ctx, cp); client.IgnoreNotFound(err) != nil {
				errs = append(errs, fmt.Errorf("delete %s %s/%s: %w", gvk.Kind, ns, cp.GetName(), err))
				pending = true
				continue
			}
			// A finalizer keeps the copy until its controller is done.
			if len(cp.GetFinalizers()) > 0 {
				pending = true
			}
			logf.FromContext(ctx).Info("organization object deleted", "namespace", ns, "kind", gvk.Kind, "name", cp.GetName())
		}
	}
	return errors.Join(errs...)
}

// rewriteHarness points a Harness spec at the organization's own pool and
// snapshot location, turns kagent's memory off and leaves the compaction
// summarizer on the agent's own model: no platform ModelConfig is in an
// organization namespace.
func rewriteHarness(spec map[string]any, pool, location string) error {
	if err := unstructured.SetNestedField(spec, pool, "substrate", "workerPoolRef", fieldName); err != nil {
		return err
	}
	if err := unstructured.SetNestedField(spec, location, "substrate", "snapshotPolicy", "location"); err != nil {
		return err
	}
	unstructured.RemoveNestedField(spec, "kagent", "memory")
	unstructured.RemoveNestedField(spec, "kagent", "compaction", "summarizer", "modelConfigRef")
	return nil
}

// setModelConfig names the organization's default ModelConfig in an agent
// template spec; with no default it names none.
func setModelConfig(template map[string]any, name string) {
	if name == "" {
		delete(template, "modelConfig")
		return
	}
	template["modelConfig"] = map[string]any{fieldName: name}
}

func objectRef(src *unstructured.Unstructured) string {
	return src.GetNamespace() + "/" + src.GetName()
}

// equal reports whether have is want, field for field: a field have holds
// and want does not is drift. Both are read from the API server with its
// defaults, so the defaults are no drift.
func equal(have, want any) bool { return reflect.DeepEqual(have, want) }
