# agent-platform-operator

Operator of the Agent Platform's organizations: reconciles each Organization (security.giantswarm.io) with the Agent Platform enabled into its organization namespace, curated copies and organization cleanup

## Terms

The operator writes two kinds of derived objects into an organization namespace, and each has its own word. A **curated copy** is an object that the operator keeps equal to a curated source in `platformNamespace`, apart from the rewrites for each organization (see "Curated copies"); the network policies (`networkPolicy.names`) are copies too, but not curated ones.

## The organization

An organization is an `Organization` (`security.giantswarm.io/v1alpha1`, cluster-scoped, the kind of organization-operator) whose `spec.capabilities.agentPlatform.enabled` is `true`. Its agents, MCP servers, models, credentials and members live in its **organization namespace**, which the operator creates. The operator imports the kind's Go types from `github.com/giantswarm/organization-operator/api/v1alpha1`; the agent-platform chart installs its CRD on a cluster without KaaS.

```yaml
apiVersion: security.giantswarm.io/v1alpha1
kind: Organization
metadata:
  name: payments
  annotations:
    agent-platform.giantswarm.io/display-name: Payments
spec:
  capabilities:
    agentPlatform:
      enabled: true
      harnesses: [kagent]
      workers:
        replicas: 1
```

- `spec.capabilities.agentPlatform.enabled`: the switch. An `Organization` without it gets nothing from the operator. Once it is on, it cannot be turned off for now: the agent-platform chart's admission policy refuses a write that turns it off or removes `spec.capabilities.agentPlatform`, because a switch-off is not supported yet. When the operator finds the switch off, or the block gone, on an `Organization` that carries its finalizer all the same, it changes nothing and erases nothing (the namespace, its contents, the admins binding and the finalizer stay as they are), and `AgentPlatformReady` is `False` with reason `AgentPlatformDisabled` and a message that says so. A delete of the `Organization` still erases it.
- `spec.capabilities.agentPlatform.harnesses`: the curated Harnesses the organization gets.
- `spec.capabilities.agentPlatform.workers.replicas`: the warm workers of the organization's WorkerPool, while it uses them (see "Curated copies"). Not set (also with no `workers` block) means 1, and the CRD writes that default into the object; 0 set on purpose runs no worker.
- The annotation `agent-platform.giantswarm.io/display-name` holds the name people see. It is not a spec field.
- The organization namespace is `agents-<name>` and the public namespace `public-agents-<name>`, each a DNS label: a name with a dot, or longer than 56 characters, gets no namespace; a name of 50 to 56 characters gets the organization namespace but no public namespace. Either way `AgentPlatformReady` is `False` with reason `NamespaceNameInvalid`. The agent-platform chart admits names of at most 49 characters.

The operator writes its own parts of the status, in the shape organization-operator's API sets out ([giantswarm/organization-operator#673](https://github.com/giantswarm/organization-operator/pull/673)), and keeps the fields and entries of other writers: organization-operator writes `status.namespace` and the `kaas` entry of `status.namespaces`, as its own field manager. A JSON merge patch replaces a whole list, so the operator sends its status under an optimistic lock: a write of another writer since its read makes the API server refuse it, and the operator reconciles again. The operator writes:

- the `agentPlatform` entry of `status.namespaces`: `{name: <organization namespace>, capability: agentPlatform}`.
- `status.capabilities.agentPlatform.publicNamespace`: the public namespace, in the same status write as `AgentPlatformReady`. A reader takes both namespaces from the status and checks their labels (see "The public namespace"); nothing derives a name from the organization's name.
- `status.capabilities.agentPlatform.snapshotPrefix`: `s3://<bucket>/<uid>`, where the organization's worker snapshots live. It is empty when the operator has no bucket (`snapshots.bucket`).
- `status.capabilities.agentPlatform.lastAppliedRevision`: the last source revision the Kustomization that applied the organization applied it from (e.g. `<branch>@sha1:<sha>` for a GitRepository), that Kustomization's `status.lastAppliedRevision` while the organization is in its settled inventory. It is kept while `AgentPlatformOrphaned` is `True`, so a removed file can be found in that revision. It is empty when no such revision was recorded: on an organization applied without Flux, and on one already missing from the inventory when the operator first ran with this field.
- its conditions in `status.conditions`, each with `observedGeneration`; their types start with `AgentPlatform`. `AgentPlatformReady` is `True` when both namespaces exist and hold every object below. It is `False` with reason `SourceMissing` while a network policy to copy is missing from `platformNamespace`, `NamespaceTerminating` while one of the two namespaces is terminating, `NameTaken` while an object the operator did not write holds the name of one of the namespaces, a RoleBinding, a curated copy or the ResourceQuota it keeps, `NamespaceLabelsRefused` while the API server refuses to bring the labels of one of the two namespaces back (see "The organization namespace"), and `ReconcileFailed` when a write fails. The operator keeps each namespace on its own: a cause in one stops nothing in the other. `SourceMissing` also covers a curated object to copy.
  - `AgentPlatformDefaultModelConfigured` (set with `curated.enabled`) is `True` while exactly one ModelConfig in the organization namespace carries the annotation `agent-platform.giantswarm.io/is-default-model-config: "true"` (giantswarm-platform-manager#789). It is `False` with reason `NoDefaultModelConfig` when none does and `SeveralDefaultModelConfigs` when more than one does: the curated Agents then have no model.
  - `AgentPlatformOrphaned` (set with `commitMode.installationKustomization.name`) is `True` while the organization carries the ownership labels of a Flux Kustomization (`kustomize.toolkit.fluxcd.io/name` and `/namespace`) but is missing from that Kustomization's `status.inventory`: its file is gone from git. That Kustomization is the installation's or any other, in any namespace: the operator reads the one the labels name, and watches every Kustomization of the cluster, keeping only the `Organization` entries of each inventory. The reason is `DeleteMerged` when the organization carries `agent-platform.giantswarm.io/delete-pull-request` (agent-manager's delete pull request merged), and `MissingFromGit` otherwise (a git mistake). The operator reads the annotation whoever set it: agent-manager sets it for an organization whose file is in agent-manager's own path in git; for an organization that another Kustomization applies, nothing sets it yet, so it is set by hand to the URL of the pull request that removed the organization's file. It is `False` with reason `InInventory` while the organization is in the inventory, and absent on an organization without those labels (applied without git). While the operator cannot read the inventory, and while that Kustomization is not settled (not `Ready` for its current generation, or `Reconciling`: Flux labels an object before it records it in the inventory), the condition stays as it was. The operator is not ready (its readiness probe fails, naming the flag) while `--installation-kustomization` names a Kustomization that it cannot read (one that does not exist, or no right to read it), and becomes ready once Flux creates it. Apart from that check, the setting is the switch of the condition: the inventory read is the one of the Kustomization that the labels name. A Kustomization or Flux ServiceAccount named after the organization namespace that lost the organization's UID label is not taken over (`NameTaken`), and cleanup stops at it in its Workloads step, before the namespace goes, naming it and both labels to restore (`organization-uid` and `organization-object: flux`), until they are back or someone deletes it. The worker replica rule reads it.
  - `AgentPlatformErasing` and `AgentPlatformSnapshotsErased` record the progress of organization cleanup (see "Organization cleanup").

## The organization namespace

The operator creates the namespace `agents-<name>`: an `Organization` name is unique in the cluster, so the namespace name is too. The namespace carries these labels:

| Label | Value |
| --- | --- |
| `agent-platform.giantswarm.io/organization` | the Organization's name |
| `agent-platform.giantswarm.io/organization-uid` | the Organization's UID |

The operator writes only a namespace that carries the organization's UID. A namespace `agents-<name>` that another writer created, or that an earlier `Organization` of the same name left while it terminates, is not taken over: the organization is `AgentPlatformReady=False NameTaken` until it is gone. The namespace has no ownerReference to the `Organization`.

The operator keeps these labels on a namespace that carries the organization's UID: when another writer changed them, its next reconcile sets `agent-platform.giantswarm.io/organization` back to the organization's name and removes `agent-platform.giantswarm.io/space` (see "The public namespace" for the namespace that carries it). It patches these two labels only, and only when one of them differs: the labels of other writers stay. When the API server refuses that write (the agent-platform chart's admission policy refuses the operator's write to a namespace that lost the organization label), the organization is `AgentPlatformReady=False NamespaceLabelsRefused`, the operator writes nothing more in that namespace, and it does not retry until the organization or one of its namespaces changes, or the sync period. The same chart admits that label edit to the operator only (`agent-platform-organization-labels`, which holds a cluster-admin too), so the way out is a cluster-admin who restores the label while that policy's binding is lifted, or an agent-platform chart that admits the operator's write.

The right to manage `Organization` objects is bound by the installation: it binds `agent-platform:organizations-admin` for the whole cluster. The operator writes no binding for it.

In the namespace the operator keeps, from the first reconcile on:

- the network policies `networkPolicy.names`, copied from `platformNamespace`;
- the agent chart's OCIRepository (`agentChart.*`), named after the chart (`agent`). Every reconcile resets its `spec.url`, `spec.interval` and `spec.ref` to `agentChart.*` (other fields and labels stay). A move of `spec.ref` to a higher major (`2.x` to `3.x`) waits per organization until agent-manager's migrate sets `agent-platform.giantswarm.io/agent-chart-ready-major` to the new major on the report ConfigMap (`agentChart.migrationReport`), with `agent-platform.giantswarm.io/agent-chart-ready-releases` naming every HelmRelease on the source and `agent-platform.giantswarm.io/agent-chart-ready-release-versions` recording each one's UID and `metadata.generation` as the run left it. A release recreated under the same name or whose spec changed after the run (or a mark without the versions) holds the move, naming the release, until migrate runs again; an organization with no HelmRelease on the source moves at once. While it waits the organization is not Ready (`ChartSourceHeld`) and is rechecked every `agentChart.migrationPoll`. A range of no release major (a pre-release alone) or of several (`>=2.6.0`) creates and moves no source: `ChartRangeInvalid`. Organizations do not pin their own chart version;
- the Helm ServiceAccount `helmReleaseServiceAccount`, which the organization's HelmReleases run as, with a RoleBinding to the ClusterRole `agent-platform-tenant-flux`;
- the RoleBinding `organization-admins`, which binds the ClusterRole `agent-platform:admin` to the Users and Groups of the organization's `spec.admins`, in their order. It follows the list while the Agent Platform is on, and an edit of it is reverted. With no admins the operator empties its binding and deletes it (emptied first, so a finalizer that holds the binding keeps no access), the organization has no such binding, and that is no error: the platform team manages the organization. A RoleBinding `organization-admins` that the operator did not write is left as it is, and the organization is `AgentPlatformReady=False NameTaken` while it has admins. The operator writes no binding in other namespaces from the list (no `cluster-admin`);
- the ResourceQuota `agent-platform-organization-objects` on object counts (`objectQuota`), so one organization cannot flood the API server with objects;
- in commit mode, the RoleBinding `organization-flux` that binds the organization's Flux ServiceAccount to `commitMode.clusterRole` (`agent-platform:organization-flux`).

## The public namespace

Every organization with the Agent Platform enabled also gets its **public namespace** `public-agents-<name>`, from the first reconcile, with no switch: there every person on the installation runs its agents and uses its MCP servers, and only the organization's admins write. It carries these labels, and never the KaaS label `giantswarm.io/organization`, on which rbac-operator binds `cluster-admin`:

| Label | Value |
| --- | --- |
| `agent-platform.giantswarm.io/organization` | the Organization's name |
| `agent-platform.giantswarm.io/organization-uid` | the Organization's UID |
| `agent-platform.giantswarm.io/space` | `public` |

A namespace is public only with `space: public`: the organization namespace carries no `space` label. The rules of the organization namespace hold: the operator writes only a namespace that carries the organization's UID (`NameTaken` otherwise), it brings the labels back as there (`space: public` here, removed there; `NamespaceLabelsRefused` when the API server refuses it), and it keeps there the same objects (the network policies, the OCIRepository, the Helm ServiceAccount, the `additionalRoleBindings`, the ResourceQuota and, in commit mode, the RoleBinding `organization-flux`), with two bindings of people:

- `organization-admins`: `agent-platform:admin` for the subjects of `spec.admins`, as in the organization namespace;
- `agent-platform:everyone`: the ClusterRole `agent-platform:platform-user` for the installation's "everyone" (`publicNamespace.everyone`, the agent-platform chart's `tenants.platform.users`). It follows the value, and an edit of it is reverted. With the value empty the operator keeps no such binding.

The operator copies no member binding there, so only the admins publish. Of the curated copies, the public namespace gets the Harnesses and the WorkerPool, and no Agent, AgentTemplate or RemoteMCPServer: every organization has the curated Agents in its organization namespace, on its own key (see "Curated copies").

## Commit mode

With `commitMode.sourceRef.name` (it needs `erasure.fluxNamespace`), an organization's contents (agents, models, connectors, egress, members) come from git. The operator keeps, for each organization, beside the installation's Flux source in `erasure.fluxNamespace`:

- a ServiceAccount, the organization's Flux ServiceAccount, bound only in the organization namespace, by the RoleBinding `organization-flux`;
- a Kustomization that applies the organization's path (`commitMode.path`, `{name}` replaced) from the source `commitMode.sourceRef`, decrypted with the SOPS key `commitMode.decryptionSecret`, into the organization namespace (`targetNamespace`) as that ServiceAccount (`serviceAccountName`, which Flux impersonates). A merged file that writes outside the organization namespace is refused. The Kustomization prunes (`prune: true`), waits on deletion until what it applied is gone (`deletionPolicy: WaitForTermination`) and is never suspended (`suspend: false`). An edit of it is reverted.

Both are named after the organization namespace (`agents-payments`). The public namespace gets a second pair, named after it (`public-agents-payments`), so every organization Kustomization starts with `agents-` or `public-agents-`. Its Kustomization applies the subdirectory `public` of the organization's path (`<commitMode.path>/public`) into the public namespace (`targetNamespace`), as its own Flux ServiceAccount, bound by the RoleBinding `organization-flux` of the public namespace only. Each Flux identity so writes one namespace. That subdirectory must exist in git, with a `kustomization.yaml` (empty is fine), or the public Kustomization is not `Ready` ("path not found"). The organization path's own Kustomization must not take in `public/`: agent-manager writes a `kustomization.yaml` that lists the organization's files, and Flux generates one that includes every subdirectory where there is none. All four carry `agent-platform.giantswarm.io/organization-uid: <uid>` and `agent-platform.giantswarm.io/organization-object: flux`. The operator deletes the Kustomizations first and the ServiceAccounts last. Keep `commitMode.path` outside what the installation's Kustomization applies, or the installation's identity applies the organization's files too. No controller-wide Flux multi-tenancy flag is needed.

Every organization's Kustomization decrypts with the installation's SOPS key, as every other manager writing to the installation's repository does. A file merged into an organization's path can therefore carry ciphertext copied from elsewhere in the repository, which Flux decrypts into the organization namespace. A `kustomization.yaml` in an organization's path can also list a file of another path (`../`), which the same key decrypts. A Flux source or a SOPS key per organization, which closes this, is tracked in giantswarm/agent-platform-operator#15. Until then the control is platform review of every merge into an organization's path, through CODEOWNERS of the installation repository that an organization's admin cannot change, never that organization's admin alone: agent-manager#292 (slice 11, the repository layout) owns it. A CI check in the installation repositories that refuses `..` in an organization's `kustomization.yaml` is giantswarm/giantswarm#39013. The agent-platform chart's ClusterRole `agent-platform:organization-flux` says the same.

## Curated copies

With `curated.enabled` (it needs `snapshots.bucket`), the operator also keeps read-only copies of the curated objects of `platformNamespace` in every organization namespace:

- the Harnesses `spec.capabilities.agentPlatform.harnesses` names, with `substrate.workerPoolRef` set to the namespace's pool, `substrate.snapshotPolicy.location` set to `s3://<bucket>/<uid>/<harness>` (`s3://<bucket>/<uid>/public/<harness>` in the public namespace, inside the prefix that cleanup deletes), `kagent.memory` removed, and no compaction summarizer model (compaction uses the agent's own model);
- the WorkerPool `curated.workerPool` with the ServiceAccount its workers run as, and the placement labels `kagent.dev/worker-pool-name` and `kagent.dev/worker-pool-namespace`;
- the Agents and AgentTemplates labelled `agent-platform.giantswarm.io/curated: "true"` whose references are met (see "The reference rule" below), with the template's `modelConfig` set to the organization's default ModelConfig, or removed while there is none;
- the RemoteMCPServers labelled `agent-platform.giantswarm.io/curated: "true"` that the tools of those Agents and templates name: the muster server the curated Agents reach their tools through;
- the EgressPolicies labelled `agent-platform.giantswarm.io/curated: "true"` that take no credential from a Secret: the installation's egress offerings (a person's ChatGPT login, a forge's credentials), which the namespace's own Agents pick by name in `egressPolicyRefs` (an Agent refers only to an EgressPolicy of its own namespace).

The public namespace gets the Harnesses, the WorkerPool and the EgressPolicies. `AgentPlatformDefaultModelConfigured` is of the organization namespace, where the curated Agents run.

**The reference rule**: a curated Agent or AgentTemplate is copied only when every object it refers to is a curated copy in the organization namespace too: its Harness must be in `spec.capabilities.agentPlatform.harnesses`, and every AgentTemplate, RemoteMCPServer and EgressPolicy it refers to must carry the curated label. Otherwise it is left out, and a copy made before goes. [docs/curated-copies.md](docs/curated-copies.md) has the full rule and why.

A copy carries its source's `kagent.dev/` labels (`kagent.dev/discovery: disabled` on the muster server), and no other label of the source.

**The worker replica rule**: the WorkerPool copy runs the warm workers that the organization uses, so an agent's first start can build its golden snapshot without a person setting a number. The rule applies to each of the two namespaces on its own use, its own ModelConfigs, Agents and sessions, so an empty public namespace runs no worker:

| State of the organization | Warm workers |
|---|---|
| No ModelConfig (of any name) in the organization namespace, or no Agent and no session | 0 |
| A ModelConfig and one Agent or more (a curated copy counts) | `spec.capabilities.agentPlatform.workers.replicas`, 1 when it is not set |
| A ModelConfig and a session, but no Agent | `spec.capabilities.agentPlatform.workers.replicas`, 1 when it is not set |
| `AgentPlatformOrphaned` is `True` | 0 |
| Deleted | `spec.capabilities.agentPlatform.workers.replicas` until its sessions are gone, whatever else holds, then 0 (see "Organization cleanup") |

Any Agent of the organization namespace counts, not only one from git: its creation and its deletion reconcile the organization. A session keeps the workers after the last Agent goes, because kagent needs a worker to suspend a session's actor. The operator lists the sessions through kagent (`kagent.target`, as cleanup does) only while the namespace holds a ModelConfig and no Agent, and only up to the first one; kagent keeps a session of an Agent that is gone until someone deletes it, so such a session keeps the workers (`spec.capabilities.agentPlatform.workers.replicas`). Nothing tells the operator that a session went: the pool goes to 0 at the next reconcile, within the sync period (`syncPeriod`, 10 minutes by default). While the operator cannot read the Agents or the sessions, the pool runs `spec.capabilities.agentPlatform.workers.replicas` and the organization is `AgentPlatformReady=False` with the error. There is no hold: when an Agent that never had a session is the last to go, the pool goes to 0 at once, and the next Agent starts a worker again.

A copy follows its source: a change in `platformNamespace`, a move of the default mark, or a change of `spec.capabilities.agentPlatform.harnesses` re-copies it into every organization it concerns. A copy whose source is no longer curated for the organization goes. An edit of a copy is reverted. The copies carry `agent-platform.giantswarm.io/organization-object: curated`, which the admission policy that refuses edits to them selects, and `agent-platform.giantswarm.io/copied-from: <platformNamespace>/<name>`.

The operator labels what it writes with `agent-platform.giantswarm.io/organization-object` and `app.kubernetes.io/managed-by: agent-platform-operator`. It never changes or deletes an object without that label, except what cleanup deletes in a deleted organization's namespace and the agent chart's OCIRepository it adopts in `platformNamespace` (below).

## The platform public namespace

With `platformPublicNamespace.name` (`public-agents`; it needs `curated.enabled`), the operator keeps one more target of the curated copies, without an Organization: the namespace of the agents the Agent Platform itself offers to every person, apart from `platformNamespace`. It is not an organization's public namespace (`public-agents-<name>`): no organization owns it and it has no status. The operator keeps there copies of the Harnesses `platformPublicNamespace.harnesses` names (snapshots at `s3://<bucket>/public-agents/<harness>`), of the curated WorkerPool with its ServiceAccount (`platformPublicNamespace.workers.replicas` workers while the namespace holds a ModelConfig and an Agent or a session, else 0) and of the network policies, and the agent chart's OCIRepository. It writes no Agent, AgentTemplate or RemoteMCPServer copy and no binding there, and does not create the namespace. Its state shows as Events regarding the Namespace and as the metric `agent_platform_operator_public_namespace_ready`. [docs/platform-public-namespace.md](docs/platform-public-namespace.md) has the details.

## The platform namespace's chart source

With `agentChart.ociUrl` set, the operator also keeps the agent chart's OCIRepository in `platformNamespace` (`kagent`), as in an organization namespace: a platform editor may only read OCIRepositories, so the first agent there needs the operator's. An existing source agent-manager created is adopted in place; a move across a chart major is left to agent-manager's migrate. Its state shows as Events regarding the Namespace and as the metric `agent_platform_operator_platform_namespace_ready`. [docs/platform-namespace.md](docs/platform-namespace.md) has the details.

<a id="erasure"></a>

## Organization cleanup

Organization deletion requests removal; organization cleanup removes the resources it leaves behind. See the [glossary](GLOSSARY.md) for the lifecycle terms. Cleanup does not promise a secure wipe of storage media or removal of retained session metadata.

Every `Organization` with the Agent Platform enabled carries the finalizer `agent-platform.giantswarm.io/erasure`, also when the operator finds the switch off. When it is deleted, the operator cleans up in this order, each step over both namespaces (the organization namespace and the public namespace) before the next, and removes the finalizer only after the last step:

1. **Workloads**: it deletes the organization's Flux Kustomizations and waits until they are gone, then deletes the HelmReleases left in its namespaces (all of them where there is no Kustomization) and their Agents (the curated copies, and Agents written outside git), and waits until they are gone.
2. **Sessions**: it lists every creator's sessions of each namespace's Agents, Agents already gone included, through the kagent controller (`kagent.target`): kagent lists every namespace's sessions and the operator keeps those whose Agent reference is in one of the organization's namespaces, and deletes each, until none is left (a session with a running turn or a lifecycle operation in progress is deleted at a later look), then waits until kagent lists no Substrate actor (`ListSubstrateActors`) in either of the organization's atespaces (the namespaces' names). The sessions of the public namespace are also those of people who are not members.
3. **Snapshots**: it deletes every object under `status.capabilities.agentPlatform.snapshotPrefix`, which holds the public namespace's snapshots too, and again after `erasure.snapshotDelay` (default 5m, Substrate's default actor workflow deadline), for an upload that started before the last actor went.
4. **Namespace**: it deletes both namespaces and waits until they are gone.
5. **OutsideObjects**: it deletes the organization's Flux ServiceAccounts beside the installation's Flux source, and waits until they are gone.
6. It removes the finalizer.

While cleanup runs, `AgentPlatformErasing` is `True` with the step as its reason (`Workloads`, `Sessions`, `Snapshots`, `Namespace` or `OutsideObjects`), and `AgentPlatformReady` is `False` with reason `Deleting`; the message of both names the step and a failure. A failing step is retried with backoff; a step that waits looks again every `erasure.pollInterval`. An organization created again with the same name gets a new UID, so a new snapshot prefix and Flux objects; its namespace has the same name, created again once the old one is gone.

The operator finds the organization's Flux Kustomization and Flux ServiceAccount in the namespace of the installation's Flux source (`erasure.fluxNamespace`, the agent-platform chart's `agentPlatformOrganizations.fluxNamespace`) by the label `agent-platform.giantswarm.io/organization-uid: <uid>`, the label the agent-platform chart's admission policy holds the operator's writes there to. It looks nowhere else: the label in another namespace names nothing the operator created. Without `erasure.fluxNamespace` there are none.

The operator keeps its progress in its conditions: the step is the reason of `AgentPlatformErasing`, and the time of the first deletion of the snapshot prefix is the `lastTransitionTime` of `AgentPlatformSnapshotsErased`, which turns `True` then (to the second, rounded up); the second deletion waits `erasure.snapshotDelay` from it. The prefix it deletes is the one `status.capabilities.agentPlatform.snapshotPrefix` recorded: the `Organization` CRD must hold that field, or the API server drops it.

kagent must authorize cross-creator session deletion for a caller granted `delete` on `sessions.api.kagent.dev` cluster-wide ([giantswarm/kagent-extensions#27](https://github.com/giantswarm/kagent-extensions/issues/27)). Without it kagent answers NotFound for another creator's session, and cleanup stops at the Sessions step and reports kagent's error in the condition.

Existing interface names retain `erasure` for compatibility: Helm values under `erasure`, the finalizer, status fields and the `--snapshot-erase-delay` and `--erasure-poll-interval` flags configure or report organization cleanup.

The operator calls kagent's SessionService and SystemService (`kagent.api.v1`) as its own ServiceAccount, with a projected token of kagent's audience (`kagent.audience`): kagent must admit it as a machine caller with cluster-wide `list` and `delete` on `sessions.api.kagent.dev` and cluster-wide `list` on `substrateactors.api.kagent.dev`. With a narrower `list` kagent leaves actors out instead of refusing, and a namespace that still has actors can look empty. The operator does not call Substrate itself. It deletes snapshots with the AWS SDK's default credentials: on a management cluster, the IRSA role in `serviceAccount.annotations`. The agent-platform chart renders that role and the kagent grant.

## Sessions of deleted Agents

kagent sets no finalizer on an Agent: when an Agent is deleted, kagent retires its definition and keeps its sessions on their pinned revisions. With `sessionSweep.enabled` (the default) and `kagent.target`, the operator ends them. Every `sessionSweep.interval` (default 1m), on the elected leader, it lists every creator's sessions through kagent (`ListSessions` with `all_creators`), then the Agents of every namespace (`kagent.apiVersion`, from the API server, page by page), and deletes each session whose Agent UID, the `metadata.uid` of the Agent its revision was pinned from, matches no Agent (`DeleteSession` without `force`). An Agent deleted and re-created under the same name gets a new UID, so the old Agent's sessions go and the new one's stay. Forks of a deleted Agent's sessions carry its UID and go too. A session kagent records no Agent UID of is left alone.

A pass tries at most `sessionSweep.maxDeletesPerPass` (default 100) deletes; the next pass goes on after the last session tried, so sessions that cannot be deleted do not hold up the others. kagent refuses to delete a session with a running turn (`FailedPrecondition`) or a lifecycle operation in progress (`Aborted`): it is deleted at a later pass. A listing that fails deletes nothing. kagent must allow the operator to delete another creator's session (see "Organization cleanup"); while it does not, it answers NotFound, and a session that is still listed and not found again fails the pass. The sweep deletes no checkpoint: kagent lists and deletes a checkpoint for its creator only.

Each pass is logged (`session-sweep`), and each delete with the session, the Agent's namespace, name and UID. Metrics:

| Metric | Meaning |
| --- | --- |
| `agent_platform_operator_session_sweep_runs_total{result}` | Passes: `success`, or `error` when a listing or a delete failed, or a session was not found a second time. |
| `agent_platform_operator_session_sweep_sessions_found` | Sessions of deleted Agents the last pass found. |
| `agent_platform_operator_session_sweep_deletes_total{result}` | Deletes: `deleted`, `busy` (retried next pass), `not_found` (gone, or kagent refuses the operator another creator's session) or `failed`. |
| `agent_platform_operator_session_sweep_last_success_timestamp_seconds` | Unix time of the last successful pass. |

## Development

See [docs/development.md](docs/development.md).
