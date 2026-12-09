package controller

import (
	"context"
	"fmt"
	"maps"
	"path"
	"reflect"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// ChartSource is the agent chart's OCIRepository, as agent-manager composes
// it (agents.BuildOCIRepository): an organization's HelmReleases reference it
// by the chart's name, the last segment of URL.
type ChartSource struct {
	URL          string
	Semver       string
	SemverFilter string
	Interval     string
	APIVersion   string
	// MigrationReport is agent-manager migrate's report ConfigMap in an
	// organization namespace (DefaultMigrationReport when empty): an
	// existing source moves across a major only while it carries
	// MigrationReadyAnnotation with the new major. MigrationPoll is how often
	// a held organization looks again (DefaultMigrationPoll when zero).
	MigrationReport string
	MigrationPoll   time.Duration
}

// The OCIRepository fields ChartSource derives.
const (
	fieldURL      = "url"
	fieldInterval = "interval"
	fieldRef      = "ref"
	fieldSemver   = "semver"
)

// Name is the OCIRepository's name: the chart's.
func (c ChartSource) Name() string { return path.Base(c.URL) }

func (c ChartSource) object(ns string) *unstructured.Unstructured {
	ref := map[string]any{fieldSemver: c.Semver}
	if c.SemverFilter != "" {
		ref["semverFilter"] = c.SemverFilter
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": c.APIVersion,
		fieldKind:    "OCIRepository",
		"metadata":   map[string]any{fieldName: c.Name(), fieldNamespace: ns},
		"spec": map[string]any{
			fieldInterval: c.Interval,
			fieldURL:      c.URL,
			fieldRef:      ref,
		},
	}}
}

// ---- unstructured objects -------------------------------------------------

// object is an empty object of gvk.
func object(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u
}

// ownLabels are the labels of what the reconciler writes.
func ownLabels(scope string) map[string]string {
	return map[string]string{ObjectLabel: scope, managedByLabel: managedByValue}
}

// stamp marks obj as the reconciler's own, of scope, in ns.
func stamp(obj *unstructured.Unstructured, ns, scope, from string) map[string]string {
	l := obj.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	for k, v := range ownLabels(scope) {
		l[k] = v
	}
	obj.SetLabels(l)
	if from != "" {
		obj.SetAnnotations(map[string]string{CopiedFromAnnotation: from})
	}
	obj.SetNamespace(ns)
	return l
}

// create writes obj. An object of that name that exists already is left as
// it is: it is another writer's, or the reconciler's own that the read did
// not see yet, whose event reconciles the organization again.
func (r *OrganizationReconciler) create(ctx context.Context, obj client.Object, kind string) error {
	err := r.Client.Create(ctx, obj, client.FieldOwner(fieldManager))
	switch {
	case apierrors.IsAlreadyExists(err):
		logf.FromContext(ctx).V(1).Info("leaving an object the reconciler did not write", "namespace", obj.GetNamespace(), "kind", kind, "name", obj.GetName())
		return nil
	case err != nil:
		return fmt.Errorf("create %s %s/%s: %w", kind, obj.GetNamespace(), obj.GetName(), err)
	}
	logf.FromContext(ctx).Info("organization object created", "namespace", obj.GetNamespace(), "kind", kind, "name", obj.GetName())
	return nil
}

// copyObject copies a platform object of gvk into ns. A missing source makes
// the organization AgentPlatformReady=False; its creation reconciles the
// organization again.
func (r *OrganizationReconciler) copyObject(ctx context.Context, gvk schema.GroupVersionKind, name, ns string) error {
	src, err := r.platformObject(ctx, gvk, name)
	if err != nil {
		return err
	}
	return r.ensureScoped(ctx, ns, ScopeNamespace, copyOf(src, ns), objectRef(src), contains)
}

// copyOf is src's spec under the same name in ns, with no metadata of src's.
func copyOf(src *unstructured.Unstructured, ns string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": src.GetAPIVersion(),
		"kind":       src.GetKind(),
		"metadata":   map[string]any{fieldName: src.GetName(), "namespace": ns},
	}}
	if spec, ok := src.Object["spec"]; ok {
		obj.Object["spec"] = runtime.DeepCopyJSONValue(spec)
	}
	return obj
}

// ensureScoped creates obj as the reconciler's own of scope, or brings its own
// copy back to it when same(copy's spec, obj's spec) is false or its labels
// differ. An object of that name the reconciler did not write is left alone;
// for a curated copy that makes the organization AgentPlatformReady=False,
// since the name is the curated object's.
func (r *OrganizationReconciler) ensureScoped(ctx context.Context, ns, scope string, obj *unstructured.Unstructured, from string, same func(have, want any) bool) error {
	want := stamp(obj, ns, scope, from)
	kind := obj.GetKind()
	existing := object(obj.GroupVersionKind())
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(obj), existing)
	if apierrors.IsNotFound(err) {
		if scope != ScopeCurated {
			return r.create(ctx, obj, kind)
		}
		// Other copies refer to a curated copy by name: an object of that
		// name created since the read is never taken for it.
		err = r.Client.Create(ctx, obj, client.FieldOwner(fieldManager))
		switch {
		case err == nil:
			logf.FromContext(ctx).Info("organization object created", "namespace", ns, "kind", kind, "name", obj.GetName())
			return nil
		case !apierrors.IsAlreadyExists(err):
			return fmt.Errorf("create %s %s/%s: %w", kind, ns, obj.GetName(), err)
		}
		err = r.APIReader.Get(ctx, client.ObjectKeyFromObject(obj), existing)
		if err == nil && existing.GetLabels()[ObjectLabel] == scope {
			return fmt.Errorf("create %s %s/%s: another reconcile created it; it is checked again on the next", kind, ns, obj.GetName())
		}
	}
	if err != nil {
		return fmt.Errorf("get %s %s/%s: %w", kind, ns, obj.GetName(), err)
	}
	if existing.GetLabels()[ObjectLabel] != scope {
		if scope == ScopeCurated {
			return &notReadyError{reason: reasonNameTaken, message: fmt.Sprintf("the %s %s/%s is not the operator's copy of %s, so the operator cannot write it", kind, ns, obj.GetName(), from)}
		}
		logf.FromContext(ctx).V(1).Info("leaving an object the reconciler did not write", "namespace", ns, "kind", kind, "name", obj.GetName())
		return nil
	}
	if scope == ScopeCurated && existing.GetDeletionTimestamp() != nil {
		// A copy that is going is no copy to refer to: what refers to it
		// waits until it is gone and copied again.
		return fmt.Errorf("the %s %s/%s is being deleted; it is copied again once it is gone", kind, ns, obj.GetName())
	}
	merged := copiedLabels(existing.GetLabels(), want, scope == ScopeCurated)
	if same(existing.Object["spec"], obj.Object["spec"]) && maps.Equal(merged, existing.GetLabels()) {
		return nil
	}
	existing.Object["spec"] = obj.Object["spec"]
	existing.SetLabels(merged)
	if err := r.Client.Update(ctx, existing, client.FieldOwner(fieldManager)); err != nil {
		return fmt.Errorf("update %s %s/%s: %w", kind, ns, obj.GetName(), err)
	}
	logf.FromContext(ctx).Info("organization object updated", "namespace", ns, "kind", kind, "name", obj.GetName())
	return nil
}

// ensureChartSource keeps the agent chart's OCIRepository in ns at
// Config.Chart. It creates it, and on every reconcile brings the fields the
// operator derives (spec.url, spec.interval and the whole spec.ref) back to
// the configured ones, so a platform release that moves the chart (another
// registry, range or filter) reaches every organization, not only new ones.
// Every other spec field, label and annotation stays as it is, and a source
// at the configured spec is not written. An object of that name the operator
// did not write is left alone. No organization pins its own chart: the
// AgentPlatformOrganization has no such field, and only the operator writes
// the source.
//
// A move of spec.ref to a higher major waits, per organization, for
// agent-manager's migrate (migrationReady): until its report in the
// namespace marks every release there as on the new major's values, the
// source keeps its ref (url and interval still follow), the organization is
// not Ready (reason ChartSourceHeld) and looks again after MigrationPoll. A
// release still on the old major's values would otherwise fail every upgrade
// on the new chart (agent chart 3.0 refuses muster.requireApproval) and stay
// on its old revision until edited by hand. A missing source whose
// namespace has releases deployed from a lower major is not created until
// the same mark. A configured range of no or several majors creates and
// moves nothing (reason ChartRangeInvalid).
func (r *OrganizationReconciler) ensureChartSource(ctx context.Context, ns string) error {
	return r.syncChartSource(ctx, ns, chartSourceKeep)
}

// adoptChartSource is ensureChartSource that also adopts, in place, a chart
// source of that name the operator did not write while it is agent-manager's
// (labelled app.kubernetes.io/managed-by: agent-manager, or by an older
// release with no such label) and no other writer's (adoptable): the
// operator's labels are set and the derived fields brought to the
// configuration. The object stays the same, so the HelmReleases whose
// chartRef names it keep resolving. One another writer keeps is left as it
// is: a cause of not Ready (NameTaken). For the platform namespace, where
// agent-manager created the chart source with the first agent before the
// operator kept it.
//
// Across a chart major it differs from ensureChartSource: agent-manager's
// migrate treats the platform namespace as a managed namespace, moves its
// source across the major itself and writes no ready mark there. So
// spec.ref is moved within the configured major only, never up or down
// across one, and nothing waits for migrate's mark; a source on another
// major keeps its ref (labels, url and interval still follow) and is
// reported (reason ChartSourceHeld) until migrate or the configuration
// brings the two to one major. A missing source is not created while
// releases there deployed from a lower major render from it.
func (r *OrganizationReconciler) adoptChartSource(ctx context.Context, ns string) error {
	return r.syncChartSource(ctx, ns, chartSourceAdopt)
}

// chartSourceMode is how syncChartSource keeps a namespace's chart source.
type chartSourceMode int

const (
	// chartSourceKeep keeps only a source the operator wrote, and moves
	// it across a major once migrate's mark allows (ensureChartSource): an
	// organization namespace and the platform public namespace.
	chartSourceKeep chartSourceMode = iota
	// chartSourceAdopt also adopts agent-manager's source and leaves a move
	// across a major to migrate (adoptChartSource): the platform namespace.
	chartSourceAdopt
)

// agentManager is agent-manager's app.kubernetes.io/managed-by value.
const agentManager = "agent-manager"

// fluxOwnerLabels mark an object a Flux Kustomization or HelmRelease applies.
var fluxOwnerLabels = []string{"kustomize.toolkit.fluxcd.io/name", "helm.toolkit.fluxcd.io/name"}

// adoptable is why the chart source obj cannot be adopted (adoptChartSource),
// empty when it can: it carries the operator's ObjectLabel of another scope,
// another manager's managed-by, or a Flux owner's label (Flux would write it
// back and prune it with its file).
func adoptable(obj client.Object) string {
	labels := obj.GetLabels()
	if scope, ok := labels[ObjectLabel]; ok {
		return fmt.Sprintf("it carries %s=%s", ObjectLabel, scope)
	}
	if by := labels[managedByLabel]; by != "" && by != agentManager {
		return fmt.Sprintf("it carries %s=%s", managedByLabel, by)
	}
	for _, l := range fluxOwnerLabels {
		if owner, ok := labels[l]; ok {
			return fmt.Sprintf("Flux applies it (%s=%s): change it where Flux applies it from", l, owner)
		}
	}
	return ""
}

// syncChartSource is ensureChartSource or adoptChartSource, by mode.
func (r *OrganizationReconciler) syncChartSource(ctx context.Context, ns string, mode chartSourceMode) error {
	want := r.Config.Chart.object(ns)
	wantLabels := stamp(want, ns, ScopeNamespace, "")
	kind := want.GetKind()
	poll := r.Config.Chart.MigrationPoll
	if poll <= 0 {
		poll = DefaultMigrationPoll
	}
	target, invalid := r.Config.Chart.targetMajor(ns)
	existing := object(want.GroupVersionKind())
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(want), existing)
	switch {
	case apierrors.IsNotFound(err):
		if invalid != nil {
			return invalid
		}
		if mode == chartSourceAdopt {
			// The platform namespace: migrate moves its source across a
			// major and marks no report there, so nothing waits for a mark.
			// Releases deployed from any other major, lower or higher, hold
			// the create: never across a major, either way.
			rels, using, served, err := r.waitingReleases(ctx, ns, want.GetName(), target, true, true)
			if err != nil {
				return err
			}
			if served && len(using) > 0 {
				return chartMajorLeftToMigrate(ns, want.GetName(), nil, target, using, deployedMajors(rels, using), poll)
			}
			return r.create(ctx, want, kind)
		}
		// A recreated source: releases deployed from a lower major still
		// wait for migrate's mark, as a move of the source would.
		ready, why, err := r.migrationReady(ctx, ns, want.GetName(), target, true)
		if err != nil {
			return err
		}
		if !ready {
			return chartSourceHeld(ns, want.GetName(), target, why, poll)
		}
		return r.create(ctx, want, kind)
	case err != nil:
		return fmt.Errorf("get %s %s/%s: %w", kind, ns, want.GetName(), err)
	}
	adopting := false
	if existing.GetLabels()[ObjectLabel] != ScopeNamespace {
		if mode != chartSourceAdopt {
			logf.FromContext(ctx).V(1).Info("leaving an object the reconciler did not write", "namespace", ns, "kind", kind, "name", want.GetName())
			return nil
		}
		if why := adoptable(existing); why != "" {
			return &notReadyError{reason: reasonNameTaken, message: fmt.Sprintf("the %s %s/%s is not the operator's to adopt, so the operator leaves it as it is: %s", kind, ns, want.GetName(), why)}
		}
		adopting = true
	}
	spec, _ := existing.Object["spec"].(map[string]any)
	if spec == nil {
		spec = map[string]any{}
	}
	wantSpec, _ := want.Object["spec"].(map[string]any)
	var held error
	if invalid != nil {
		// An invalid range is reported also when the source already carries
		// it: Flux would move it to a major migrate never marked (D-GO-37).
		held = invalid
	}
	if !reflect.DeepEqual(spec[fieldRef], wantSpec[fieldRef]) {
		have, _ := spec[fieldRef].(map[string]any)
		switch {
		case invalid != nil:
		case mode == chartSourceAdopt:
			// The platform namespace: never across a major, either way.
			if !onMajor(have, target) {
				if have == nil {
					have = map[string]any{}
				}
				held = chartMajorLeftToMigrate(ns, want.GetName(), have, target, nil, nil, poll)
			}
		case crossesMajor(have, target):
			ready, why, err := r.migrationReady(ctx, ns, want.GetName(), target, false)
			if err != nil {
				return err
			}
			if !ready {
				held = chartSourceHeld(ns, want.GetName(), target, why, poll)
			}
		}
		if held != nil {
			wantSpec = maps.Clone(wantSpec)
			wantSpec[fieldRef] = spec[fieldRef]
		}
	}
	labels := copiedLabels(existing.GetLabels(), wantLabels, false)
	same := maps.Equal(labels, existing.GetLabels())
	for k, v := range wantSpec {
		same = same && reflect.DeepEqual(spec[k], v)
	}
	if same {
		return held
	}
	from := map[string]any{fieldURL: spec[fieldURL], fieldRef: spec[fieldRef], fieldInterval: spec[fieldInterval]}
	maps.Copy(spec, wantSpec)
	existing.Object["spec"] = spec
	existing.SetLabels(labels)
	before := existing.GetResourceVersion()
	if err := r.Client.Update(ctx, existing, client.FieldOwner(fieldManager)); err != nil {
		return fmt.Errorf("update %s %s/%s: %w", kind, ns, want.GetName(), err)
	}
	if existing.GetResourceVersion() == before {
		// The API server stored nothing: a field its CRD prunes or a value
		// it normalises differs from what the operator derives. Not a change.
		logf.FromContext(ctx).V(1).Info("organization chart source written, nothing stored", "namespace", ns, "kind", kind, "name", want.GetName())
		return held
	}
	logf.FromContext(ctx).Info("organization chart source updated", "namespace", ns, "kind", kind, "name", want.GetName(),
		"from", from, "to", wantSpec, "adopted", adopting)
	return held
}

// contains reports whether every field of want is in have with the same
// value: the API server adds defaults to what was written, which is no drift.
func contains(have, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		h, ok := have.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range w {
			if !contains(h[k], v) {
				return false
			}
		}
		return true
	case []any:
		h, ok := have.([]any)
		if !ok || len(h) != len(w) {
			return false
		}
		for i := range w {
			if !contains(h[i], w[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(have, want)
	}
}

func subset(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// copiedLabels are the labels an object holding have gets: want on top of
// have. With takesSourceKagentLabels, as for a curated copy, the labels the
// copy takes from its source (kagentLabelPrefix) are want's only, so a label
// the source lost goes; labels other writers add stay.
func copiedLabels(have, want map[string]string, takesSourceKagentLabels bool) map[string]string {
	merged := make(map[string]string, len(have)+len(want))
	for k, v := range have {
		if takesSourceKagentLabels && strings.HasPrefix(k, kagentLabelPrefix) {
			continue
		}
		merged[k] = v
	}
	maps.Copy(merged, want)
	return merged
}

// ---- typed objects ----------------------------------------------------------

// ensureServiceAccount creates the ServiceAccount, the reconciler's own of
// scope; one that exists is kept as it is (a ServiceAccount has nothing to
// drift). A curated one is the workers' identity, so one of that name that is
// not curated, another writer's or the reconciler's own of another scope, makes
// the organization AgentPlatformReady=False. The cache holds only
// ServiceAccounts labelled ObjectLabel, so a name it misses that create finds
// taken is read from the API server.
func (r *OrganizationReconciler) ensureServiceAccount(ctx context.Context, ns, name, scope string) error {
	key := client.ObjectKey{Namespace: ns, Name: name}
	existing := &corev1.ServiceAccount{}
	err := r.Client.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: ownLabels(scope)}}
		if scope != ScopeCurated {
			return r.create(ctx, sa, "ServiceAccount")
		}
		err = r.Client.Create(ctx, sa, client.FieldOwner(fieldManager))
		if err == nil {
			logf.FromContext(ctx).Info("organization object created", "namespace", ns, "kind", "ServiceAccount", "name", name)
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create ServiceAccount %s/%s: %w", ns, name, err)
		}
		err = r.APIReader.Get(ctx, key, existing)
	}
	switch {
	case err != nil:
		return fmt.Errorf("get ServiceAccount %s/%s: %w", ns, name, err)
	case scope == ScopeCurated && existing.Labels[ObjectLabel] != scope:
		return &notReadyError{reason: reasonNameTaken, message: fmt.Sprintf("the ServiceAccount %s/%s is not the operator's curated one, so the curated WorkerPool's workers cannot run as it", ns, name)}
	}
	return nil
}

// ensureHelmRoleBinding binds the Helm ClusterRole to the Helm
// ServiceAccount in ns.
func (r *OrganizationReconciler) ensureHelmRoleBinding(ctx context.Context, ns string) error {
	name := r.Config.HelmServiceAccount
	return r.ensureRoleBinding(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: ownLabels(ScopeNamespace)},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: r.Config.HelmClusterRole},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: ns}},
	})
}

// ensureRoleBinding creates want, or brings the reconciler's own binding of
// the same scope back to it: its subjects and the copied-from annotation;
// annotations of other writers are kept. A RoleBinding's roleRef cannot change, so the
// reconciler's own binding to another role is replaced.
func (r *OrganizationReconciler) ensureRoleBinding(ctx context.Context, want *rbacv1.RoleBinding) error {
	ns, name := want.Namespace, want.Name
	existing := &rbacv1.RoleBinding{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, existing)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("get RoleBinding %s/%s: %w", ns, name, err)
	case existing.Labels[ObjectLabel] != want.Labels[ObjectLabel]:
		// Another object holds the name: it is left as it is, and the
		// organization is AgentPlatformReady=False until the name is free.
		return &notReadyError{reason: reasonNameTaken, message: fmt.Sprintf("the RoleBinding %s/%s is not the operator's %s binding, so the operator cannot write it", ns, name, want.Labels[ObjectLabel])}
	case existing.RoleRef == want.RoleRef && reflect.DeepEqual(existing.Subjects, want.Subjects) && existing.Annotations[CopiedFromAnnotation] == want.Annotations[CopiedFromAnnotation]:
		return nil
	case existing.RoleRef == want.RoleRef:
		existing.Subjects = want.Subjects
		// Only the reconciler's own annotation: another writer's stay.
		if from := want.Annotations[CopiedFromAnnotation]; from != "" {
			if existing.Annotations == nil {
				existing.Annotations = map[string]string{}
			}
			existing.Annotations[CopiedFromAnnotation] = from
		} else {
			delete(existing.Annotations, CopiedFromAnnotation)
		}
		if err := r.Client.Update(ctx, existing, client.FieldOwner(fieldManager)); err != nil {
			return fmt.Errorf("update RoleBinding %s/%s: %w", ns, name, err)
		}
		logf.FromContext(ctx).Info("organization object updated", "namespace", ns, "kind", "RoleBinding", "name", name)
		return nil
	default:
		if err := r.Client.Delete(ctx, existing); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("replace RoleBinding %s/%s: %w", ns, name, err)
		}
	}
	return r.create(ctx, want, "RoleBinding")
}
