# The platform public namespace

The platform public namespace (`public-agents`) holds the agents that the
Agent Platform offers to every person on an installation. It is apart from
the platform namespace (`kagent`), which runs the kagent components and holds
the platform's own Secrets. The installation's platform editors write the
shared agents there, and need no right in `kagent`.

The operator keeps `public-agents` as one more target of its curated copies,
next to the namespaces of the organizations, with the same code. No
`Organization` owns it: it has no organization label and no status. It is not
an organization's public namespace (`public-agents-<name>`), where an
organization shares its own agents.

## Configuration

| Chart value | Flag | Meaning |
|---|---|---|
| `platformPublicNamespace.name` | `--platform-public-namespace` | The namespace, `public-agents`. Empty (the default) keeps none, and the operator does what it did before. Needs `curated.enabled`. |
| `platformPublicNamespace.harnesses` | `--platform-public-namespace-harnesses` | The Harnesses of `platformNamespace` copied into it: every Harness there. |
| `platformPublicNamespace.workers.replicas` | `--platform-public-namespace-workers` | The worker count of its WorkerPool copy (default 4). |

The agent-platform chart does not set these values yet:
giantswarm/giantswarm#39702 makes it create `public-agents` and set them. The
namespace is fixed, the Harnesses are `kagent.harness.name` and each
`kagent.harnesses[].name`, and the worker count is its
`platformPublicNamespace.workers.replicas`.

## What the operator keeps there

- The label `agent-platform.giantswarm.io/agents: "true"` on the namespace,
  which marks it as an Agent namespace. It is the one label of the namespace
  the operator writes, by a patch of that label alone; the agent-platform
  chart's admission policies must admit that write (see "Admission").
- The ConfigMap `credential-destinations`, created once when the namespace
  has none and never changed: see
  [credential destinations](credential-destinations.md).
- A copy of each Harness that `harnesses` names. The copy points at the
  namespace's own WorkerPool copy and at the snapshot location
  `s3://<snapshots.bucket>/public-agents/<harness>`. kagent's memory and the
  summarizer's ModelConfig are removed, as in an organization namespace.
- A copy of the curated WorkerPool (`curated.workerPool`) with the
  ServiceAccount its workers run as.
- A copy of each network policy that `networkPolicy.names` names.
- The agent chart's OCIRepository. An editor cannot create it:
  `agent-platform:editor` only reads OCIRepositories. As in an organization
  namespace, a move of `agentChart.semver` to a higher major waits until
  agent-manager migrate's report in the namespace
  (`agentChart.migrationReport`) marks that major, while a HelmRelease there
  uses the source. agent-manager migrate writes that report only in its
  managed namespaces, so `public-agents` must be one of them.

An edit of a copy is reverted. A change of a source in `kagent` reaches the
copy.

The operator does not:

- create the namespace (the agent-platform chart creates it);
- copy curated Agents, AgentTemplates or RemoteMCPServers, or set a default
  ModelConfig on them;
- write a binding, the Helm ServiceAccount or a ResourceQuota.

## The worker rule

The WorkerPool copy runs `workers.replicas` workers while the namespace holds
a ModelConfig and an Agent or a session. Else it runs 0. An editor's agents
in `public-agents` therefore get no worker until the installation moves its
models there.

## State

There is no status object. The operator reports the state of the namespace
in two places:

- **The metric** `agent_platform_operator_public_namespace_ready{namespace,reason}`:
  1 while the copies are kept (reason `Reconciled`), 0 otherwise. The reason
  tells why: for example `NamespaceMissing`, `NamespaceTerminating`,
  `SourceMissing`, `NameTaken`, `ChartSourceHeld` or `ReconcileFailed`.
- **Events** regarding the Namespace: `Normal` with reason `Reconciled` at
  each change to that state, and `Warning` with the reason of the failure at
  each reconcile while the namespace is not Ready. The API server expires
  Events (after one hour by default), so a failure that lasts keeps a recent
  Event. The Namespace is a cluster-scoped object, so its Events are in the
  namespace `default`, and the operator may write Events there only.
  `kubectl describe namespace public-agents` shows them.

The controller `public-namespace` also has controller-runtime's reconcile
metrics (`controller_runtime_reconcile_total{controller="public-namespace"}`,
and others).

## When the operator reconciles

- At its start.
- On a change of a Harness, the WorkerPool or a network policy in `kagent`.
- On a change of a copy, of the pool's ServiceAccount, of a ModelConfig or of
  an Agent in `public-agents`.
- Every `syncPeriod`.
- Every minute while the namespace does not exist or is terminating.

## Admission

The agent-platform chart's admission policies hold the operator's writes, and
they are in giantswarm/agent-platform, not in this chart. Without an
exception for `public-agents`, they refuse every write of the operator there.
The exception (giantswarm/giantswarm#39702) admits only the Harnesses, the
WorkerPool, the network policies, the OCIRepository and the WorkerPool's
ServiceAccount, and holds the workers there as in an organization namespace.
While the API server refuses the label write, the state is not Ready with
reason `NamespaceLabelsRefused`, and the copies are kept all the same.

## Exit

The WorkerPool copy exists only because a Harness's `workerPoolRef` is local
to its namespace (kagent-dev/kagent#3240). When the kagent fork carries a
cross-namespace reference (kagent-dev/kagent#3631, or its successor), the
Harness copies point at `kagent`'s pool, and the WorkerPool copy, its
ServiceAccount, the network policy copies and the worker rule go. The Harness
copies and the OCIRepository stay.
