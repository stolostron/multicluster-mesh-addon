# Samples

Example manifests for common configurations.

The Istio installation samples configure sidecar mode only. For ambient mode, see [Customize Istio](../docs/user-guide.md#customize-istio).

## Hub (MultiClusterMesh)

| Manifest | Use when |
|----------|----------|
| [cert-manager-issuer.yaml](cert-manager-issuer.yaml) | Self-signed trust chain for testing |
| [mesh-placement.yaml](mesh-placement.yaml) | ClusterSet binding and mesh member Placement (requires the `mesh-clusters` ClusterSet) |
| [basic.yaml](basic.yaml) | Minimal mesh for any platform (after the Sail or OSSM operator is installed) |
| [complete.yaml](complete.yaml) | Fully annotated field reference |

Apply hub samples on the hub cluster in your mesh namespace (for example `mesh-system`).
Update `spec.placementRef.name` to match your Placement name.

The control plane namespace is auto-derived per mesh and reported in
`status.controlPlaneNamespace`. Install the mesh operator before creating a
`MultiClusterMesh` (see OperatorPolicy samples below).

## Hub (OperatorPolicy)

Install the Sail or OSSM operator on managed clusters before creating a mesh.
These samples require the governance-policy-framework, config-policy-controller,
and a Placement named `mesh-placement` in the apply namespace.

| Manifest | Use when |
|----------|----------|
| [operator-policy-sail.yaml](operator-policy-sail.yaml) | kind / vanilla Kubernetes (Sail) |
| [operator-policy-ossm.yaml](operator-policy-ossm.yaml) | OpenShift (OSSM) |

Apply on the hub, for example:

```bash
kubectl apply -n mesh-system -f samples/operator-policy-sail.yaml
```

## Hub (Istio Control Plane Policy)

Pre-built ACM policies that configure the Istio control plane on managed clusters from the hub using hub templates. No spoke access or build tools needed.

| Manifest | Purpose |
|----------|---------|
| [policy-istio-control-plane.yaml](policy-istio-control-plane.yaml) | Istio CR + east-west Gateway, gated on `Secret/cacerts` (hub templates resolve per-cluster values) |
| [policy-istiocni.yaml](policy-istiocni.yaml) | IstioCNI namespace + CR + readiness check (cluster-level prerequisite for OpenShift and ambient; apply once, not per mesh) |

The control-plane policy ensures that the Istio CR is created only when `Secret/cacerts` is available. Use this approach for meshes with addon-managed trust. For meshes without trust, remove the cacerts check template and both `extraDependencies` blocks.

The samples use the `sample-mesh` mesh and `mesh-placement` Placement names from the user guide. If your mesh or Placement has a different name, set the `mesh.open-cluster-management.io/mesh-name` label on the Policy (it drives the mesh lookup, trust domain, and mesh ID), edit the Placement reference, and rename the Policy and PlacementBinding when they would collide. The ConfigurationPolicy names are derived from the Policy name, so every mesh that selects the same spoke needs a unique Policy name:

```bash
kubectl apply -n mesh-system -f samples/policy-istio-control-plane.yaml
```

See [Step 8 of the User Guide](../docs/user-guide.md#step-8-configure-istio) for the full procedure.

## Hub (PolicyGenerator for GitOps)

Decomposed manifests with hub templates for use with the [PolicyGenerator Kustomize plugin](../docs/istio-policygenerator.md#prerequisites). Suitable for GitOps workflows with Kustomize or ArgoCD.

| Path | Purpose |
|------|---------|
| [policygenerator/kustomization.yaml](policygenerator/kustomization.yaml) | Kustomize entry point |
| [policygenerator/policygenerator.yaml](policygenerator/policygenerator.yaml) | PolicyGenerator CR defining policies |
| [policygenerator/istio-manifests/istio.yaml](policygenerator/istio-manifests/istio.yaml) | Istio CR with hub templates |
| [policygenerator/istio-manifests/eastwest-gateway.yaml](policygenerator/istio-manifests/eastwest-gateway.yaml) | East-west Gateway with hub templates |
| [policygenerator/istio-manifests/cacerts.yaml](policygenerator/istio-manifests/cacerts.yaml) | `Secret/cacerts` check that gates the Istio CR |

IstioCNI (OpenShift/ambient) is a cluster-level prerequisite. Manage it separately using [policy-istiocni.yaml](policy-istiocni.yaml).

The sample targets the `mesh-system` namespace, the `sample-mesh` mesh, and the `mesh-placement` Placement.
If yours differ, edit `policyDefaults.namespace`, the mesh-name label under `policyDefaults.policyLabels`, and `policyDefaults.placement.placementName` in `policygenerator.yaml` before building, and use that namespace in the -n flags below.

Build the directory and apply the bundle:

```bash
kustomize build --enable-alpha-plugins samples/policygenerator \
  | kubectl apply -n mesh-system -f -
```

See [Configure Istio with PolicyGenerator](../docs/istio-policygenerator.md) for the full guide.
