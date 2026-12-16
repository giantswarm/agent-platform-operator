// agent-platform-operator reconciles each Organization
// (security.giantswarm.io) with the Agent Platform enabled into its
// organization namespace and its public namespace. It serves no API of its
// own: only metrics and health probes.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	orgv1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/agent-platform-operator/internal/controller"
	"github.com/giantswarm/agent-platform-operator/internal/grpcwire"
	"github.com/giantswarm/agent-platform-operator/internal/kagent"
	"github.com/giantswarm/agent-platform-operator/internal/snapshots"
	"github.com/giantswarm/agent-platform-operator/internal/substrate"
)

const (
	// leaderElectionID names the Lease the replicas elect the leader with.
	leaderElectionID = "agent-platform-operator"
	// eventReporter is the reporting controller of the operator's Events.
	eventReporter = "agent-platform-operator"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	var (
		cfg                       controller.Config
		snapshotEndpoint          string
		snapshotUsePathStyle      bool
		networkPolicyFlavor       string
		networkPolicies           string
		curatedCopies             bool
		curatedWorkerPool         string
		kagentAPIVersion          string
		workerPoolAPIVersion      string
		objectQuota               string
		kustomizationAPIVersion   string
		helmReleaseAPIVersion     string
		kagentSessions            grpcwire.Config
		substrateAPI              grpcwire.Config
		syncPeriod                time.Duration
		metricsAddr, probeAddr    string
		leaderElect               bool
		leaderElectionNamespace   string
		installationKustomization string
		additionalRoleBindings    string
		everyoneSubjects          string
		publicNamespaceHarnesses  string
		sessionSweep              bool
		sessionSweepInterval      time.Duration
		sessionSweepMaxDeletes    int
	)
	flag.StringVar(&cfg.PlatformNamespace, "platform-namespace", "kagent", "The platform namespace the network policies and curated objects are copied from, where the operator also keeps the agent chart's OCIRepository")
	flag.StringVar(&networkPolicyFlavor, "network-policy-flavor", "", "Kind of the network policies copied into an organization namespace: kubernetes (NetworkPolicy) or cilium (CiliumNetworkPolicy); empty copies none")
	flag.StringVar(&networkPolicies, "network-policies", "", "Comma-separated names of the network policies copied from --platform-namespace into every organization namespace")
	flag.StringVar(&cfg.Chart.URL, "agent-chart-oci-url", "oci://gsoci.azurecr.io/charts/giantswarm/agent", "OCI URL of the agent chart; the OCIRepository the operator keeps in every organization namespace, in --platform-public-namespace and in --platform-namespace (adopting the one agent-manager created there) is named after its last segment. Empty keeps no OCIRepository")
	flag.StringVar(&cfg.Chart.Semver, "agent-chart-semver", "2.x", "Semver range the OCIRepository tracks")
	flag.StringVar(&cfg.Chart.SemverFilter, "agent-chart-semver-filter", "", "Regular expression the agent chart's tags must match before the range is evaluated, as the OCIRepository's ref.semverFilter; empty filters nothing")
	flag.StringVar(&cfg.Chart.Interval, "ocirepository-interval", "30m", "OCIRepository.spec.interval of the agent chart's source")
	flag.StringVar(&cfg.Chart.APIVersion, "flux-ocirepository-api-version", "source.toolkit.fluxcd.io/v1", "source.toolkit.fluxcd.io API version of the OCIRepository")
	flag.StringVar(&cfg.Chart.MigrationReport, "agent-chart-migration-report", controller.DefaultMigrationReport, "agent-manager migrate's report ConfigMap in an organization namespace: an existing OCIRepository moves to a higher agent chart major only while it carries "+controller.MigrationReadyAnnotation+" with that major, or no HelmRelease there uses it")
	flag.DurationVar(&cfg.Chart.MigrationPoll, "agent-chart-migration-poll", controller.DefaultMigrationPoll, "How often an organization whose chart source waits at its major looks for migrate's annotation again")
	flag.StringVar(&cfg.HelmServiceAccount, "helmrelease-service-account", "kagent-flux", "The ServiceAccount the organization's HelmReleases run as, kept in every organization namespace; empty keeps none")
	flag.StringVar(&cfg.HelmClusterRole, "helm-cluster-role", "agent-platform-tenant-flux", "ClusterRole bound to --helmrelease-service-account in every organization namespace")
	flag.StringVar(&additionalRoleBindings, "additional-role-bindings", "", `JSON list of {"clusterRoleName": ..., "subjects": [{"kind": "ServiceAccount", "namespace": ..., "name": ...}]}, as Capsule's Tenant additionalRoleBindings: each ClusterRole is bound to those ServiceAccounts of another namespace in every organization namespace, by one RoleBinding named after the ClusterRole that holds the subjects of all its entries, so they hold the ClusterRole there and nowhere they are not bound (Substrate's credential providers); a ClusterRole removed from the list loses its bindings; empty binds none`)
	flag.StringVar(&everyoneSubjects, "everyone-subjects", "", `JSON list of RBAC subjects {"apiGroup": ..., "kind": ..., "name": ..., "namespace": ...}, the installation's "everyone": bound to `+controller.PlatformUserClusterRole+` in every organization's public namespace by the RoleBinding `+controller.EveryoneBinding+`, so every person runs its agents and uses its MCP servers; empty binds none, and the operator deletes its binding`)
	flag.StringVar(&cfg.SnapshotBucket, "snapshot-bucket", "", "Bucket of the organizations' worker snapshots: status.capabilities.agentPlatform.snapshotPrefix is s3://<bucket>/<uid>; empty leaves it empty")
	flag.StringVar(&snapshotEndpoint, "snapshot-endpoint", "", "S3 endpoint URL for snapshot cleanup; empty uses the AWS endpoint")
	flag.BoolVar(&snapshotUsePathStyle, "snapshot-use-path-style", false, "Address snapshot buckets in the URL path")
	flag.BoolVar(&curatedCopies, "curated-copies", false, "Copy the curated objects of --platform-namespace into every organization namespace: the Harnesses its spec.capabilities.agentPlatform.harnesses names, the WorkerPool --curated-worker-pool with its ServiceAccount, the Agents and AgentTemplates labelled "+v1alpha1.CuratedLabel+"=true and the RemoteMCPServers they name. Needs --snapshot-bucket")
	flag.StringVar(&curatedWorkerPool, "curated-worker-pool", "kagent-default", "The curated WorkerPool in --platform-namespace every organization gets a copy of")
	flag.StringVar(&kagentAPIVersion, "kagent-api-version", "api.kagent.dev/v1alpha3", "api.kagent.dev API version of the Agents, AgentTemplates, Harnesses, ModelConfigs and RemoteMCPServers; cleanup deletes a deleted organization's Agents of it")
	flag.StringVar(&workerPoolAPIVersion, "workerpool-api-version", "ate.dev/v1", "ate.dev API version of the WorkerPool")
	flag.StringVar(&objectQuota, "object-quota", "", "Comma-separated <resource>=<count> hard limits of the ResourceQuota "+controller.ObjectQuotaName+" kept in every organization namespace, for example configmaps=500,count/agents.api.kagent.dev=200; empty keeps none")
	flag.StringVar(&kustomizationAPIVersion, "flux-kustomization-api-version", "kustomize.toolkit.fluxcd.io/v1", "kustomize.toolkit.fluxcd.io API version of the organizations' Flux Kustomizations and of the installation's")
	flag.StringVar(&helmReleaseAPIVersion, "flux-helmrelease-api-version", "helm.toolkit.fluxcd.io/v2", "helm.toolkit.fluxcd.io API version of the HelmReleases cleanup deletes")
	flag.StringVar(&kagentSessions.Target, "kagent-target", "", "The kagent controller's gRPC API, grpc://host:port or grpcs://host[:port], through which cleanup deletes a deleted organization's sessions and the worker replica rule asks whether an organization with a ModelConfig and no Agent still has a session; empty skips them. Needed with --curated-copies")
	flag.StringVar(&kagentSessions.CAFile, "kagent-ca-file", "", "CA bundle of a grpcs --kagent-target; empty uses the system roots")
	flag.StringVar(&kagentSessions.TokenFile, "kagent-token-file", "/var/run/secrets/agent-platform-operator/kagent/token", "Projected ServiceAccount token of the kagent controller's machine audience, sent to --kagent-target")
	flag.StringVar(&substrateAPI.Target, "substrate-target", "", "Substrate's ate-api, grpcs://host[:port], which the operator asks for a deleted organization's actors; empty skips the wait. Needed with --curated-copies")
	flag.StringVar(&substrateAPI.CAFile, "substrate-ca-file", "", "CA bundle of --substrate-target; empty uses the system roots")
	flag.StringVar(&substrateAPI.TokenFile, "substrate-token-file", "/var/run/secrets/agent-platform-operator/substrate/token", "Projected ServiceAccount token of an audience ate-api trusts, sent to --substrate-target")
	flag.StringVar(&cfg.Flux.Namespace, "flux-namespace", "", "Namespace of the installation's Flux source and SOPS key, where an organization's Flux Kustomization and Flux ServiceAccount live, labelled "+v1alpha1.OrganizationUIDLabel+"=<its UID>; cleanup deletes them there. Empty: there are none")
	flag.StringVar(&cfg.Flux.SourceKind, "flux-source-kind", "GitRepository", "Kind of the installation's Flux source in --flux-namespace: GitRepository or OCIRepository")
	flag.StringVar(&cfg.Flux.SourceName, "flux-source-name", "", "The installation's Flux source in --flux-namespace. Set: commit mode, every organization gets, in --flux-namespace, a Kustomization applying its path from this source into its namespace and the Flux ServiceAccount that Kustomization runs as, both named after the organization namespace. Empty: none. Needs --flux-namespace")
	flag.StringVar(&cfg.Flux.DecryptionSecret, "flux-decryption-secret", "", "The installation's SOPS key Secret in --flux-namespace, which the organizations' Kustomizations decrypt with; empty decrypts nothing")
	flag.StringVar(&cfg.Flux.Path, "organization-path", "./agent-platform/organizations/{name}", "An organization's path in --flux-source-name, with {name} replaced by its name. Keep it outside what the installation's Kustomization applies")
	flag.StringVar(&cfg.Flux.Interval, "organization-kustomization-interval", "10m", "spec.interval of the organizations' Kustomizations")
	flag.StringVar(&cfg.Flux.ClusterRole, "organization-flux-cluster-role", "agent-platform:organization-flux", "ClusterRole an organization's Flux ServiceAccount is bound to, in its organization namespace only")
	flag.StringVar(&installationKustomization, "installation-kustomization", "", "<namespace>/<name> of the installation's Kustomization that applies the Organizations (a bare name is in --flux-namespace). Set: an organization that a Flux Kustomization applied, this one or any other as its ownership labels name it, is AgentPlatformOrphaned while it is missing from that Kustomization's inventory, and the operator is not ready while this Kustomization cannot be read. Empty: no AgentPlatformOrphaned condition")
	flag.DurationVar(&cfg.Erasure.SnapshotDelay, "snapshot-erase-delay", 5*time.Minute, "How long after the first deletion of a deleted organization's snapshot prefix it is deleted again: at least Substrate's --actor-workflow-deadline (5m by default), so an upload that started before the last actor went has ended")
	flag.DurationVar(&cfg.Erasure.Poll, "erasure-poll-interval", 10*time.Second, "How often a cleanup step that waits for something to be gone looks again")
	flag.StringVar(&cfg.PublicNamespace.Name, "platform-public-namespace", "", "The platform public namespace (public-agents), where the Agent Platform's shared agents run: the operator keeps in it copies of the Harnesses --platform-public-namespace-harnesses names, of the WorkerPool --curated-worker-pool with its ServiceAccount and of the --network-policies, and the agent chart's OCIRepository; no Agent copy, no binding. It does not create the namespace, and reports its state as Events regarding it and the metric agent_platform_operator_public_namespace_ready. Empty keeps none. Needs --curated-copies")
	flag.StringVar(&publicNamespaceHarnesses, "platform-public-namespace-harnesses", "", "Comma-separated names of the Harnesses in --platform-namespace copied into --platform-public-namespace, pointed at its WorkerPool copy and at the snapshot prefix s3://<--snapshot-bucket>/<--platform-public-namespace>: every Harness there")
	flag.Int64Var(&cfg.PublicNamespace.Workers, "platform-public-namespace-workers", 4, "Replicas of the WorkerPool copy in --platform-public-namespace while it holds a ModelConfig and an Agent or a session; 0 otherwise")
	flag.BoolVar(&sessionSweep, "session-sweep", false, "Delete, through --kagent-target, every creator's sessions whose Agent no longer exists: the Agent UID a session's revision was pinned from matches no Agent of --kagent-api-version, so the sessions of an Agent deleted and re-created under the same name go too. Needs --kagent-target")
	flag.DurationVar(&sessionSweepInterval, "session-sweep-interval", time.Minute, "How often --session-sweep lists the sessions and the Agents; a session with a running turn is deleted at a later pass")
	flag.IntVar(&sessionSweepMaxDeletes, "session-sweep-max-deletes", 100, "The most sessions a pass of --session-sweep deletes; the rest wait for the next pass")
	flag.DurationVar(&syncPeriod, "sync-period", 10*time.Minute, "How often every organization, the platform public namespace and the platform namespace are reconciled without a change")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Address the metrics endpoint binds to; 0 disables it")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probes bind to")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Elect a leader among the replicas, so one reconciles")
	flag.StringVar(&leaderElectionNamespace, "leader-election-namespace", "", "Namespace of the leader Lease; empty is the pod's namespace, so a run outside a cluster must set it")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	gvk, err := networkPolicyGVK(networkPolicyFlavor)
	if err != nil {
		return err
	}
	cfg.NetworkPolicyGVK = gvk
	cfg.NetworkPolicies = splitList(networkPolicies)
	if cfg.AdditionalRoleBindings, err = controller.ParseAdditionalRoleBindings(additionalRoleBindings); err != nil {
		return fmt.Errorf("--additional-role-bindings: %w", err)
	}
	for _, b := range cfg.AdditionalRoleBindings {
		if b.ClusterRoleName == cfg.HelmServiceAccount || b.ClusterRoleName == controller.FluxRoleBinding {
			return fmt.Errorf("--additional-role-bindings: the RoleBinding of ClusterRole %q would take the name of the operator's Helm or Flux binding", b.ClusterRoleName)
		}
	}
	if cfg.Everyone, err = controller.ParseSubjects(everyoneSubjects); err != nil {
		return fmt.Errorf("--everyone-subjects: %w", err)
	}
	if cfg.ObjectQuota, err = controller.ParseObjectQuota(objectQuota); err != nil {
		return fmt.Errorf("--object-quota: %w", err)
	}
	kagentGV, err := schema.ParseGroupVersion(kagentAPIVersion)
	if err != nil {
		return fmt.Errorf("--kagent-api-version: %w", err)
	}
	cfg.Erasure.Agent = kagentGV.WithKind("Agent")
	kustomizationGV, err := schema.ParseGroupVersion(kustomizationAPIVersion)
	if err != nil {
		return fmt.Errorf("--flux-kustomization-api-version: %w", err)
	}
	cfg.Flux.Kustomization = kustomizationGV.WithKind("Kustomization")
	if k := cfg.Flux.SourceKind; k != "GitRepository" && k != "OCIRepository" {
		return fmt.Errorf("--flux-source-kind %q: GitRepository or OCIRepository", k)
	}
	if cfg.Flux.SourceName != "" && cfg.Flux.Namespace == "" {
		return errors.New("--flux-source-name needs --flux-namespace: the organizations' Kustomizations live beside the source")
	}
	if installationKustomization != "" {
		ns, name, ok := strings.Cut(installationKustomization, "/")
		if !ok {
			ns, name = cfg.Flux.Namespace, installationKustomization
		}
		if ns == "" || name == "" {
			return fmt.Errorf("--installation-kustomization %q: <namespace>/<name>, or a name with --flux-namespace", installationKustomization)
		}
		cfg.Flux.Installation = types.NamespacedName{Namespace: ns, Name: name}
	}
	helmReleaseGV, err := schema.ParseGroupVersion(helmReleaseAPIVersion)
	if err != nil {
		return fmt.Errorf("--flux-helmrelease-api-version: %w", err)
	}
	cfg.Erasure.HelmRelease = helmReleaseGV.WithKind("HelmRelease")
	if curatedCopies {
		if kagentSessions.Target == "" || substrateAPI.Target == "" {
			return errors.New("--curated-copies needs --kagent-target and --substrate-target: a deleted organization's sessions and actors are removed through them")
		}
		if cfg.SnapshotBucket == "" {
			return errors.New("--curated-copies needs --snapshot-bucket: a Harness copy's snapshot location is s3://<bucket>/<uid>/<harness>")
		}
		if curatedWorkerPool == "" {
			return errors.New("--curated-copies needs --curated-worker-pool")
		}
		cfg.Curated.WorkerPool = curatedWorkerPool
		cfg.Curated.Kagent = kagentGV
		if cfg.Curated.Substrate, err = schema.ParseGroupVersion(workerPoolAPIVersion); err != nil {
			return fmt.Errorf("--workerpool-api-version: %w", err)
		}
	}
	cfg.PublicNamespace.Harnesses = splitList(publicNamespaceHarnesses)
	if cfg.PublicNamespace.Enabled() {
		if !curatedCopies {
			return errors.New("--platform-public-namespace needs --curated-copies: the namespace holds copies of the curated WorkerPool")
		}
		if err := cfg.PublicNamespace.Validate(cfg.PlatformNamespace); err != nil {
			return fmt.Errorf("--platform-public-namespace: %w", err)
		}
	}

	if sessionSweep {
		if kagentSessions.Target == "" {
			return errors.New("--session-sweep needs --kagent-target: the sessions are listed and deleted through it")
		}
		if sessionSweepInterval <= 0 || sessionSweepMaxDeletes <= 0 {
			return errors.New("--session-sweep needs a positive --session-sweep-interval and --session-sweep-max-deletes")
		}
	}

	var sessions *kagent.Sessions
	if kagentSessions.Target != "" {
		conn, err := grpcwire.Dial(kagentSessions)
		if err != nil {
			return fmt.Errorf("--kagent-target: %w", err)
		}
		defer conn.Close() //nolint:errcheck // closed on exit
		sessions = kagent.New(conn)
		cfg.Erasure.Sessions = sessions
	}
	if substrateAPI.Target != "" {
		conn, err := grpcwire.Dial(substrateAPI)
		if err != nil {
			return fmt.Errorf("--substrate-target: %w", err)
		}
		defer conn.Close() //nolint:errcheck // closed on exit
		cfg.Erasure.Actors = substrate.New(conn)
	}
	if cfg.SnapshotBucket != "" {
		s3, err := snapshots.NewS3(context.Background(), snapshotEndpoint, snapshotUsePathStyle)
		if err != nil {
			return err
		}
		cfg.Erasure.Snapshots = s3
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := orgv1.AddToScheme(scheme); err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                        scheme,
		Cache:                         controller.CacheOptions(cfg, syncPeriod),
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              leaderElectionID,
		LeaderElectionNamespace:       leaderElectionNamespace,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return fmt.Errorf("manager: %w", err)
	}
	// The network policy kind and the curated kinds are watched: a kind the
	// API server does not serve would fail only later, as a watch that never
	// syncs.
	watched := map[schema.GroupVersionKind]string{}
	if !gvk.Empty() {
		watched[gvk] = "--network-policy-flavor " + networkPolicyFlavor
	}
	if cfg.Curated.Enabled() {
		for _, k := range cfg.Curated.Kinds() {
			watched[k] = "--curated-copies"
		}
	}
	if cfg.Flux.SourceName != "" || cfg.Flux.Installation.Name != "" {
		watched[cfg.Flux.Kustomization] = "--flux-source-name or --installation-kustomization"
	}
	for k, by := range watched {
		_, err := mgr.GetRESTMapper().RESTMapping(k.GroupKind(), k.Version)
		switch {
		case meta.IsNoMatchError(err):
			return fmt.Errorf("%s: the API server does not serve %s %s", by, k.GroupVersion(), k.Kind)
		case err != nil:
			return fmt.Errorf("discovering %s: %w", k, err)
		}
	}
	r := &controller.OrganizationReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Cache: mgr.GetCache(), Config: cfg}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("controller: %w", err)
	}
	if cfg.PublicNamespace.Enabled() {
		p := &controller.PublicNamespaceReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Config: cfg,
			Recorder: mgr.GetEventRecorder(eventReporter), SyncPeriod: syncPeriod,
		}
		if err := p.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("public namespace controller: %w", err)
		}
	}
	if cfg.Chart.URL != "" {
		p := &controller.PlatformNamespaceReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Config: cfg,
			Recorder: mgr.GetEventRecorder(eventReporter), SyncPeriod: syncPeriod,
		}
		if err := p.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("platform namespace controller: %w", err)
		}
	}
	if sessionSweep {
		if err := mgr.Add(&controller.SessionSweeper{
			Reader: mgr.GetAPIReader(), Sessions: sessions, Agent: cfg.Erasure.Agent,
			Interval: sessionSweepInterval, MaxDeletes: sessionSweepMaxDeletes,
		}); err != nil {
			return fmt.Errorf("session sweep: %w", err)
		}
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	// A mistyped name, or no right to read Kustomizations, shows on the pod.
	if check := controller.InstallationCheck(mgr.GetAPIReader(), cfg.Flux); check != nil {
		if err := mgr.AddReadyzCheck("installation-kustomization", check); err != nil {
			return err
		}
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

// networkPolicyGVK is the kind of network policy a flavor copies.
func networkPolicyGVK(flavor string) (schema.GroupVersionKind, error) {
	switch flavor {
	case "":
		return schema.GroupVersionKind{}, nil
	case "kubernetes":
		return schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"}, nil
	case "cilium":
		return schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}, nil
	}
	return schema.GroupVersionKind{}, fmt.Errorf("--network-policy-flavor %q: kubernetes, cilium or empty", flavor)
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
