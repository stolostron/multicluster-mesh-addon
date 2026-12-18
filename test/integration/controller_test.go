//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "open-cluster-management.io/api/cluster/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/multicluster-mesh-addon/pkg/key"
	clusterv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	workv1 "open-cluster-management.io/api/work/v1"
	workv1alpha1 "open-cluster-management.io/api/work/v1alpha1"

	meshv1alpha1 "github.com/stolostron/multicluster-mesh-addon/pkg/apis/mesh/v1alpha1"
	meshcontroller "github.com/stolostron/multicluster-mesh-addon/pkg/hub/mesh"
	"github.com/stolostron/multicluster-mesh-addon/test/util"
	msav1beta1 "open-cluster-management.io/managed-serviceaccount/apis/authentication/v1beta1"
)

const rotatedTokenData = "new-token-data"

var _ = Describe("MultiClusterMesh Controller", func() {
	var (
		testNs        string
		testPlacement string
		meshName      string
		clusterName   string
	)

	BeforeEach(func() {
		testNs = util.UniqueName("test-ns")
		testPlacement = util.UniqueName("placement")
		meshName = util.UniqueName("mesh")
		clusterName = util.UniqueName("cluster")

		util.CreateNamespace(ctx, k8sClient, testNs)
	})

	AfterEach(func() {
		meshList := &meshv1alpha1.MultiClusterMeshList{}
		_ = k8sClient.List(ctx, meshList)
		for i := range meshList.Items {
			_ = k8sClient.Delete(ctx, &meshList.Items[i])
		}

		workList := &workv1.ManifestWorkList{}
		_ = k8sClient.List(ctx, workList)
		for i := range workList.Items {
			_ = k8sClient.Delete(ctx, &workList.Items[i])
		}

		msaList := &msav1beta1.ManagedServiceAccountList{}
		_ = k8sClient.List(ctx, msaList)
		for i := range msaList.Items {
			_ = k8sClient.Delete(ctx, &msaList.Items[i])
		}

		clusterList := &clusterv1.ManagedClusterList{}
		_ = k8sClient.List(ctx, clusterList)
		for i := range clusterList.Items {
			_ = k8sClient.Delete(ctx, &clusterList.Items[i])
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterList.Items[i].Name}}
			_ = k8sClient.Delete(ctx, ns)
		}

		pdList := &clusterv1beta1.PlacementDecisionList{}
		_ = k8sClient.List(ctx, pdList)
		for i := range pdList.Items {
			_ = k8sClient.Delete(ctx, &pdList.Items[i])
		}

		placementList := &clusterv1beta1.PlacementList{}
		_ = k8sClient.List(ctx, placementList)
		for i := range placementList.Items {
			_ = k8sClient.Delete(ctx, &placementList.Items[i])
		}

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNs}}
		_ = k8sClient.Delete(ctx, ns)
	})

	Context("Basic reconciliation", func() {
		When("two clusters exist", func() {
			var cluster2Name string

			BeforeEach(func() {
				cluster2Name = util.UniqueName("cluster")

				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				util.CreateManagedCluster(ctx, k8sClient, cluster2Name)
				createPlacementWithDecision(testPlacement, testNs, clusterName, cluster2Name)
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				simulateDiscoveryDistributed(mesh, clusterName)
				simulateDiscoveryDistributed(mesh, cluster2Name)
			})

			It("should create control plane namespace ManifestWorks and become ready", func() {
				cpNs := cpNamespaceFor(meshName, testNs)

				cpNsWork1, ns1 := expectControlPlaneNamespaceManifestWork(clusterName, cpNs)
				cpNsWork2, ns2 := expectControlPlaneNamespaceManifestWork(cluster2Name, cpNs)

				expectMeshOwnedLabels(cpNsWork1.Labels, meshName, testNs, clusterName)
				expectMeshOwnedLabels(cpNsWork2.Labels, meshName, testNs, cluster2Name)

				Expect(ns1.Labels[meshcontroller.MeshNameLabel]).To(Equal(meshName))
				Expect(ns1.Labels[meshcontroller.MeshNamespaceLabel]).To(Equal(testNs))
				Expect(ns2.Labels[meshcontroller.MeshNameLabel]).To(Equal(meshName))
				Expect(ns2.Labels[meshcontroller.MeshNamespaceLabel]).To(Equal(testNs))

				expectPlacementSelected(meshName, testNs, clusterName, meshv1alpha1.ReasonSelected)
				expectPlacementSelected(meshName, testNs, cluster2Name, meshv1alpha1.ReasonSelected)
				expectMeshReady(meshName, testNs)
				expectStatusControlPlaneNamespace(meshName, testNs)
			})
		})

		When("referencing a non-existent Placement", func() {
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, "nonexistent-placement")
			})

			It("should report PlacementNotFound", func() {
				expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonPlacementNotFound)
				expectNoManifestWorks()
			})

			It("should reconcile when the Placement is created with clusters", func() {
				expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonPlacementNotFound)
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision("nonexistent-placement", testNs, clusterName)
				simulateDiscoveryDistributed(mesh, clusterName)
				expectControlPlaneNamespace(meshName, testNs, clusterName)
				expectMeshReady(meshName, testNs)
			})
		})

		When("Placement selects no clusters", func() {
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				createPlacementWithDecision(testPlacement, testNs)
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
			})

			It("should report NoClustersSelected", func() {
				expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonNoClustersSelected)
				expectNoManifestWorks()
			})

			It("should process a cluster when it's added to the PlacementDecision", func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				updatePlacementWithDecision(testPlacement, testNs, clusterName)
				simulateDiscoveryDistributed(mesh, clusterName)
				expectControlPlaneNamespace(meshName, testNs, clusterName)
				expectMeshReady(meshName, testNs)
			})

			It("should remove all cluster resources after the grace period", func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				updatePlacementWithDecision(testPlacement, testNs, clusterName)
				simulateDiscoveryDistributed(mesh, clusterName)
				expectMeshReady(meshName, testNs)

				updatePlacementWithDecision(testPlacement, testNs)

				expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonNoClustersSelected)
				expectPlacementSelected(meshName, testNs, clusterName, meshv1alpha1.ReasonRemovalPending)

				util.ExpectResourceDeleted(ctx, k8sClient, &workv1.ManifestWork{},
					meshcontroller.ManifestWorkNameCPNSPrefix+cpNamespaceFor(meshName, testNs), clusterName)
				expectNoClusterStatus(meshName, testNs, clusterName)
			})
		})

		It("should not tear down infrastructure when PlacementDecision count is inconsistent with NumberOfSelectedClusters", func() {
			util.CreateManagedCluster(ctx, k8sClient, clusterName)
			createPlacementWithDecision(testPlacement, testNs, clusterName)
			util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
			expectControlPlaneNamespace(meshName, testNs, clusterName)

			By("simulating a transient PlacementDecision gap — decisions emptied but NumberOfSelectedClusters still 1")
			pd := &clusterv1beta1.PlacementDecision{}
			Expect(k8sClient.Get(ctx, key.Of(testPlacement+"-decision-1", testNs), pd)).To(Succeed())
			pd.Status.Decisions = []clusterv1beta1.ClusterDecision{}
			Expect(k8sClient.Status().Update(ctx, pd)).To(Succeed())

			By("verifying ManifestWorks are NOT deleted during the inconsistency")
			Consistently(func() []workv1.ManifestWork {
				workList := &workv1.ManifestWorkList{}
				Expect(k8sClient.List(ctx, workList)).To(Succeed())
				return workList.Items
			}).ShouldNot(BeEmpty())

			By("resolving the inconsistency — setting NumberOfSelectedClusters to 0")
			updatePlacementWithDecision(testPlacement, testNs)
			expectAllManifestWorksDeleted()
		})

		It("should add finalizer on MultiClusterMesh creation", func() {
			createPlacementWithDecision(testPlacement, testNs)
			util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
			expectFinalizer(meshName, testNs)
		})

		When("a cluster is pushed to another PlacementDecision while a new one is added", func() {
			var clusters []string
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				clusters = []string{clusterName, util.UniqueName("cluster"), util.UniqueName("cluster"), util.UniqueName("cluster")}
				for _, name := range clusters {
					util.CreateManagedCluster(ctx, k8sClient, name)
				}

				createPlacementWithDecision(testPlacement, testNs, clusters[0], clusters[1])
				util.CreatePlacementDecision(ctx, k8sClient, testPlacement+"-decision-2", testPlacement, testNs, clusters[2])
				util.UpdatePlacementSelectedCount(ctx, k8sClient, testPlacement, testNs, 3)

				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				simulateDiscoveryDistributed(mesh, clusters[0])
				simulateDiscoveryDistributed(mesh, clusters[1])
				simulateDiscoveryDistributed(mesh, clusters[2])
				expectMeshReady(meshName, testNs)
			})

			It("should defer removal until the PlacementDecisions settle", func() {
				cpnsWork, _ := expectControlPlaneNamespace(meshName, testNs, clusters[0])

				By("rewriting the first PlacementDecision while the second keeps stale content")
				// Simulates OCM mid-write: the added cluster takes the pushed cluster's slot in decision-1, decision-2 still holds the old content, and the count still reflects the old selection.
				// The deduped set matches the stale count, so the reconcile proceeds and the removal must be deferred.
				util.UpdatePlacementDecision(ctx, k8sClient, testPlacement+"-decision-1", testNs, clusters[1], clusters[3])

				expectPlacementSelected(meshName, testNs, clusters[0], meshv1alpha1.ReasonRemovalPending)

				By("completing the redistribution")
				util.UpdatePlacementDecision(ctx, k8sClient, testPlacement+"-decision-2", testNs, clusters[0], clusters[2])
				util.UpdatePlacementSelectedCount(ctx, k8sClient, testPlacement, testNs, 4)

				expectPlacementSelected(meshName, testNs, clusters[0], meshv1alpha1.ReasonSelected)
				preservedWork, _ := expectControlPlaneNamespace(meshName, testNs, clusters[0])
				Expect(preservedWork.UID).To(Equal(cpnsWork.UID))
				expectControlPlaneNamespace(meshName, testNs, clusters[3])
				simulateDiscoveryDistributed(mesh, clusters[3])
				expectMeshReady(meshName, testNs)
			})
		})

		Context("Control plane namespace", func() {
			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
			})

			It("should derive a unique control plane namespace from mesh identity", func() {
				util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)

				_, ns := expectControlPlaneNamespace(meshName, testNs, clusterName)
				Expect(ns.Name).To(Equal(cpNamespaceFor(meshName, testNs)))
				expectStatusControlPlaneNamespace(meshName, testNs)
			})

			It("should default network label to cluster name", func() {
				util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)

				_, ns := expectControlPlaneNamespace(meshName, testNs, clusterName)
				Expect(ns.Labels[meshcontroller.IstioNetworkLabel]).To(Equal(clusterName))
			})

			It("should use network label from ManagedCluster when set", func() {
				updateClusterLabel(clusterName, meshcontroller.IstioNetworkLabel, "network-east")
				util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)

				_, ns := expectControlPlaneNamespace(meshName, testNs, clusterName)
				Expect(ns.Labels[meshcontroller.IstioNetworkLabel]).To(Equal("network-east"))
			})

			It("should sync network label when ManagedCluster label is updated after mesh creation", func() {
				util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				expectControlPlaneNamespace(meshName, testNs, clusterName)

				updateClusterLabel(clusterName, meshcontroller.IstioNetworkLabel, "network-west")

				Eventually(func() string {
					_, ns := expectControlPlaneNamespace(meshName, testNs, clusterName)
					return ns.Labels[meshcontroller.IstioNetworkLabel]
				}).Should(Equal("network-west"))
			})
		})

		Context("ManagedCluster client config updates", func() {
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				setupMsaTokenSecret(mesh, clusterName)
			})

			It("should reconcile when ManagedCluster client config URL changes", func() {
				expectManifestWorkReplicaSet(meshName, testNs, assertRemoteSecretContains(clusterName, "https://"+clusterName+":6443"))

				By("updating the ManagedCluster API server URL")
				cluster := &clusterv1.ManagedCluster{}
				Expect(k8sClient.Get(ctx, key.Of(clusterName), cluster)).To(Succeed())
				oldGeneration := cluster.Generation
				cluster.Spec.ManagedClusterClientConfigs = []clusterv1.ClientConfig{{URL: "https://new-api-server:6443"}}
				Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
				Expect(cluster.Generation).To(BeNumerically(">", oldGeneration))

				By("verifying the ManifestWorkReplicaSet remote secret reflects the new URL")
				expectManifestWorkReplicaSet(meshName, testNs, assertRemoteSecretContains(clusterName, "https://new-api-server:6443"))
			})
		})

		When("referencing a Placement with a cluster", func() {
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				expectControlPlaneNamespace(meshName, testNs, clusterName)
			})

			It("should cleanup ManifestWorks when the cluster is removed from PlacementDecision", func() {
				updatePlacementWithDecision(testPlacement, testNs)

				// The cluster should temporarily show a RemovalPending until we remove all resources from it.
				expectPlacementSelected(meshName, testNs, clusterName, meshv1alpha1.ReasonRemovalPending)

				expectAllManifestWorksDeleted()
				expectNoClusterStatus(meshName, testNs, clusterName)
			})

			It("should defer ManifestWork cleanup until PlacementDecision is updated after cluster deletion", func() {
				util.DeleteResource(ctx, k8sClient, &clusterv1.ManagedCluster{}, clusterName, "")

				By("verifying ManifestWorks are preserved while PlacementDecision still lists the cluster")
				Consistently(func() []workv1.ManifestWork {
					workList := &workv1.ManifestWorkList{}
					Expect(k8sClient.List(ctx, workList)).To(Succeed())
					return workList.Items
				}).ShouldNot(BeEmpty())

				By("simulating Placement controller removing the cluster from PlacementDecision")
				updatePlacementWithDecision(testPlacement, testNs)
				expectAllManifestWorksDeleted()
				expectNoClusterStatus(meshName, testNs, clusterName)
			})

			It("should recreate control plane namespace ManifestWork when it is externally deleted", func() {
				work, _ := expectControlPlaneNamespace(meshName, testNs, clusterName)
				originalUID := work.UID
				Expect(k8sClient.Delete(ctx, work)).To(Succeed())
				Eventually(func() types.UID {
					recreated, _ := expectControlPlaneNamespace(meshName, testNs, clusterName)
					return recreated.UID
				}).ShouldNot(Equal(originalUID))
			})

			When("two meshes target the same cluster", func() {
				var otherNs, otherMesh string

				BeforeEach(func() {
					otherNs = util.UniqueName("other-ns")
					otherMesh = util.UniqueName("other-mesh")
					util.CreateNamespace(ctx, k8sClient, otherNs)
					otherPlacement := util.UniqueName("placement")
					createPlacementWithDecision(otherPlacement, otherNs, clusterName)
					other := util.CreateMultiClusterMesh(ctx, k8sClient, otherMesh, otherNs, otherPlacement)
					simulateDiscoveryDistributed(mesh, clusterName)
					simulateDiscoveryDistributed(other, clusterName)
				})

				It("should give each mesh a distinct control plane namespace", func() {
					cpNs1 := cpNamespaceFor(meshName, testNs)
					cpNs2 := cpNamespaceFor(otherMesh, otherNs)
					Expect(cpNs1).NotTo(Equal(cpNs2))

					expectControlPlaneNamespace(meshName, testNs, clusterName)
					expectControlPlaneNamespace(otherMesh, otherNs, clusterName)
					expectMeshReady(meshName, testNs)
					expectMeshReady(otherMesh, otherNs)
				})

				It("should keep the other mesh ManifestWorks when one mesh is deleted", func() {
					expectControlPlaneNamespace(otherMesh, otherNs, clusterName)
					util.DeleteResource(ctx, k8sClient, &meshv1alpha1.MultiClusterMesh{}, otherMesh, otherNs)
					expectControlPlaneNamespace(meshName, testNs, clusterName)
				})

				It("should delete all ManifestWorks when both meshes are deleted", func() {
					expectControlPlaneNamespace(otherMesh, otherNs, clusterName)
					util.DeleteResource(ctx, k8sClient, &meshv1alpha1.MultiClusterMesh{}, meshName, testNs)
					util.DeleteResource(ctx, k8sClient, &meshv1alpha1.MultiClusterMesh{}, otherMesh, otherNs)
					expectAllManifestWorksDeleted()
				})
			})
		})
	})

	Context("Mesh Ready status", func() {
		var cluster2Name string

		BeforeEach(func() {
			cluster2Name = util.UniqueName("cluster")

			util.CreateManagedCluster(ctx, k8sClient, clusterName)
			util.CreateManagedCluster(ctx, k8sClient, cluster2Name)
			createPlacementWithDecision(testPlacement, testNs, clusterName, cluster2Name)
		})

		It("should require discovery distributed on all clusters", func() {
			mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
			expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

			simulateDiscoveryDistributed(mesh, clusterName)
			expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

			simulateDiscoveryDistributed(mesh, cluster2Name)
			expectMeshReady(meshName, testNs)
		})

		When("trust is configured", func() {
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement, util.CertManagerSpec("mesh-issuer"))
				simulateDiscoveryDistributed(mesh, clusterName)
				simulateDiscoveryDistributed(mesh, cluster2Name)
				expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)
			})

			It("should report the TrustDistributed condition is CertificatePending before cacerts secret exists", func() {
				expectClusterTrustCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonCertificatePending)
			})

			It("should require trust distributed on all clusters", func() {
				By("trust distributed on one cluster, mesh should stay not-ready")
				simulateTrustDistributed(mesh, clusterName)
				expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

				By("trust distributed on all clusters, mesh should become ready")
				simulateTrustDistributed(mesh, cluster2Name)
				expectMeshReady(meshName, testNs)
			})

			Context("with trust distributed on both clusters", func() {
				BeforeEach(func() {
					simulateTrustDistributed(mesh, clusterName)
					simulateTrustDistributed(mesh, cluster2Name)
					expectMeshReady(meshName, testNs)
				})

				It("should become not-ready when a cluster loses trust distribution", func() {
					By("simulating a cluster losing its trust distribution")
					work := expectCacertsManifestWork(mesh, clusterName)
					util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkAvailable, metav1.ConditionFalse)

					expectClusterTrustCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributionPending)
					expectClusterTrustCondition(meshName, testNs, cluster2Name, meshv1alpha1.ReasonDistributed)
					expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

					By("simulating the cluster having trust distributed back")
					util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkAvailable, metav1.ConditionTrue)
					expectMeshReady(meshName, testNs)
				})

				It("should report trust pending while a rotated certificate is being distributed", func() {
					By("rotating the hub certificate Secret")
					secret := &corev1.Secret{}
					Expect(k8sClient.Get(ctx, key.Of(meshcontroller.CacertsName(mesh, clusterName), testNs), secret)).To(Succeed())
					secret.Data["tls.crt"] = []byte("rotated-cert-data")
					Expect(k8sClient.Update(ctx, secret)).To(Succeed())

					expectClusterTrustCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributionPending)
					expectClusterTrustCondition(meshName, testNs, cluster2Name, meshv1alpha1.ReasonDistributed)
					expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

					By("completing distribution of the rotated certificate")
					work := expectCacertsManifestWork(mesh, clusterName)
					util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkApplied, metav1.ConditionTrue)
					expectClusterTrustCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributed)
					expectMeshReady(meshName, testNs)
				})
			})
		})
	})

	Context("Validation", func() {
		BeforeEach(func() {
			util.CreateManagedCluster(ctx, k8sClient, clusterName)
			createPlacementWithDecision(testPlacement, testNs, clusterName)
			util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
			expectControlPlaneNamespace(meshName, testNs, clusterName)
		})

		When("metadata.name exceeds 63 characters", func() {
			It("should reject creation", func() {
				expectInvalidCreateMeshFailure(
					"a-mesh-name-that-is-way-too-long-and-exceeds-the-sixty-three-character-limit", testNs,
					meshv1alpha1.MultiClusterMeshSpec{PlacementRef: meshv1alpha1.PlacementReference{Name: testPlacement}},
					"metadata.name must not exceed 63 characters")
			})
		})

		When("metadata.name contains a dot", func() {
			It("should reject creation", func() {
				expectInvalidCreateMeshFailure("prod.mesh", testNs,
					meshv1alpha1.MultiClusterMeshSpec{PlacementRef: meshv1alpha1.PlacementReference{Name: testPlacement}},
					"metadata.name must be a valid DNS label")
			})
		})

		When("spec.placementRef.name is empty", func() {
			It("should reject creation", func() {
				expectInvalidCreateMeshFailure(meshName+"-empty", testNs,
					meshv1alpha1.MultiClusterMeshSpec{PlacementRef: meshv1alpha1.PlacementReference{Name: ""}},
					"spec.placementRef.name")
			})
		})
	})

	Context("Deleting MultiClusterMesh", func() {
		It("should delete related ManifestWorks", func() {
			cluster2 := util.UniqueName("cluster2")
			util.CreateManagedCluster(ctx, k8sClient, clusterName)
			util.CreateManagedCluster(ctx, k8sClient, cluster2)
			createPlacementWithDecision(testPlacement, testNs, clusterName, cluster2)
			util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
			expectFinalizer(meshName, testNs)
			expectControlPlaneNamespace(meshName, testNs, clusterName)
			expectControlPlaneNamespace(meshName, testNs, cluster2)

			cpNsMWName := meshcontroller.ManifestWorkNameCPNSPrefix + cpNamespaceFor(meshName, testNs)
			util.DeleteResource(ctx, k8sClient, &meshv1alpha1.MultiClusterMesh{}, meshName, testNs)
			util.ExpectResourceDeleted(ctx, k8sClient, &workv1.ManifestWork{}, cpNsMWName, clusterName)
			util.ExpectResourceDeleted(ctx, k8sClient, &workv1.ManifestWork{}, cpNsMWName, cluster2)
		})

		It("should work when Placement doesn't exist", func() {
			util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, "nonexistent-placement")
			expectFinalizer(meshName, testNs)

			util.DeleteResource(ctx, k8sClient, &meshv1alpha1.MultiClusterMesh{}, meshName, testNs)
		})

		It("should remove a pending cluster's resources on mesh deletion", func() {
			util.CreateManagedCluster(ctx, k8sClient, clusterName)
			createPlacementWithDecision(testPlacement, testNs, clusterName)
			mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
			simulateDiscoveryDistributed(mesh, clusterName)
			expectMeshReady(meshName, testNs)

			updatePlacementWithDecision(testPlacement, testNs)
			expectPlacementSelected(meshName, testNs, clusterName, meshv1alpha1.ReasonRemovalPending)

			util.DeleteResource(ctx, k8sClient, &meshv1alpha1.MultiClusterMesh{}, meshName, testNs)
			util.ExpectResourceDeleted(ctx, k8sClient, &workv1.ManifestWork{},
				meshcontroller.ManifestWorkNameCPNSPrefix+cpNamespaceFor(meshName, testNs), clusterName)
		})
	})

	Context("Certificate distribution", func() {
		When("cert-manager issuer is configured", func() {
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement, util.CertManagerSpec("mesh-issuer"))
			})

			It("should create Certificate resource with owner reference", func() {
				cert := expectCertificate(testNs, clusterName, meshName, "mesh-issuer", "Issuer")

				Expect(cert.OwnerReferences).To(HaveLen(1))
				ownerRef := cert.OwnerReferences[0]
				Expect(ownerRef.APIVersion).To(Equal(meshv1alpha1.GroupVersion.String()))
				Expect(ownerRef.Kind).To(Equal("MultiClusterMesh"))
				Expect(ownerRef.Name).To(Equal(meshName))
				Expect(ownerRef.UID).To(Equal(mesh.UID))
				Expect(*ownerRef.Controller).To(BeTrue())
				Expect(*ownerRef.BlockOwnerDeletion).To(BeTrue())
			})

			It("should set Subject and URI SAN on Certificate", func() {
				longCluster := "ci-managed-cluster-with-a-long-generated-name-for-subject-test"
				util.CreateManagedCluster(ctx, k8sClient, longCluster)
				updatePlacementWithDecision(testPlacement, testNs, clusterName, longCluster)

				cert := expectCertificate(testNs, longCluster, meshName, "mesh-issuer", "Issuer")

				Expect(cert.Spec.Subject).NotTo(BeNil())
				Expect(cert.Spec.Subject.Organizations).To(ConsistOf(meshName))
				Expect(cert.Spec.Subject.OrganizationalUnits).To(ConsistOf(longCluster))

				expectedSAN := "spiffe://" + meshName + "/cluster/" + longCluster + "/ca/istio-ca"
				Expect(cert.Spec.URIs).To(ConsistOf(expectedSAN))
			})

			It("should restore Certificate spec when externally modified", func() {
				cert := expectCertificate(testNs, clusterName, meshName, "mesh-issuer", "Issuer")

				cert.Spec.CommonName = "tampered"
				Expect(k8sClient.Update(ctx, cert)).To(Succeed())

				Eventually(func() string {
					c := &certmanagerv1.Certificate{}
					if err := k8sClient.Get(ctx, key.For(cert), c); err != nil {
						return ""
					}
					return c.Spec.CommonName
				}).Should(Equal("Istio CA"))
			})

			It("should recreate Certificate when it is externally deleted", func() {
				cert := expectCertificate(testNs, clusterName, meshName, "mesh-issuer", "Issuer")
				originalUID := cert.UID
				Expect(k8sClient.Delete(ctx, cert)).To(Succeed())

				Eventually(func() types.UID {
					return expectCertificate(testNs, clusterName, meshName, "mesh-issuer", "Issuer").UID
				}).ShouldNot(Equal(originalUID))
			})

			It("should create ManifestWork when cacerts secret is created", func() {
				util.CreateCacertsSecret(ctx, k8sClient, mesh, clusterName)

				work := expectCacertsManifestWork(mesh, clusterName)
				expectCacertsSecretManifest(work, mesh.GetControlPlaneNamespace())
			})

			It("should update ManifestWork when cacerts secret is updated", func() {
				secret := util.CreateCacertsSecret(ctx, k8sClient, mesh, clusterName)
				expectCacertsManifestWork(mesh, clusterName)

				secret.Data["tls.crt"] = []byte("updated-cert-data")
				Expect(k8sClient.Update(ctx, secret)).To(Succeed())

				Eventually(func() string {
					work := &workv1.ManifestWork{}
					if err := k8sClient.Get(ctx, key.Of(meshcontroller.CacertsManifestWorkName(mesh), clusterName), work); err != nil {
						return ""
					}
					manifestSecret := &corev1.Secret{}
					if err := unmarshalManifest(work.Spec.Workload.Manifests[0], manifestSecret); err != nil {
						return ""
					}
					return string(manifestSecret.Data["tls.crt"])
				}).Should(Equal("updated-cert-data"))
			})

			When("another mesh is targeting the same cluster", func() {
				var otherMeshName string
				var otherMesh *meshv1alpha1.MultiClusterMesh

				BeforeEach(func() {
					otherMeshName = util.UniqueName("other-mesh")
					otherMesh = util.CreateMultiClusterMesh(ctx, k8sClient, otherMeshName, testNs, testPlacement, util.CertManagerSpec("mesh-issuer"))
				})

				It("should have distinct names for certificates", func() {
					cert1 := expectCertificate(testNs, clusterName, meshName, "mesh-issuer", "Issuer")
					cert2 := expectCertificate(testNs, clusterName, otherMeshName, "mesh-issuer", "Issuer")
					Expect(cert1.Name).NotTo(Equal(cert2.Name))
				})

				It("should have distinct names for secret ManifestWorks", func() {
					util.CreateCacertsSecret(ctx, k8sClient, mesh, clusterName)
					util.CreateCacertsSecret(ctx, k8sClient, otherMesh, clusterName)

					cacertsWork1 := expectCacertsManifestWork(mesh, clusterName)
					cacertsWork2 := expectCacertsManifestWork(otherMesh, clusterName)
					Expect(cacertsWork1.Name).NotTo(Equal(cacertsWork2.Name))
				})
			})
		})

		When("cert-manager ClusterIssuer is configured", func() {
			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement, util.CertManagerSpecWithKind("cluster-issuer", "ClusterIssuer"))
			})

			It("should create Certificate with ClusterIssuer kind", func() {
				expectCertificate(testNs, clusterName, meshName, "cluster-issuer", "ClusterIssuer")
			})
		})

		When("multiple clusters have cacerts secrets", func() {
			It("should create ManifestWork for each cluster", func() {
				cluster1 := util.UniqueName("cluster")
				cluster2 := util.UniqueName("cluster")

				util.CreateManagedCluster(ctx, k8sClient, cluster1)
				util.CreateManagedCluster(ctx, k8sClient, cluster2)
				createPlacementWithDecision(testPlacement, testNs, cluster1, cluster2)
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement, util.CertManagerSpec("mesh-issuer"))

				util.CreateCacertsSecret(ctx, k8sClient, mesh, cluster1)
				util.CreateCacertsSecret(ctx, k8sClient, mesh, cluster2)

				expectCacertsManifestWork(mesh, cluster1)
				expectCacertsManifestWork(mesh, cluster2)
			})
		})

		When("a cluster is removed from PlacementDecision", func() {
			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement, util.CertManagerSpec("mesh-issuer"))
			})

			It("should cleanup Certificate for that cluster", func() {
				cert := expectCertificate(testNs, clusterName, meshName, "mesh-issuer", "Issuer")

				updatePlacementWithDecision(testPlacement, testNs)

				util.ExpectResourceDeleted(ctx, k8sClient, &certmanagerv1.Certificate{}, cert.Name, testNs)
			})

			It("should remove cluster status", func() {
				expectClusterTrustCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonCertificatePending)

				updatePlacementWithDecision(testPlacement, testNs)

				expectNoClusterStatus(meshName, testNs, clusterName)
				expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonNoClustersSelected)
			})
		})

		When("issuer is removed after initial configuration", func() {
			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement, util.CertManagerSpec("mesh-issuer"))
				simulateDiscoveryDistributed(mesh, clusterName)
			})

			It("should cleanup all Certificates", func() {
				cert := expectCertificate(testNs, clusterName, meshName, "mesh-issuer", "Issuer")

				updateMesh(meshName, testNs, func(mesh *meshv1alpha1.MultiClusterMesh) {
					mesh.Spec.Security.Trust.CertManager.IssuerRef.Name = ""
				})

				util.ExpectResourceDeleted(ctx, k8sClient, &certmanagerv1.Certificate{}, cert.Name, testNs)
			})

			It("should remove TrustDistributed condition", func() {
				expectClusterTrustCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonCertificatePending)

				updateMesh(meshName, testNs, func(mesh *meshv1alpha1.MultiClusterMesh) {
					mesh.Spec.Security.Trust.CertManager.IssuerRef.Name = ""
				})

				Eventually(func(g Gomega) {
					mesh := &meshv1alpha1.MultiClusterMesh{}
					g.Expect(k8sClient.Get(ctx, key.Of(meshName, testNs), mesh)).To(Succeed())
					g.Expect(mesh.Status.ClusterStatus).To(ContainElement(HaveField("ClusterName", clusterName)))
					g.Expect(findClusterCondition(mesh, clusterName, meshv1alpha1.ConditionTrustDistributed)).To(BeNil())
				}).Should(Succeed())
				expectMeshReady(meshName, testNs)
			})
		})

		When("no issuer is configured", func() {
			It("should not create cacerts ManifestWork", func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)

				simulateDiscoveryDistributed(mesh, clusterName)
				expectMeshReady(meshName, testNs)
				expectNoCacertsManifestWork(mesh, clusterName)

				latest := &meshv1alpha1.MultiClusterMesh{}
				Expect(k8sClient.Get(ctx, key.Of(meshName, testNs), latest)).To(Succeed())
				Expect(latest.Status.ClusterStatus).To(ContainElement(HaveField("ClusterName", clusterName)))
				Expect(findClusterCondition(latest, clusterName, meshv1alpha1.ConditionTrustDistributed)).To(BeNil())
			})
		})
	})

	Context("Endpoint discovery", func() {
		When("referencing a Placement with a cluster", func() {
			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
			})

			It("should create ManagedServiceAccount with correct labels and default validity", func() {
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				msa := expectManagedServiceAccount(mesh, clusterName)

				expectMeshOwnedLabels(msa.Labels, meshName, testNs, clusterName)
				Expect(msa.Spec.Rotation.Validity).To(Equal(metav1.Duration{Duration: 360 * time.Hour}))
			})

			It("should sync ManagedServiceAccount validity with the mesh spec and default it when security is removed", func() {
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement, meshv1alpha1.MultiClusterMeshSpec{
					Security: meshv1alpha1.SecurityConfig{
						Discovery: meshv1alpha1.DiscoveryConfig{
							TokenValidity: &metav1.Duration{Duration: 15 * time.Minute},
						},
					},
				})
				msa := expectManagedServiceAccount(mesh, clusterName)
				Expect(msa.Spec.Rotation.Validity).To(Equal(metav1.Duration{Duration: 15 * time.Minute}))

				By("removing spec.security")
				// Remove spec.security via unstructured so security.discovery is absent from the
				// request and the CRD default does not apply. The finalizer already exists, so no
				// write-back materializes the default before the controller reads the mesh.
				meshUnstructured := &unstructured.Unstructured{}
				meshUnstructured.SetGroupVersionKind(meshv1alpha1.GroupVersion.WithKind("MultiClusterMesh"))
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, key.Of(meshName, testNs), meshUnstructured)).To(Succeed())
					unstructured.RemoveNestedField(meshUnstructured.Object, "spec", "security")
					g.Expect(k8sClient.Update(ctx, meshUnstructured)).To(Succeed())
				}).Should(Succeed())

				updated := &meshv1alpha1.MultiClusterMesh{}
				Expect(k8sClient.Get(ctx, key.Of(meshName, testNs), updated)).To(Succeed())
				Expect(updated.Spec.Security.Discovery.TokenValidity).To(BeNil())

				Eventually(func(g Gomega) {
					g.Expect(getManagedServiceAccount(g, mesh, clusterName).Spec.Rotation.Validity).
						To(Equal(metav1.Duration{Duration: 360 * time.Hour}))
				}).Should(Succeed())
			})

			It("should create ManagedServiceAccount for newly added cluster", func() {
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				expectManagedServiceAccount(mesh, clusterName)

				cluster2 := util.UniqueName("cluster")
				util.CreateManagedCluster(ctx, k8sClient, cluster2)
				updatePlacementWithDecision(testPlacement, testNs, clusterName, cluster2)
				expectManagedServiceAccount(mesh, cluster2)
			})

			It("should create istio-reader ManifestWork with ClusterRole and ClusterRoleBinding", func() {
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)

				work := expectIstioReaderManifestWork(mesh, clusterName)
				expectMeshOwnedLabels(work.Labels, meshName, testNs, clusterName)
				Expect(work.Spec.Workload.Manifests).To(HaveLen(2))

				cr := &rbacv1.ClusterRole{}
				Expect(unmarshalManifest(work.Spec.Workload.Manifests[0], cr)).To(Succeed())
				expectedName := meshcontroller.IstioReaderName(mesh)
				Expect(cr.Name).To(Equal(expectedName))
				expectIstioReaderRules(cr.Rules)

				crb := &rbacv1.ClusterRoleBinding{}
				Expect(unmarshalManifest(work.Spec.Workload.Manifests[1], crb)).To(Succeed())
				Expect(crb.Name).To(Equal(expectedName))
				Expect(crb.RoleRef.Kind).To(Equal("ClusterRole"))
				Expect(crb.RoleRef.Name).To(Equal(expectedName))
				Expect(crb.Subjects).To(HaveLen(1))
				Expect(crb.Subjects[0].Kind).To(Equal("ServiceAccount"))
				Expect(crb.Subjects[0].Name).To(Equal(meshcontroller.EndpointDiscoveryName(mesh)))
				Expect(crb.Subjects[0].Namespace).To(Equal(meshcontroller.MSANamespace))
			})

			It("should create istio-reader ManifestWork for newly added cluster", func() {
				mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				expectIstioReaderManifestWork(mesh, clusterName)

				cluster2 := util.UniqueName("cluster")
				util.CreateManagedCluster(ctx, k8sClient, cluster2)
				updatePlacementWithDecision(testPlacement, testNs, clusterName, cluster2)
				expectIstioReaderManifestWork(mesh, cluster2)
			})

			When("the cluster has no API endpoint", func() {
				It("should recover discovery after an API endpoint is configured", func() {
					cluster := &clusterv1.ManagedCluster{}
					Expect(k8sClient.Get(ctx, key.Of(clusterName), cluster)).To(Succeed())
					cluster.Spec.ManagedClusterClientConfigs = nil
					Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
					mesh := util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)

					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonNoAPIEndpoint)
					expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

					By("configuring the cluster API endpoint")
					Expect(k8sClient.Get(ctx, key.Of(clusterName), cluster)).To(Succeed())
					cluster.Spec.ManagedClusterClientConfigs = []clusterv1.ClientConfig{{URL: "https://" + clusterName + ":6443"}}
					Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonTokenPending)

					By("completing discovery distribution")
					simulateDiscoveryDistributed(mesh, clusterName)
					expectMeshReady(meshName, testNs)
				})
			})

			When("the ManagedServiceAccount exists", func() {
				var mesh *meshv1alpha1.MultiClusterMesh

				BeforeEach(func() {
					mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
					expectManagedServiceAccount(mesh, clusterName)
				})

				It("should report TokenPending until the token secret is available", func() {
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonTokenPending)
					expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

					By("creating the token secret")
					setupMsaTokenSecret(mesh, clusterName)
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributionPending)
				})

				It("should update ManagedServiceAccount validity when mesh spec changes", func() {
					updateMesh(meshName, testNs, func(mesh *meshv1alpha1.MultiClusterMesh) {
						mesh.Spec.Security.Discovery.TokenValidity = &metav1.Duration{Duration: 15 * time.Minute}
					})
					Eventually(func(g Gomega) {
						msa := getManagedServiceAccount(g, mesh, clusterName)
						g.Expect(msa.Spec.Rotation.Validity).To(Equal(metav1.Duration{Duration: 15 * time.Minute}))
					}).Should(Succeed())
				})

				It("should cleanup ManagedServiceAccount when cluster is removed from PlacementDecision", func() {
					updatePlacementWithDecision(testPlacement, testNs)
					util.ExpectResourceDeleted(ctx, k8sClient, &msav1beta1.ManagedServiceAccount{},
						meshcontroller.EndpointDiscoveryName(mesh), clusterName)
				})

				It("should defer ManagedServiceAccount cleanup until PlacementDecision is updated after cluster deletion", func() {
					util.DeleteResource(ctx, k8sClient, &clusterv1.ManagedCluster{}, clusterName, "")

					By("verifying ManagedServiceAccount is preserved while PlacementDecision still lists the cluster")
					Consistently(func() error {
						msa := &msav1beta1.ManagedServiceAccount{}
						return k8sClient.Get(ctx, key.Of(meshcontroller.EndpointDiscoveryName(mesh), clusterName), msa)
					}).Should(Succeed())

					By("simulating Placement controller removing the cluster from PlacementDecision")
					updatePlacementWithDecision(testPlacement, testNs)
					util.ExpectResourceDeleted(ctx, k8sClient, &msav1beta1.ManagedServiceAccount{},
						meshcontroller.EndpointDiscoveryName(mesh), clusterName)
				})

				It("should cleanup istio-reader ManifestWork when cluster is removed from PlacementDecision", func() {
					expectIstioReaderManifestWork(mesh, clusterName)
					updatePlacementWithDecision(testPlacement, testNs)
					util.ExpectResourceDeleted(ctx, k8sClient, &workv1.ManifestWork{},
						meshcontroller.IstioReaderManifestWorkName(mesh), clusterName)
				})
			})
		})

		When("ManagedServiceAccount secret exists", func() {
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				setupMsaTokenSecret(mesh, clusterName)
			})

			It("should create ManifestWorkReplicaSet referencing the user-managed Placement", func() {
				mwrset := expectManifestWorkReplicaSet(meshName, testNs, expectManifestWorkReplicaSetToHaveOneManifest)
				Expect(mwrset.OwnerReferences).To(HaveLen(1))
				Expect(mwrset.OwnerReferences[0].Name).To(Equal(meshName))
				Expect(mwrset.Labels[meshcontroller.ManagedByLabel]).To(Equal(meshcontroller.ManagedByValue))
				Expect(mwrset.Labels[meshcontroller.MeshNameLabel]).To(Equal(meshName))
				Expect(mwrset.Labels[meshcontroller.MeshNamespaceLabel]).To(Equal(testNs))
				Expect(mwrset.Spec.PlacementRefs[0].Name).To(Equal(testPlacement))
				expectRemoteSecret(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests[0], clusterName, mesh.GetControlPlaneNamespace())
			})

			It("should update ManifestWorkReplicaSet for newly added cluster", func() {
				cluster2Name := util.UniqueName("cluster")
				util.CreateManagedCluster(ctx, k8sClient, cluster2Name)
				updatePlacementWithDecision(testPlacement, testNs, clusterName, cluster2Name)
				setupMsaTokenSecret(mesh, cluster2Name)

				expectManifestWorkReplicaSet(meshName, testNs, func(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
					g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).To(HaveLen(2))
					for _, cluster := range []string{clusterName, cluster2Name} {
						found := false
						for _, m := range mwrset.Spec.ManifestWorkTemplate.Workload.Manifests {
							secret := &corev1.Secret{}
							g.Expect(unmarshalManifest(m, secret)).To(Succeed())
							if secret.Name == meshcontroller.RemoteSecretName(cluster) {
								found = true
								break
							}
						}
						g.Expect(found).To(BeTrue(), "no remote secret for %s", cluster)
					}
				})
			})

			It("should preserve remote secrets while all selected ManagedClusters are missing and refresh them after restoration", func() {
				var originalManifests []workv1.Manifest
				expectManifestWorkReplicaSet(meshName, testNs, func(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
					g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).To(HaveLen(1))
					originalManifests = mwrset.Spec.ManifestWorkTemplate.Workload.Manifests
				})

				util.DeleteResource(ctx, k8sClient, &clusterv1.ManagedCluster{}, clusterName, "")
				expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonNoClustersSelected)

				By("preserving the template after reconciliation observes the missing ManagedCluster")
				Consistently(func(g Gomega) {
					mwrset := &workv1alpha1.ManifestWorkReplicaSet{}
					g.Expect(k8sClient.Get(ctx, key.Of(meshName, testNs), mwrset)).To(Succeed())
					g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).To(Equal(originalManifests))
				}).Should(Succeed())

				By("restoring the ManagedCluster and refreshing its discovery credentials")
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				simulateMsaTokenSecretRotation(mesh, clusterName)
				expectManifestWorkReplicaSet(meshName, testNs, assertRemoteSecretContains(clusterName, rotatedTokenData))

				By("removing the secret when the missing cluster leaves the PlacementDecision")
				util.DeleteResource(ctx, k8sClient, &clusterv1.ManagedCluster{}, clusterName, "")
				updatePlacementWithDecision(testPlacement, testNs)
				expectManifestWorkReplicaSet(meshName, testNs, func(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
					g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).To(BeEmpty())
				})
			})

			It("should drop one ManifestWorkReplicaSet manifest when removing one cluster from the PlacementDecision", func() {
				cluster2Name := util.UniqueName("cluster")
				util.CreateManagedCluster(ctx, k8sClient, cluster2Name)
				updatePlacementWithDecision(testPlacement, testNs, clusterName, cluster2Name)
				setupMsaTokenSecret(mesh, cluster2Name)

				updatePlacementWithDecision(testPlacement, testNs, cluster2Name)

				expectManifestWorkReplicaSet(meshName, testNs, func(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
					g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).To(HaveLen(1))
					expectRemoteSecret(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests[0], cluster2Name, mesh.GetControlPlaneNamespace())
				})
			})

			It("should cleanup ManifestWorkReplicaSet Manifests when removing all clusters from the PlacementDecision", func() {
				updatePlacementWithDecision(testPlacement, testNs)
				Eventually(func(g Gomega) {
					mwrset := &workv1alpha1.ManifestWorkReplicaSet{}
					g.Expect(k8sClient.Get(ctx, key.Of(meshName, testNs), mwrset)).To(Succeed())
					g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).To(BeEmpty())
				}).Should(Succeed())
			})

			Context("with discovery distributed", func() {
				BeforeEach(func() {
					work := expectIstioReaderManifestWork(mesh, clusterName)
					util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkApplied, metav1.ConditionTrue)
					util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkAvailable, metav1.ConditionTrue)
					simulateRemoteSecretsReady(mesh)
					expectMeshReady(meshName, testNs)
				})

				It("should wait for rotated credentials to finish rolling out", func() {
					simulateMsaTokenSecretRotation(mesh, clusterName)
					expectManifestWorkReplicaSet(meshName, testNs, assertRemoteSecretContains(clusterName, rotatedTokenData))

					By("simulating the MWRS being distributed by the controller")
					mwrset := expectManifestWorkReplicaSet(meshName, testNs, expectManifestWorkReplicaSetToHaveOneManifest)
					util.SetManifestWorkReplicaSetCondition(ctx, k8sClient, mwrset, workv1alpha1.ManifestWorkReplicaSetConditionPlacementRolledOut, metav1.ConditionFalse)
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributionPending)
					expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

					By("simulating the MWRS finished distributing")
					util.SetManifestWorkReplicaSetCondition(ctx, k8sClient, mwrset, workv1alpha1.ManifestWorkReplicaSetConditionPlacementRolledOut, metav1.ConditionTrue)
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributed)
					expectMeshReady(meshName, testNs)
				})

				It("should recover after discovery RBAC becomes unavailable", func() {
					By("simulating discovery RBAC becoming unavailable")
					work := expectIstioReaderManifestWork(mesh, clusterName)
					util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkAvailable, metav1.ConditionFalse)
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributionPending)
					expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

					By("simulating discovery RBAC becoming available again")
					util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkAvailable, metav1.ConditionTrue)
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributed)
					expectMeshReady(meshName, testNs)
				})

				It("should recover after remote secrets become unavailable", func() {
					By("simulating remote secrets becoming unavailable")
					mwrset := expectManifestWorkReplicaSet(meshName, testNs, expectManifestWorkReplicaSetToHaveOneManifest)
					util.SetManifestWorkReplicaSetCondition(ctx, k8sClient, mwrset, workv1alpha1.ManifestWorkReplicaSetConditionManifestworkApplied, metav1.ConditionFalse)
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributionPending)
					expectMeshNotReady(meshName, testNs, meshv1alpha1.ReasonClustersNotReady)

					By("simulating remote secrets becoming available again")
					util.SetManifestWorkReplicaSetCondition(ctx, k8sClient, mwrset, workv1alpha1.ManifestWorkReplicaSetConditionManifestworkApplied, metav1.ConditionTrue)
					expectClusterDiscoveryCondition(meshName, testNs, clusterName, meshv1alpha1.ReasonDistributed)
					expectMeshReady(meshName, testNs)
				})

			})

			It("should restore an externally modified ManifestWorkReplicaSet", func() {
				mwrset := expectManifestWorkReplicaSet(meshName, testNs, expectManifestWorkReplicaSetToHaveOneManifest)
				expected := mwrset.DeepCopy()

				// Do this inside an Eventually since the controller also writes to ManifestWorkReplicaSet.
				Eventually(func() error {
					current := &workv1alpha1.ManifestWorkReplicaSet{}
					if err := k8sClient.Get(ctx, key.Of(meshName, testNs), current); err != nil {
						return err
					}
					current.Spec.ManifestWorkTemplate.Workload.Manifests = nil
					return k8sClient.Update(ctx, current)
				}).Should(Succeed())

				expectManifestWorkReplicaSet(meshName, testNs, func(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
					expectManifestWorkReplicaSetToMatch(g, expected, mwrset)
				})
			})

			It("should recreate a deleted ManifestWorkReplicaSet", func() {
				mwrset := expectManifestWorkReplicaSet(meshName, testNs, expectManifestWorkReplicaSetToHaveOneManifest)
				originalMwrset := mwrset.DeepCopy()
				Expect(k8sClient.Delete(ctx, mwrset)).To(Succeed())

				expectManifestWorkReplicaSet(meshName, testNs, func(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
					g.Expect(mwrset.UID).NotTo(Equal(originalMwrset.UID))
					expectManifestWorkReplicaSetToMatch(g, originalMwrset, mwrset)
				})
			})
		})

		When("Placement selects no clusters", func() {
			var mesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				createPlacementWithDecision(testPlacement, testNs)
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
			})

			It("should not create ManagedServiceAccount", func() {
				expectNoManagedServiceAccount(mesh, clusterName)
			})

			It("should create ManagedServiceAccount when cluster is added", func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				updatePlacementWithDecision(testPlacement, testNs, clusterName)
				expectManagedServiceAccount(mesh, clusterName)
			})
		})

		When("two meshes target the same cluster", func() {
			var mesh, otherMesh *meshv1alpha1.MultiClusterMesh

			BeforeEach(func() {
				util.CreateManagedCluster(ctx, k8sClient, clusterName)
				createPlacementWithDecision(testPlacement, testNs, clusterName)
				mesh = util.CreateMultiClusterMesh(ctx, k8sClient, meshName, testNs, testPlacement)
				simulateDiscoveryDistributed(mesh, clusterName)
				expectMeshReady(meshName, testNs)

				otherMesh = util.CreateMultiClusterMesh(ctx, k8sClient, util.UniqueName("other-mesh"), testNs, testPlacement)
				simulateDiscoveryDistributed(otherMesh, clusterName)
				expectMeshReady(otherMesh.Name, testNs)
			})

			It("should delete only the removed mesh's ManagedServiceAccount when one mesh is deleted", func() {
				expectManagedServiceAccount(mesh, clusterName)
				expectManagedServiceAccount(otherMesh, clusterName)

				util.DeleteResource(ctx, k8sClient, &meshv1alpha1.MultiClusterMesh{}, meshName, testNs)
				util.ExpectResourceDeleted(ctx, k8sClient, &msav1beta1.ManagedServiceAccount{},
					meshcontroller.EndpointDiscoveryName(mesh), clusterName)

				Consistently(func(g Gomega) {
					getManagedServiceAccount(g, otherMesh, clusterName)
				}).Should(Succeed())
			})

			It("should create separate istio-reader ManifestWorks for each mesh", func() {
				work1 := expectIstioReaderManifestWork(mesh, clusterName)
				work2 := expectIstioReaderManifestWork(otherMesh, clusterName)

				Expect(work1.Name).NotTo(Equal(work2.Name))

				crb1 := &rbacv1.ClusterRoleBinding{}
				Expect(unmarshalManifest(work1.Spec.Workload.Manifests[1], crb1)).To(Succeed())
				crb2 := &rbacv1.ClusterRoleBinding{}
				Expect(unmarshalManifest(work2.Spec.Workload.Manifests[1], crb2)).To(Succeed())
			})

			It("should delete only the removed mesh's istio-reader ManifestWork when one mesh is deleted", func() {
				work1 := expectIstioReaderManifestWork(mesh, clusterName)
				work2 := expectIstioReaderManifestWork(otherMesh, clusterName)

				util.DeleteResource(ctx, k8sClient, &meshv1alpha1.MultiClusterMesh{}, meshName, testNs)
				util.ExpectResourceDeleted(ctx, k8sClient, &workv1.ManifestWork{}, work1.Name, clusterName)

				Consistently(func() error {
					return k8sClient.Get(ctx, key.Of(work2.Name, clusterName), &workv1.ManifestWork{})
				}).Should(Succeed())
			})
		})
	})
})

func createPlacementWithDecision(placement, namespace string, clusterNames ...string) {
	util.CreatePlacement(ctx, k8sClient, placement, namespace)
	util.CreatePlacementDecision(ctx, k8sClient, placement+"-decision-1", placement, namespace, clusterNames...)
	util.UpdatePlacementSelectedCount(ctx, k8sClient, placement, namespace, int32(len(clusterNames)))
}

func updatePlacementWithDecision(placement, namespace string, clusterNames ...string) {
	util.UpdatePlacementDecision(ctx, k8sClient, placement+"-decision-1", namespace, clusterNames...)
	util.UpdatePlacementSelectedCount(ctx, k8sClient, placement, namespace, int32(len(clusterNames)))
}

func expectPlacementSelected(meshName, namespace, clusterName, reason string) {
	status := metav1.ConditionFalse
	if reason == meshv1alpha1.ReasonSelected {
		status = metav1.ConditionTrue
	}

	expectClusterCondition(meshName, namespace, clusterName, meshv1alpha1.ConditionPlacementSelected, reason, status)
}

func cpNamespaceFor(meshName, meshNS string) string {
	return (&meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: meshName, Namespace: meshNS},
	}).GetControlPlaneNamespace()
}

func expectControlPlaneNamespace(meshName, meshNS, clusterName string) (*workv1.ManifestWork, *corev1.Namespace) {
	work, ns := expectControlPlaneNamespaceManifestWork(clusterName, cpNamespaceFor(meshName, meshNS))
	Expect(ns.Labels[meshcontroller.MeshNameLabel]).To(Equal(meshName))
	Expect(ns.Labels[meshcontroller.MeshNamespaceLabel]).To(Equal(meshNS))
	return work, ns
}

func expectStatusControlPlaneNamespace(meshName, meshNS string) {
	Eventually(func(g Gomega) {
		mesh := &meshv1alpha1.MultiClusterMesh{}
		g.Expect(k8sClient.Get(ctx, key.Of(meshName, meshNS), mesh)).To(Succeed())
		g.Expect(mesh.Status.ControlPlaneNamespace).To(Equal(mesh.GetControlPlaneNamespace()))
	}).Should(Succeed())
}

func expectFinalizer(name, namespace string) {
	Eventually(func() []string {
		mesh := &meshv1alpha1.MultiClusterMesh{}
		if err := k8sClient.Get(ctx, key.Of(name, namespace), mesh); err != nil {
			return nil
		}
		return mesh.Finalizers
	}).Should(ContainElement(meshcontroller.FinalizerName))
}

func updateClusterLabel(clusterName, labelKey, labelValue string) {
	cluster := &clusterv1.ManagedCluster{}
	Expect(k8sClient.Get(ctx, key.Of(clusterName), cluster)).To(Succeed())
	if cluster.Labels == nil {
		cluster.Labels = make(map[string]string)
	}
	cluster.Labels[labelKey] = labelValue
	Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
}

// expectNoManifestWorks makes sure that no ManifestWorks are created, checking consistently
func expectNoManifestWorks() {
	Consistently(func() []workv1.ManifestWork {
		workList := &workv1.ManifestWorkList{}
		Expect(k8sClient.List(ctx, workList)).To(Succeed())
		return workList.Items
	}).Should(BeEmpty())
}

// updateMesh makes sure to retry the read-modify-write cycle in case of a conflict.
func updateMesh(meshName, namespace string, mutate func(*meshv1alpha1.MultiClusterMesh)) {
	mesh := &meshv1alpha1.MultiClusterMesh{}
	Eventually(func() error {
		if err := k8sClient.Get(ctx, key.Of(meshName, namespace), mesh); err != nil {
			return err
		}
		mutate(mesh)
		return k8sClient.Update(ctx, mesh)
	}).Should(Succeed())
}

func expectMeshOwnedLabels(labels map[string]string, meshName, meshNamespace, clusterName string) {
	Expect(labels[meshcontroller.ManagedByLabel]).To(Equal(meshcontroller.ManagedByValue))
	Expect(labels[meshcontroller.MeshNameLabel]).To(Equal(meshName))
	Expect(labels[meshcontroller.MeshNamespaceLabel]).To(Equal(meshNamespace))
	Expect(labels[meshcontroller.ClusterNameLabel]).To(Equal(clusterName))
}

// expectAllManifestWorksDeleted makes sure ManifestWorks are deleted and none remain
func expectAllManifestWorksDeleted() {
	Eventually(func() []workv1.ManifestWork {
		workList := &workv1.ManifestWorkList{}
		Expect(k8sClient.List(ctx, workList)).To(Succeed())
		return workList.Items
	}).Should(BeEmpty())
}

func expectManifestWork(name, namespace string) *workv1.ManifestWork {
	work := &workv1.ManifestWork{}
	Eventually(func() error {
		return k8sClient.Get(ctx, key.Of(name, namespace), work)
	}).Should(Succeed())
	return work
}

func expectCacertsManifestWork(mesh *meshv1alpha1.MultiClusterMesh, clusterNamespace string) *workv1.ManifestWork {
	return expectManifestWork(meshcontroller.CacertsManifestWorkName(mesh), clusterNamespace)
}

func expectNoCacertsManifestWork(mesh *meshv1alpha1.MultiClusterMesh, clusterNamespace string) {
	Consistently(func() bool {
		work := &workv1.ManifestWork{}
		err := k8sClient.Get(ctx, key.Of(meshcontroller.CacertsManifestWorkName(mesh), clusterNamespace), work)
		return errors.IsNotFound(err)
	}).Should(BeTrue())
}

func expectCertificate(namespace, clusterName, meshName, issuerName, issuerKind string) *certmanagerv1.Certificate {
	certList := &certmanagerv1.CertificateList{}
	Eventually(func() []certmanagerv1.Certificate {
		Expect(k8sClient.List(ctx, certList,
			client.InNamespace(namespace),
			client.MatchingLabels{
				meshcontroller.MeshNameLabel:    meshName,
				meshcontroller.ClusterNameLabel: clusterName,
			},
		)).To(Succeed())
		return certList.Items
	}).Should(HaveLen(1), "expected exactly one Certificate for cluster %s", clusterName)

	cert := &certList.Items[0]
	Expect(cert.Labels[meshcontroller.ManagedByLabel]).To(Equal(meshcontroller.ManagedByValue))
	Expect(cert.Spec.SecretName).To(Equal(cert.Name))
	Expect(cert.Spec.IsCA).To(BeTrue())
	Expect(cert.Spec.IssuerRef.Name).To(Equal(issuerName))
	Expect(cert.Spec.IssuerRef.Kind).To(Equal(issuerKind))
	return cert
}

func expectCacertsSecretManifest(work *workv1.ManifestWork, expectedNamespace string) {
	Expect(work.Spec.Workload.Manifests).To(HaveLen(1))
	secret := &corev1.Secret{}
	Expect(unmarshalManifest(work.Spec.Workload.Manifests[0], secret)).To(Succeed())
	Expect(secret.Name).To(Equal("cacerts"))
	Expect(secret.Namespace).To(Equal(expectedNamespace))
	Expect(secret.Type).To(Equal(corev1.SecretTypeTLS))
	Expect(secret.Data).To(HaveKey("tls.crt"))
	Expect(secret.Data).To(HaveKey("tls.key"))
	Expect(secret.Data).To(HaveKey("ca.crt"))
}

func expectControlPlaneNamespaceManifestWork(clusterName, cpNamespace string) (*workv1.ManifestWork, *corev1.Namespace) {
	work := expectManifestWork(meshcontroller.ManifestWorkNameCPNSPrefix+cpNamespace, clusterName)
	Expect(work.Spec.Workload.Manifests).To(HaveLen(1))
	ns := expectNamespace(work, 0, cpNamespace)

	return work, ns
}

func expectInvalidCreateMeshFailure(name, namespace string, spec meshv1alpha1.MultiClusterMeshSpec, messageSubstring string) {
	mesh := &meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       spec,
	}
	err := k8sClient.Create(ctx, mesh)
	Expect(err).To(HaveOccurred())
	Expect(errors.IsInvalid(err)).To(BeTrue())
	Expect(err.Error()).To(ContainSubstring(messageSubstring))
}

func getManagedServiceAccount(g Gomega, mesh *meshv1alpha1.MultiClusterMesh, clusterName string) *msav1beta1.ManagedServiceAccount {
	msa := &msav1beta1.ManagedServiceAccount{}
	g.Expect(k8sClient.Get(ctx, key.Of(meshcontroller.EndpointDiscoveryName(mesh), clusterName), msa)).To(Succeed())
	return msa
}

func expectManagedServiceAccount(mesh *meshv1alpha1.MultiClusterMesh, clusterName string) *msav1beta1.ManagedServiceAccount {
	var msa *msav1beta1.ManagedServiceAccount
	Eventually(func(g Gomega) {
		msa = getManagedServiceAccount(g, mesh, clusterName)
	}).Should(Succeed())
	return msa
}

// expectNoManagedServiceAccount makes sure that no ManagedServiceAccount is created for a cluster, checking consistently
func expectNoManagedServiceAccount(mesh *meshv1alpha1.MultiClusterMesh, clusterName string) {
	Consistently(func() bool {
		msa := &msav1beta1.ManagedServiceAccount{}
		err := k8sClient.Get(ctx, key.Of(meshcontroller.EndpointDiscoveryName(mesh), clusterName), msa)
		return errors.IsNotFound(err)
	}).Should(BeTrue())
}

func expectManifestWorkReplicaSet(meshName, meshNamespace string, assert func(Gomega, *workv1alpha1.ManifestWorkReplicaSet)) *workv1alpha1.ManifestWorkReplicaSet {
	var mwrset *workv1alpha1.ManifestWorkReplicaSet
	Eventually(func(g Gomega) {
		mwrset = &workv1alpha1.ManifestWorkReplicaSet{}
		g.Expect(k8sClient.Get(ctx, key.Of(meshName, meshNamespace), mwrset)).To(Succeed())
		assert(g, mwrset)
	}).Should(Succeed())
	return mwrset
}

func expectManifestWorkReplicaSetToHaveOneManifest(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
	g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).To(HaveLen(1))
}

func expectManifestWorkReplicaSetToMatch(g Gomega, expected, actual *workv1alpha1.ManifestWorkReplicaSet) {
	g.Expect(actual.Labels).To(Equal(expected.Labels))
	g.Expect(actual.OwnerReferences).To(Equal(expected.OwnerReferences))
	g.Expect(actual.Spec).To(Equal(expected.Spec))
}

func assertRemoteSecretContains(clusterName, substring string) func(Gomega, *workv1alpha1.ManifestWorkReplicaSet) {
	return func(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
		g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).To(HaveLen(1))
		secret := &corev1.Secret{}
		g.Expect(unmarshalManifest(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests[0], secret)).To(Succeed())
		g.Expect(string(secret.Data[clusterName])).To(ContainSubstring(substring))
	}
}

func expectRemoteSecret(manifest workv1.Manifest, clusterName, expectedNamespace string) {
	secret := &corev1.Secret{}
	Expect(unmarshalManifest(manifest, secret)).To(Succeed())
	Expect(secret.Name).To(Equal(meshcontroller.RemoteSecretName(clusterName)))
	Expect(secret.Namespace).To(Equal(expectedNamespace))
	Expect(secret.Labels["istio/multiCluster"]).To(Equal("true"))
	Expect(secret.Annotations["networking.istio.io/cluster"]).To(Equal(clusterName))
	Expect(secret.Data).To(HaveKey(clusterName))
}

// createMsaSecret creates a ServiceAccount and a secret that simulates what ManagedServiceAccount controller would create.
func createMsaSecret(ctx context.Context, k8sClient client.Client, msaName, clusterName string) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      msaName,
			Namespace: clusterName,
			Labels: map[string]string{
				"authentication.open-cluster-management.io/is-managed-serviceaccount": "true",
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			corev1.ServiceAccountRootCAKey: []byte("test-ca-data"),
			corev1.ServiceAccountTokenKey:  []byte("test-token-data"),
		},
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
}

// updateMsaSecret updates a ManagedServiceAccount secret that simulates token rotation.
func updateMsaSecret(ctx context.Context, k8sClient client.Client, msaName, clusterName string) {
	secret := &corev1.Secret{}
	Expect(k8sClient.Get(ctx, key.Of(msaName, clusterName), secret)).To(Succeed())
	secret.Data["token"] = []byte(rotatedTokenData)
	Expect(k8sClient.Update(ctx, secret)).To(Succeed())
}

// setMsaStatus updates a ManagedServiceAccount's status TokenSecretRef,
// simulating what the ManagedServiceAccount controller does
func setMsaStatus(ctx context.Context, k8sClient client.Client, msaName, clusterName string, testDuration time.Duration) {
	msa := &msav1beta1.ManagedServiceAccount{}
	Expect(k8sClient.Get(ctx, key.Of(msaName, clusterName), msa)).To(Succeed())
	msa.Status = msav1beta1.ManagedServiceAccountStatus{
		TokenSecretRef: &msav1beta1.SecretRef{
			Name:                 msaName,
			LastRefreshTimestamp: metav1.NewTime(metav1.Now().Add(testDuration)),
		},
	}
	Expect(k8sClient.Status().Update(ctx, msa)).To(Succeed())
}

func setupMsaTokenSecret(mesh *meshv1alpha1.MultiClusterMesh, clusterName string) {
	msa := expectManagedServiceAccount(mesh, clusterName)
	createMsaSecret(ctx, k8sClient, msa.Name, clusterName)
	setMsaStatus(ctx, k8sClient, msa.Name, clusterName, 0)
}

func simulateMsaTokenSecretRotation(mesh *meshv1alpha1.MultiClusterMesh, clusterName string) {
	msa := expectManagedServiceAccount(mesh, clusterName)
	updateMsaSecret(ctx, k8sClient, msa.Name, clusterName)
	setMsaStatus(ctx, k8sClient, msa.Name, clusterName, time.Duration(time.Minute))
}

func simulateDiscoveryDistributed(mesh *meshv1alpha1.MultiClusterMesh, clusterName string) {
	setupMsaTokenSecret(mesh, clusterName)
	work := expectIstioReaderManifestWork(mesh, clusterName)
	util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkApplied, metav1.ConditionTrue)
	util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkAvailable, metav1.ConditionTrue)
	simulateRemoteSecretsReady(mesh)
	expectClusterDiscoveryCondition(mesh.Name, mesh.Namespace, clusterName, meshv1alpha1.ReasonDistributed)
}

func simulateRemoteSecretsReady(mesh *meshv1alpha1.MultiClusterMesh) {
	mwrset := expectManifestWorkReplicaSet(mesh.Name, mesh.Namespace, func(g Gomega, mwrset *workv1alpha1.ManifestWorkReplicaSet) {
		g.Expect(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests).NotTo(BeEmpty())
	})
	util.SetManifestWorkReplicaSetCondition(ctx, k8sClient, mwrset, workv1alpha1.ManifestWorkReplicaSetConditionPlacementRolledOut, metav1.ConditionTrue)
	util.SetManifestWorkReplicaSetCondition(ctx, k8sClient, mwrset, workv1alpha1.ManifestWorkReplicaSetConditionManifestworkApplied, metav1.ConditionTrue)
}

func simulateTrustDistributed(mesh *meshv1alpha1.MultiClusterMesh, clusterName string) {
	util.CreateCacertsSecret(ctx, k8sClient, mesh, clusterName)
	work := expectCacertsManifestWork(mesh, clusterName)
	util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkApplied, metav1.ConditionTrue)
	util.SetManifestWorkCondition(ctx, k8sClient, work, workv1.WorkAvailable, metav1.ConditionTrue)
	expectClusterTrustCondition(mesh.Name, mesh.Namespace, clusterName, meshv1alpha1.ReasonDistributed)
}

func unmarshalManifest(manifest workv1.Manifest, into interface{}) error {
	return json.Unmarshal(manifest.Raw, into)
}

func expectIstioReaderManifestWork(mesh *meshv1alpha1.MultiClusterMesh, clusterNamespace string) *workv1.ManifestWork {
	return expectManifestWork(meshcontroller.IstioReaderManifestWorkName(mesh), clusterNamespace)
}

func expectIstioReaderRules(rules []rbacv1.PolicyRule) {
	Expect(rules).NotTo(BeEmpty())
}

func expectNamespace(work *workv1.ManifestWork, index int, expectedName string) *corev1.Namespace {
	ns := &corev1.Namespace{}
	Expect(unmarshalManifest(work.Spec.Workload.Manifests[index], ns)).To(Succeed())
	Expect(ns.Name).To(Equal(expectedName))
	return ns
}

func findCondition(g Gomega, conditions []metav1.Condition, conditionType string) *metav1.Condition {
	c := meta.FindStatusCondition(conditions, conditionType)
	g.Expect(c).NotTo(BeNil(), "condition %s not found", conditionType)
	return c
}

func expectMeshReadyStatus(meshName, namespace string, expected metav1.ConditionStatus, reason string) {
	Eventually(func(g Gomega) {
		mesh := &meshv1alpha1.MultiClusterMesh{}
		g.Expect(k8sClient.Get(ctx, key.Of(meshName, namespace), mesh)).To(Succeed())
		c := findCondition(g, mesh.Status.Conditions, meshv1alpha1.ConditionReady)
		g.Expect(c.Status).To(Equal(expected))
		g.Expect(c.Reason).To(Equal(reason))
		g.Expect(c.ObservedGeneration).To(Equal(mesh.Generation))
	}).Should(Succeed())
}

func expectMeshNotReady(meshName, namespace, reason string) {
	expectMeshReadyStatus(meshName, namespace, metav1.ConditionFalse, reason)
}

func expectMeshReady(meshName, namespace string) {
	expectMeshReadyStatus(meshName, namespace, metav1.ConditionTrue, meshv1alpha1.ReasonAllClustersReady)
}

func expectClusterTrustCondition(meshName, namespace, clusterName, reason string) {
	status := metav1.ConditionFalse
	if reason == meshv1alpha1.ReasonDistributed {
		status = metav1.ConditionTrue
	}

	expectClusterCondition(meshName, namespace, clusterName, meshv1alpha1.ConditionTrustDistributed, reason, status)
}

func expectClusterDiscoveryCondition(meshName, namespace, clusterName, reason string) {
	status := metav1.ConditionFalse
	if reason == meshv1alpha1.ReasonDistributed {
		status = metav1.ConditionTrue
	}
	expectClusterCondition(meshName, namespace, clusterName, meshv1alpha1.ConditionDiscoveryDistributed, reason, status)
}

func expectClusterCondition(meshName, namespace, clusterName, conditionType, reason string, status metav1.ConditionStatus) {
	Eventually(func(g Gomega) {
		mesh := &meshv1alpha1.MultiClusterMesh{}
		g.Expect(k8sClient.Get(ctx, key.Of(meshName, namespace), mesh)).To(Succeed())
		c := findClusterCondition(mesh, clusterName, conditionType)
		g.Expect(c).NotTo(BeNil(), "cluster condition %s/%s not found in status", clusterName, conditionType)
		g.Expect(c.Reason).To(Equal(reason))
		g.Expect(c.Status).To(Equal(status))
		g.Expect(c.ObservedGeneration).To(Equal(mesh.Generation))
	}).Should(Succeed())
}

func findClusterCondition(mesh *meshv1alpha1.MultiClusterMesh, clusterName, conditionType string) *metav1.Condition {
	for _, cs := range mesh.Status.ClusterStatus {
		if cs.ClusterName == clusterName {
			return meta.FindStatusCondition(cs.Conditions, conditionType)
		}
	}
	return nil
}

func expectNoClusterStatus(meshName, namespace, clusterName string) {
	Eventually(func() bool {
		mesh := &meshv1alpha1.MultiClusterMesh{}
		if err := k8sClient.Get(ctx, key.Of(meshName, namespace), mesh); err != nil {
			return false
		}
		for _, cs := range mesh.Status.ClusterStatus {
			if cs.ClusterName == clusterName {
				return false
			}
		}
		return true
	}).Should(BeTrue())
}
