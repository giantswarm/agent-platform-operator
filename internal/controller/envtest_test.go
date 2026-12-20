package controller_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	orgv1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/agent-platform-operator/internal/controller"
)

const (
	chartDir = "../../helm/agent-platform-operator"
	// crdsDir holds the kagent, Substrate and Flux CRDs at the versions a
	// management cluster serves (`make envtest-crds`).
	crdsDir          = "testdata/crds"
	releaseNamespace = "agent-platform"
	// operatorName is the chart's and the operator's name: the
	// managedByLabel value of what the operator writes.
	operatorName   = "agent-platform-operator"
	managedByLabel = "app.kubernetes.io/managed-by"
	platformNS     = "kagent"
	workerPolicy   = "substrate-workers-ingress"
	helmSA         = "kagent-flux"
	// agentChart names the agent chart's OCIRepository: the last element of
	// the chart's URL.
	agentChart      = "agent"
	helmClusterRole = "agent-platform-tenant-flux"
	snapshotBucket  = "agent-snapshots"
	appLabel        = "app"
	workerApp       = "substrate-worker"

	// The curated objects of the platform namespace.
	curatedPool      = "kagent-default"
	poolSA           = "substrate-worker"
	curatedHarness   = "kagent"
	curatedAgent     = "agent-manager-assistant"
	platformAgent    = "platform-sre"
	curatedTemplate  = "triage"
	musterServer     = "muster"
	platformModel    = "default-model-config"
	platformLocation = "s3://platform-snapshots/kagent"
	workerImage      = "gsoci.azurecr.io/giantswarm/substrate-worker:1.0.0"
	harnessImage     = "gsoci.azurecr.io/giantswarm/kagent/golang-adk@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// harnessImageNext is the image a curated Harness moves to.
	harnessImageNext = "gsoci.azurecr.io/giantswarm/kagent/golang-adk@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// discoveryLabel is the label kagent reads to skip a RemoteMCPServer's
	// tool discovery.
	discoveryLabel = "kagent.dev/discovery"
	// promptField is an agent template's system prompt field.
	promptField = "systemPrompt"
	// agentPrompt is the curated Agent's system prompt.
	agentPrompt = "Help with agents."

	// snapshotDelay is the erasure's delay between the two deletions of a
	// snapshot prefix.
	snapshotDelay = 2 * time.Second

	// Commit mode: the installation's Flux source, SOPS key and
	// Kustomization in fluxNS, and the ClusterRole an organization's Flux
	// ServiceAccount is bound to.
	fluxSource          = "management-clusters-fleet"
	fluxSourceKind      = "GitRepository"
	fluxInterval        = "10m"
	sopsSecret          = "sops-keys"
	installationKS      = "flux"
	organizationFluxCR  = "agent-platform:organization-flux"
	organizationPathFmt = "./agent-platform/organizations/{name}"

	// An AdditionalRoleBinding: a credential provider's Secret reader
	// ClusterRole and its ServiceAccount in Substrate's namespace.
	bindingClusterRole = "k8s-credential-provider-secret-reader"
	bindingNS          = "ate-system"
	bindingSA          = "k8s-credential-provider"
	// bindingSecondSA shares bindingClusterRole with bindingSA.
	bindingSecondSA = "google-access-token-credential-provider"
)

var (
	ociGVK = schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "OCIRepository"}
	npGVK  = schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"}
	// The versions the agent-platform chart ships: the kagent line's
	// api.kagent.dev/v1alpha3 and Substrate's ate.dev/v1.
	kagentGV    = schema.GroupVersion{Group: "api.kagent.dev", Version: "v1alpha3"}
	substrateGV = schema.GroupVersion{Group: "ate.dev", Version: "v1"}
	agentGVK    = kagentGV.WithKind("Agent")
	templateGVK = kagentGV.WithKind("AgentTemplate")
	harnessGVK  = kagentGV.WithKind("Harness")
	modelGVK    = kagentGV.WithKind("ModelConfig")
	serverGVK   = kagentGV.WithKind("RemoteMCPServer")
	egressGVK   = kagentGV.WithKind("EgressPolicy")
	poolGVK     = substrateGV.WithKind("WorkerPool")
	// The Flux kinds the erasure deletes.
	kustomizationGVK = schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}
	helmReleaseGVK   = schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}
)

// cluster is a kube-apiserver holding the Organization CRD and the chart's
// RBAC, with the reconciler running as the chart's ServiceAccount.
type cluster struct {
	// admin is a client with every right.
	admin client.Client
	// rest is the API server's admin config, to impersonate others with.
	rest *rest.Config
	// config is the reconciler's Config.
	config controller.Config
	// operator is the operator's user, as the chart's RBAC binds it.
	operator string
	// log records, in order, what the erasure did through the fakes of
	// kagent's session API, Substrate's actors and the snapshot bucket, and
	// what the erasure observers saw it delete.
	log      *eventLog
	sessions *fakeSessions
	actors   *fakeActors
	bucket   *fakeBucket
}

// startEnvtest starts the API server, installs the Organization CRD of the
// organization-operator module go.mod requires and the kagent, Substrate and
// Flux CRDs of testdata/crds, applies the chart's RBAC
// (templates/rbac.yaml), creates the platform namespace with the
// worker network policy and the Flux namespace, and runs the reconciler, in
// commit mode, as the chart's ServiceAccount. Skipped without envtest binaries: run via
// `make test-envtest`, which resolves KUBEBUILDER_ASSETS with setup-envtest
// (and needs helm).
func startEnvtest(t *testing.T, options ...func(*controller.Config)) *cluster {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}
	rendered, err := exec.Command("helm", "template", operatorName, chartDir,
		"--namespace", releaseNamespace,
		"--show-only", "templates/rbac.yaml",
		"--set", "networkPolicy.flavor=kubernetes",
		"--set", "networkPolicy.names={"+workerPolicy+"}",
		"--set", "curated.enabled=true",
		"--set", "erasure.fluxNamespace="+fluxNS,
		"--set", "commitMode.sourceRef.name="+fluxSource,
		"--set", "commitMode.installationKustomization.name="+installationKS,
		"--set", "snapshots.bucket="+snapshotBucket,
		"--set", "erasure.kagent.target=grpc://kagent-controller.kagent.svc:8083",
		"--set", "erasure.substrate.target=grpcs://ate-api.substrate.svc",
		"--set", "erasure.substrate.audience=ate-api",
		// The Role for the Events regarding the platform public namespace.
		"--set", "platformPublicNamespace.name="+publicNS,
		"--set-json", `additionalRoleBindings=[{"clusterRoleName":"`+bindingClusterRole+`","subjects":[{"kind":"ServiceAccount","namespace":"`+bindingNS+`","name":"`+bindingSA+`"}]},{"clusterRoleName":"`+bindingClusterRole+`","subjects":[{"kind":"ServiceAccount","namespace":"`+bindingNS+`","name":"`+bindingSecondSA+`"}]}]`,
	).Output()
	require.NoError(t, err, "helm template: %s", stderrOf(err))

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{organizationCRDs(t), crdsDir},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err, "start envtest")
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, orgv1.AddToScheme(scheme))
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := t.Context()

	createNamespace(t, admin, releaseNamespace)
	operator := ""
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(rendered), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := decoder.Decode(&u.Object); errors.Is(err, io.EOF) {
			break
		} else {
			require.NoError(t, err)
		}
		if len(u.Object) == 0 {
			continue
		}
		require.NoError(t, admin.Create(ctx, u), "create %s %s", u.GetKind(), u.GetName())
		if u.GetKind() == "ClusterRoleBinding" {
			subjects, _, _ := unstructured.NestedSlice(u.Object, "subjects")
			sa := subjects[0].(map[string]any)
			operator = "system:serviceaccount:" + sa["namespace"].(string) + ":" + sa["name"].(string)
		}
	}
	require.NotEmpty(t, operator, "the chart renders no ClusterRoleBinding for the operator")

	// The ClusterRoles the operator binds grant what the operator does not
	// hold itself, so only `bind` lets it write the bindings.
	for _, name := range []string{helmClusterRole, organizationFluxCR, bindingClusterRole, adminClusterRole, platformUserCR} {
		require.NoError(t, admin.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list", "create"}}},
		}))
	}

	createNamespace(t, admin, platformNS)
	createNamespace(t, admin, fluxNS)
	policy := newObject(npGVK, platformNS, workerPolicy, nil, map[string]any{
		"podSelector": map[string]any{"matchLabels": map[string]any{appLabel: workerApp}},
		"policyTypes": []any{"Ingress"},
	})
	require.NoError(t, admin.Create(ctx, policy))
	for _, obj := range curatedSources() {
		require.NoError(t, admin.Create(ctx, obj), "create %s %s", obj.GetKind(), obj.GetName())
	}
	// envtest runs no kube-controller-manager: stand in for its quota
	// controller, without which the quota admission refuses every object a
	// ResourceQuota counts.
	go recordQuotaUsage(ctx, admin)

	log := &eventLog{}
	sessions := &fakeSessions{log: log, byID: map[string]*fakeSession{}}
	actors := &fakeActors{log: log, sessions: sessions, linger: map[string]int{}}
	bucket := &fakeBucket{log: log, objects: map[string]int{}, fail: map[string]error{}}
	c := &cluster{admin: admin, rest: cfg, operator: operator, log: log, sessions: sessions, actors: actors, bucket: bucket, config: controller.Config{
		PlatformNamespace: platformNS,
		NetworkPolicies:   []string{workerPolicy},
		NetworkPolicyGVK:  npGVK,
		Chart: controller.ChartSource{
			URL: "oci://gsoci.azurecr.io/charts/giantswarm/agent", Semver: "2.x",
			Interval: chartInterval, APIVersion: ociGVK.GroupVersion().String(),
			MigrationPoll: 200 * time.Millisecond,
		},
		HelmServiceAccount: helmSA,
		HelmClusterRole:    helmClusterRole,
		AdditionalRoleBindings: []controller.AdditionalRoleBinding{
			{ClusterRoleName: bindingClusterRole, Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: bindingNS, Name: bindingSA}}},
			{ClusterRoleName: bindingClusterRole, Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: bindingNS, Name: bindingSecondSA}}},
		},
		// As the agent-platform chart forwards its tenants.platform.users,
		// through the chart's flag.
		Everyone:       chartEveryone(t),
		SnapshotBucket: snapshotBucket,
		Curated:        controller.CuratedConfig{WorkerPool: curatedPool, Kagent: kagentGV, Substrate: substrateGV},
		// The chart's default, so a key the API server refuses in it keeps
		// every organization from Ready.
		ObjectQuota: chartObjectQuota(t),
		Erasure: controller.ErasureConfig{
			Sessions: sessions.serve(t), Actors: actors, Snapshots: bucket,
			SnapshotDelay: snapshotDelay, Poll: 100 * time.Millisecond,
			HelmRelease: helmReleaseGVK, Agent: agentGVK,
		},
		Flux: controller.FluxConfig{
			Namespace: fluxNS, Kustomization: kustomizationGVK,
			SourceKind: fluxSourceKind, SourceName: fluxSource, DecryptionSecret: sopsSecret,
			Path: organizationPathFmt, Interval: fluxInterval, ClusterRole: organizationFluxCR,
			Installation: types.NamespacedName{Namespace: fluxNS, Name: installationKS},
		},
	}}

	for _, option := range options {
		option(&c.config)
	}

	asOperator := rest.CopyConfig(cfg)
	asOperator.Impersonate = rest.ImpersonationConfig{UserName: operator}
	// Every test starts its own manager in this process, and controller names
	// are unique per process unless the validation is skipped.
	skipNameValidation := true
	mgr, err := ctrl.NewManager(asOperator, ctrl.Options{
		Scheme:                 scheme,
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skipNameValidation},
		Cache:                  controller.CacheOptions(c.config, time.Hour),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	require.NoError(t, err)
	r := &controller.OrganizationReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Cache: mgr.GetCache(), Config: c.config}
	require.NoError(t, r.SetupWithManager(mgr))
	if c.config.PublicNamespace.Enabled() {
		p := &controller.PublicNamespaceReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Config: c.config,
			Recorder: mgr.GetEventRecorder("agent-platform-operator"), SyncPeriod: time.Hour,
		}
		require.NoError(t, p.SetupWithManager(mgr))
	}
	mgrCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mgrCtx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
	return c
}

// curatedSources are the platform namespace's curated objects: a Harness
// with memory on, the WorkerPool it runs on, a curated Agent reaching muster,
// a curated AgentTemplate, the curated muster RemoteMCPServer, and an Agent that is
// not curated.
func curatedSources() []*unstructured.Unstructured {
	obj := func(gvk schema.GroupVersionKind, name string, labels map[string]string, spec map[string]any) *unstructured.Unstructured {
		return newObject(gvk, platformNS, name, labels, spec)
	}
	server := nameRef(musterServer)
	server["kind"] = "RemoteMCPServer"
	tools := []any{map[string]any{"mcp": map[string]any{"server": server}}}
	return []*unstructured.Unstructured{
		obj(harnessGVK, curatedHarness, nil, map[string]any{
			"workload": map[string]any{"image": harnessImage},
			"kagent": map[string]any{
				"memory":     map[string]any{"modelConfigRef": nameRef("embeddings"), "ttlDays": int64(15)},
				"compaction": map[string]any{"tokenThreshold": int64(1000), "eventRetentionSize": int64(10), "summarizer": map[string]any{"modelConfigRef": nameRef(platformModel)}},
			},
			"substrate": map[string]any{
				"workerPoolRef":  nameRef("platform-pool"),
				"snapshotPolicy": map[string]any{"location": platformLocation},
			},
		}),
		obj(poolGVK, curatedPool, nil, map[string]any{
			"replicas":       int64(4),
			"workerImage":    workerImage,
			"sandboxClasses": []any{map[string]any{"name": "gvisor"}},
			"template":       map[string]any{"serviceAccountName": poolSA},
		}),
		obj(agentGVK, curatedAgent, curatedLabels, agentSpec(agentPrompt, map[string]any{"modelConfig": nameRef(platformModel), toolsField: tools})),
		obj(agentGVK, platformAgent, nil, agentSpec("Platform only.", nil)),
		obj(templateGVK, curatedTemplate, curatedLabels, templateSpec("Triage.", map[string]any{"modelConfig": nameRef(platformModel), toolsField: tools})),
		obj(serverGVK, musterServer, curatedWith(map[string]string{discoveryLabel: "disabled", "app.kubernetes.io/name": "agent"}), map[string]any{urlField: "https://muster.example.com/mcp", descriptionField: "muster"}),
	}
}

// curatedLabels make an Agent, AgentTemplate or RemoteMCPServer of the
// platform namespace curated.
var curatedLabels = map[string]string{v1alpha1.CuratedLabel: "true"}

// curatedWith is labels and curatedLabels.
func curatedWith(labels map[string]string) map[string]string {
	out := maps.Clone(labels)
	maps.Copy(out, curatedLabels)
	return out
}

// newObject is an object of gvk ns/name with labels and spec.
func newObject(gvk schema.GroupVersionKind, ns, name string, labels map[string]string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetLabels(labels)
	return u
}

// templateSpec is an agent template's spec: the system prompt and fields.
func templateSpec(prompt string, fields map[string]any) map[string]any {
	spec := map[string]any{promptField: prompt}
	for k, v := range fields {
		spec[k] = v
	}
	return spec
}

// agentSpec is the spec of an Agent on the curated Harness with an inline
// template.
func agentSpec(prompt string, fields map[string]any) map[string]any {
	return map[string]any{harnessRefField: nameRef(curatedHarness), templateField: map[string]any{inlineField: templateSpec(prompt, fields)}}
}

// refAgentSpec is the spec of an Agent on the curated Harness that refers to
// the AgentTemplate template.
func refAgentSpec(template string) map[string]any {
	return map[string]any{harnessRefField: nameRef(curatedHarness), templateField: map[string]any{refField: nameRef(template)}}
}

// helmReleaseSpec is the spec of a HelmRelease of the agent chart, from the
// organization namespace's OCIRepository.
var helmReleaseSpec = map[string]any{
	intervalField: "30m",
	"chartRef":    map[string]any{kindField: ociGVK.Kind, nameField: agentChart},
}

// nameRef is a reference to an object by name.
func nameRef(name string) map[string]any { return map[string]any{nameField: name} }

// The fields of a reference and a Flux object's interval, and of an Agent and
// an agent template.
const (
	kindField        = "kind"
	urlField         = "url"
	semverField      = "semver"
	chartInterval    = "30m"
	nameField        = "name"
	intervalField    = "interval"
	harnessRefField  = "harnessRef"
	templateField    = "template"
	inlineField      = "inline"
	refField         = "ref"
	toolsField       = "tools"
	descriptionField = "description"
)

// recordQuotaUsage does what kube-controller-manager's quota controller does
// for a new ResourceQuota until ctx ends: it records the hard limits and the
// objects counted so far in the status. The quota admission counts every
// object it admits after that.
func recordQuotaUsage(ctx context.Context, c client.Client) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		quotas := &corev1.ResourceQuotaList{}
		if err := c.List(ctx, quotas); err != nil {
			continue
		}
		for i := range quotas.Items {
			q := &quotas.Items[i]
			if equality.Semantic.DeepEqual(q.Status.Hard, q.Spec.Hard) {
				continue
			}
			used := corev1.ResourceList{}
			for name := range q.Spec.Hard {
				// A kind the API server does not serve counts nothing.
				n, _ := countObjects(ctx, c, q.Namespace, name)
				used[name] = *resource.NewQuantity(int64(n), resource.DecimalSI)
			}
			q.Status = corev1.ResourceQuotaStatus{Hard: q.Spec.Hard, Used: used}
			_ = c.Status().Update(ctx, q)
		}
	}
}

// countObjects counts the objects of a ResourceQuota object-count resource
// (configmaps, count/<resource>.<group>) in ns.
func countObjects(ctx context.Context, c client.Client, ns string, name corev1.ResourceName) (int, error) {
	gr := schema.ParseGroupResource(strings.TrimPrefix(string(name), "count/"))
	gvk, err := c.RESTMapper().KindFor(gr.WithVersion(""))
	if err != nil {
		return 0, err
	}
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := c.List(ctx, list, client.InNamespace(ns)); err != nil {
		return 0, err
	}
	return len(list.Items), nil
}

// chartObjectQuota is the --object-quota the chart passes the operator with
// its default values: the ResourceQuota every organization namespace gets
// when objectQuota is left as it is.
func chartObjectQuota(t *testing.T) corev1.ResourceList {
	t.Helper()
	quota, err := controller.ParseObjectQuota(chartFlag(t, "object-quota"))
	require.NoError(t, err, "--object-quota")
	return quota
}

// The installation's "everyone" of the envtest: an OIDC group of every
// person, and a person by name.
const (
	everyoneGroup = "oidc:everyone"
	everyoneUser  = "guest@example.com"
)

// chartEveryone is the --everyone-subjects the chart passes the operator for
// publicNamespace.everyone set to everyoneGroup and everyoneUser, in the
// shape of the agent-platform chart's tenants.platform.users.
func chartEveryone(t *testing.T) []rbacv1.Subject {
	t.Helper()
	subjects, err := controller.ParseSubjects(chartFlag(t, "everyone-subjects", "--set-json",
		`publicNamespace.everyone=[{"apiGroup":"rbac.authorization.k8s.io","kind":"Group","name":"`+everyoneGroup+`"},{"kind":"User","name":"`+everyoneUser+`"}]`))
	require.NoError(t, err, "--everyone-subjects")
	return subjects
}

// chartFlag is the value of the operator's flag --<name> as the chart's
// Deployment passes it, rendered with values (helm template arguments).
func chartFlag(t *testing.T, name string, values ...string) string {
	t.Helper()
	//nolint:gosec // G204: the values are this test's own constants
	rendered, err := exec.Command("helm", append([]string{"template", operatorName, chartDir,
		"--namespace", releaseNamespace,
		"--show-only", "templates/deployment.yaml",
	}, values...)...).Output()
	require.NoError(t, err, "helm template: %s", stderrOf(err))
	deployment := &appsv1.Deployment{}
	require.NoError(t, utilyaml.Unmarshal(rendered, deployment))
	for _, container := range deployment.Spec.Template.Spec.Containers {
		for _, arg := range container.Args {
			if value, ok := strings.CutPrefix(arg, "--"+name+"="); ok {
				return value
			}
		}
	}
	require.FailNow(t, "the chart's Deployment passes no --"+name, "values: %v", values)
	return ""
}

// organizationCRDs is the directory of the Organization CRD in the
// organization-operator module that go.mod requires: the CRD of the Go types
// the operator imports.
func organizationCRDs(t *testing.T) string {
	t.Helper()
	dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/giantswarm/organization-operator").Output()
	require.NoError(t, err, "go list: %s", stderrOf(err))
	return filepath.Join(strings.TrimSpace(string(dir)), "config", "crd", "bases")
}

func createNamespace(t *testing.T, c client.Client, name string) {
	t.Helper()
	err := c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
}

func stderrOf(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(exit.Stderr)
	}
	return ""
}
