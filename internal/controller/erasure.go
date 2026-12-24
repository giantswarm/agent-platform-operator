package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	orgv1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/agent-platform-operator/internal/kagent"
)

const (
	reasonDeleting = "Deleting"
	// reasonPrefixDeleted is the reason of the AgentPlatformSnapshotsErased
	// condition.
	reasonPrefixDeleted = "PrefixDeleted"
)

// Sessions is kagent's session API, as the operator's identity.
type Sessions interface {
	// List returns the IDs of every creator's sessions of the Agents in
	// namespace.
	List(ctx context.Context, namespace string) ([]string, error)
	// Any reports whether a creator holds a session of the Agents in
	// namespace; it stops at the first one (the worker replica rule).
	Any(ctx context.Context, namespace string) (bool, error)
	// Delete deletes one session; NotFound is an error (see
	// kagent.Sessions.Delete).
	Delete(ctx context.Context, id string) error
}

// Actors is kagent's listing of Substrate's actors.
type Actors interface {
	// Count is the number of actors in atespace (the organization
	// namespace's name), whatever their state.
	Count(ctx context.Context, atespace string) (int, error)
}

// Snapshots is the worker snapshot bucket.
type Snapshots interface {
	// DeletePrefix deletes every object under prefix, s3://<bucket>/<uid>.
	DeletePrefix(ctx context.Context, prefix string) error
}

// ErasureConfig is how the reconciler erases a deleted organization.
type ErasureConfig struct {
	// Sessions, Actors and Snapshots erase what the organization left in
	// kagent, Substrate and the snapshot bucket; a nil one is not in this
	// installation, and its part of a step is skipped.
	Sessions  Sessions
	Actors    Actors
	Snapshots Snapshots
	// SnapshotDelay is how long after the first deletion of the snapshot
	// prefix the operator deletes it again: at least Substrate's actor
	// workflow deadline, so an upload that started before the last actor
	// went has ended.
	SnapshotDelay time.Duration
	// Poll is how often a step that waits for something to be gone looks
	// again.
	Poll time.Duration
	// HelmRelease and Agent are the served kinds the first step deletes after
	// the organization's Kustomization (FluxConfig.Kustomization); an empty
	// or unserved one has nothing to delete.
	HelmRelease schema.GroupVersionKind
	Agent       schema.GroupVersionKind
}

// erasureSteps are the steps of the erasure, in order, the reasons of the
// AgentPlatformErasing condition; the finalizer's removal is the last.
var erasureSteps = []string{
	orgv1.AgentPlatformErasingWorkloads,
	orgv1.AgentPlatformErasingSessions,
	orgv1.AgentPlatformErasingSnapshots,
	orgv1.AgentPlatformErasingNamespace,
	orgv1.AgentPlatformErasingOutsideObjects,
}

// waiting is a step that is not done yet and looks again after after.
type waiting struct {
	message string
	after   time.Duration
}

// sessionsGone reports whether the erasure has passed the Sessions step: the
// organization has no session and no actor left.
func sessionsGone(step string) bool {
	return slices.Index(erasureSteps, step) > slices.Index(erasureSteps, orgv1.AgentPlatformErasingSessions)
}

// erasureStep is the erasure step that conditions record: the reason of the
// AgentPlatformErasing condition while it is True, "" before the erasure.
func erasureStep(conditions []metav1.Condition) string {
	erasing := meta.FindStatusCondition(conditions, orgv1.AgentPlatformErasing)
	if erasing == nil || erasing.Status != metav1.ConditionTrue {
		return ""
	}
	return erasing.Reason
}

// setErasing records step as the erasure step: AgentPlatformErasing is True
// with step as its reason.
func (s *orgState) setErasing(step, message string, generation int64) {
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type: orgv1.AgentPlatformErasing, Status: metav1.ConditionTrue, Reason: step,
		Message: message, ObservedGeneration: generation,
	})
}

// erase runs the erasure of a deleted organization from the step its status
// records, and removes the finalizer once every step is done. A failing step
// is retried with the controller's backoff; a step that waits looks again
// after the poll interval. AgentPlatformErasing is True with the step as its
// reason, AgentPlatformReady stays False with reason Deleting, and the
// message of both names the step.
func (r *OrganizationReconciler) erase(ctx context.Context, org *orgv1.Organization) (reconcile.Result, error) {
	// The progress is in the status: read it from the API server, so a
	// reconcile of a stale cached copy never runs a step it has passed (the
	// workers back up after the sessions went, the prefix deleted again).
	fresh := &orgv1.Organization{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(org), fresh); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	org = fresh
	if !controllerutil.ContainsFinalizer(org, v1alpha1.Finalizer) {
		return reconcile.Result{}, nil
	}
	status := stateOf(org)
	start := max(slices.Index(erasureSteps, erasureStep(status.Conditions)), 0)
	var (
		step string
		wait *waiting
		err  error
	)
	for i := start; i < len(erasureSteps) && wait == nil && err == nil; i++ {
		step = erasureSteps[i]
		// Before the step: the worker replica rule reads it.
		status.setErasing(step, "", org.Generation)
		wait, err = r.eraseStep(ctx, org, status, step)
	}

	message := fmt.Sprintf("cleanup step %d of %d (%s)", slices.Index(erasureSteps, step)+1, len(erasureSteps)+1, step)
	switch {
	case err != nil:
		message += " failed: " + err.Error()
	case wait != nil:
		message += ": " + wait.message
	default:
		message = "cleanup complete; removing the finalizer"
	}
	status.setErasing(step, message, org.Generation)
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: orgv1.AgentPlatformReady, Status: metav1.ConditionFalse, Reason: reasonDeleting,
		Message: message, ObservedGeneration: org.Generation,
	})
	if uerr := r.writeStatus(ctx, org, status); uerr != nil {
		return reconcile.Result{}, errors.Join(err, uerr)
	}
	switch {
	case err != nil:
		return reconcile.Result{}, err
	case wait != nil:
		return reconcile.Result{RequeueAfter: wait.after}, nil
	}
	patch := client.MergeFromWithOptions(org.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.RemoveFinalizer(org, v1alpha1.Finalizer)
	if err := r.Client.Patch(ctx, org, patch); client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, fmt.Errorf("remove the finalizer: %w", err)
	}
	logf.FromContext(ctx).Info("organization erased")
	return reconcile.Result{}, nil
}

// eraseStep runs step over both namespaces of the organization.
func (r *OrganizationReconciler) eraseStep(ctx context.Context, org *orgv1.Organization, status *orgState, step string) (*waiting, error) {
	// Empty for a namespace the organization never had.
	namespaces := make([]string, 0, len(spaces))
	for _, s := range spaces {
		ns, err := r.erasedNamespace(ctx, org, s)
		if err != nil {
			return nil, err
		}
		namespaces = append(namespaces, ns)
	}
	switch step {
	case orgv1.AgentPlatformErasingWorkloads:
		if err := r.scaleWorkers(ctx, org, status, namespaces); err != nil {
			return nil, err
		}
		return r.eraseWorkloads(ctx, org, namespaces)
	case orgv1.AgentPlatformErasingSessions:
		if err := r.scaleWorkers(ctx, org, status, namespaces); err != nil {
			return nil, err
		}
		return r.eraseSessions(ctx, namespaces)
	case orgv1.AgentPlatformErasingSnapshots:
		if err := r.scaleWorkers(ctx, org, status, namespaces); err != nil {
			return nil, err
		}
		return r.eraseSnapshots(ctx, org, status)
	case orgv1.AgentPlatformErasingNamespace:
		return r.eraseNamespace(ctx, org)
	case orgv1.AgentPlatformErasingOutsideObjects:
		return r.eraseOutsideObjects(ctx, org, namespaces)
	}
	return nil, fmt.Errorf("unknown cleanup step %q", step)
}

// erasedNamespace is the name of org's namespace of s: agents-<name> or
// public-agents-<name> while that namespace carries the organization's UID,
// else the one its status records (s.recorded; empty when none was ever
// created). kagent and Substrate key the organization's sessions and actors by
// that name, also once it is gone. A namespace of that name without the
// organization's UID is never erased. When the status records that name, it
// fails the step: the name is fixed, so the steps would delete another writer's
// workloads and sessions there. A person deletes it, or restores the label; the
// step is retried. When the status records none, the name was taken before the
// organization had a namespace, and there is nothing of the organization there.
func (r *OrganizationReconciler) erasedNamespace(ctx context.Context, org *orgv1.Organization, s space) (string, error) {
	name, err := s.name(org)
	if err != nil {
		return s.recorded(org), nil //nolint:nilerr // such an organization never had that namespace
	}
	ns := &corev1.Namespace{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, ns); apierrors.IsNotFound(err) {
		return s.recorded(org), nil
	} else if err != nil {
		return "", fmt.Errorf("get the namespace %s: %w", name, err)
	}
	if ns.Labels[v1alpha1.OrganizationUIDLabel] != string(org.UID) {
		if s.recorded(org) == "" {
			// The organization never had it: the name was taken before.
			return "", nil
		}
		return "", fmt.Errorf("the namespace %s does not carry %s=%s: it is not this organization's, so the erasure does not touch it; delete it, or restore the label if it is the organization's",
			name, v1alpha1.OrganizationUIDLabel, org.UID)
	}
	return name, nil
}

// ownNamespace is org's namespace of s when it carries the organization's
// UID, or nil: absent, another writer's, or a name that is not a valid
// namespace name.
func (r *OrganizationReconciler) ownNamespace(ctx context.Context, org *orgv1.Organization, s space) (*corev1.Namespace, error) {
	name, err := s.name(org)
	if err != nil {
		return nil, nil //nolint:nilerr // such an organization never had that namespace
	}
	ns := &corev1.Namespace{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, ns); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("get the namespace %s: %w", name, err)
	}
	if ns.Labels[v1alpha1.OrganizationUIDLabel] != string(org.UID) {
		return nil, nil
	}
	return ns, nil
}

// scaleWorkers keeps the WorkerPool copy of each of the organization's
// namespaces at the worker replica rule's count for a deleted organization:
// its replicas until its sessions are gone, so kagent can suspend its actors,
// and 0 after.
func (r *OrganizationReconciler) scaleWorkers(ctx context.Context, org *orgv1.Organization, status *orgState, namespaces []string) error {
	errs := make([]error, 0, len(namespaces))
	for _, ns := range namespaces {
		errs = append(errs, r.scalePool(ctx, org, status, ns))
	}
	return errors.Join(errs...)
}

// scalePool keeps the WorkerPool copy in ns at the worker replica rule's
// count for the deleted organization.
func (r *OrganizationReconciler) scalePool(ctx context.Context, org *orgv1.Organization, status *orgState, ns string) error {
	c := r.Config.Curated
	if !c.Enabled() || ns == "" {
		return nil
	}
	pool := object(c.pool())
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: c.WorkerPool}, pool)
	if apierrors.IsNotFound(err) || (err == nil && (pool.GetLabels()[ObjectLabel] != ScopeCurated || pool.GetDeletionTimestamp() != nil)) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get WorkerPool %s/%s: %w", ns, c.WorkerPool, err)
	}
	erasing := org.DeepCopy()
	status.applyTo(erasing)
	// A deleted organization's rule reads its erasure step only.
	want := workerReplicas(erasing, usage{})
	if have, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas"); have == want {
		return nil
	}
	if err := unstructured.SetNestedField(pool.Object, want, "spec", "replicas"); err != nil {
		return err
	}
	if err := r.Client.Update(ctx, pool, client.FieldOwner(fieldManager)); err != nil {
		return fmt.Errorf("scale WorkerPool %s/%s to %d: %w", ns, c.WorkerPool, want, err)
	}
	return nil
}

// eraseWorkloads deletes the organization's Flux Kustomizations and waits
// until they are gone, then deletes the HelmReleases left in its namespaces
// (all of them where there is no Kustomization) and their Agents, and waits
// until they are gone. Empty names in namespaces are skipped.
func (r *OrganizationReconciler) eraseWorkloads(ctx context.Context, org *orgv1.Organization, namespaces []string) (*waiting, error) {
	e, f := r.Config.Erasure, r.Config.Flux
	// The organization's Flux objects are searched in the Flux namespace
	// only: the UID label elsewhere names nothing the operator created.
	if f.Namespace != "" {
		left, err := r.deleteAll(ctx, f.Kustomization, f.Namespace, fluxLabels(org))
		if err != nil || len(left) > 0 {
			return r.waitFor(left), err
		}
		// Before the namespace step, for both kinds: a Flux object the label
		// no longer finds holds the namespace, whose RoleBinding it needs.
		if f.commitMode() {
			left = nil
			for _, ns := range namespaces {
				terminating, err := r.unlabelled(ctx, object(f.Kustomization), org, ns)
				if err != nil {
					return nil, err
				}
				left = append(left, terminating...)
			}
			if len(left) > 0 {
				return r.waitFor(left), nil
			}
			for _, ns := range namespaces {
				if _, err := r.unlabelled(ctx, &corev1.ServiceAccount{}, org, ns); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, gvk := range []schema.GroupVersionKind{e.HelmRelease, e.Agent} {
		var left []string
		for _, ns := range namespaces {
			if ns == "" {
				// deleteAll would delete in every namespace.
				continue
			}
			gone, err := r.deleteAll(ctx, gvk, ns, nil)
			if err != nil {
				return nil, err
			}
			left = append(left, gone...)
		}
		if len(left) > 0 {
			return r.waitFor(left), nil
		}
	}
	return nil, nil
}

// eraseSessions deletes every session of the Agents of the organization's
// namespaces through kagent, a busy one at a later look, until none is left,
// then waits until kagent lists no Substrate actor of either: once none is
// left, no snapshot upload starts.
// Empty names in namespaces are skipped.
func (r *OrganizationReconciler) eraseSessions(ctx context.Context, namespaces []string) (*waiting, error) {
	e := r.Config.Erasure
	if e.Sessions != nil {
		var left []string
		for _, ns := range namespaces {
			if ns == "" {
				continue
			}
			ids, err := e.Sessions.List(ctx, ns)
			if err != nil {
				return nil, err
			}
			var errs []error
			busy := 0
			for _, id := range ids {
				err := e.Sessions.Delete(ctx, id)
				if kagent.IsBusy(err) {
					busy++
					continue
				}
				errs = append(errs, err)
			}
			if err := errors.Join(errs...); err != nil {
				return nil, err
			}
			if n := len(ids) - busy; n > 0 {
				left = append(left, fmt.Sprintf("%d sessions of %s deleted", n, ns))
			}
			if busy > 0 {
				left = append(left, fmt.Sprintf("%d sessions of %s busy (a running turn or a lifecycle operation)", busy, ns))
			}
		}
		if len(left) > 0 {
			// kagent deletes a session asynchronously, and a busy one only
			// later: list again.
			return &waiting{message: strings.Join(left, ", ") + "; waiting until none is left", after: e.Poll}, nil
		}
	}
	if e.Actors != nil {
		var left []string
		for _, ns := range namespaces {
			if ns == "" {
				continue
			}
			n, err := e.Actors.Count(ctx, ns)
			if err != nil {
				return nil, err
			}
			if n > 0 {
				left = append(left, fmt.Sprintf("%d Substrate actors left in %s", n, ns))
			}
		}
		if len(left) > 0 {
			return &waiting{message: strings.Join(left, ", "), after: e.Poll}, nil
		}
	}
	return nil, nil
}

// eraseSnapshots deletes the organization's snapshot prefix, records when
// (AgentPlatformSnapshotsErased turns True: its lastTransitionTime is that
// time), and deletes it once more after the snapshot delay.
func (r *OrganizationReconciler) eraseSnapshots(ctx context.Context, org *orgv1.Organization, status *orgState) (*waiting, error) {
	e := r.Config.Erasure
	// The prefix the status recorded last.
	prefix := platformStatus(org).SnapshotPrefix
	if prefix == "" {
		prefix = r.snapshotPrefix(org)
	}
	if e.Snapshots == nil || prefix == "" {
		return nil, nil
	}
	if !meta.IsStatusConditionTrue(status.Conditions, orgv1.AgentPlatformSnapshotsErased) {
		if err := e.Snapshots.DeletePrefix(ctx, prefix); err != nil {
			return nil, err
		}
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: orgv1.AgentPlatformSnapshotsErased, Status: metav1.ConditionTrue, Reason: reasonPrefixDeleted,
			Message:            fmt.Sprintf("%s emptied; emptied once more %s after", prefix, e.SnapshotDelay),
			ObservedGeneration: org.Generation,
			// A condition's time is kept to the second: rounded up, the
			// second deletion never comes before the delay has passed.
			LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second).Add(time.Second)),
		})
	}
	again := meta.FindStatusCondition(status.Conditions, orgv1.AgentPlatformSnapshotsErased).LastTransitionTime.Add(e.SnapshotDelay)
	if left := time.Until(again); left > 0 {
		return &waiting{
			message: fmt.Sprintf("%s emptied; emptying it again at %s", prefix, again.UTC().Format(time.RFC3339)),
			after:   left,
		}, nil
	}
	return nil, e.Snapshots.DeletePrefix(ctx, prefix)
}

// eraseNamespace deletes the organization's namespaces and waits until they
// are gone.
func (r *OrganizationReconciler) eraseNamespace(ctx context.Context, org *orgv1.Organization) (*waiting, error) {
	var left []string
	for _, s := range spaces {
		ns, err := r.ownNamespace(ctx, org, s)
		if err != nil {
			return nil, err
		}
		if ns == nil {
			continue
		}
		if ns.DeletionTimestamp == nil {
			if err := r.Client.Delete(ctx, ns); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("delete Namespace %s: %w", ns.Name, err)
			}
			logf.FromContext(ctx).Info(s.String()+" deleted", "namespace", ns.Name)
		}
		left = append(left, "Namespace "+ns.Name)
	}
	return r.waitFor(left), nil
}

// eraseOutsideObjects deletes the organization's Flux ServiceAccounts beside
// the installation's Flux source and waits until they are gone, also when one
// named after a name in namespaces is terminating without the organization's
// UID label.
func (r *OrganizationReconciler) eraseOutsideObjects(ctx context.Context, org *orgv1.Organization, namespaces []string) (*waiting, error) {
	ns := r.Config.Flux.Namespace
	if ns == "" {
		return nil, nil
	}
	list := &corev1.ServiceAccountList{}
	if err := r.APIReader.List(ctx, list, client.InNamespace(ns), fluxLabels(org)); err != nil {
		return nil, fmt.Errorf("list the organization's Flux ServiceAccounts: %w", err)
	}
	var left []string
	for i := range list.Items {
		sa := &list.Items[i]
		left = append(left, "ServiceAccount "+sa.Namespace+"/"+sa.Name)
		if sa.DeletionTimestamp != nil {
			continue
		}
		if err := r.Client.Delete(ctx, sa); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("delete ServiceAccount %s/%s: %w", sa.Namespace, sa.Name, err)
		}
		logf.FromContext(ctx).Info("organization object deleted", "namespace", sa.Namespace, "kind", "ServiceAccount", "name", sa.Name)
	}
	if r.Config.Flux.commitMode() {
		for _, name := range namespaces {
			if slices.ContainsFunc(list.Items, func(sa corev1.ServiceAccount) bool { return sa.Name == name }) {
				continue
			}
			terminating, err := r.unlabelled(ctx, &corev1.ServiceAccount{}, org, name)
			if err != nil {
				return nil, err
			}
			left = append(left, terminating...)
		}
	}
	return r.waitFor(left), nil
}

// unlabelled looks in the Flux namespace for an object of obj's kind named
// after the organization namespace name (the name the operator gave the
// organization's Flux objects; the one the erasure resolves, also with an
// empty status) that the organization's UID label does not find. A
// terminating one is returned, so the step waits until it is gone: a
// finalizer (Flux's on a Kustomization) may still hold it. One that is not
// terminating fails the step: the operator's own object that someone
// stripped, which the erasure would not find by the label and the
// agent-platform admission policy lets it not delete, or a squatter. Either
// way a person decides; the step is retried.
func (r *OrganizationReconciler) unlabelled(ctx context.Context, obj client.Object, org *orgv1.Organization, name string) ([]string, error) {
	if name == "" {
		return nil, nil
	}
	ns := r.Config.Flux.Namespace
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj)
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get %s/%s: %w", ns, name, err)
	}
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	if kind == "" {
		kind = "ServiceAccount"
	}
	if obj.GetDeletionTimestamp() != nil {
		return []string{kind + " " + ns + "/" + name}, nil
	}
	if obj.GetLabels()[v1alpha1.OrganizationUIDLabel] == string(org.UID) {
		return nil, nil
	}
	return nil, fmt.Errorf("the %s %s/%s, named after the organization namespace, does not carry %s=%s: restore it with %s=%s, so the erasure finds and deletes it at once, or delete it",
		kind, ns, name, v1alpha1.OrganizationUIDLabel, org.UID, ObjectLabel, ScopeFlux)
}

// deleteAll deletes every object of gvk in ns (every namespace when ns is
// empty) that matches selector, and returns those still there. A kind the API
// server does not serve has none.
func (r *OrganizationReconciler) deleteAll(ctx context.Context, gvk schema.GroupVersionKind, ns string, selector client.MatchingLabels) ([]string, error) {
	if gvk.Empty() {
		return nil, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	opts := []client.ListOption{client.InNamespace(ns)}
	if selector != nil {
		opts = append(opts, selector)
	}
	if err := r.Client.List(ctx, list, opts...); meta.IsNoMatchError(err) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("list %ss: %w", gvk.Kind, err)
	}
	var left []string
	for i := range list.Items {
		o := &list.Items[i]
		left = append(left, gvk.Kind+" "+o.GetNamespace()+"/"+o.GetName())
		if o.GetDeletionTimestamp() != nil {
			continue
		}
		if err := r.Client.Delete(ctx, o, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("delete %s %s/%s: %w", gvk.Kind, o.GetNamespace(), o.GetName(), err)
		}
		logf.FromContext(ctx).Info("organization object deleted", "namespace", o.GetNamespace(), "kind", gvk.Kind, "name", o.GetName())
	}
	return left, nil
}

// waitFor waits for the objects named in left to be gone; none left waits for
// nothing.
func (r *OrganizationReconciler) waitFor(left []string) *waiting {
	if len(left) == 0 {
		return nil
	}
	return &waiting{message: "waiting until these are gone: " + strings.Join(left, ", "), after: r.Config.Erasure.Poll}
}

// fluxLabels select, in the Flux namespace, the organization's Flux
// Kustomization and Flux ServiceAccount: those labelled with its UID.
func fluxLabels(org *orgv1.Organization) client.MatchingLabels {
	return client.MatchingLabels{v1alpha1.OrganizationUIDLabel: string(org.UID)}
}
