# Configure Istio with PolicyGenerator

Use the PolicyGenerator Kustomize plugin to manage Istio configuration as code.

The samples configure sidecar mode only. For ambient mode, see [Customize Istio](user-guide.md#customize-istio).

This page covers the [PolicyGenerator] + Kustomize approach for users who manage configuration in Git and want to generate ACM policies from plain Kubernetes manifests. If you want a ready-to-apply policy without build tools, see [Step 8 of the user guide](user-guide.md#step-8-configure-istio) instead.

## Prerequisites

- The [PolicyGenerator Kustomize plugin][PolicyGenerator] must be installed. For ACM, the CLI is available from the OpenShift console. See [Red Hat's download instructions][policygenerator-download]. Follow the [installation instructions][policygenerator-install] to set up the local Kustomize plugin.
- The governance-policy-framework and config-policy-controller add-ons must be enabled on the managed clusters. See [Install the Service Mesh Operator](operator-installation.md) for setup.
- The MultiClusterMesh must be created and reporting `status.controlPlaneNamespace`.
- Compatible Gateway API CRDs are available on each spoke. If they are not already present, see [Install Gateway API CRDs](operator-installation.md#install-gateway-api-crds).

## How it works

PolicyGenerator is a Kustomize plugin that reads Kubernetes manifest files and wraps them into `Policy`, `ConfigurationPolicy`, and `PlacementBinding` objects. The manifests can contain [hub templates][hub-templates] that the governance-policy-propagator resolves per cluster at propagation time.

The Istio manifests use hub templates to read the control plane namespace from the MultiClusterMesh status and to derive per-cluster values:

| Variable | Hub template |
|---|---|
| Control plane namespace | `{{hub (lookup "mesh.open-cluster-management.io/v1alpha1" "MultiClusterMesh" .PolicyMetadata.namespace (index .PolicyMetadata.labels "mesh.open-cluster-management.io/mesh-name")).status.controlPlaneNamespace hub}}` |
| Mesh name / trust domain | `{{hub (index .PolicyMetadata.labels "mesh.open-cluster-management.io/mesh-name") hub}}` |
| Cluster name | `{{hub .ManagedClusterName hub}}` |
| Network | `{{hub (index .ManagedClusterLabels "topology.istio.io/network") \| default .ManagedClusterName hub}}` |

The templates use the root Policy's namespace and mesh-name label. The Policy must be in the same namespace as the MultiClusterMesh, because the default hub-template resolver restricts `lookup` to the policy namespace.

## Sample directory structure

The `samples/policygenerator/` directory provides three bundles, one per policy it generates:

```
samples/policygenerator/
  istio/                       # Istio control plane bundle, per mesh
    kustomization.yaml         # references policygenerator.yaml as a generator
    policygenerator.yaml       # PolicyGenerator CR defining policies and manifests
    manifests/
      istio.yaml               # Istio CR with hub templates
      eastwest-gateway.yaml    # Gateway with hub templates
  operator/                    # operator policy bundle, OPERATOR=sail or ossm
  istiocni/                    # IstioCNI policy bundle, OpenShift and ambient
```

> **Note:** IstioCNI (required on OpenShift and for ambient mode) is a cluster-level prerequisite, not a per-mesh resource. Manage it separately with the pre-built [policy-istiocni.yaml](../samples/policy-istiocni.yaml) sample or the [istiocni bundle](../samples/policygenerator/istiocni/policygenerator.yaml), with a Placement covering all clusters that need CNI.

When CNI is used, wait for the CNI policy to report `Compliant` before deploying mesh workloads.
This includes checking that `IstioCNI/default` reports `Ready=True`.
See [Step 8 of the user guide](user-guide.md#step-8-configure-istio) for the apply and wait commands.

## Build and apply

Render the `MESH_NAMESPACE`, `MESH_NAME`, and `PLACEMENT_NAME` placeholders in `policygenerator.yaml` with envsubst into a copy of the bundle directory, so the manifest paths referenced by the config travel with it, then build and apply:

```bash
export MESH_NAMESPACE=mesh-system
export MESH_NAME=sample-mesh
export PLACEMENT_NAME=mesh-placement
render_dir="$(mktemp -d)"
cp -r samples/policygenerator/istio/. "${render_dir}"/
envsubst < samples/policygenerator/istio/policygenerator.yaml \
  > "${render_dir}/policygenerator.yaml"
kustomize build --enable-alpha-plugins "${render_dir}" \
  | kubectl apply -n "$MESH_NAMESPACE" -f -
rm -rf "${render_dir}"
```

For additional Istio settings and the sample file to edit, see [Customize Istio](user-guide.md#customize-istio).

Check the generated policies:

```bash
kubectl get policy -n "$MESH_NAMESPACE"
```

Wait for compliance:

```bash
kubectl wait --for=jsonpath='{.status.compliant}'=Compliant \
  policy/policy-istio -n "$MESH_NAMESPACE" --timeout=15m
```

## Per-environment customization

PolicyGenerator requires all manifest paths to be within the build directory tree.
Render each environment's namespace, Placement, and mesh-name label into its copy of `policygenerator.yaml` with envsubst. The Istio manifests read the namespace and mesh name from the generated policy's metadata.

If multiple meshes share a hub namespace, set `policies[].name` to a unique value for each mesh, for example `policy-istio-sample-mesh`.
In a single-policy build the PlacementBinding name derives from the policy name, so unique policy names also keep the bindings unique.
The generated ConfigurationPolicy names also derive from `policies[].name`, so unique policy names keep the templates distinct on a spoke the meshes share.
Unique names separate hub resources and the generated templates, not the Istio objects themselves.
If meshes select the same spoke, additional Istio configuration is required as described in [Step 8 of the user guide](user-guide.md#step-8-configure-istio).

Copy the `samples/policygenerator/istio/` directory for each environment and render the placeholders in its `policygenerator.yaml` with envsubst:

```
my-mesh-config/
  production/
    kustomization.yaml
    policygenerator.yaml         # production namespace, Placement, and mesh-name label
    manifests/
      istio.yaml
      eastwest-gateway.yaml
  staging/
    kustomization.yaml
    policygenerator.yaml         # staging namespace, Placement, and mesh-name label
    manifests/
      istio.yaml
      eastwest-gateway.yaml
```

Build and apply a specific environment:

```bash
kustomize build --enable-alpha-plugins my-mesh-config/production/ \
  | kubectl apply -n prod-mesh -f -
```

For larger setups, you can avoid duplicating manifests with a two-stage approach.
Maintain shared base manifests under plain Kustomize and render them with `kustomize build`.
Then feed the rendered output to PolicyGenerator.
See the [ACM PolicyGenerator documentation][PolicyGenerator] and [managing cluster policies with PolicyGenerator in GitOps ZTP][ZTP] for more on policy generation and customization.

## Cleanup

Delete the generated policy and its binding on the hub. Use the namespace configured in `policyDefaults.namespace`. If you changed the generated resource names, use those names instead:

```bash
kubectl delete policy policy-istio -n "$MESH_NAMESPACE"
kubectl delete placementbinding binding-policy-istio -n "$MESH_NAMESPACE"
```

The generated policy sets `pruneObjectBehavior: DeleteIfCreated`.
Deleting it also removes the Istio CR and east-west gateway it created on the spokes.
Pruning is asynchronous and only covers objects the policy created.

If the `Istio/default` CR already existed before the policy was applied, delete it on each spoke.
Replace the example context names with those from your kubeconfig:

```bash
for CONTEXT in context-for-cluster1 context-for-cluster2; do
  kubectl --context "$CONTEXT" delete istio.sailoperator.io default --ignore-not-found
done
```

Then continue with the MultiClusterMesh deletion in [Step 9 of the user guide](user-guide.md#step-9-cleanup).

[PolicyGenerator]: https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_management_for_kubernetes/latest/html/governance/integrate-policy-generator
[policygenerator-download]: https://access.redhat.com/articles/7049658
[policygenerator-install]: https://github.com/open-cluster-management-io/policy-generator-plugin#install-the-policy-generator
[hub-templates]: https://open-cluster-management.io/docs/getting-started/integration/policy-controllers/policy/#hub-cluster-templating-in-configuration-policies
[ZTP]: https://docs.redhat.com/en/documentation/openshift_container_platform/latest/html/edge_computing/managing-cluster-policies-with-policygenerator-resources
