//go:build e2e_multicluster

package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshv1alpha1 "github.com/stolostron/multicluster-mesh-addon/pkg/apis/mesh/v1alpha1"
	meshcontroller "github.com/stolostron/multicluster-mesh-addon/pkg/hub/mesh"
	"github.com/stolostron/multicluster-mesh-addon/pkg/key"
	"github.com/stolostron/multicluster-mesh-addon/test/util"
)

var (
	testdataDir string
	samplesDir  string
)

func init() {
	_, thisFile, _, _ := runtime.Caller(0)
	testdataDir = filepath.Join(filepath.Dir(thisFile), "testdata")
	samplesDir = filepath.Join(filepath.Dir(thisFile), "..", "..", "samples")
}

var _ = Describe("Multi-primary data plane", Ordered, Serial, func() {
	const (
		meshName = "sample-mesh"
		sampleNS = "sample"
	)

	var (
		mesh        *meshv1alpha1.MultiClusterMesh
		meshNS      string
		cpNamespace string
		networks    = map[string]string{
			"cluster1": "network1",
			"cluster2": "network2",
		}
	)

	BeforeAll(func(ctx SpecContext) {
		meshNS = util.UniqueName("mp-test-ns")
		util.CreateNamespace(ctx, hubClient, meshNS)

		Step("Applying mesh Placement sample (ClusterSet binding and Placement)")
		hubClient.ApplyFile(ctx, filepath.Join(samplesDir, "mesh-placement.yaml"), nil, meshNS)

		Step("Setting up cert-manager trust chain in %s", meshNS)
		hubClient.ApplyFile(ctx, filepath.Join(samplesDir, "cert-manager-issuer.yaml"), nil, meshNS)

		Step("Labeling ManagedClusters with network identity")
		for cluster := range spokeClients {
			mc := &clusterv1.ManagedCluster{}
			Expect(hubClient.Get(ctx, key.Of(cluster), mc)).To(Succeed())
			metav1.SetMetaDataLabel(&mc.ObjectMeta, meshcontroller.IstioNetworkLabel, networks[cluster])
			Expect(hubClient.Update(ctx, mc)).To(Succeed())
		}

		Step("Applying MultiClusterMesh sample %s", meshName)
		hubClient.ApplyFile(ctx, filepath.Join(samplesDir, "basic.yaml"), nil, meshNS)

		mesh = &meshv1alpha1.MultiClusterMesh{
			ObjectMeta: metav1.ObjectMeta{Name: meshName, Namespace: meshNS},
		}
		Expect(hubClient.Get(ctx, key.For(mesh), mesh)).To(Succeed())
		cpNamespace = mesh.GetControlPlaneNamespace()

		Step("Waiting for the mesh to become ready")
		Eventually(func(g Gomega) {
			g.Expect(hubClient.Get(ctx, key.For(mesh), mesh)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(mesh.Status.Conditions, meshv1alpha1.ConditionReady)).To(BeTrue())
			g.Expect(mesh.Status.ControlPlaneNamespace).To(Equal(cpNamespace))
		}).Should(Succeed())

		Step("Verifying control plane namespace exists with mesh identity labels")
		for _, spokeClient := range spokeClients {
			ns := &corev1.Namespace{}
			Expect(spokeClient.Get(ctx, key.Of(cpNamespace), ns)).To(Succeed())
			Expect(ns.Labels).To(HaveKey(meshcontroller.IstioNetworkLabel))
			Expect(ns.Labels[meshcontroller.MeshNameLabel]).To(Equal(mesh.Name))
			Expect(ns.Labels[meshcontroller.MeshNamespaceLabel]).To(Equal(mesh.Namespace))
		}
	}, NodeTimeout(5*time.Minute))

	AfterAll(func(ctx SpecContext) {
		collectArtifacts(ctx, "multi-primary",
			[]string{meshNS},
			[]string{cpNamespace, testOperatorNamespace, sampleNS, "istio-cni"},
		)

		Step("Deleting Istio policies so pruning removes Istio resources before the mesh teardown")
		hubClient.DeleteFile(ctx, filepath.Join(samplesDir, "policy-istio-control-plane.yaml"), nil, meshNS)
		hubClient.DeleteFile(ctx, filepath.Join(samplesDir, "policy-istiocni.yaml"), nil, meshNS)

		Step("Cleaning up spoke resources")
		for _, spokeClient := range spokeClients {
			_ = client.IgnoreNotFound(spokeClient.Delete(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: sampleNS},
			}))
			spokeClient.Cleanup(ctx)
		}

		Step("Deleting test mesh %s", meshName)
		if mesh != nil {
			_ = client.IgnoreNotFound(hubClient.Delete(ctx, mesh))

			Step("Waiting for mesh %s to be fully removed", meshName)
			Eventually(func() bool {
				err := hubClient.Get(ctx, key.For(mesh), mesh)
				return apierrors.IsNotFound(err)
			}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(BeTrue())
		}

		Step("Removing network labels from ManagedClusters")
		for cluster := range spokeClients {
			Eventually(func() error {
				mc := &clusterv1.ManagedCluster{}
				if err := hubClient.Get(ctx, key.Of(cluster), mc); err != nil {
					if apierrors.IsNotFound(err) {
						return nil
					}
					return err
				}
				delete(mc.Labels, meshcontroller.IstioNetworkLabel)
				return hubClient.Update(ctx, mc)
			}).WithTimeout(30*time.Second).WithPolling(1*time.Second).Should(Succeed(),
				"failed to remove network label from ManagedCluster %s", cluster)
		}

		Step("Cleaning up hub resources")
		hubClient.Cleanup(ctx)
		_ = client.IgnoreNotFound(hubClient.Delete(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: meshNS},
		}))

		Step("Waiting for policy-pruned Istio resources to be removed from spokes")
		waitForPrunedResource(ctx, istioGVK, spokeClients)
		waitForPrunedResource(ctx, istioCNIGVK, spokeClients)
	})

	When("Istio multi-cluster is deployed", func() {
		BeforeAll(func(ctx SpecContext) {
			Step("Applying IstioCNI policy on the hub")
			hubClient.ApplyFile(ctx, filepath.Join(samplesDir, "policy-istiocni.yaml"), nil, meshNS)

			Step("Applying Istio control plane policy on the hub")
			hubClient.ApplyFile(ctx, filepath.Join(samplesDir, "policy-istio-control-plane.yaml"), nil, meshNS)

			Step("Waiting for the IstioCNI policy to become Compliant")
			waitForPolicyCompliant(ctx, "policy-istiocni", meshNS)

			Step("Waiting for the Istio control plane policy to become Compliant")
			waitForPolicyCompliant(ctx, "policy-istio-sample-mesh", meshNS)

			for cluster, spokeClient := range spokeClients {
				Step("Waiting for istiod to be ready on %s", cluster)
				waitForDeploymentReady(ctx, spokeClient, "istiod", cpNamespace, 5*time.Minute)
				Success("istiod is ready on %s", cluster)
			}

			for cluster, spokeClient := range spokeClients {
				Step("Waiting for east-west gateway deployment to be ready on %s", cluster)
				waitForDeploymentReady(ctx, spokeClient, "eastwestgateway-istio", cpNamespace, 3*time.Minute)

				Step("Waiting for LoadBalancer IP on %s", cluster)
				ip := waitForLoadBalancerIP(ctx, spokeClient, "eastwestgateway-istio", cpNamespace, 3*time.Minute)
				Success("East-west gateway on %s has IP: %s", cluster, ip)
			}
		}, NodeTimeout(15*time.Minute))

		It("should have cross-cluster data plane traffic working", func(ctx SpecContext) {
			Step("Creating sample namespace with istio-injection on both clusters")
			for _, spokeClient := range spokeClients {
				util.CreateNamespace(ctx, spokeClient, sampleNS, map[string]string{
					"istio-injection": "enabled",
				})
			}

			Step("Deploying helloworld Service on both clusters")
			for _, spokeClient := range spokeClients {
				spokeClient.ApplyFile(ctx, filepath.Join(testdataDir, "helloworld-service.yaml"), nil, sampleNS)
			}

			Step("Deploying helloworld-v1 on cluster1")
			spokeClients["cluster1"].ApplyFile(ctx, filepath.Join(testdataDir, "helloworld.yaml"),
				map[string]string{"Version": "v1"}, sampleNS)

			Step("Deploying helloworld-v2 on cluster2")
			spokeClients["cluster2"].ApplyFile(ctx, filepath.Join(testdataDir, "helloworld.yaml"),
				map[string]string{"Version": "v2"}, sampleNS)

			Step("Deploying curl on both clusters")
			for _, spokeClient := range spokeClients {
				spokeClient.ApplyFile(ctx, filepath.Join(testdataDir, "curl.yaml"), nil, sampleNS)
			}

			Step("Waiting for helloworld-v1 to be ready on cluster1")
			waitForDeploymentReady(ctx, spokeClients["cluster1"], "helloworld-v1", sampleNS)

			Step("Waiting for helloworld-v2 to be ready on cluster2")
			waitForDeploymentReady(ctx, spokeClients["cluster2"], "helloworld-v2", sampleNS)

			Step("Waiting for curl to be ready on both clusters")
			for _, spokeClient := range spokeClients {
				waitForDeploymentReady(ctx, spokeClient, "curl", sampleNS)
			}

			Step("Verifying cross-cluster traffic from each cluster")
			for cluster, spokeClient := range spokeClients {
				var sawV1, sawV2 bool
				Eventually(func(g Gomega) {
					output, err := spokeClient.Exec(ctx,
						sampleNS, "deployment/curl", "curl",
						[]string{"curl", "-sS", "--fail", fmt.Sprintf("helloworld.%s:5000/hello", sampleNS)})
					if err == nil {
						sawV1 = sawV1 || strings.Contains(output, "v1")
						sawV2 = sawV2 || strings.Contains(output, "v2")
					}
					g.Expect(sawV1).To(BeTrue(), "never saw v1 from %s", cluster)
					g.Expect(sawV2).To(BeTrue(), "never saw v2 from %s", cluster)
				}).WithTimeout(3 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())
				Success("Cross-cluster traffic verified from %s", cluster)
			}
		}, SpecTimeout(8*time.Minute))
	})
})

var (
	istioGVK = schema.GroupVersionKind{
		Group: "sailoperator.io", Version: "v1", Kind: "Istio",
	}
	istioCNIGVK = schema.GroupVersionKind{
		Group: "sailoperator.io", Version: "v1", Kind: "IstioCNI",
	}
)

// waitForPolicyCompliant waits until the policy reports Compliant in aggregate and on
// every spoke cluster. The aggregate status can be Compliant while a spoke has not
// reported yet, so the per-cluster check is what actually gates on every cluster.
func waitForPolicyCompliant(ctx context.Context, name, namespace string) {
	policyGVK := schema.GroupVersionKind{
		Group: "policy.open-cluster-management.io", Version: "v1", Kind: "Policy",
	}
	Eventually(func(g Gomega) {
		policy := &unstructured.Unstructured{}
		policy.SetGroupVersionKind(policyGVK)
		g.Expect(hubClient.Get(ctx, key.Of(name, namespace), policy)).To(Succeed())
		compliant, found, err := unstructured.NestedString(policy.Object, "status", "compliant")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue(), "policy %s/%s has no compliance status yet", namespace, name)
		g.Expect(compliant).To(Equal("Compliant"))

		statuses, found, err := unstructured.NestedSlice(policy.Object, "status", "status")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue(), "policy %s/%s has no per-cluster status yet", namespace, name)
		states := map[string]string{}
		for _, status := range statuses {
			entry, ok := status.(map[string]any)
			if !ok {
				continue
			}
			cluster, _, _ := unstructured.NestedString(entry, "clustername")
			state, _, _ := unstructured.NestedString(entry, "compliant")
			if cluster != "" {
				states[cluster] = state
			}
		}
		for cluster := range spokeClients {
			g.Expect(states).To(HaveKeyWithValue(cluster, "Compliant"),
				"policy %s/%s is not Compliant on %s; per-cluster compliance: %v",
				namespace, name, cluster, states)
		}
	}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	Success("Policy %s/%s is Compliant on all clusters", namespace, name)
}

// waitForPrunedResource waits until a cluster-scoped resource is gone from every spoke.
// The policies set pruneObjectBehavior: DeleteIfCreated, so deleting them on the hub
// removes the resources they created on the spokes asynchronously.
func waitForPrunedResource(ctx context.Context, gvk schema.GroupVersionKind, clients map[string]*util.E2EClient) {
	for cluster, c := range clients {
		Eventually(func() bool {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(gvk)
			return apierrors.IsNotFound(c.Get(ctx, key.Of("default"), obj))
		}).WithTimeout(2*time.Minute).WithPolling(2*time.Second).Should(BeTrue(),
			"%s default was not pruned from %s", gvk.Kind, cluster)
	}
}

func waitForDeploymentReady(ctx context.Context, k8sClient client.Client, name, namespace string, timeout ...time.Duration) {
	e := Eventually(func(g Gomega) {
		deploy := &appsv1.Deployment{}
		g.Expect(k8sClient.Get(ctx, key.Of(name, namespace), deploy)).To(Succeed())
		g.Expect(deploy.Status.ObservedGeneration).To(Equal(deploy.Generation),
			"deployment %s/%s status not yet observed for current generation", namespace, name)
		g.Expect(deploy.Status.Conditions).To(ContainElement(And(
			HaveField("Type", appsv1.DeploymentAvailable),
			HaveField("Status", corev1.ConditionTrue),
		)), "deployment %s/%s is not Available", namespace, name)
	}).WithPolling(2 * time.Second)
	if len(timeout) > 0 {
		e = e.WithTimeout(timeout[0])
	}
	e.Should(Succeed())
}

func waitForLoadBalancerIP(ctx context.Context, k8sClient client.Client, name, namespace string, timeout ...time.Duration) string {
	var address string
	e := Eventually(func(g Gomega) {
		svc := &corev1.Service{}
		g.Expect(k8sClient.Get(ctx, key.Of(name, namespace), svc)).To(Succeed())
		g.Expect(svc.Status.LoadBalancer.Ingress).NotTo(BeEmpty(),
			"service %s/%s has no LoadBalancer ingress", namespace, name)
		address = svc.Status.LoadBalancer.Ingress[0].IP
		if address == "" {
			address = svc.Status.LoadBalancer.Ingress[0].Hostname
		}
		g.Expect(address).NotTo(BeEmpty(), "service %s/%s has no IP or hostname", namespace, name)
	}).WithPolling(2 * time.Second)
	if len(timeout) > 0 {
		e = e.WithTimeout(timeout[0])
	}
	e.Should(Succeed())
	return address
}
