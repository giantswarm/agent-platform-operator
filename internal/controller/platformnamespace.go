package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	ctrlsource "sigs.k8s.io/controller-runtime/pkg/source"
)

// This file keeps the agent chart's OCIRepository in the platform namespace
// (Config.PlatformNamespace, kagent), as in every organization namespace and
// in the platform public namespace. The reason is Kubernetes RBAC:
// agent-manager creates a namespace's chart source as the caller with the
// namespace's first agent, but a platform editor (agent-platform:editor) may
// only read OCIRepositories (giantswarm/agent-platform#1267), so a non-admin
// editor cannot create the first one in the platform namespace; and
// agent-manager removes the source with the namespace's last agent unless the
// operator's label marks it as kept.
//
// A chart source of that name that exists already, created by agent-manager
// with the namespace's first agent (labelled app.kubernetes.io/managed-by:
// agent-manager, or with no label by an older release), is adopted in place:
// the operator's labels set and the derived spec fields brought to the
// configuration, as ensureChartSource keeps them, never deleted and created
// again, so every HelmRelease whose chartRef names it keeps resolving. One
// another writer keeps (a Flux Kustomization or HelmRelease applies it,
// another manager, another scope of the operator's) is left as it is and
// reported. agent-manager never deletes the chart source the operator keeps
// (its ObjectLabel), with the last agent neither.
//
// The reconciler has one work item, reconciled at the start and every
// SyncPeriod; a cause of not Ready looks again sooner, except NameTaken,
// which needs a person and is looked at again at SyncPeriod. There is no
// watch on the OCIRepository: a deleted source returns at the next
// reconcile, at SyncPeriod while Ready. Its state goes to the metric
// agent_platform_operator_platform_namespace_ready, which carries a lasting
// state, to the log, and to Events regarding the Namespace (in the namespace
// default, as for every cluster-scoped object) at each change only.

const (
	// platformNamespaceController names the controller, which its reconcile
	// metrics carry.
	platformNamespaceController = "platform-namespace"

	reasonChartSourceRefused = "ChartSourceRefused"
)

// platformNamespaceReady is the state of the platform namespace's chart
// source.
var platformNamespaceReady = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "agent_platform_operator_platform_namespace_ready",
	Help: "1 while agent-platform-operator keeps the agent chart's OCIRepository in the platform namespace, 0 while it cannot; reason is why (Reconciled when 1).",
}, []string{fieldNamespace, "reason"})

func init() {
	metrics.Registry.MustRegister(platformNamespaceReady)
}

// PlatformNamespaceReconciler keeps the agent chart's OCIRepository in the
// platform namespace.
type PlatformNamespaceReconciler struct {
	// Client writes to the API server; the OCIRepository is read from it
	// (unstructured, not cached).
	Client client.Client
	// APIReader reads the namespace and the HelmReleases from the API server.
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

// SetupWithManager registers the controller.
func (r *PlatformNamespaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	req := reconcile.Request{NamespacedName: client.ObjectKey{Name: r.Config.PlatformNamespace}}
	return ctrl.NewControllerManagedBy(mgr).
		Named(platformNamespaceController).
		// The first reconcile; each asks for the next.
		WatchesRawSource(ctrlsource.Func(func(_ context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
			q.Add(req)
			return nil
		})).
		Complete(r)
}

// Reconcile keeps the chart source and reports its state.
func (r *PlatformNamespaceReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	ns, reconcileErr := r.namespace(ctx)
	if reconcileErr == nil {
		reconcileErr = r.chartSource(ctx)
	}
	ready, err := readyCondition(reconcileErr, 0)
	r.report(ctx, ns, ready)
	if err != nil {
		return reconcile.Result{}, err
	}
	after := r.SyncPeriod
	if after <= 0 {
		// No sync period: there is no watch on the source, so a Ready one
		// would never be looked at again.
		after = DefaultPublicNamespacePoll
	}
	if a := requeueAfter(reconcileErr); a > 0 && a < after {
		after = a
	}
	return reconcile.Result{RequeueAfter: after}, nil
}

// namespace is the platform namespace, read from the API server.
func (r *PlatformNamespaceReconciler) namespace(ctx context.Context) (*corev1.Namespace, error) {
	name := r.Config.PlatformNamespace
	ns := &corev1.Namespace{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, ns)
	switch {
	case apierrors.IsNotFound(err):
		return nil, &notReadyError{reason: reasonNamespaceMissing, requeueAfter: DefaultPublicNamespacePoll,
			message: fmt.Sprintf("the platform namespace %s does not exist", name)}
	case err != nil:
		return nil, fmt.Errorf("get the namespace %s: %w", name, err)
	case ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating:
		return ns, &notReadyError{reason: reasonNamespaceTerminating, requeueAfter: DefaultPublicNamespacePoll,
			message: fmt.Sprintf("the platform namespace %s is terminating", name)}
	}
	return ns, nil
}

// chartSource keeps the chart source in the platform namespace, adopting
// the one there. A write the API server refuses is a cause of not Ready that
// is looked at again after the poll: the agent-platform chart's admission
// policy admits it from the release that names the platform namespace's
// chart source.
func (r *PlatformNamespaceReconciler) chartSource(ctx context.Context) error {
	ns := r.Config.PlatformNamespace
	err := r.organizationCode().adoptChartSource(ctx, ns)
	var nr *notReadyError
	if err != nil && !errors.As(err, &nr) && apierrors.IsForbidden(err) {
		return &notReadyError{reason: reasonChartSourceRefused, requeueAfter: DefaultPublicNamespacePoll,
			message: fmt.Sprintf("the API server refused the agent chart's OCIRepository %s/%s: %v", ns, r.Config.Chart.Name(), err)}
	}
	if nr != nil && nr.requeueAfter <= 0 && nr.reason != reasonNameTaken {
		// NameTaken lasts until a person moves the other writer's source:
		// Reconcile looks again at SyncPeriod (the poll without one).
		nr.requeueAfter = DefaultPublicNamespacePoll
	}
	return err
}

// organizationCode runs the organization namespaces' chart source code with
// this reconciler's clients and configuration, as PublicNamespaceReconciler
// runs their copy code.
func (r *PlatformNamespaceReconciler) organizationCode() *OrganizationReconciler {
	return &OrganizationReconciler{Client: r.Client, APIReader: r.APIReader, Config: r.Config}
}

// report records cond, the chart source's state: in the metric at once,
// which carries a state that lasts; and in the log and in an Event regarding
// ns (none while the namespace does not exist) only when it is not the state
// reported last. A held or refused source lasts until a person or migrate
// acts, so an Event at each reconcile would repeat one Warning a minute.
func (r *PlatformNamespaceReconciler) report(ctx context.Context, ns *corev1.Namespace, cond metav1.Condition) {
	name := r.Config.PlatformNamespace
	ready := cond.Status == metav1.ConditionTrue
	value := 0.0
	if ready {
		value = 1
	}
	platformNamespaceReady.DeletePartialMatch(prometheus.Labels{fieldNamespace: name})
	platformNamespaceReady.WithLabelValues(name, cond.Reason).Set(value)

	r.mu.Lock()
	defer r.mu.Unlock()
	last := r.reported
	if last != nil && last.Status == cond.Status && last.Reason == cond.Reason && last.Message == cond.Message {
		return
	}
	r.reported = &cond
	eventType, note := corev1.EventTypeNormal, cond.Message
	if !ready {
		eventType = corev1.EventTypeWarning
	}
	if note == "" {
		note = fmt.Sprintf("the agent chart's OCIRepository %s/%s is kept", name, r.Config.Chart.Name())
	}
	logf.FromContext(ctx).Info("platform namespace chart source state", "namespace", name, "ready", cond.Status, "reason", cond.Reason, "message", note)
	if ns == nil || r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(ns, nil, eventType, cond.Reason, eventAction, "%s", truncate(note, eventNoteLimit))
}
