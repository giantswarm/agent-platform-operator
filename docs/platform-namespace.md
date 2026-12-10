# The platform namespace's chart source

With `agentChart.ociUrl` set, the operator keeps the agent chart's
OCIRepository (`agent`) in `platformNamespace` (`kagent`), as it does in an
organization namespace and in the platform public namespace. The controller
is `platform-namespace`; there is no extra flag or value.

## Why

agent-manager creates a namespace's chart source as the caller, with the
first agent there. A platform editor (`agent-platform:editor`) may only read
OCIRepositories (giantswarm/agent-platform#1267), so a non-admin editor
cannot create the first one in `kagent`. agent-manager also removes the
source with the last agent, unless it carries the operator's label.

## Adoption

A source of that name that exists already, created by agent-manager
(labelled `app.kubernetes.io/managed-by: agent-manager`, or with no labels by
an older release), is adopted in place: the operator sets its labels
(`agent-platform.giantswarm.io/organization-object: namespace`,
`app.kubernetes.io/managed-by: agent-platform-operator`) and brings
`spec.url`, `spec.interval` and `spec.ref` to `agentChart.*`. Other labels
and spec fields stay. The object is never deleted and created again, so the
HelmReleases whose `chartRef` names it keep resolving.

A source another writer keeps is left as it is (`NameTaken`, looked at again
at `--sync-period`): one a Flux Kustomization or HelmRelease applies, one
with another `managed-by`, or one with another scope of the operator's
label.

agent-manager never deletes a chart source with the operator's label, and
its start-up `ConvergeSources` stops moving it within a major once it is
labelled `managed-by: agent-platform-operator`.

## Chart majors

agent-manager's migrate treats `kagent` as a managed namespace: it moves the
source across a chart major itself and writes no ready mark there. So the
operator moves `spec.ref` within the configured major only, never across a
major, up or down, and waits for no mark.

- A source on another major keeps its ref (labels, url and interval still
  follow) and is reported as `ChartSourceHeld` until migrate or the
  configuration brings the two to one major. A source no HelmRelease uses
  waits for migrate too, which moves it.
- A missing source is not created while releases deployed from another
  major render from it.
- A source with no semver range (a tag or digest pin) keeps its ref.

Migrate moves only a source that exists and carries a semver range, so the
last two need a person first: recreate the source on the releases' major
and then run migrate for the hop (or wait for the configuration to reach
that major), or set a semver range, which migrate does not do either.

## When the operator reconciles

At its start and every `--sync-period` (every minute with `--sync-period=0`).
A cause of not Ready is looked at again after a minute (`ChartSourceHeld`
after `agentChart.migrationPoll`), except `NameTaken`, which needs a person
and is looked at again at the sync period. There is no watch on the
OCIRepository: a deleted source returns at the next sync period.

## State

- **The metric** `agent_platform_operator_platform_namespace_ready{namespace,reason}`:
  1 while the source is kept (reason `Reconciled`), 0 otherwise, with the
  reason: `NamespaceMissing`, `NamespaceTerminating`, `NameTaken`,
  `ChartSourceHeld`, `ChartRangeInvalid`, `ChartSourceRefused` or
  `ReconcileFailed`.
- **Events** regarding the Namespace (in the namespace `default`, as for
  every cluster-scoped object), one at each change of the state only: a
  held or refused source lasts until a person or migrate acts, and the
  metric carries it meanwhile. The last state is kept in memory, so each
  operator start or leader change records the current state once more.

`ChartSourceRefused` is a write the API server refuses: the agent-platform
chart's `agent-platform-organization-operator-scope` policy, until it admits
this source (giantswarm/agent-platform#1630).
