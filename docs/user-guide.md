# User Guide

End-to-end walkthrough for setting up a multi-cluster service mesh.
For a quick overview of what the addon does, see the [architecture](architecture.md).
New to OCM? See the [OCM concepts docs][ocm-concepts] for background on terms like ManagedCluster and ManifestWork.

This guide uses predefined sample manifests suitable for development and testing.
For production, use your own configurations (e.g., your organization's CA instead of the self-signed example).

> **Note:** Commands use `kubectl`. On OpenShift, `oc` is a drop-in replacement for the `kubectl` commands in this guide.

## Prerequisites

- An OCM hub cluster with managed clusters registered
- [cert-manager] installed on the hub cluster (mints per-cluster intermediate CAs for mTLS trust)
- [`ManifestWorkReplicaSet`][mwrs] feature gate enabled on the hub's `ClusterManager`

## Step 1: Install the Addon

```bash
helm repo add multicluster-mesh-addon https://stolostron.github.io/multicluster-mesh-addon
helm repo update
helm install multicluster-mesh-addon multicluster-mesh-addon/multicluster-mesh-addon \
  --namespace multicluster-mesh-system \
  --create-namespace
```

For more install options, see the [Helm chart docs](../chart/README.md).

## Step 2: Set Up Clusters

Ensure your clusters are registered as ManagedClusters with the hub:

```bash
clusteradm get clusters
```

> **Note:** `cluster1` and `cluster2` are example ManagedCluster names.
> Run `clusteradm get clusters` to list the actual names in your environment.

### Network identity (optional)

In a multi-network mesh, each cluster needs a network identity.
By default the addon uses the managed cluster name.
To override it, label the ManagedCluster on the hub before creating the mesh:

```bash
kubectl label managedcluster cluster1 topology.istio.io/network=network-a
kubectl label managedcluster cluster2 topology.istio.io/network=network-b
```

The addon applies this value as `topology.istio.io/network` on the control plane namespace on the managed cluster.
Your Istio CR and east-west gateway must use the same value (see [Step 8](#step-8-configure-istio)).

## Step 3: Create a Trust Chain

The addon uses cert-manager to distribute intermediate CAs to each cluster, implementing Istio's [Plug-in CA] pattern.
All clusters in a mesh share the same root CA, enabling mTLS across cluster boundaries.

You need to create a cert-manager issuer that acts as the Root CA.
Use an `Issuer` (namespace-scoped) for per-mesh trust isolation, or a `ClusterIssuer` for a shared root CA across meshes in different namespaces.

A self-signed trust chain (for testing):

```bash
kubectl create namespace mesh-system
kubectl apply -n mesh-system -f samples/cert-manager-issuer.yaml
```

This creates a self-signed `Issuer`, a root CA `Certificate`, and a root CA-backed `Issuer` that the addon will use to mint intermediate certificates.

> **Note:** For production, replace the self-signed root with your preferred root CA.

## Step 4: Create a Placement

A [Placement] selects which clusters join the mesh.
Placements only consider clusters from [ManagedClusterSets][clusterset] that are bound to the Placement's namespace, so you need three things in order:

1. **ClusterSet membership** - each cluster must belong to a ClusterSet (via the `cluster.open-cluster-management.io/clusterset` label).
2. **ManagedClusterSetBinding** - the ClusterSet must be bound to the mesh namespace.
3. **Placement** - selects which clusters join the mesh from the bound ClusterSets.

### Create a ClusterSet

Create a dedicated [ManagedClusterSet] for the mesh and assign your clusters to it:

```bash
kubectl apply -f - <<EOF
apiVersion: cluster.open-cluster-management.io/v1beta2
kind: ManagedClusterSet
metadata:
  name: mesh-clusters
EOF

kubectl label managedcluster cluster1 cluster.open-cluster-management.io/clusterset=mesh-clusters
kubectl label managedcluster cluster2 cluster.open-cluster-management.io/clusterset=mesh-clusters
```

> **Tip:** For quick testing on ACM, you can bind the `global` ClusterSet instead (edit the ClusterSet name in the sample below) - it automatically includes
> all managed clusters and doesn't require labeling. For production, use a dedicated ClusterSet to limit
> which clusters the Placement can select.

### Create the Placement

The Placement must be in the same namespace as the `MultiClusterMesh` resource.
Apply [samples/mesh-placement.yaml](../samples/mesh-placement.yaml), which binds the ClusterSet to the mesh namespace and creates a Placement that selects all clusters from it:

```bash
kubectl apply -n mesh-system -f samples/mesh-placement.yaml
```

> **Note:** The ManagedClusterSetBinding name must match the ClusterSet name. For more granular control, add a `predicates` selector with `requiredClusterSelector` instead of (or in addition to) `clusterSets`, and label the ManagedClusters to match. This is useful when the ClusterSet contains clusters that should not join the mesh, for example a shared or `global` ClusterSet.

Verify the Placement selected your clusters:

```bash
kubectl get placementdecision -n mesh-system -l cluster.open-cluster-management.io/placement=mesh-placement
```

> **Warning:** An empty selection uninstalls the mesh. If the Placement exists and its PlacementDecisions agree that zero clusters are selected (`status.numberOfSelectedClusters` is 0), the addon deletes the plumbing for every cluster: control plane namespace ManifestWorks (and the namespaces they created, including any Istio you installed there), intermediate CA Certificates, cacerts, ManagedServiceAccounts, and remote secrets.
> The deletion runs after the removal grace period (30 seconds), during which the clusters report `PlacementSelected=False` with reason `RemovalPending`.
> The grace period applies only while the mesh status still tracks the clusters.
> Deleting the Placement clears the status, so a recreated Placement cleans up immediately instead of after the grace period.
>
> Deleting the Placement does not do this. The mesh reports `PlacementNotFound` and leaves the existing plumbing in place until the Placement exists again.
>
> A short mismatch does not uninstall anything. If PlacementDecisions are briefly empty while `status.numberOfSelectedClusters` is still greater than zero, the addon waits until the counts agree.
>
> This empty selection usually comes from an adjacent change: deleting the ManagedClusterSetBinding, removing a cluster's clusterset label, or editing Placement predicates so they no longer match.

## Step 5: Install the Service Mesh Operator

The service mesh operator must be installed on managed clusters before creating a mesh.
The recommended approach uses [OperatorPolicy] from the [governance-policy-framework][gpf] to distribute the operator using Placement-based targeting.

Follow [Install the Service Mesh Operator](operator-installation.md) to set up the prerequisites, install Sail or OSSM using `mesh-placement` from Step 4, and verify the operator on each cluster. Once verification is complete, continue with [Step 6](#step-6-create-a-multiclustermesh).

## Step 6: Create a MultiClusterMesh

Apply [samples/basic.yaml](../samples/basic.yaml), which creates `sample-mesh`.
See [samples/complete.yaml](../samples/complete.yaml) for a fully annotated example.

```bash
kubectl apply -n mesh-system -f samples/basic.yaml
```

Update `spec.placementRef.name` to match your Placement name.
See the [API reference](api-reference.md) for all available fields.

## Step 7: Verify the Setup

Check mesh status:

```bash
kubectl wait --for=condition=Ready=True multiclustermesh/sample-mesh \
  -n mesh-system --timeout=15m
kubectl get multiclustermesh -n mesh-system -o yaml
```

When every resolved cluster reports `DiscoveryDistributed=True`, and `TrustDistributed=True` when trust is configured, the mesh shows `Ready=True` with reason `AllClustersReady`.
The auto-derived control plane namespace is reported in `status.controlPlaneNamespace`.
See the [API reference](api-reference.md#status-conditions) for all reported conditions.

If something isn't working, see the [troubleshooting guide](troubleshooting.md).

## Step 8: Configure Istio

The addon creates the control plane namespace, distributes trust, and handles endpoint discovery (remote secrets), but you configure the mesh control plane on each cluster yourself.
Both OSSM 3.x and upstream Sail use the `sailoperator.io` API group.
See the [Sail operator multicluster docs][sail-multicluster] for the full procedure.

The recommended approach uses ACM policies to configure all clusters from the hub. No direct spoke access is needed to apply the policies. The policy samples read the mesh name from the `mesh.open-cluster-management.io/mesh-name` label on the Policy and the control plane namespace from the MultiClusterMesh status using the `lookup` hub template function.

The samples configure sidecar mode only. For ambient mode, see [Customize Istio](#customize-istio).

> **Note:** The east-west gateway uses Gateway API CRDs, which your clusters may already provide. If they are not already present, see [Install Gateway API CRDs](operator-installation.md#install-gateway-api-crds) for compatibility guidance and installation instructions.

> **Warning:** The policy sample creates the cluster-scoped `Istio/default` resource. This means one mesh per spoke cluster. Running two meshes on the same cluster requires distinct Istio resource names plus revision, injection, discovery-selector, and gateway ownership configuration.

For OpenShift or ambient mode, install IstioCNI. IstioCNI is a cluster-level prerequisite (like the operator), not a per-mesh resource. Apply it once with a Placement covering all clusters that need CNI, typically the same Placement used for the operator:

```bash
kubectl apply -n mesh-system -f samples/policy-istiocni.yaml
```

The CNI policy checks that `IstioCNI/default` reports `Ready=True`, in addition to creating the namespace and IstioCNI resource.

Apply the control plane policy:

```bash
kubectl apply -n mesh-system -f samples/policy-istio-control-plane.yaml
kubectl wait --for=jsonpath='{.status.compliant}'=Compliant \
  policy/policy-istio-sample-mesh -n mesh-system --timeout=15m
```

> **Note:** The policy samples use the `sample-mesh` mesh and `mesh-placement` Placement names from [Step 4](#step-4-create-a-placement) and [Step 6](#step-6-create-a-multiclustermesh). If your mesh or Placement has a different name, set the `mesh.open-cluster-management.io/mesh-name` label on the Policy (it drives the mesh lookup, trust domain, and mesh ID) and edit the Placement reference and the Policy and PlacementBinding names in the samples before applying. The `kubectl wait` commands in this step and the cleanup commands in [Step 9](#step-9-cleanup) also assume the sample Policy and PlacementBinding names, so substitute your names there as well.
>
> Reusing `mesh-placement` for the mesh, its control plane policy, the operator, and IstioCNI is a quickstart shortcut: it works because the quickstart runs a single mesh on every cluster the operator covers. Outside the quickstart, each mesh and its Istio control plane policy should share a per-mesh Placement. Target the operator and IstioCNI with a separate Placement that covers every spoke that needs them across meshes; the operator and IstioCNI can share that Placement if they target the same spokes, or use separate Placements if their targets differ. Otherwise, removing a spoke from one mesh can prune the policy-created IstioCNI (the policy sets `pruneObjectBehavior: DeleteIfCreated`) while another mesh on that spoke still needs it.

Verify per-cluster compliance:

```bash
for CLUSTER_NAME in cluster1 cluster2; do
  kubectl wait \
    --for="jsonpath={.status.status[?(@.clustername==\"${CLUSTER_NAME}\")].compliant}=Compliant" \
    policy/policy-istio-sample-mesh -n mesh-system --timeout=15m || break
done
```

When new clusters are added to the Placement, the policies are automatically propagated to them. The Istio CR and gateway remain Pending until the addon distributes `cacerts`. See [Prevent self-signed CA fallback](#prevent-self-signed-ca-fallback).

When CNI is used, wait for its policy to report `Compliant` before deploying mesh workloads. This checks that `IstioCNI/default` reports `Ready=True`.

```bash
kubectl wait --for=jsonpath='{.status.compliant}'=Compliant \
  policy/policy-istiocni -n mesh-system --timeout=10m
```

### Verify runtime readiness

Policy compliance confirms the desired resources are present. Before using the mesh, verify runtime readiness on each spoke. These checks require spoke access; replace the example kubeconfig context names below.

```bash
CP_NAMESPACE="$(kubectl get multiclustermesh sample-mesh -n mesh-system -o jsonpath='{.status.controlPlaneNamespace}')"
CLUSTER_CONTEXTS=("context-for-cluster1" "context-for-cluster2")

if [[ -n "$CP_NAMESPACE" ]]; then
  for CONTEXT in "${CLUSTER_CONTEXTS[@]}"; do
    kubectl --context "$CONTEXT" wait --for=condition=Ready \
      istio.sailoperator.io/default --timeout=15m || break
    kubectl --context "$CONTEXT" wait --for=condition=Available \
      deployment/istiod -n "$CP_NAMESPACE" --timeout=15m || break
    kubectl --context "$CONTEXT" wait --for=create \
      service/eastwestgateway-istio -n "$CP_NAMESPACE" --timeout=15m || break
    kubectl --context "$CONTEXT" wait --for=jsonpath='{.status.loadBalancer.ingress}' \
      service/eastwestgateway-istio -n "$CP_NAMESPACE" --timeout=15m || break
  done
else
  echo "Mesh control plane namespace is not available yet" >&2
fi
```

For GitOps workflows with Kustomize, see [Configure Istio with PolicyGenerator](istio-policygenerator.md).

### Prevent self-signed CA fallback

The policy sample waits for `Secret/cacerts` to become available in the control-plane namespace before creating the Istio CR and east-west gateway. This ensures that a new cluster does not start istiod without the addon's plug-in CA. The check continues until `cacerts` is first created, after which it stops reevaluating. Removing `cacerts` later does not delete the Istio CR or gateway. However, deleting the policy still removes both resources because the enforce templates use `pruneObjectBehavior: DeleteIfCreated`.

This gate applies only to meshes with addon-managed trust (`spec.security.trust.certManager.issuerRef.name`). For meshes without trust, no `cacerts` Secret is created, so remove the cacerts check template and both `extraDependencies` blocks from the sample.

If you install Istio outside these policy samples, the gate does not apply. With Istio 1.32 or later, set `PILOT_DISABLE_SELF_SIGNED_CA: "true"` in the Istio CR. For earlier versions, wait until `secret/cacerts` is available in the control-plane namespace before applying the Istio CR.

### Customize Istio

The policy samples use the default sidecar profile and do not deploy ztunnel.
Ambient mode requires `spec.profile: ambient` on the Istio and IstioCNI resources, a ZTunnel deployment, and additional multicluster gateway configuration.
See the [Sail operator ambient multicluster guide][sail-ambient-multicluster] for the full configuration.

The samples are minimal starting points. To configure additional Istio fields, such as discovery selectors, pilot settings, or proxy resource limits, edit `spec.values` in the Istio resource. See the [Sail operator API reference][sail-api] for all available fields.

By default, the samples assume each service exists in every member cluster, so kube-dns resolves the service name locally and the sidecar load-balances across endpoints in all clusters. To call a service that exists only in a remote cluster by its `svc.cluster.local` name, enable Istio DNS capture: remote-only services are in the sidecar's registry through endpoint discovery, but the local cluster's kube-dns cannot resolve them. Add the following under `spec.values.meshConfig`:

```yaml
defaultConfig:
  proxyMetadata:
    ISTIO_META_DNS_CAPTURE: "true"
```

Use the sample for your configuration path:

| Configuration path | File to edit |
|---|---|
| ACM policies | The Istio `objectDefinition` in [samples/policy-istio-control-plane.yaml](../samples/policy-istio-control-plane.yaml) |
| PolicyGenerator | [samples/policygenerator/istio/manifests/istio.yaml](../samples/policygenerator/istio/manifests/istio.yaml) |

Make these changes before applying the policy or building with PolicyGenerator.

### Next Steps

Once the mesh is running, you can use [Fleet Service Mesh][fleet-mesh] for multi-cluster mesh observability.
Fleet Service Mesh is an OpenShift console plugin and requires an OpenShift cluster with ACM (Advanced Cluster Management).
See the [Fleet Service Mesh Dev Preview Guide][fleet-mesh] for setup instructions.

## Step 9: Cleanup

If you used PolicyGenerator, follow its [cleanup instructions](istio-policygenerator.md#cleanup) to remove the generated policy before deleting the MultiClusterMesh below.

First remove the Istio configuration. If you used the policy-based approach from Step 8, delete the policy and its binding on the hub:

```bash
kubectl delete policy policy-istio-sample-mesh -n mesh-system
kubectl delete placementbinding binding-istio-sample-mesh -n mesh-system
```

The sample policies set `pruneObjectBehavior: DeleteIfCreated`, so deleting them also removes the Istio CR and east-west gateway they created on the spokes. Pruning is asynchronous and only covers objects the policy created.

> **Note:** The IstioCNI policy from Step 8 is shared across meshes on the selected clusters. Delete it only when no remaining mesh needs CNI on those clusters. Deleting it removes the `IstioCNI` CR and the `istio-cni` namespace it created, affecting all meshes that use them.

Deleting the `MultiClusterMesh` requests deletion of its ManifestWorks and ManagedServiceAccounts. Kubernetes garbage collection removes its owned Certificates and ManifestWorkReplicaSet; OCM applies the resulting spoke cleanup asynchronously. The addon does not delete the external operator, OperatorPolicies, Placements, bindings, issuers, or cluster-scoped Istio/IstioCNI custom resources.

> **Warning:** Deleting a mesh also deletes the control plane namespace on each spoke cluster, including any Istio resources you deployed there.
> Back up your Istio configuration before deleting.

```bash
kubectl delete multiclustermesh -n mesh-system <mesh-name>
```

<!-- Reference links -->
[cert-manager]: https://cert-manager.io/
[fleet-mesh]: https://github.com/kiali/openshift-servicemesh-plugin/blob/main/docs/fleet-mesh/DEV-PREVIEW-GUIDE.md
[gpf]: https://open-cluster-management.io/docs/getting-started/integration/policy-controllers/policy-framework/
[mwrs]: https://open-cluster-management.io/docs/concepts/work-distribution/manifestworkreplicaset/
[clusterset]: https://open-cluster-management.io/docs/concepts/cluster-inventory/managedclusterset/
[ManagedClusterSet]: https://open-cluster-management.io/docs/concepts/cluster-inventory/managedclusterset/
[OperatorPolicy]: https://open-cluster-management.io/docs/getting-started/integration/policy-controllers/operator-policy/
[Placement]: https://open-cluster-management.io/docs/concepts/content-placement/placement/
[ocm-concepts]: https://open-cluster-management.io/docs/concepts/
[Plug-in CA]: https://istio.io/latest/docs/tasks/security/cert-management/plugin-ca-cert/
[sail-api]: https://github.com/istio-ecosystem/sail-operator/blob/main/docs/api-reference/sailoperator.io.md
[sail-ambient-multicluster]: https://github.com/istio-ecosystem/sail-operator/blob/main/docs/deployment-models/multicluster.adoc#multi-primary---multi-network-ambient-mode
[sail-multicluster]: https://github.com/istio-ecosystem/sail-operator/blob/main/docs/deployment-models/multicluster.adoc#multi-primary---multi-network
