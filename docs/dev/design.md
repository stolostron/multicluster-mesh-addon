# Design

> This document describes the **target design**, not the current implementation.
> See the [Phased Approach](#phased-approach) section for implementation status.

## Table of Contents

- [Overview](#overview)
- [Architecture](#architecture)
- [Scope](#scope)
- [Supported Topologies](#supported-topologies)
- [Custom Resource](#custom-resource)
- [Cluster Selection](#cluster-selection)
- [Operator Lifecycle](#operator-lifecycle)
- [Control Plane Namespace](#control-plane-namespace)
- [Trust Distribution](#trust-distribution)
- [Endpoint Discovery](#endpoint-discovery)
- [Lifecycle Events](#lifecycle-events)
- [Phased Approach](#phased-approach)

## Overview

The OCM Service Mesh Add-on automates multi-cluster Istio service mesh setup via [OCM]. It manages the `MultiClusterMesh` custom resource on the hub cluster to orchestrate two concerns across managed clusters:

1. **Trust Distribution** - Establishing mTLS trust via [cert-manager]
2. **Endpoint Discovery** - Exchanging discovery credentials via [ManagedServiceAccount]

The service mesh operator (Sail or OSSM) is a prerequisite that the user installs separately, for example via [OperatorPolicy] from the governance-policy-framework.

Without this add-on, multi-cluster mesh setup is a manual process involving certificate management and O(N^2) secret exchanges.

## Architecture

The add-on follows OCM's hub-and-spoke model:

- **Hub**: The Mesh Add-on controller watches `MultiClusterMesh` resources and creates [ManifestWorks][ManifestWork], orchestrates cert-manager and ManagedServiceAccount
- **Spoke** (managed clusters): Receives ManifestWorks from the hub, runs the service mesh operator and Istio control plane

A [ClusterManagementAddOn] resource is deployed to register this addon with OCM's addon manager, but the addon uses manual installation strategy and does not leverage the framework's lifecycle management features (auto-deployment, per-cluster enable/disable via `ManagedClusterAddOn`).

```mermaid
flowchart TD
    subgraph Hub Cluster
        mesh([MultiClusterMesh]) --> addon[Mesh Add-on]
        addon --> cert(["Certificate
        (per cluster)"])
        cert --> certmanager[cert-manager]
        addon --> msa(["ManagedServiceAccount
        (per cluster, per mesh)"])
        certmanager --> casecret(["Secret
        (intermediate CA, per cluster)"])
        msa -.->|"token synced
        back by OCM"| tokensecret(["Secret
        (MSA token, per cluster)"])
        addon --> mw_cpns(["ManifestWork
        (control plane namespace)"])
        addon --> mw_reader(["ManifestWork
        (istio-reader RBAC, per mesh)"])
        casecret --> mw_cacerts(["ManifestWork
        (cacerts)"])
        addon --> mwrs(["ManifestWorkReplicaSet
        (per mesh)"])
        tokensecret --> mwrs
        mwrs --> mw_remote(["ManifestWork
        (all remote secrets, per target cluster)"])
    end

    subgraph Managed Cluster
        agent[Work Agent - OCM] --> cpns(["Namespace
        (control plane)"])
        agent --> cacerts(["Secret
        (cacerts)"])
        agent --> reader_rbac(["ClusterRole + ClusterRoleBinding
        (istio-reader)"])
        agent --> remotesecret(["Secret
        (remote secret, per peer)"])
    end

    mw_cpns --> agent
    mw_reader --> agent
    mw_cacerts --> agent
    mw_remote --> agent

    subgraph Legend[Legend #40;colors show managing component#41;]
        L1([Resource]) ~~~ L2[Component]
        C1[Mesh Add-on]:::addon ~~~ C2[cert-manager]:::certmgr ~~~ C3[OCM]:::ocm
    end

    %% fake link to make legend centered
    cacerts ~~~ Legend

    style Legend fill:#d0d0d0,stroke:#999,color:#333
    style C1 stroke:none
    style C2 stroke:none
    style C3 stroke:none

    %% Mesh Add-on managed (blue)
    classDef addon fill:#dbeafe,stroke:#3b82f6,color:#1e3a5f
    class addon,mesh,mwrs addon

    %% cert-manager managed (green)
    classDef certmgr fill:#d1fae5,stroke:#10b981,color:#064e3b
    class certmanager,cert certmgr

    %% OCM managed (orange)
    classDef ocm fill:#ffedd5,stroke:#f97316,color:#7c2d12
    class agent,msa,mw_cpns,mw_reader,mw_cacerts,mw_remote ocm

```


## Scope

### What the add-on does (Plumbing)

- Creates the control plane namespace on managed clusters (auto-derived, unique per mesh)
- Distributes intermediate CA certificates for mTLS trust
- Exchanges discovery tokens between peer clusters
- Handles lifecycle events (cluster add/remove, mesh creation/deletion)

### What the add-on does not do (Configuration)

- Does not install the service mesh operator (the user installs it via [OperatorPolicy] or equivalent)
- Does not create or manage Istio custom resources (the user or GitOps owns this)
- Does not patch existing Istio CRs on spoke clusters (this would conflict with ArgoCD/GitOps reconciliation)
- Does not enforce control plane version consistency across clusters
- Does not deploy monitoring, observability, or application workloads
- Does not create AuthorizationPolicies or other application-level security config
- Does not integrate with ACM addon lifecycle (enable/disable via `ManagedClusterAddOn` and such)
- Does not adopt pre-existing mesh deployments (brownfield)

## Supported Topologies

The MVP supports the [Multi-Primary Multi-Network] mesh topology. This aligns with OCM's model where each cluster runs its own control plane. Support for other topologies (e.g., Primary-Remote, External Control Plane) can be added with backwards-compatible API changes.

### Network Partitioning

In a multi-network mesh, each cluster's control plane namespace must be labeled with `topology.istio.io/network` so that istiod knows which network the cluster belongs to.
The controller reads this label from the `ManagedCluster` object on the hub.
If the label is not set, the controller falls back to using the cluster name as the network identifier.

```bash
kubectl label managedcluster cluster1 topology.istio.io/network=network-a
kubectl label managedcluster cluster2 topology.istio.io/network=network-b
```

## Custom Resource

`MultiClusterMesh` is a namespaced resource. The namespace provides tenant isolation on the hub.
The resource name (`metadata.name`) must be a DNS label: lowercase alphanumeric characters or `-`, starting and ending with an alphanumeric character, and at most 63 characters.
Custom resource names are otherwise DNS subdomains, which allow dots, but this name is embedded in the control plane namespace.
The mesh name is also the SPIFFE trust domain, so the trust domain is limited to a DNS label as well.

### Key Fields

| Field | Required | Description |
|-------|----------|-------------|
| `spec.placementRef.name` | Yes | Name of the [Placement] defining cluster membership. Must be in the same namespace as the mesh. |
| `spec.security.trust.certManager.issuerRef.name` | No | cert-manager Issuer name for Root CA |
| `spec.security.trust.certManager.issuerRef.kind` | No | Kind of the cert-manager issuer (`Issuer` or `ClusterIssuer`, default: `Issuer`) |
| `spec.security.discovery.tokenValidity` | No | ManagedServiceAccount token lifetime (default: `360h`, minimum value: `10m`) |
| `status.controlPlaneNamespace` | (status) | Auto-derived control plane namespace (see [Control Plane Namespace](#control-plane-namespace)) |

### Example

```yaml
apiVersion: mesh.open-cluster-management.io/v1alpha1
kind: MultiClusterMesh
metadata:
  name: prod-mesh
  namespace: mesh-team-a
spec:
  placementRef:
    name: mesh-placement
  security:
    trust:
      certManager:
        issuerRef:
          name: mesh-root-issuer
          kind: Issuer
    discovery:
      tokenValidity: "168h"
```

## Cluster Selection

The add-on uses OCM [Placement] for cluster selection. The user creates a `Placement` resource in the same namespace as the `MultiClusterMesh`, and the mesh references it via `spec.placementRef.name`. The controller reads the resulting [PlacementDecision] resources (labeled with `cluster.open-cluster-management.io/placement={name}`) to determine which clusters to target.

This design gives the user full control over cluster selection using Placement's rich scheduling capabilities: label selectors, cluster sets, tolerations, priority-based scheduling, spread policies, etc. The add-on is agnostic to how clusters are selected - it simply reads the decisions.

Multiple meshes can target overlapping clusters. Their certificates, discovery tokens, RBAC, and control plane namespaces are scoped to their hub namespace/name identity. Trust domains are derived only from the mesh name, so meshes with the same name in different hub namespaces share a trust-domain string. Separate resource identities alone do not provide workload trust or service-discovery isolation; users configure issuers and Istio discovery selectors accordingly.

Plumbing resources (ManifestWorks, ManagedServiceAccounts, Certificates) use a deterministic naming strategy scoped to the owning mesh, so that multiple meshes on the same cluster don't collide.

The controller lists decisions by Placement-name label in the mesh namespace, deduplicates their cluster names, and sorts them.
It compares the deduplicated set size with `Placement.status.numberOfSelectedClusters`.
A mismatch means OCM is still writing the `PlacementDecision` objects, because it updates the count only after every object is written. A mesh that has not yet become ready reports `PlacementDecisionPending` while the counts disagree; a mesh already reporting `Ready=True` keeps that condition, so a brief rescheduling gap does not flap readiness.
The reconcile returns without changes, and the `PlacementDecision` and `Placement` watches re-trigger once the counts converge.

A deduplicated set that matches the count can still be a mixed snapshot.
While OCM redistributes decisions, a cluster moving between `PlacementDecision` objects is temporarily absent from the observed set, and a cluster added in the same transition can keep the set size equal to the stale count.
Deletion is therefore deferred.
A cluster that leaves the observed set gets the per-cluster `PlacementSelected=False` condition with reason `RemovalPending`, keeps its resources, and stays in the effective membership passed to cleanup for a fixed removal grace period of 30 seconds.
If it reappears, the condition clears and the removal is cancelled.
If it stays missing past the grace period, the controller deletes its resources and prunes its `clusterStatus` entry.
The reconcile requeues at the earliest pending deadline, so deletions fire without further events.
Mesh deletion bypasses the grace period.
The finalizer deletes labeled resources directly.

Residual: the grace window lives in the persisted `status.clusterStatus`, so a cluster whose entry is missing is not protected.
The entry can be missing because the cluster joined within informer cache lag of the status write, because the status write failed, or because the Placement was deleted and recreated, which clears the status.
If the Placement controller stalls mid-write for longer than the grace period, a mixed snapshot can still delete a valid member's resources.
The grace period narrows the upstream window.
It does not eliminate it.
The real fix belongs in OCM, tracked in [ocm#1346]: a decision revision on `Placement.status` stamped on every `PlacementDecision`, with consumers waiting for all objects to match it.

Selected names and resolved ManagedCluster objects are tracked separately.
Resource creation and remote-secret updates use resolved objects.
Existing remote-secret manifests are retained for selected clusters until replacements can be built, including when their ManagedCluster objects, API endpoints, or discovery tokens are not yet available.
If no manifest exists yet, creation waits until these prerequisites are available.
Cleanup and status pruning use the effective membership, observed names plus clusters pending removal inside the grace period, preserving resources for a missing ManagedCluster until its name leaves the decisions and the grace period expires.
Readiness uses the resolved objects, so a partially missing selection is not currently reflected as an unready member.

Placement and PlacementDecision events enqueue meshes using a namespace-scoped field index on `spec.placementRef.name`. ManagedCluster events find affected meshes from their labeled ManifestWorks. The addon also watches mesh-labeled Secrets and ManagedServiceAccounts, addon-managed ManifestWorks, generation changes to owned Certificates, and all changes to owned ManifestWorkReplicaSets, so external edits and deletions are repaired promptly.

## Operator Lifecycle

The service mesh operator (Sail or OSSM) is a **prerequisite** that the user installs before creating a `MultiClusterMesh`. The add-on does not manage operator installation.

The recommended approach is to use [OperatorPolicy] from the OCM governance-policy-framework. This gives the user full control over operator versions, upgrade channels, and approval modes, while ACM handles distribution to managed clusters via the same Placement-based targeting.

See [samples/operator-policy-sail.yaml](../../samples/operator-policy-sail.yaml) and [samples/operator-policy-ossm.yaml](../../samples/operator-policy-ossm.yaml) for ready-to-use examples.

### Why externalized

The operator is a cluster-scoped singleton shared across meshes. Managing it inside the add-on introduced complex collision detection (between meshes and with pre-existing operator installations) and tightly coupled the add-on to OLM internals. Externalizing it to OperatorPolicy:

- Eliminates inter-mesh operator conflict detection
- Gives the user explicit control over operator versions and upgrade policies
- Leverages ACM's policy engine for compliance reporting and remediation
- Decouples the add-on from OLM, making it work with any operator installation method

## Control Plane Namespace

The control plane namespace is auto-derived from the mesh identity using a deterministic formula:

```
istio-system-{meshName truncated to 39 characters}-{SHA-256(meshNamespace/meshName)[:10]}
```

The mesh name is cut at 39 characters so the full namespace stays within 63 characters.

The formula provides:

- The result is always at most 63 characters (Kubernetes namespace name limit)
- The result is a DNS label
- The hash includes both the hub namespace and name, so same-name meshes in different namespaces normally receive different spoke namespaces
- No user-configurable control plane namespace

The derived namespace is reported in `status.controlPlaneNamespace` after the first reconciliation.

The controller creates the namespace on each managed cluster via ManifestWork.
The namespace is labeled with `topology.istio.io/network` (the cluster's network identity for istiod, see [Network Partitioning](#network-partitioning)) and with `mesh.open-cluster-management.io/mesh-name` and `mesh.open-cluster-management.io/mesh-namespace` for identification.

The namespace ManifestWork is owned by the mesh, not shared across meshes.
Deleting the mesh deletes the namespace and everything in it on the spoke, including any Istio control plane resources the user deployed there.
Users should be aware that removing a mesh will clean up the entire control plane namespace on each cluster.

## Trust Distribution

Trust distribution requires [cert-manager] to be installed on the hub cluster. The user is responsible for setting up cert-manager and creating the `Issuer` or `ClusterIssuer` resource that acts as the Root CA.

The add-on implements Istio's [Plug-in CA] pattern:

1. A cert-manager `Issuer` or `ClusterIssuer` acts as the Root CA (user-provisioned)
2. The add-on creates per-cluster `Certificate` resources, yielding intermediate CAs
3. Intermediate CAs are distributed to managed clusters as `cacerts` secrets in the control plane namespace
4. The root CA private key never leaves the hub

The trust domain is derived from the mesh name (one trust domain per mesh, not per cluster).
Because the mesh name must be a DNS label, the trust domain cannot contain dots. A value such as `cluster.local` is not a valid mesh name.
The controller encodes the trust domain in the certificate's subject organization and SPIFFE URI, with the CN set to `Istio CA`.
The user must configure the matching `trustDomain` in their Istio CR.
All clusters in a mesh share the same trust domain, so workloads can authenticate across clusters without additional configuration.

Certificate rotation is handled automatically by cert-manager. Updated certificates are propagated to clusters when they change.

Deleting a Certificate does not explicitly delete its hub Secret. cert-manager retains that Secret by default; installations using `--enable-certificate-owner-ref` can garbage-collect it with the Certificate. Reselecting a cluster can reuse valid retained material and does not guarantee a fresh intermediate CA. See [cert-manager Secret cleanup][cert-secret-cleanup].

### Trust Status

Each resolved cluster appears in `status.clusterStatus`.
Existing entries remain while their names stay selected, even if their ManagedCluster objects are missing.

When trust is configured (`spec.security.trust`), controller reports per-cluster `TrustDistributed` condition:

| Status | Reason | When |
|---|---|---|
| False | `CertificatePending` | CA certificate has not been issued yet |
| False | `DistributionPending` | Latest trust material has not yet been distributed to cluster or is unavailable |
| True | `Distributed` | Latest trust material is distributed and available on cluster |

Mesh-level `Ready` requires `DiscoveryDistributed=True` for every resolved cluster, and `TrustDistributed=True` for every cluster when trust is configured.
This lets users wait for intermediate CA distribution before starting istiod, which otherwise can fall back to self-signed CA and break cross-cluster mTLS.
During certificate rotation, affected cluster reports `DistributionPending` until updated trust material is distributed and available.
Mesh reports `Ready=False` while any cluster is pending.
This status tracks distribution of latest desired trust material; existing traffic can continue using valid older material.
When trust is unconfigured, `TrustDistributed` is omitted.
Removing issuer clears existing trust conditions, including retained entries for missing ManagedClusters.

## Endpoint Discovery

For multi-primary mesh topologies, each control plane needs API access to its peers. The add-on automates this using [ManagedServiceAccount]:

1. Creates a `ManagedServiceAccount` per cluster per mesh, yielding short-lived tokens and a `ServiceAccount` on the clusters.
2. Grants each `ServiceAccount` on each cluster an istio-reader `ClusterRole` and `ClusterRoleBinding` (per-mesh, cleaned up with the mesh) so it has the read permissions Istio's remote endpoint discovery needs
3. Constructs kubeconfig-style remote secrets from these tokens
4. Distributes remote secrets to all peer clusters in the mesh via [ManifestWorkReplicaSet], using the same Placement referenced by the mesh
5. Token rotation is handled automatically by the OCM platform
6. When a cluster is removed from the mesh, its MSA is deleted and its remote secrets are removed from all peers after the removal grace period

### Discovery Status

Controller reports per-cluster `DiscoveryDistributed` condition that tracks the distribution of endpoint discovery resources:

| Status | Reason | When |
|---|---|---|
| False | `NoAPIEndpoint` | The cluster has no API endpoint configured |
| False | `TokenPending` | The managed-serviceaccount addon has not created the cluster's token secret yet |
| False | `DistributionPending` | Discovery resources are pending distribution or unavailable |
| True | `Distributed` | Discovery resources are distributed and available |

Distribution covers all clusters selected by the mesh's `Placement`.
A cluster must have an API endpoint and its remote secret included in the `ManifestWorkReplicaSet` template.
Until the managed-serviceaccount addon creates the cluster's token secret, no remote secret is built and the condition reports `TokenPending`.
During token rotation, discovery status is reported as pending until updated credentials reach every selected cluster.
The status can briefly lag while OCM reconciles distribution.

Its istio-reader `ManifestWork` must report `Applied=True` for the current generation and `Available=True`.
Remote-secret distribution requires the `ManifestWorkReplicaSet` to report both `PlacementRolledOut=True` and `ManifestworkApplied=True`.

Each remote secret has a CEL rule reporting `Progressing=False` because secrets need no rollout after application.
This lets OCM verify current-generation application through its rollout condition, while `ManifestworkApplied` tracks availability.

## Lifecycle Events

- **Scale Up**: When a new cluster is selected by the Placement, the controller provisions the mesh plumbing for it: the control plane namespace, an intermediate CA Certificate when an issuer is set, istio-reader RBAC, a ManagedServiceAccount, and remote secrets for the current members. This is the same process as the initial mesh bootstrap, applied to the new cluster.
- **Scale Down**: When a cluster leaves the decisions and the deduplicated set matches `status.numberOfSelectedClusters`, the cluster is marked `RemovalPending` and its resources are preserved for a fixed removal grace period of 30 seconds.
  After the grace period, reconciliation requests deletion of its mesh ManifestWorks, intermediate CA Certificate, and ManagedServiceAccount, and rebuilds the ReplicaSet without its remote secret.
  A cluster that reappears within the window, for example while moving between `PlacementDecision` objects during redistribution, has its mark cleared and the removal is cancelled.
  OCM applies those changes asynchronously.
- **Empty selection**: When the Placement exists and `status.numberOfSelectedClusters` agrees with the PlacementDecisions that zero clusters are selected, the same cleanup runs for every cluster after the removal grace period.
  The grace period applies only while `status.clusterStatus` still tracks the clusters: a Placement that was deleted and recreated starts with no entries and cleans up immediately.
  Control plane namespaces, intermediate CA Certificates, cacerts, ManagedServiceAccounts, and remote secrets are deleted.
  A transient mismatch between the decision list and `status.numberOfSelectedClusters` does not trigger this cleanup.
- **Missing Placement**: If the referenced Placement does not exist, the controller reports `PlacementNotFound` and does not run cleanup. Existing plumbing stays until the Placement is created or the reference is fixed. `status.clusterStatus` is cleared while the Placement is missing.
- **Missing ManagedClusters**: Resources for names still present in decisions are retained, including their Certificates when trust remains configured. If all selected objects are missing, the mesh reports `NoClustersSelected`; this does not mean its desired membership is empty.
- **Placement resolution errors**: If fetching the Placement, listing PlacementDecisions, or resolving a selected ManagedCluster fails, the controller reports `Ready=False` with `ReconcileError` and the underlying error message, then retries with backoff. Cleanup does not run, so existing plumbing stays in place until a reconciliation completes.
- **Mesh deletion**: The finalizer requests deletion of labeled ManifestWorks and ManagedServiceAccounts and is removed after those API calls succeed. It does not wait for remote cleanup. Garbage collection removes owned Certificates and the ReplicaSet, and OCM removes the ReplicaSet's remote-secret works. User-created Placements, bindings, issuers, operators, and cluster-scoped Istio resources remain outside addon ownership.

## Phased Approach

**Phase 1 (MVP)**: "Lean" approach - the add-on handles plumbing (certificates, discovery, namespace creation).

The user is responsible for:

- Installing the service mesh operator on managed clusters (via [OperatorPolicy] or equivalent)
- Creating and managing Istio custom resources on each spoke cluster (directly or via GitOps)
- Setting `values.global.network` in the Istio CR to match the cluster's network identity (cluster name by default, or the value of `topology.istio.io/network` on the ManagedCluster if set). See [Network Partitioning](#network-partitioning).
- Enabling Istio CNI on OpenShift clusters
- Configuring `discoverySelectors` in multi-tenant environments to prevent cross-mesh service visibility
- Labeling application namespaces to match discovery selector configuration
- Creating and managing Placement resources for cluster selection

ACM policies with hub templates are the recommended approach for managing Istio configuration across clusters. See the [user guide](../user-guide.md#step-8-configure-istio) for the policy-based workflow. ArgoCD ApplicationSets are an alternative for teams already using ArgoCD.

**Phase 2 (Future)**: "Full" approach - the add-on also manages Istio custom resources centrally, automating topology configuration and enforcing consistency.

Potential additions include observability stack management and full addon framework integration (leveraging `ManagedClusterAddOn` for per-cluster enable/disable).

<!-- Reference links -->
[cert-manager]: https://cert-manager.io/
[cert-secret-cleanup]: https://cert-manager.io/docs/usage/certificate/#cleaning-up-secrets-when-certificates-are-deleted
[ClusterManagementAddOn]: https://open-cluster-management.io/docs/concepts/addon/#clustermanagementaddon
[ManagedServiceAccount]: https://open-cluster-management.io/docs/getting-started/integration/managed-serviceaccount/
[ManifestWork]: https://open-cluster-management.io/docs/concepts/work-distribution/manifestwork/
[ManifestWorkReplicaSet]: https://open-cluster-management.io/docs/concepts/work-distribution/manifestworkreplicaset/
[Multi-Primary Multi-Network]: https://istio.io/latest/docs/setup/install/multicluster/multi-primary_multi-network/
[OCM]: https://open-cluster-management.io/
[ocm#1346]: https://github.com/open-cluster-management-io/ocm/issues/1346
[OperatorPolicy]: https://open-cluster-management.io/docs/getting-started/integration/policy-controllers/operator-policy/
[Placement]: https://open-cluster-management.io/docs/concepts/content-placement/placement/
[PlacementDecision]: https://open-cluster-management.io/docs/concepts/content-placement/placement/#placementdecisions
[Plug-in CA]: https://istio.io/latest/docs/tasks/security/cert-management/plugin-ca-cert/
