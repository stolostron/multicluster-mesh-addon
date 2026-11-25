#!/usr/bin/env bash
# Runs the customer-facing multi-cluster mesh demo.
#
# The default platform is OpenShift.
# Use PLATFORM=kind for the local Sail environment prepared by `make demo-dev-env`.

set -euo pipefail

fail() {
    printf 'ERROR: %s\n' "$*" >&2
    exit 1
}

PLATFORM="${PLATFORM:-openshift}"
DEMO_KUBECONFIG="${DEMO_KUBECONFIG:-}"
DEMO_DRY_RUN="${DEMO_DRY_RUN:-}"
read -r -a SPOKE_CLUSTERS <<< "${SPOKE_CLUSTERS}"
((${#SPOKE_CLUSTERS[@]} == 3)) || fail "SPOKE_CLUSTERS must contain three cluster names"

MESH_NAMESPACE=mesh-system
MESH_PLACEMENT=mesh-placement
POLICY_RENDER_DIR=/tmp/mcm-addon-demo
CM_NAME=ACM
OPERATOR_NAME=OSSM
BOOKINFO_REF="${BOOKINFO_REF:-release-${ISTIO_VERSION%.*}}"
DEMO_TIMEOUT="${DEMO_TIMEOUT:-5m}"
DEMO_COMMAND_PAUSE=${DEMO_COMMAND_PAUSE:-3}
TYPEWRITER_DELAY=${TYPEWRITER_DELAY:-0.03}
HELM="${HELM:-helm}"
ISTIOCTL="${ISTIOCTL:-istioctl}"
KUSTOMIZE="${KUSTOMIZE:-kustomize}"

export BAT_STYLE=plain
export BAT_PAGING=never
export BAT_THEME="Catppuccin Frappe"

# Use `bat` instead of `cat` to print YAMLs, to get syntax highlights.
cat() {
    yq -C . "$1" | bat
}
export -f cat

# Expecting a KUBECONFIG style variable with path/to/hub.config:path/to/spoke1.config:...
[[ -n "${DEMO_KUBECONFIG}" ]] || fail "DEMO_KUBECONFIG must contain hub and three spoke kubeconfig paths"
IFS=: read -r -a kubeconfig_paths <<< "${DEMO_KUBECONFIG}"

((${#kubeconfig_paths[@]} == 4)) || fail "DEMO_KUBECONFIG must contain four colon-separated paths"
for index in "${!kubeconfig_paths[@]}"; do
    kubeconfig="${kubeconfig_paths[${index}]}"
    [[ -f "${kubeconfig}" ]] || fail "DEMO_KUBECONFIG file not found: ${kubeconfig}"
    [[ -r "${kubeconfig}" ]] || fail "DEMO_KUBECONFIG file is not readable: ${kubeconfig}"
done

# The kubeconfig expected order is hub, then the spokes in matching order to SPOKE_CLUSTERS.
declare -A KUBECONFIGS=([hub]="${kubeconfig_paths[0]}")
for index in "${!SPOKE_CLUSTERS[@]}"; do
    KUBECONFIGS["${SPOKE_CLUSTERS[${index}]}"]="${kubeconfig_paths[$((index + 1))]}"
done

case "${PLATFORM}" in
    openshift)
        KUBECTL=oc
        MESH_NAME=openshift-mesh
        MESH_SAMPLE=samples/openshift.yaml
        OPERATOR_POLICY_SAMPLE=samples/operator-policy-ossm.yaml
        OPERATOR_POLICY_NAME=policy-ossm-operator
        ;;
    kind)
        KUBECTL=kubectl
        CM_NAME=OCM
        OPERATOR_NAME=Sail
        MESH_NAME=basic-mesh
        MESH_SAMPLE=samples/basic.yaml
        OPERATOR_POLICY_SAMPLE=samples/operator-policy-sail.yaml
        OPERATOR_POLICY_NAME=policy-sail-operator
        ;;
    *)
        fail "PLATFORM must be openshift or kind"
        ;;
esac

for tool in "${KUBECTL}" clear envsubst bat yq "${HELM}" "${ISTIOCTL}" "${KUSTOMIZE}"; do
    command -v "${tool}" >/dev/null 2>&1 || fail "required command not found: ${tool}"
done
policy_generator_home="${KUSTOMIZE_PLUGIN_HOME:-${HOME}/.config/kustomize/plugin}"
if [[ ! -x "${policy_generator_home}/policy.open-cluster-management.io/v1/policygenerator/PolicyGenerator" ]]; then
    fail "PolicyGenerator kustomize plugin not found under ${policy_generator_home}; run 'make demo-dev-env' or see docs/istio-policygenerator.md#prerequisites"
fi

if [[ -n "${DEMO_DRY_RUN}" ]]; then
    TYPEWRITER_DELAY=0
    DEMO_COMMAND_PAUSE=0
fi

typewriter() {
    local text="$*"
    local index

    printf '\033[33m$\033[0m '
    sleep 0.2

    for ((index = 0; index < ${#text}; index++)); do
        printf '%s' "${text:index:1}"
        sleep "${TYPEWRITER_DELAY}"
    done
}

demo_comment_fmt() {
    typewriter $'\033[2;39m# '"$1"$'\033[0m'
}

demo_comment() {
    local line
    local -a lines=()

    # Use arguments for inline comments and stdin for heredoc comments.
    if (($# > 0)); then
        mapfile -t lines <<< "$*"
    else
        mapfile -t lines
    fi

    for line in "${lines[@]}"; do
        demo_comment_fmt "${line}"$'\n'
    done
}

demo_title() {
    demo_comment <<EOF
$1
${1//?/=}
EOF
}

demo_logo() {
    local line
    while IFS= read -r line || [[ -n "${line}" ]]; do
        TYPEWRITER_DELAY=0.005 demo_comment $'\033[1;36m'"${line}"
    done
}

demo_run() {
    local command="$*"
    typewriter $'\033[93m'"${command}"$'\033[0m\n'

    [[ -z "${DEMO_DRY_RUN}" ]] || return 0
    if eval "${command}"; then
        sleep "${DEMO_COMMAND_PAUSE}"
    else
        return "$?"
    fi
}

demo_wait() {
    [[ -z "${DEMO_DRY_RUN}" ]] || return 0
    TYPEWRITER_DELAY=0 demo_comment_fmt "<Press any key to continue>"

    # Any pressed character will release and continue
    read -r -n 1 -s
    printf '\n'
    demo_comment ""
}

run_kubectl() {
    # $1 is the cluster key; the remaining arguments are passed to $KUBECTL.
    demo_run "${KUBECTL}" --kubeconfig "${KUBECONFIGS[$1]}" "${@:2}"
}

run_kubectl_apply() {
    # $1 is the cluster, $2 is the manifest, and later arguments are apply options.
    run_kubectl "$1" apply "${@:3}" -f "$2"
    demo_run cat "$2"
}

run_helm() {
    demo_run "${HELM}" --kubeconfig "${KUBECONFIGS[hub]}" "$@"
}

apply_policy() {
    # $1 is the cluster, $2 is the manifest, and later arguments are env var assignments.
    # Raw policy manifests carry no namespace, so apply them into the mesh namespace.
    demo_run "${*:3} envsubst < $2 | ${KUBECTL} --kubeconfig ${KUBECONFIGS[$1]} apply -n ${MESH_NAMESPACE} -f -"
    demo_run "${*:3} envsubst < $2 | yq -C . | bat"
}

install_istio_policy() {
    demo_comment "Generate the Istio policy using the Policy Generator."
    demo_comment "Copy the sample so that we can wire it up to deploy with our mesh."
    demo_run "cp -r samples/policygenerator/. ${POLICY_RENDER_DIR}/"

    demo_comment "Update the Policy Generator copy to use our mesh."
    demo_run "MESH_NAMESPACE=${MESH_NAMESPACE} MESH_NAME=${MESH_NAME} PLACEMENT_NAME=${MESH_PLACEMENT} envsubst < samples/policygenerator/policygenerator.yaml > ${POLICY_RENDER_DIR}/policygenerator.yaml"
    demo_run "cat ${POLICY_RENDER_DIR}/policygenerator.yaml"
    demo_wait
    demo_comment "It contains the Istio and east-west gateway manifests, which resolve the per-cluster values dynamically through hub templates."
    demo_run "cat samples/policygenerator/istio-manifests/istio.yaml"
    demo_run "cat samples/policygenerator/istio-manifests/eastwest-gateway.yaml"
    demo_wait

    demo_comment <<EOF
Now, generate the actual policy bundle and deploy it on the hub.
${CM_NAME}'s policy controller will make sure it's applied on all clusters selected by the placement.
EOF
    demo_run "${KUSTOMIZE} build --enable-alpha-plugins ${POLICY_RENDER_DIR} > ${POLICY_RENDER_DIR}/bundle.yaml"
    run_kubectl hub apply -n "${MESH_NAMESPACE}" -f "${POLICY_RENDER_DIR}/bundle.yaml"
}

run_istioctl_remote_clusters() {
    demo_run "${ISTIOCTL}" remote-clusters --kubeconfig "${KUBECONFIGS[$1]}" -i "\"\${CP_NAMESPACE}\""
}

deploy_bookinfo_version() {
    local DEMO_COMMAND_PAUSE=0
    local cluster="$1"
    local version="$2"
    local bookinfo_base
    local bookinfo_manifest
    local workload_selector

    if [[ "${PLATFORM}" == "openshift" ]]; then
        bookinfo_base="https://raw.githubusercontent.com/openshift-service-mesh/istio/${BOOKINFO_REF}"
    else
        bookinfo_base="https://raw.githubusercontent.com/istio/istio/${BOOKINFO_REF}"
    fi
    bookinfo_manifest="${bookinfo_base}/samples/bookinfo/platform/kube/bookinfo.yaml"

    case "${version}" in
        v1)
            workload_selector="'app in (ratings,reviews),version=v1'"
            ;;
        v2)
            workload_selector="'app=reviews,version=v2'"
            ;;
        v3)
            workload_selector="'app=reviews,version=v3'"
            ;;
        *)
            fail "unsupported Bookinfo version: ${version}"
            ;;
    esac

    demo_comment "Create the Istio-injected Bookinfo namespace on ${cluster}."
    run_kubectl_apply "${cluster}" hack/demo/bookinfo-namespace.yaml
    demo_comment "Apply the reviews and ratings Services and ServiceAccounts on ${cluster}."
    run_kubectl "${cluster}" apply -n bookinfo -f "${bookinfo_manifest}" -l "'service in (reviews,ratings)'"
    run_kubectl "${cluster}" apply -n bookinfo -f "${bookinfo_manifest}" -l "'account in (reviews,ratings)'"
    demo_comment "Deploy the Bookinfo workloads needed on ${cluster}."
    run_kubectl "${cluster}" apply -n bookinfo -f "${bookinfo_manifest}" -l "${workload_selector}"
    demo_comment "Mark reviews-${version} with ${cluster}'s name so each response shows where it came from."
    run_kubectl "${cluster}" set env "deployment/reviews-${version}" "CLUSTER_NAME=${cluster}" -n bookinfo
    demo_comment "Wait for the Bookinfo workloads to finish deploying on ${cluster}."
    run_kubectl "${cluster}" rollout status "deployment/reviews-${version}" \
        -n bookinfo --timeout="${DEMO_TIMEOUT}"
    if [[ "${version}" == "v1" ]]; then
        run_kubectl "${cluster}" wait --for=condition=Available "deployment/ratings-v1" \
            -n bookinfo --timeout="${DEMO_TIMEOUT}"
    fi
}

show_bookinfo_traffic() {
    local request
    local traffic_loop

    request="${KUBECTL} --kubeconfig ${KUBECONFIGS["${SPOKE_CLUSTERS[1]}"]} exec deployment/curl -n bookinfo -c curl -- curl -sS http://reviews:9080/reviews/0"
    traffic_loop="declare -A counts=()
for i in {1..$1}; do
    response=\$(${request} | yq -r '.podname + \" \" + .clustername')
    echo \"\${response}\"
    cluster=\${response##* }
    counts[\${cluster}]=\$((\${counts[\${cluster}]:-0} + 1))
done
printf '\nResponses by cluster:\n'
for cluster in \"\${!counts[@]}\"; do
    printf '  %s  %s\n' \"\${cluster}\" \"\${counts[\${cluster}]}\"
done | sort"
    demo_comment <<EOF
Call the shared reviews service a few times.
Each line shows the pod and cluster that answered.
EOF
    demo_run "${traffic_loop}"
}

clear
demo_logo <<EOF

███╗   ███╗███████╗███████╗██╗  ██╗    █████╗ ██████╗ ██████╗  █████╗ ███╗   ██╗
████╗ ████║██╔════╝██╔════╝██║  ██║   ██╔══██╗██╔══██╗██╔══██╗██╔══██╗████╗  ██║
██╔████╔██║█████╗  ███████╗███████║   ███████║██║  ██║██║  ██║██║  ██║██╔██╗ ██║
██║╚██╔╝██║██╔══╝  ╚════██║██╔══██║   ██╔══██║██║  ██║██║  ██║██║  ██║██║╚██╗██║
██║ ╚═╝ ██║███████╗███████║██║  ██║   ██║  ██║██████╔╝██████╔╝╚█████╔╝██║ ╚████║
╚═╝     ╚═╝╚══════╝╚══════╝╚═╝  ╚═╝   ╚═╝  ╚═╝╚═════╝ ╚═════╝  ╚════╝ ╚═╝  ╚═══╝

                          Multicluster Mesh Addon - DP1
                              ── ${CM_NAME} x ${OPERATOR_NAME} Demo ──

EOF
demo_comment <<EOF
Welcome to the multi-cluster service mesh add-on demo.
The demo runs scripted commands on a real ${CM_NAME} cluster set.
You can copy each command and run it yourself.

The add-on prepares the mesh for installation:
 * Creates each selected cluster's control-plane namespace.
 * Distributes shared trust.
 * Distributes the necessary resources for endpoint discovery.

Once the mesh is prepared, we'll use standard ${CM_NAME} resources to install Istio using the ${OPERATOR_NAME} operator.

We'll start with two clusters, then add a third to show how to scale out.
We'll use the Bookinfo sample app to show traffic distributing across the clusters.
EOF
[[ "${PLATFORM}" == "openshift" ]] && demo_comment "The demo will also install and launch the OSSM console plugin."
demo_comment <<EOF

The demo pauses at key points so you can read the results before continuing.
EOF
demo_wait

demo_title "Step 1: Preparing ${CM_NAME}"
demo_comment <<EOF
${CM_NAME} is already installed, and is the core platform which we'll be working on.
The addon uses ${CM_NAME} to accomplish all the necessary bootstrapping.

Check that all three clusters appear in the hub's inventory and are available.
EOF
run_kubectl hub get managedclusters
run_kubectl hub wait --for=condition=ManagedClusterConditionAvailable=True \
    "managedcluster/${SPOKE_CLUSTERS[0]}" "managedcluster/${SPOKE_CLUSTERS[1]}" "managedcluster/${SPOKE_CLUSTERS[2]}" \
    --timeout=5m
if [[ "${PLATFORM}" == "openshift" ]]; then
    demo_comment "Enable the \`ManifestWorkReplicaSet\` feature gate so the add-on can distribute resources through ${CM_NAME}."
    mwrs_patch='{"spec":{"workConfiguration":{"featureGates":[{"feature":"ManifestWorkReplicaSet","mode":"Enable"}]}}}'
    run_kubectl hub patch clustermanager cluster-manager --type=merge -p "'${mwrs_patch}'"
fi
demo_comment "Install Gateway API CRDs on spokes that do not already provide them."
for cluster in "${SPOKE_CLUSTERS[@]}"; do
    if [[ -n "${DEMO_DRY_RUN}" ]] || ! "${KUBECTL}" --kubeconfig "${KUBECONFIGS["${cluster}"]}" get crd \
        gateways.gateway.networking.k8s.io gatewayclasses.gateway.networking.k8s.io >/dev/null 2>&1; then
        DEMO_COMMAND_PAUSE=0 run_kubectl "${cluster}" apply --server-side \
            -f "https://github.com/kubernetes-sigs/gateway-api/releases/download/${GATEWAY_API_VERSION}/standard-install.yaml"
    fi
done
demo_wait

demo_title "Step 2: Preparing certificates"
demo_comment <<EOF
The add-on uses cert-manager to distribute a shared trust bundle rooted in a provided CA.
For the demo, we'll create a small self-signed trust chain and use that.
In production, use the issuer and trust policy required by your organization.

EOF
if [[ "${PLATFORM}" == "openshift" ]]; then
    demo_comment "Check if cert-manager is deployed on the hub."
    if [[ -z "${DEMO_DRY_RUN}" ]] && \
        "${KUBECTL}" --kubeconfig "${KUBECONFIGS[hub]}" get deployment cert-manager -n cert-manager &>/dev/null; then
        demo_comment "cert-manager is already deployed on the hub, skipping the installation."
    else
        demo_comment "Install the Red Hat cert-manager Operator from the redhat-operators catalog."
        run_kubectl_apply hub hack/demo/cert-manager-operator.yaml
    fi
fi
demo_comment "Wait for cert-manager to become available on the hub."
run_kubectl hub wait --for=create deployment/cert-manager deployment/cert-manager-cainjector \
    deployment/cert-manager-webhook -n cert-manager --timeout=5m
run_kubectl hub wait --for=condition=Available deployment/cert-manager deployment/cert-manager-cainjector \
    deployment/cert-manager-webhook -n cert-manager --timeout=5m
demo_comment "Create the mesh namespace and apply the self-signed root trust chain."
run_kubectl_apply hub hack/demo/mesh-namespace.yaml
run_kubectl_apply hub samples/cert-manager-issuer.yaml -n "${MESH_NAMESPACE}"
demo_comment "Wait for the bootstrap issuer, root certificate, and CA-backed issuer to become ready."
run_kubectl hub wait --for=condition=Ready issuer/mesh-selfsigned-issuer certificate/mesh-root-ca \
    issuer/mesh-root-ca -n "${MESH_NAMESPACE}" --timeout=5m
demo_wait

demo_title "Step 3: Installing the mesh add-on"
addon_args=(--namespace multicluster-mesh-system --create-namespace --wait --timeout 5m)
if [[ "${PLATFORM}" == "kind" ]]; then
    demo_comment "Install the add-on from this branch's chart."
    addon_chart=chart
    addon_args+=(--reset-values
        --set platform=kind --set image.pullPolicy=IfNotPresent
        --set "image.repository=${ADDON_IMAGE_REPOSITORY}"
        --set "image.tag=${ADDON_IMAGE_TAG}")
else
    demo_comment <<EOF
The add-on is not available in ACM or the OLM catalog yet.
Install its controller directly from the project's Helm repository.

Add the add-on's Helm repository.
EOF
    run_helm repo add --force-update multicluster-mesh-addon \
        https://stolostron.github.io/multicluster-mesh-addon
    run_helm repo update
    demo_comment "Install the add-on controller from the Helm chart."
    addon_chart=multicluster-mesh-addon/multicluster-mesh-addon
fi
run_helm upgrade --install multicluster-mesh-addon "${addon_chart}" "${addon_args[@]}"
demo_wait

demo_title "Step 4: Selecting the initial mesh members"
demo_comment <<EOF
Throughout the demo we'll use a Placement selecting clusters labeled as mesh-demo=enabled from the default ClusterSet.

The add-on prepares the resources that the multi-network multi-primary topology needs, so that's what we'll deploy.
Label the first two clusters for selection and give them their Istio network identities.
EOF
run_kubectl hub label managedcluster "${SPOKE_CLUSTERS[0]}" mesh-demo=enabled topology.istio.io/network=network-a --overwrite
run_kubectl hub label managedcluster "${SPOKE_CLUSTERS[1]}" mesh-demo=enabled topology.istio.io/network=network-b --overwrite
demo_comment "Bind the default ClusterSet to the mesh namespace and create the Placement."
run_kubectl_apply hub hack/demo/mesh-placement.yaml -n "${MESH_NAMESPACE}"
demo_wait

demo_title "Step 5: Installing the mesh operator"
demo_comment <<EOF
The ${OPERATOR_NAME} operator is a prerequisite for deploying the Istio control planes.
We'll install it using an OperatorPolicy, referencing the Placement we just created.

Apply the OperatorPolicy.
EOF
INSTALLED_POLICIES=("${OPERATOR_POLICY_NAME}")
run_kubectl_apply hub "${OPERATOR_POLICY_SAMPLE}" -n "${MESH_NAMESPACE}"
demo_comment "The operator now deploys on the spokes in the background while we set up the mesh."
demo_wait

demo_title "Step 6: Creating the MultiClusterMesh"
demo_comment <<EOF
Create the MultiClusterMesh resource on the hub.
The mesh references the same Placement we already created, which selects the member clusters.
The add-on watches this resource and prepares trust and discovery on the selected clusters.
EOF
run_kubectl_apply hub "${MESH_SAMPLE}" -n "${MESH_NAMESPACE}"
demo_wait
demo_comment "Wait for the add-on to report the mesh ready."
run_kubectl hub wait --for=condition=Ready=True "multiclustermesh/${MESH_NAME}" \
    -n "${MESH_NAMESPACE}" --timeout="${DEMO_TIMEOUT}"
run_kubectl hub get "multiclustermesh/${MESH_NAME}" -n "${MESH_NAMESPACE}"
demo_comment "Let's check each cluster's specific conditions."
demo_run "${KUBECTL} --kubeconfig ${KUBECONFIGS[hub]} get multiclustermesh/${MESH_NAME} -n ${MESH_NAMESPACE} -o yaml | yq -C .status.clusterStatus | bat"
demo_comment "Read the auto-derived control plane namespace from the mesh status, which we'll use to access Istio on each cluster."
demo_run "export CP_NAMESPACE=\$(${KUBECTL} --kubeconfig ${KUBECONFIGS[hub]} get multiclustermesh/${MESH_NAME} -n ${MESH_NAMESPACE} -o jsonpath='{.status.controlPlaneNamespace}')"
demo_run "echo \"\${CP_NAMESPACE}\""
demo_wait

demo_title "Step 7: Deploying Istio"
demo_comment <<EOF
The add-on has finished preparing the clusters.
Now we'll install the Istio components through ${CM_NAME} policies.
We set the policies to use the same Placement as the mesh, so they apply to the same selected clusters.
EOF
if [[ "${PLATFORM}" == "openshift" ]]; then
    demo_comment "Install Istio CNI, a cluster-level prerequisite, with its own policy."
    INSTALLED_POLICIES+=("policy-istiocni")
    apply_policy hub samples/policy-istiocni.yaml "CNI_PLACEMENT_NAME=${MESH_PLACEMENT}"
fi
install_istio_policy
demo_comment <<EOF
The operator has been deploying in the background.
The Istio policy applies the control plane as soon as the operator is ready.

Apply a readiness policy that will help us track when the control planes and east-west gateways are up.
EOF
INSTALLED_POLICIES+=("policy-istio-readiness")
apply_policy hub hack/demo/policy-istio-readiness.yaml \
    "MESH_NAME=${MESH_NAME} PLACEMENT_NAME=${MESH_PLACEMENT}"
for policy in "${INSTALLED_POLICIES[@]}"; do
    demo_comment "Wait for ${policy} to become Compliant."
    DEMO_COMMAND_PAUSE=0 run_kubectl hub wait --for="'jsonpath={.status.compliant}'=Compliant" \
        "policy/${policy}" -n "${MESH_NAMESPACE}" --timeout="${DEMO_TIMEOUT}"
done
demo_comment <<EOF

The multi-cluster mesh is deployed and running!
Let's check that the clusters can see each other before deploying Bookinfo.
EOF
run_istioctl_remote_clusters "${SPOKE_CLUSTERS[0]}"
run_istioctl_remote_clusters "${SPOKE_CLUSTERS[1]}"
demo_wait

demo_title "Step 8: Deploying Bookinfo and testing connectivity"
demo_comment <<EOF
Both clusters can see each other in the mesh.
Now let's check that traffic can cross between them using Bookinfo.

EOF
demo_title "Step 8.1: Deploy Bookinfo v1 on ${SPOKE_CLUSTERS[0]}"
demo_comment <<EOF
Deploy the first reviews version on ${SPOKE_CLUSTERS[0]}.
This cluster runs reviews v1 and ratings, which the other reviews versions call for star ratings.
The other clusters will run only the reviews service.
EOF
deploy_bookinfo_version "${SPOKE_CLUSTERS[0]}" v1
demo_wait

demo_title "Step 8.2: Deploy Bookinfo v2 on ${SPOKE_CLUSTERS[1]}"
demo_comment <<EOF
Deploy a different reviews version on ${SPOKE_CLUSTERS[1]}.
Istio will make both versions available through the shared service.
EOF
deploy_bookinfo_version "${SPOKE_CLUSTERS[1]}" v2
demo_wait

demo_title "Step 8.3: Check cross-cluster traffic"
demo_comment <<EOF
Deploy a small curl pod in ${SPOKE_CLUSTERS[1]} and send a few requests to reviews.
We should see responses from both clusters.
EOF
run_kubectl_apply "${SPOKE_CLUSTERS[1]}" test/e2e/testdata/curl.yaml -n bookinfo
run_kubectl "${SPOKE_CLUSTERS[1]}" wait --for=condition=Available deployment/curl -n bookinfo --timeout="${DEMO_TIMEOUT}"
demo_wait
show_bookinfo_traffic 8
demo_wait

demo_title "Step 9: Scaling out to another cluster"
demo_comment <<EOF
Now that we've seen requests cross between the first two clusters, let's add a third one.
Since we're using the same Placement for the mesh and the ${CM_NAME} policies,
the cluster will be scaled out automatically once the Placement picks it up.
The only action we need to do is to label the cluster.

Label the cluster as mesh-demo=enabled and set its Istio network identity.
EOF
run_kubectl hub label managedcluster "${SPOKE_CLUSTERS[2]}" mesh-demo=enabled topology.istio.io/network=network-c --overwrite
demo_comment "Let's wait for the mesh add-on to add ${SPOKE_CLUSTERS[2]} to the mesh status and report the mesh ready."
run_kubectl hub wait --for="'jsonpath={.status.clusterStatus[?(@.clusterName==\"${SPOKE_CLUSTERS[2]}\")].clusterName}=${SPOKE_CLUSTERS[2]}'" \
    --for=condition=Ready=True \
    "multiclustermesh/${MESH_NAME}" -n "${MESH_NAMESPACE}" --timeout="${DEMO_TIMEOUT}"
demo_run "${KUBECTL} --kubeconfig ${KUBECONFIGS[hub]} get multiclustermesh/${MESH_NAME} -n ${MESH_NAMESPACE} -o yaml | yq -C .status | bat"
run_kubectl hub get "multiclustermesh/${MESH_NAME}" -n "${MESH_NAMESPACE}"
demo_wait
demo_comment "The policies we applied scale out automatically to ${SPOKE_CLUSTERS[2]}, let's wait for them to finish."
for policy in "${INSTALLED_POLICIES[@]}"; do
    # The policies are already Compliant on the first two clusters, so the aggregate would return before cluster3 reports; wait on cluster3's own status.
    demo_comment "Wait for ${policy} to become Compliant on ${SPOKE_CLUSTERS[2]}."
    DEMO_COMMAND_PAUSE=0 run_kubectl hub wait \
        --for="'jsonpath={.status.status[?(@.clustername==\"${SPOKE_CLUSTERS[2]}\")].compliant}=Compliant'" \
        "policy/${policy}" -n "${MESH_NAMESPACE}" --timeout="${DEMO_TIMEOUT}"
done
demo_comment <<EOF
The multi-cluster mesh successfully scaled out to ${SPOKE_CLUSTERS[2]}.
Check that ${SPOKE_CLUSTERS[2]} can see the rest of the mesh.
EOF
run_istioctl_remote_clusters "${SPOKE_CLUSTERS[2]}"
demo_wait
demo_comment <<EOF
Now that ${SPOKE_CLUSTERS[2]} is part of the mesh, let's deploy another version of Bookinfo on it and see that traffic gets sent to all 3 clusters.

Deploy the third reviews version on the new cluster.
EOF
deploy_bookinfo_version "${SPOKE_CLUSTERS[2]}" v3
demo_wait
demo_comment "Using the same curl client, we should now also see reviews v3 from ${SPOKE_CLUSTERS[2]}."
show_bookinfo_traffic 12
demo_wait

if [[ "${PLATFORM}" == "openshift" ]]; then
    demo_title "Step 10: Setting up the OSSM Console"
    demo_comment <<EOF
Let's add the OSSM Console plugin to the ACM hub so we can explore the mesh in the console.

First, install the OSSM Console operator.
EOF
    run_kubectl_apply hub hack/demo/kiali-ossm-subscription.yaml
    demo_comment "Wait for the console operator to install."
    run_kubectl hub wait --for=create deployment/kiali-operator \
        -n openshift-operators --timeout=10m
    run_kubectl hub wait --for=condition=Available deployment/kiali-operator \
        -n openshift-operators --timeout=10m
    demo_comment "Create the OSSMConsole resource that enables the Fleet Service Mesh perspective."
    run_kubectl_apply hub hack/demo/ossm-console.yaml
    demo_comment "Wait for the console plugin to be created."
    run_kubectl hub wait --for=create consoleplugin/ossmconsole --timeout=10m
    run_kubectl hub get ossmconsole -A
    run_kubectl hub get consoleplugin ossmconsole
    demo_comment <<EOF
Open the console and navigate to the Fleet Service Mesh perspective.
On the Meshes page, select ${MESH_NAME} to see the cluster status and control plane details.
EOF

    demo_run "console_url=\$(${KUBECTL} --kubeconfig ${KUBECONFIGS[hub]} get route console -n openshift-console -o 'jsonpath=https://{.spec.host}')"
    demo_run "echo \"Console URL: \${console_url}\""
    opener=""
    if command -v xdg-open >/dev/null 2>&1; then
        opener=xdg-open
    elif command -v open >/dev/null 2>&1; then
        opener=open
    fi
    if [[ -z "${opener}" ]]; then
        demo_comment "Open the printed console URL manually."
    elif ! demo_run "${opener} \"\${console_url}\""; then
        demo_comment "Could not open the console URL automatically. Open it manually."
    fi
fi

demo_comment <<EOF
That's it for the demo.
Feel free to keep exploring the mesh.

EOF
if [[ "${PLATFORM}" == "kind" ]]; then
    demo_comment "When you're ready to clean up, run: make demo-dev-clean"
else
    demo_comment <<EOF
When you're ready to clean up:
- Delete the bookinfo namespace on each spoke.
- Delete the ${MESH_NAMESPACE} namespace on the hub, which cleans up the mesh, including Istio and IstioCNI, from the spokes.
- Remove mesh-demo labels and restore the clusters' original network labels.
- Delete ${POLICY_RENDER_DIR}, containing the Istio policy generator and bundle.

The add-on and the operators stay installed.
EOF
fi
