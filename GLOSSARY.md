# Agent Platform organizations

The lifecycle terms shared by the organization operator, platform charts and
integration proofs.

## Language

**Organization deletion**:
An administrator's request to remove an organization, completed after its
resources have been cleaned up.
_Avoid_: Organization erasure

**Organization cleanup**:
The removal of a deleted organization's workloads, runnable sessions, actors,
snapshot objects, namespace and associated infrastructure resources.
The `Organization` status and the chart values call it erasure
(`AgentPlatformErasing`, `erasure.*`).
_Avoid_: Secure wipe

**Curated copy**:
An object in an organization namespace, an organization's public namespace or
the platform public namespace that the operator keeps equal to a curated
source of the platform namespace, apart from the rewrites for each namespace:
a Harness, the WorkerPool with its ServiceAccount, an EgressPolicy, an Agent, an
AgentTemplate or a RemoteMCPServer. Only an organization namespace gets the
Agent, AgentTemplate and RemoteMCPServer copies.
_Avoid_: Mirror

**Platform public namespace**:
The namespace `public-agents`, where the Agent Platform's own shared agents
run, apart from the platform namespace (`kagent`), which runs the kagent
components. No organization owns it, and it has no status. It is not an
organization's public namespace (`public-agents-<name>`).

**Session sweep**:
The periodic deletion, through kagent, of the sessions whose Agent no longer
exists, by the Agent's UID.
_Avoid_: Session cleanup, session garbage collection

**Orphaned organization**:
An organization absent from the settled inventory of the Flux Kustomization that
applied it (the one its ownership labels name): its `AgentPlatformOrphaned`
condition is `True`.
Orphaning prevents new work; deletion requires a separate administrative action.

**Snapshot store**:
The object storage used by the runtime to persist snapshots for suspension and
resumption. Cleanup removes the deleted organization's snapshot objects from
that same store.
