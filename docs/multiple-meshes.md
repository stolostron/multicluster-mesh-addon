# Multiple meshes on shared clusters

Team A and Team B can each run a service mesh in sidecar mode across the same two managed clusters, `cluster1` and `cluster2`. The add-on prepares a separate control plane namespace, trust material, and discovery credentials for each mesh. Use ACM PolicyGenerator to install both Istio control planes on each spoke. [How the add-on selects clusters and distributes resources](architecture.md#cluster-selection)

```mermaid
flowchart TD
    accTitle: Two meshes on shared managed clusters
    accDescr: Each team's hub namespace has its own mesh and Placement. Both Placements select cluster1 and cluster2. On each spoke, one operator manages two Istio control planes, each serving its own team's application namespace.

    subgraph hub["OCM hub cluster"]
        subgraph teamA["Namespace team-a-ns"]
            meshA(["MultiClusterMesh<br/>mcm-team-a"]) --> placementA(["Placement<br/>mesh-placement"])
        end
        subgraph teamB["Namespace team-b-ns"]
            meshB(["MultiClusterMesh<br/>mcm-team-b"]) --> placementB(["Placement<br/>mesh-placement"])
        end
        placementA -->|selects from| clusterSet(["ManagedClusterSet<br/>mesh-clusters"])
        placementB -->|selects from| clusterSet
    end

    subgraph spoke1["Managed cluster: cluster1"]
        direction TB
        operator1["Sail or OSSM operator"]
        operator1 --> istiod1A["istiod-mcm-team-a"]
        operator1 --> istiod1B["istiod-mcm-team-b"]
        istiod1A -->|discovers| app1A(["Namespace<br/>app-team-a"])
        istiod1B -->|discovers| app1B(["Namespace<br/>app-team-b"])
    end
    subgraph spoke2["Managed cluster: cluster2"]
        direction TB
        operator2["Sail or OSSM operator"]
        operator2 --> istiod2A["istiod-mcm-team-a"]
        operator2 --> istiod2B["istiod-mcm-team-b"]
        istiod2A -->|discovers| app2A(["Namespace<br/>app-team-a"])
        istiod2B -->|discovers| app2B(["Namespace<br/>app-team-b"])
    end

    clusterSet -->|member| spoke1
    clusterSet -->|member| spoke2
```

Each istiod runs in its mesh's control plane namespace alongside that mesh's east-west gateway.

## Set up each mesh on the hub

| Hub namespace | MultiClusterMesh name | Placement in that namespace | Enforce policy name | Readiness policy name |
|---|---|---|---|---|
| `team-a-ns` | `mcm-team-a` | `mesh-placement` | `policy-istio-team-a` | `policy-istio-readiness-team-a` |
| `team-b-ns` | `mcm-team-b` | `mesh-placement` | `policy-istio-team-b` | `policy-istio-readiness-team-b` |

In this example, the administrator of the ACM hub cluster creates both hub namespaces and assigns `cluster1` and `cluster2` to the shared ManagedClusterSet. The hub administrator applies `samples/mesh-placement.yaml` in each namespace to create the ManagedClusterSetBinding and the initial `mesh-placement` Placement. Creating each binding requires cluster-scoped `create` permission on `managedclustersets/bind` for the shared set. [Placement setup](user-guide.md#step-4-create-a-placement) · [OCM ClusterSet permissions](https://open-cluster-management.io/docs/concepts/cluster-inventory/managedclusterset/#clusterset-rbac-permission-control)

The hub administrator applies ACM policies on the hub to install the Sail or OSSM operator once per spoke and create `IstioCNI/default` on spokes that require it. Both meshes share these components, so the hub administrator applies these policies in a separate hub namespace they own, such as `mesh-infra`, with its own ManagedClusterSetBinding and a Placement that selects both spokes. Build the [operator bundle](../samples/policygenerator/operator/) and the [istiocni bundle](../samples/policygenerator/istiocni/policygenerator.yaml) with `policyDefaults.namespace` set to that namespace and `policyDefaults.placement.placementName` set to its Placement. If these policies used a team's `mesh-placement`, removing a spoke from that Placement would remove the policies from that spoke. Because the IstioCNI policy sets `pruneObjectBehavior: DeleteIfCreated`, that also deletes `IstioCNI/default` and the `istio-cni` namespace, which the other mesh may still need. For a direct installation, the managed cluster administrator installs them on the spoke. [Operator installation](operator-installation.md) · [Step 8: Configure Istio](user-guide.md#step-8-configure-istio) · [PolicyGenerator prerequisites](istio-policygenerator.md#prerequisites)

The hub administrator applies the issuer sample in each hub namespace to create a separate root CA. They create the MultiClusterMesh from the table row for that namespace with `spec.placementRef.name: mesh-placement` and the local `mesh-root-ca` Issuer. Use distinct mesh names because the name determines the trust domain. Before installing Istio, confirm that each Placement selects both spokes and each mesh reports `Ready=True`. Its derived namespace is in `status.controlPlaneNamespace`. [Trust chain](user-guide.md#step-3-create-a-trust-chain) · [MultiClusterMesh example](user-guide.md#step-6-create-a-multiclustermesh) · [Verify the setup](user-guide.md#step-7-verify-the-setup)

## Configure the two PolicyGenerator builds

Copy `samples/policygenerator/istio/` to `meshes/team-a` and `meshes/team-b`. In each copy's `policygenerator.yaml`, use its table row to set `policyDefaults.namespace`, the mesh-name label under `policyDefaults.policyLabels`, `policyDefaults.placement.placementName`, and both `policies[].name` entries. The distinct policy names give the generated ConfigurationPolicies unique names on the shared spokes. [Per-environment customization](istio-policygenerator.md#per-environment-customization)

In each copy's `manifests/istio.yaml`, merge the following fields into the sample. The values shown are for Team A. For Team B, use `mcm-team-b` and `team-b-ns`. Preserve the sample's hub templates for the control plane namespace, trust domain, mesh ID, cluster name, and network.

```yaml
metadata:
  name: mcm-team-a
spec:
  updateStrategy:
    type: InPlace
  values:
    meshConfig:
      discoverySelectors:
        - matchLabels:
            mesh.open-cluster-management.io/mesh-name: mcm-team-a
            mesh.open-cluster-management.io/mesh-namespace: team-a-ns
```

The Istio CR is cluster-scoped, so each team needs a distinct name. With `InPlace`, that name also identifies the revision.

The sample matches both labels because a MultiClusterMesh name is unique only within its hub namespace. The add-on sets both labels on the control plane namespace it creates on each spoke, so the selector includes that namespace and its east-west gateway.

You can use your own namespace labels in `discoverySelectors`. On each spoke, make sure each mesh selects its own control plane and application namespaces. Keep the two meshes' selections disjoint. If they overlap, both control planes can try to manage the `istio-ca-root-cert` ConfigMap in the same namespace.

Discovery selectors provide soft multi-tenancy. Each istiod still watches namespaces cluster-wide and filters which objects it processes. Use an Istio `AuthorizationPolicy` to control which workloads can communicate. [Focus mesh resources on specific namespaces (OSSM)](https://docs.redhat.com/en/documentation/red_hat_openshift_service_mesh/3.5/configure-ossm_scoping_service_mesh_with_discoveryselectors) · [Istio configuration scoping](https://istio.io/latest/docs/ops/configuration/mesh/configuration-scoping/)

In `manifests/eastwest-gateway.yaml`, add `istio.io/rev: mcm-team-a` or `istio.io/rev: mcm-team-b` alongside the existing network label under `metadata.labels`. Both Gateways can use the name `eastwestgateway` because they live in separate control plane namespaces.

In `manifests/istio-ready.yaml`, set the Istio object's `metadata.name` to the same CR name, `mcm-team-a` or `mcm-team-b`, so the readiness policy checks that team's own control plane.
The `manifests/eastwest-gateway-ready.yaml` check needs no change because it targets the control plane namespace through the sample's hub template and the Gateway keeps the name `eastwestgateway`.

The hub administrator builds each directory locally, applies the generated Policy and PlacementBinding to that team's hub namespace, and waits for the policies from the table to report `Compliant`. [Build and apply](istio-policygenerator.md#build-and-apply)

```bash
kustomize build --enable-alpha-plugins meshes/team-a \
  | kubectl apply -n team-a-ns -f -
kubectl wait --for=jsonpath='{.status.compliant}'=Compliant \
  policy/policy-istio-team-a -n team-a-ns --timeout=15m
kubectl wait --for=jsonpath='{.status.compliant}'=Compliant \
  policy/policy-istio-readiness-team-a -n team-a-ns --timeout=15m
```

```bash
kustomize build --enable-alpha-plugins meshes/team-b \
  | kubectl apply -n team-b-ns -f -
kubectl wait --for=jsonpath='{.status.compliant}'=Compliant \
  policy/policy-istio-team-b -n team-b-ns --timeout=15m
kubectl wait --for=jsonpath='{.status.compliant}'=Compliant \
  policy/policy-istio-readiness-team-b -n team-b-ns --timeout=15m
```

## Check both control planes before enrolling workloads

The generated policies can report `Compliant` while istiod is still starting. Before creating or restarting application pods, run the following checks on **each spoke**. Replace the example context name with the spoke's kubeconfig context, and repeat for the other spoke.

```bash
SPOKE_CONTEXT=context-for-cluster1
```

Wait for both control planes and check their active revisions.

```bash
kubectl --context "$SPOKE_CONTEXT" wait --for=condition=Ready --timeout=15m \
  istio.sailoperator.io/mcm-team-a istio.sailoperator.io/mcm-team-b
kubectl --context "$SPOKE_CONTEXT" get istio.sailoperator.io mcm-team-a mcm-team-b \
  -o custom-columns='MESH:.metadata.name,NAMESPACE:.spec.namespace,REVISION:.status.activeRevisionName'
```

Each row should show the corresponding mesh's `status.controlPlaneNamespace` from the hub and a revision matching its mesh name. Check that each east-west gateway is programmed, its deployment is available, and its Service has a load-balancer address.

```bash
(
  set -e
  for mesh in mcm-team-a mcm-team-b; do
    cp_namespace=$(kubectl --context "$SPOKE_CONTEXT" get istio.sailoperator.io "$mesh" \
      -o jsonpath='{.spec.namespace}')
    kubectl --context "$SPOKE_CONTEXT" -n "$cp_namespace" wait --timeout=15m \
      --for=condition=Programmed gateway.gateway.networking.k8s.io/eastwestgateway
    kubectl --context "$SPOKE_CONTEXT" -n "$cp_namespace" rollout status \
      deployment/eastwestgateway-istio --timeout=15m
    kubectl --context "$SPOKE_CONTEXT" -n "$cp_namespace" wait --timeout=15m \
      --for=jsonpath='{.status.loadBalancer.ingress}' service/eastwestgateway-istio
  done
)
```

If a check times out, inspect the named Istio CR and the `istiod-<revision>` deployment in that mesh's namespace. [Troubleshooting discovery and Istio](troubleshooting.md#mesh-is-ready-but-discovery-or-istio-is-not-working)

## Enroll workloads

On **each spoke**, the managed cluster administrator labels each team's application namespaces for discovery and sidecar injection. Run the following command for Team A's existing `app-team-a` namespace. Repeat for Team B with its namespace, mesh name, and revision. Remove any legacy `istio-injection` label first and recreate existing pods to pick up the selected revision.

```bash
kubectl --context "$SPOKE_CONTEXT" label namespace app-team-a \
  mesh.open-cluster-management.io/mesh-name=mcm-team-a \
  mesh.open-cluster-management.io/mesh-namespace=team-a-ns \
  istio.io/rev=mcm-team-a
```

After the new pods are running, confirm that they joined Team A's revision. Each pod's `sidecar.istio.io/status` annotation should list the `istio-proxy` container and revision `mcm-team-a`. Repeat for Team B with its namespace and revision.

```bash
kubectl --context "$SPOKE_CONTEXT" -n app-team-a get pods \
  -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.annotations.sidecar\.istio\.io/status}{"\n"}{end}'
```

## Remove one mesh

Retire or migrate the departing mesh's workloads before removing its control plane. The hub administrator deletes the Policy and PlacementBinding generated from `meshes/team-a` or `meshes/team-b` and waits for pruning of the Istio CR and Gateway on both spokes, then deletes that mesh's MultiClusterMesh. Keep the shared operator and `IstioCNI/default` resource for the remaining mesh. [PolicyGenerator cleanup](istio-policygenerator.md#cleanup)

## Delegate mesh administration (optional)

The steps above use one hub administrator for both meshes. When delegating, the hub administrator keeps ManagedClusterSet membership, the ManagedClusterSetBinding in each team namespace, and the shared operator and IstioCNI policies. Each team's mesh administrators manage their MultiClusterMesh, Placement, trust chain, and generated Istio Policy and PlacementBinding. The managed cluster administrator labels application namespaces on each spoke. [Enroll workloads](#enroll-workloads)

To let a team administer its own namespace, the hub administrator applies the following Role and RoleBinding in `team-a-ns`. Team A's mesh administrators can then manage their mesh, trust chain, and Placement, check which clusters the Placement selects, and build, apply, and check their PolicyGenerator output as described in [Configure the two PolicyGenerator builds](#configure-the-two-policygenerator-builds). To remove their mesh after its workloads are retired or migrated, they delete their Policy and PlacementBinding, wait for pruning of the Istio CR and Gateway on both spokes, and then delete their MultiClusterMesh. Repeat for Team B with its namespace and mesh administrator group. Give other team members read-only access as needed. [PolicyGenerator cleanup](istio-policygenerator.md#cleanup)

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: mesh-admin
  namespace: team-a-ns
rules:
  - apiGroups: ["mesh.open-cluster-management.io"]
    resources: ["multiclustermeshes"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["cluster.open-cluster-management.io"]
    resources: ["placements"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["cluster.open-cluster-management.io"]
    resources: ["placementdecisions"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["cert-manager.io"]
    resources: ["issuers", "certificates"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["policy.open-cluster-management.io"]
    resources: ["policies", "placementbindings"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: mesh-admin-team-a
  namespace: team-a-ns
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: mesh-admin
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: team-a-mesh-admins
```
