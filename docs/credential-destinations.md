# Agent namespaces and their credential destinations

An **Agent namespace** is a namespace where agents run and send
credentials: each organization's namespace (`agents-<name>`), its public
namespace (`public-agents-<name>`) and the platform public namespace
(`public-agents`). The operator labels each one
`agent-platform.giantswarm.io/agents: "true"` and keeps that label while it
keeps the namespace. muster, credential-api and the agent-platform chart's
admission policies select the Agent namespaces by it (giantswarm/bumblebee-plans#283).

## The list

The ConfigMap `credential-destinations` of an Agent namespace says, for each
credential Secret of the namespace, where it may be sent: a comma-separated,
sorted list of destinations in the stored form of
`github.com/giantswarm/credential-api/destinations` (an HTTPS origin,
`provider:<Name>` or `endpoint:<organization>`). The agent-platform chart's
admission policy refuses an MCPServer, ModelConfig or EgressPolicy that sends
a Secret where the list does not allow it, and credential-api refuses a save
in a namespace without a list (giantswarm/credential-api#49).

When an Agent namespace has no list, the operator creates it from what the
namespace's consumers send today: muster's `MCPServer`s
(`muster.giantswarm.io`), kagent's `ModelConfig`s and `EgressPolicy`s
(`api.kagent.dev`), each read at the version the API server prefers, with the
derivation of that module. A new namespace gets an empty list. A consumer
kind the API server does not serve sends nothing. A failed read creates no
list, and the next reconcile tries again.

The operator only creates the list. A list that exists holds the decisions of
the people who confirmed destinations on credential-api's page, so the
operator never reads it past its existence, changes it or adds to it, also
when the namespace's consumers change. A list deleted by hand is created
again, from the consumers of that time, at the next reconcile.

The list carries no ownerReference, since it goes with its namespace, and none
of the operator's labels: credential-api adds to it, and the agent-platform
chart's policy on the operator's copies
(`agent-platform.giantswarm.io/organization-object`) refuses every write of
one by anyone but the operator.

## Rights and admission

The operator reads the consumers as itself: its ClusterRole gets `get` and
`list` on `mcpservers`, `modelconfigs` and `egresspolicies`, `get` on the
ConfigMaps named `credential-destinations` and `create` on ConfigMaps. RBAC
cannot name the object of a create; the agent-platform chart's
`agent-platform-credential-destinations-writers` policy holds which
ConfigMap the operator may create, and must admit the operator's create of
the list. While the API server refuses it, an organization is
`AgentPlatformReady=False` with reason `DestinationsRefused`, and the
platform public namespace is not Ready with that reason.
