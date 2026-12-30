# PolicyGenerator samples

Each directory is a kustomization that uses the PolicyGenerator Kustomize plugin to wrap its manifests into Policy + ConfigurationPolicy + PlacementBinding objects.

Before building, [install the plugin](../../docs/istio-policygenerator.md#prerequisites).

The operator bundles require OLM, the governance-policy-framework and config-policy-controller add-ons, and the `operator-policy-disabled=false` annotation on the config-policy-controller ManagedClusterAddOn on the managed clusters.

The samples target the `mesh-system` namespace and the `mesh-placement` Placement (`spec.placementRef.name` on the `MultiClusterMesh`), and the `istio` bundle additionally targets the `sample-mesh` mesh.

Copy a directory and edit those values for a different setup.

See [the build and apply procedure](../../docs/istio-policygenerator.md#build-and-apply) for the full walkthrough.

| Bundle | Policies | Use when |
|--------|----------|----------|
| [istio/](istio/) | `policy-istio` and `policy-istio-readiness` | The mesh's Istio control plane and east-west gateway, one mesh per spoke |
| [operator/sail/](operator/sail/) | `policy-sail-operator` | The Sail operator on vanilla Kubernetes, once per fleet |
| [operator/ossm/](operator/ossm/) | `policy-ossm-operator` | The OSSM operator on OpenShift, once per fleet |
| [istiocni/](istiocni/) | `policy-istiocni` and `policy-istiocni-readiness` | IstioCNI, once per fleet on OpenShift or for ambient mode |
