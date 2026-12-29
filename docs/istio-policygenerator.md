# Configure Istio with PolicyGenerator

Use the PolicyGenerator Kustomize plugin to manage Istio configuration as code.

The samples configure sidecar mode only. For ambient mode, see [Customize Istio](user-guide.md#customize-istio).

This page covers the [PolicyGenerator] + Kustomize approach for users who manage configuration in Git and want to generate ACM policies from plain Kubernetes manifests. If you want a ready-to-apply policy without build tools, see [Step 8 of the user guide](user-guide.md#step-8-configure-istio) instead.

## Prerequisites

- The [PolicyGenerator Kustomize plugin][PolicyGenerator] must be installed. For ACM, the CLI is available from the OpenShift console. See [Red Hat's download instructions][policygenerator-download]. Follow the [installation instructions][policygenerator-install] to set up the local Kustomize plugin.
- The governance-policy-framework and config-policy-controller add-ons must be enabled on the managed clusters. See [Install the Service Mesh Operator](operator-installation.md) for setup.
- The MultiClusterMesh must be created and reporting `status.controlPlaneNamespace`.
- The generated policy gates the Istio CR on `Secret/cacerts`, so the mesh must use addon-managed trust (`spec.security.trust.certManager.issuerRef.name`). When not using the trust, remove the `cacerts.yaml` manifest from the `policies[].manifests` list.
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

The generated policy also includes an inform ConfigurationPolicy that waits for `Secret/cacerts`. `orderManifests` chains the templates so that the Istio template depends on the cacerts check, and the gateway depends on the Istio template. The check stops reevaluating after its first success, meaning that removing cacerts later does not delete the Istio CR. However, deleting the policy still prunes it because the enforce templates use `DeleteIfCreated`.

## Sample directory structure

The `samples/policygenerator/` directory provides a working example:

```
samples/policygenerator/
  kustomization.yaml           # references policygenerator.yaml as a generator
  policygenerator.yaml         # PolicyGenerator CR defining policies and manifests
  istio-manifests/
    cacerts.yaml               # Secret check that gates the Istio CR
    istio.yaml                 # Istio CR with hub templates
    eastwest-gateway.yaml      # Gateway with hub templates
```

> **Note:** IstioCNI (required on OpenShift and for ambient mode) is a cluster-level prerequisite, not a per-mesh resource. Manage it separately using the pre-built [policy-istiocni.yaml](../samples/policy-istiocni.yaml) sample with a Placement covering all clusters that need CNI.

When CNI is used, wait for the CNI policy to report `Compliant` before deploying mesh workloads.
This includes checking that `IstioCNI/default` reports `Ready=True`.
See [Step 8 of the user guide](user-guide.md#step-8-configure-istio) for the apply and wait commands.

## Build and apply

The sample targets the `mesh-system` namespace, the `sample-mesh` mesh, and the `mesh-placement` Placement.
If yours differ, edit `policyDefaults.namespace`, the mesh-name label under `policyDefaults.policyLabels`, and `policyDefaults.placement.placementName` in `policygenerator.yaml` before building, and use that namespace in the -n flags below.

Build the sample directory and apply the bundle:

```bash
kustomize build --enable-alpha-plugins samples/policygenerator \
  | kubectl apply -n mesh-system -f -
```

For additional Istio settings and the sample file to edit, see [Customize Istio](user-guide.md#customize-istio).

The generated `policy-istio` remains a single Policy with one PlacementBinding, containing the latched cacerts check along with the enforce Istio and gateway templates. The ConfigurationPolicy names are derived from `policies[].name`, resulting in `policy-istio`, `policy-istio2`, and `policy-istio3` in this example.

Check the generated policies:

```bash
kubectl get policy -n mesh-system
```

Wait for compliance:

```bash
kubectl wait --for=jsonpath='{.status.compliant}'=Compliant \
  policy/policy-istio -n mesh-system --timeout=15m
```

## Per-environment customization

PolicyGenerator requires all manifest paths to be within the build directory tree.
Set each environment's namespace, Placement, and mesh-name label in its copy of `policygenerator.yaml`. The Istio manifests read the namespace and mesh name from the policy's metadata.

If multiple meshes share a hub namespace or select the same spoke, set `policies[].name` to a unique value for each mesh, for example `policy-istio-sample-mesh`.
In a single-policy build the PlacementBinding name derives from the policy name, so unique policy names also keep the bindings unique.
The generated ConfigurationPolicy names also derive from `policies[].name`, so unique policy names keep the templates distinct on a spoke the meshes share.
Unique names separate hub resources and the generated templates, not the Istio objects themselves.
On shared spokes, each mesh also needs its own Istio revision, discovery selectors, and gateway ownership. See [Multiple meshes on shared clusters](multiple-meshes.md).
For other changes to the Istio values, such as enabling DNS capture for services that exist only in remote clusters, see [Customize Istio](user-guide.md#customize-istio).

Copy the `samples/policygenerator/` directory for each environment and set the values in its `policygenerator.yaml`:

```
my-mesh-config/
  production/
    kustomization.yaml
    policygenerator.yaml         # production namespace, Placement, and mesh-name label
    istio-manifests/
      cacerts.yaml
      istio.yaml
      eastwest-gateway.yaml
  staging/
    kustomization.yaml
    policygenerator.yaml         # staging namespace, Placement, and mesh-name label
    istio-manifests/
      cacerts.yaml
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

Delete the generated policy and its binding on the hub. Use the same build directory, configuration, and namespace you applied:

```bash
kustomize build --enable-alpha-plugins samples/policygenerator/ \
  | kubectl delete -n mesh-system -f -
```

For the sample, this deletes the `policy-istio` Policy and the `binding-policy-istio` PlacementBinding.
If you copied the directory or renamed the policy, build that copy and use its namespace instead.

The generated enforce templates set `pruneObjectBehavior: DeleteIfCreated`.
Deleting the policy also removes the Istio CR and east-west gateway it created on the spokes. The cacerts check is inform and creates nothing.
Pruning is asynchronous and only covers objects the policy created.

If an Istio CR or Gateway predated the policy and belongs to the mesh you are retiring, remove it separately. For example, the single-mesh sample uses `Istio/default`. For shared spokes, set `ISTIO_NAME` to the departing mesh's Istio CR name. Replace the example context names with those from your kubeconfig:

```bash
ISTIO_NAME=default
for CONTEXT in context-for-cluster1 context-for-cluster2; do
  kubectl --context "$CONTEXT" delete istio.sailoperator.io "$ISTIO_NAME" --ignore-not-found
done
```

Then continue with the MultiClusterMesh deletion in [Step 9 of the user guide](user-guide.md#step-9-cleanup).

[PolicyGenerator]: https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_management_for_kubernetes/latest/html/governance/integrate-policy-generator
[policygenerator-download]: https://access.redhat.com/articles/7049658
[policygenerator-install]: https://github.com/open-cluster-management-io/policy-generator-plugin#install-the-policy-generator
[hub-templates]: https://open-cluster-management.io/docs/getting-started/integration/policy-controllers/policy/#hub-cluster-templating-in-configuration-policies
[ZTP]: https://docs.redhat.com/en/documentation/red_hat_openshift/latest/deploy-policygenerator_apply_configuration_intro
