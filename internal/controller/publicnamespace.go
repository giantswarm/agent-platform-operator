package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	ctrlsource "sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
)

// This file keeps the platform public namespace (Config.PublicNamespace,
// public-agents): the namespace of the agents the Agent Platform offers to
// every person, apart from the platform namespace, which runs the kagent
// components. It is a second target of the curated copies (target.go),
// without an Organization.
//
// In it the reconciler keeps, with the code of the organization namespaces:
//
//   - the Agent namespace label (v1alpha1.AgentsLabel) on the namespace, the
//     one label of it the operator writes;
//   - the credential-destinations list, created once when the namespace has
//     none (destinations.go);
//   - copies of the platform namespace's Harnesses that
//     PublicNamespaceConfig.Harnesses names (every Harness there), pointed
//     at the namespace's own pool and at the snapshot prefix
//     s3://<bucket>/<namespace>, with kagent's memory off;
//   - a copy of the curated WorkerPool with its ServiceAccount, scaled by
//     the worker replica rule: PublicNamespaceConfig.Workers while the
//     namespace holds a ModelConfig and an Agent or a session, else 0;
//   - copies of the network policies (Config.NetworkPolicies);
//   - the agent chart's OCIRepository, which an editor of the namespace
//     cannot create.
//
// An edit of a copy is reverted. It writes no Agent, AgentTemplate or
// RemoteMCPServer copy, no binding, no Helm ServiceAccount and no
// ResourceQuota there, and it sets no default-model condition. It does not
// create the namespace: the agent-platform chart does. Until the namespace
// exists, the reconciler looks for it every PublicNamespaceConfig.Poll.
//
// The namespace has no status. The reconciler's state goes to the metric
// agent_platform_operator_public_namespace_ready and to Events regarding the
// Namespace: one at each change, and one at each reconcile while it is not
// Ready (report). As for every cluster-scoped object, those Events are in the
// namespace default; `kubectl describe namespace` shows them.
//
// The WorkerPool copy exists only because a Harness's workerPoolRef is local
// (kagent-dev/kagent#3240). Once the kagent fork carries a cross-namespace
// reference (kagent-dev/kagent#3631 or its successor), the Harness copies
// name the platform namespace's pool, and the WorkerPool copy, its
// ServiceAccount and the worker replica rule go.

const (
	// DefaultPublicNamespacePoll is how often the reconciler looks again for
	// a platform public namespace that does not exist or is terminating, when
	// PublicNamespaceConfig.Poll is zero.
	DefaultPublicNamespacePoll = time.Minute

	// publicNamespaceController names the controller, which its reconcile
	// metrics carry.
	publicNamespaceController = "public-namespace"
	// eventAction is the action of the Events on the platform public
	// namespace.
	eventAction = "Reconcile"
	// eventNoteLimit is the longest note the API server accepts in an
	// events.k8s.io Event.
	eventNoteLimit = 1024

	reasonNamespaceMissing = "NamespaceMissing"
)

// PublicNamespaceConfig is the platform public namespace. The zero value
// keeps none.
type PublicNamespaceConfig struct {
	// Name is the namespace, public-agents; empty keeps none.
	Name string
	// Harnesses are the names of the Harnesses of the platform namespace
	// copied into it: every Harness there.
	Harnesses []string
	// Workers is the worker count of its WorkerPool copy while it holds a
	// ModelConfig and an Agent or a session.
	Workers int64
	// Poll is how often a namespace that does not exist or is terminating is
	// looked for again; DefaultPublicNamespacePoll when zero.
	Poll time.Duration
}

// Enabled reports whether the reconciler keeps a platform public namespace.
func (c PublicNamespaceConfig) Enabled() bool { return c.Name != "" }

// Validate checks the configuration against the platform namespace: the
// namespace is a valid namespace name, is not the platform namespace and
// cannot be a namespace of an organization (agents-<name>,
// public-agents-<name>), and its worker count is not negative.
func (c PublicNamespaceConfig) Validate(platformNamespace string) error {
	if errs := validation.IsDNS1123Label(c.Name); len(errs) > 0 {
		return fmt.Errorf("%q is not a valid namespace name: %s", c.Name, strings.Join(errs, "; "))
	}
	if c.Name == platformNamespace {
		return fmt.Errorf("%q is the platform namespace: the copies are made from it", c.Name)
	}
	for _, prefix := range []string{NamespacePrefix, PublicNamespacePrefix} {
		if strings.HasPrefix(c.Name, prefix) {
			return fmt.Errorf("%q starts with %q, the prefix of an organization's namespaces", c.Name, prefix)
		}
	}
	if c.Workers < 0 {
		return fmt.Errorf("the worker count %d is negative", c.Workers)
	}
	return nil
}

func (c PublicNamespaceConfig) poll() time.Duration {
	if c.Poll <= 0 {
		return DefaultPublicNamespacePoll
	}
	return c.Poll
}

// publicNamespaceReady is the platform public namespace's state.
var publicNamespaceReady = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "agent_platform_operator_public_namespace_ready",
	Help: "1 while agent-platform-operator keeps the copies in the platform public namespace, 0 while it cannot; reason is why (Reconciled when 1).",
}, []string{fieldNamespace, "reason"})

func init() {
	metrics.Registry.MustRegister(publicNamespaceReady)
}

// PublicNamespaceReconciler keeps the platform public namespace: one work
// item, reconciled at the start, on a change of a source in the platform
// namespace or of an object in the namespace that the reconciler reads or
// writes, and every SyncPeriod.
type PublicNamespaceReconciler struct {
	// Client reads from the cache and writes to the API server.
	Client client.Client
	// APIReader reads from the API server: the namespace is not in the
	// cache, which holds the organization namespaces only.
	APIReader client.Reader
	Config    Config
	// Recorder records the Events regarding the namespace.
	Recorder events.EventRecorder
	// SyncPeriod is how often the namespace is reconciled without a change.
	SyncPeriod time.Duration

	mu sync.Mutex
	// reported is the state of the last Event; nil before the first.
	reported *metav1.Condition
}

// request is the one work item.
func (r *PublicNamespaceReconciler) request() reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKey{Name: r.Config.PublicNamespace.Name}}
}

// SetupWithManager registers the controller.
func (r *PublicNamespaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	name, req := r.Config.PublicNamespace.Name, r.request()
	in := func(namespaces ...string) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			for _, ns := range namespaces {
				if o.GetNamespace() == ns {
					return []reconcile.Request{req}
				}
			}
			return nil
		})
	}
	isOwn := predicate.NewPredicateFuncs(func(o client.Object) bool {
		_, ok := o.GetLabels()[ObjectLabel]
		return ok
	})
	specOrLabels := predicate.Or(predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{})
	c := r.Config.Curated
	b := ctrl.NewControllerManagedBy(mgr).
		Named(publicNamespaceController).
		// The first reconcile. Each reconcile asks for the next one after
		// SyncPeriod: the sources' resyncs pass no predicate below.
		WatchesRawSource(ctrlsource.Func(func(_ context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
			q.Add(req)
			return nil
		})).
		// The pool's ServiceAccount.
		Watches(&corev1.ServiceAccount{}, in(name), builder.WithPredicates(isOwn))
	copied := []schema.GroupVersionKind{c.harness(), c.pool()}
	if !r.Config.NetworkPolicyGVK.Empty() {
		copied = append(copied, r.Config.NetworkPolicyGVK)
	}
	for _, gvk := range copied {
		// A source of the platform namespace, and a copy.
		b = b.Watches(object(gvk), in(r.Config.PlatformNamespace, name), builder.WithPredicates(specOrLabels))
	}
	for _, gvk := range []schema.GroupVersionKind{c.modelConfig(), c.agent()} {
		// The worker replica rule: a ModelConfig or an Agent comes or goes.
		m := &metav1.PartialObjectMetadata{}
		m.SetGroupVersionKind(gvk)
		b = b.Watches(m, in(name), builder.OnlyMetadata, builder.WithPredicates(predicate.GenerationChangedPredicate{}))
	}
	return b.Complete(r)
}

// Reconcile keeps the platform public namespace and reports its state.
func (r *PublicNamespaceReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	ns, reconcileErr := r.namespace(ctx)
	if reconcileErr == nil {
		reconcileErr = r.reconcile(ctx, ns)
	}
	ready, err := readyCondition(reconcileErr, 0)
	(&publicTarget{cfg: r.Config.PublicNamespace, sink: func(cond metav1.Condition) { r.report(ctx, ns, cond) }}).setCondition(ready)
	if err != nil {
		return reconcile.Result{}, err
	}
	after := r.SyncPeriod
	if a := requeueAfter(reconcileErr); a > 0 && (after <= 0 || a < after) {
		after = a
	}
	return reconcile.Result{RequeueAfter: after}, nil
}

// namespace is the platform public namespace, read from the API server. One
// that does not exist, or is terminating, is a cause of not Ready that is
// looked at again after the poll.
func (r *PublicNamespaceReconciler) namespace(ctx context.Context) (*corev1.Namespace, error) {
	cfg := r.Config.PublicNamespace
	ns := &corev1.Namespace{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Name: cfg.Name}, ns)
	switch {
	case apierrors.IsNotFound(err):
		return nil, &notReadyError{reason: reasonNamespaceMissing, requeueAfter: cfg.poll(),
			message: fmt.Sprintf("the platform public namespace %s does not exist; the agent-platform chart creates it", cfg.Name)}
	case err != nil:
		return nil, fmt.Errorf("get the namespace %s: %w", cfg.Name, err)
	case ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating:
		return ns, &notReadyError{reason: reasonNamespaceTerminating, requeueAfter: cfg.poll(),
			message: fmt.Sprintf("the platform public namespace %s is terminating", cfg.Name)}
	}
	return ns, nil
}

// reconcile keeps the Agent namespace label of ns and the objects in it,
// with the code of the organization namespaces.
func (r *PublicNamespaceReconciler) reconcile(ctx context.Context, namespace *corev1.Namespace) error {
	copies := &OrganizationReconciler{Client: r.Client, APIReader: r.APIReader, Config: r.Config}
	ns := namespace.Name
	errs := []error{r.keepAgentsLabel(ctx, namespace), copies.seedDestinations(ctx, ns)}
	if r.Config.Chart.URL != "" {
		errs = append(errs, copies.ensureChartSource(ctx, ns))
	}
	if !r.Config.NetworkPolicyGVK.Empty() {
		for _, name := range r.Config.NetworkPolicies {
			errs = append(errs, copies.copyObject(ctx, r.Config.NetworkPolicyGVK, name, ns))
		}
	}
	errs = append(errs, copies.keepCurated(ctx, &publicTarget{cfg: r.Config.PublicNamespace, prefix: r.snapshotPrefix()}))
	return errors.Join(errs...)
}

// keepAgentsLabel sets v1alpha1.AgentsLabel on ns, the platform public
// namespace, when it does not carry it. The agent-platform chart creates and
// owns the namespace, so the operator patches that one label only, by a merge
// patch without a lock, and leaves every other label and field as it is. A
// write the API server refuses is a cause of not Ready, not a failure to
// retry: the copies are kept all the same.
func (r *PublicNamespaceReconciler) keepAgentsLabel(ctx context.Context, ns *corev1.Namespace) error {
	if ns.Labels[v1alpha1.AgentsLabel] == v1alpha1.AgentsTrue {
		return nil
	}
	before := ns.DeepCopy()
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	ns.Labels[v1alpha1.AgentsLabel] = v1alpha1.AgentsTrue
	if err := r.Client.Patch(ctx, ns, client.MergeFrom(before), client.FieldOwner(fieldManager)); err != nil {
		if apierrors.IsForbidden(err) {
			return &notReadyError{reason: reasonNamespaceLabelsRefused, message: fmt.Sprintf("the platform public namespace %s does not carry %s=%s, and the API server refused to set it: %v", ns.Name, v1alpha1.AgentsLabel, v1alpha1.AgentsTrue, err)}
		}
		return fmt.Errorf("set %s on the namespace %s: %w", v1alpha1.AgentsLabel, ns.Name, err)
	}
	logf.FromContext(ctx).Info("platform public namespace labelled as an Agent namespace", "namespace", ns.Name)
	return nil
}

// snapshotPrefix is s3://<bucket>/<namespace>: no organization's UID is a
// namespace name. Empty without a bucket.
func (r *PublicNamespaceReconciler) snapshotPrefix() string {
	if r.Config.SnapshotBucket == "" {
		return ""
	}
	return "s3://" + r.Config.SnapshotBucket + "/" + r.Config.PublicNamespace.Name
}

// report records cond, the namespace's state: in the metric at once; in the
// log when it is not the state reported last; and in an Event regarding ns
// (none while the namespace does not exist) when it is not the state
// reported last, and again at each reconcile while it is not Ready. The API
// server expires Events (after an hour by default), so a failure that lasts
// keeps a recent Event; client-go folds the repeats into the Event's series.
func (r *PublicNamespaceReconciler) report(ctx context.Context, ns *corev1.Namespace, cond metav1.Condition) {
	name := r.Config.PublicNamespace.Name
	ready := cond.Status == metav1.ConditionTrue
	value := 0.0
	if ready {
		value = 1
	}
	publicNamespaceReady.DeletePartialMatch(prometheus.Labels{fieldNamespace: name})
	publicNamespaceReady.WithLabelValues(name, cond.Reason).Set(value)

	r.mu.Lock()
	defer r.mu.Unlock()
	last := r.reported
	changed := last == nil || last.Status != cond.Status || last.Reason != cond.Reason || last.Message != cond.Message
	if !changed && ready {
		return
	}
	r.reported = &cond
	eventType, note := corev1.EventTypeNormal, cond.Message
	if !ready {
		eventType = corev1.EventTypeWarning
	}
	if note == "" {
		note = fmt.Sprintf("the copies of %s are kept in %s", r.Config.PlatformNamespace, name)
	}
	if changed {
		logf.FromContext(ctx).Info("platform public namespace state", "namespace", name, "ready", cond.Status, "reason", cond.Reason, "message", note)
	}
	if ns == nil || r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(ns, nil, eventType, cond.Reason, eventAction, "%s", truncate(note, eventNoteLimit))
}

// truncate cuts s to at most n bytes, marking the cut.
func truncate(s string, n int) string {
	const mark = "..."
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n-len(mark)], "") + mark
}

// publicTarget is the platform public namespace as a target of the copies:
// the configured Harnesses and worker count, its own snapshot prefix, no
// Agent, AgentTemplate or RemoteMCPServer copies, and its state reported
// through sink (nil: none).
type publicTarget struct {
	cfg    PublicNamespaceConfig
	prefix string
	sink   func(metav1.Condition)
}

func (t *publicTarget) namespace() string       { return t.cfg.Name }
func (t *publicTarget) harnesses() []string     { return t.cfg.Harnesses }
func (t *publicTarget) snapshotPrefix() string  { return t.prefix }
func (t *publicTarget) workersOff() bool        { return false }
func (t *publicTarget) workers(use usage) int64 { return byRule(t.cfg.Workers, use) }
func (t *publicTarget) copiesAgents() bool      { return false }

func (t *publicTarget) setCondition(cond metav1.Condition) {
	if t.sink != nil {
		t.sink(cond)
	}
}
