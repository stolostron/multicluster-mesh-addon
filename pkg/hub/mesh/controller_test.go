package mesh

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	workfake "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	workv1 "open-cluster-management.io/api/work/v1"
	workv1alpha1 "open-cluster-management.io/api/work/v1alpha1"
	msav1beta1 "open-cluster-management.io/managed-serviceaccount/apis/authentication/v1beta1"
	"open-cluster-management.io/sdk-go/pkg/apis/work/v1/applier"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	meshv1alpha1 "github.com/stolostron/multicluster-mesh-addon/pkg/apis/mesh/v1alpha1"
)

func TestCheckPrerequisiteCRDs(t *testing.T) {
	certGVK := certmanagerv1.SchemeGroupVersion.WithKind("Certificate")
	msaGVK := msav1beta1.GroupVersion.WithKind("ManagedServiceAccount")
	mwrsGVK := schema.GroupVersion{Group: workv1alpha1.GroupName, Version: workv1alpha1.GroupVersion.Version}.WithKind("ManifestWorkReplicaSet")

	tests := []struct {
		name        string
		gvks        []schema.GroupVersionKind
		expectError bool
		contains    []string
	}{
		{
			name:        "all present",
			gvks:        []schema.GroupVersionKind{certGVK, msaGVK, mwrsGVK},
			expectError: false,
		},
		{
			name:        "cert-manager missing",
			gvks:        []schema.GroupVersionKind{msaGVK, mwrsGVK},
			expectError: true,
			contains:    []string{"cert-manager"},
		},
		{
			name:        "managed-serviceaccount missing",
			gvks:        []schema.GroupVersionKind{certGVK, mwrsGVK},
			expectError: true,
			contains:    []string{"managed-serviceaccount"},
		},
		{
			name:        "work missing",
			gvks:        []schema.GroupVersionKind{certGVK, msaGVK},
			expectError: true,
			contains:    []string{"work"},
		},
		{
			name:        "all missing",
			gvks:        nil,
			expectError: true,
			contains:    []string{"cert-manager", "managed-serviceaccount", "work"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mapper := meta.NewDefaultRESTMapper(nil)
			for _, gvk := range tc.gvks {
				mapper.Add(gvk, meta.RESTScopeNamespace)
			}

			err := checkPrerequisiteCRDs(mapper)
			if (err != nil) != tc.expectError {
				t.Fatalf("expectError=%v, got: %v", tc.expectError, err)
			}
			for _, s := range tc.contains {
				if err != nil && !strings.Contains(err.Error(), s) {
					t.Errorf("expected error to contain %q, got: %v", s, err)
				}
			}
		})
	}
}

var errAPIServerUnreachable = errors.New("API server unreachable")

type errorMapper struct {
	meta.RESTMapper
}

func (m *errorMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	return nil, errAPIServerUnreachable
}

func TestCheckPrerequisiteCRDsUnexpectedError(t *testing.T) {
	err := checkPrerequisiteCRDs(&errorMapper{})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, errAPIServerUnreachable) {
		t.Errorf("expected original error, got: %v", err)
	}
}

func TestGetClustersFromPlacementResolvesClusters(t *testing.T) {
	scheme := newTestScheme()

	placement := &clusterv1beta1.Placement{
		ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"},
		Status:     clusterv1beta1.PlacementStatus{NumberOfSelectedClusters: 3},
	}

	pd := placementDecision("test-placement", "default", "cluster-c", "cluster-a", "cluster-b")

	expectedClusters := []clusterv1.ManagedCluster{
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-b"}},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pd, &expectedClusters[0], &expectedClusters[1], &expectedClusters[2]).
		Build()

	r := &Reconciler{Client: c, Scheme: scheme}

	clusters, err := r.getClustersFromPlacement(context.Background(), placement)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(clusters) != 3 {
		t.Fatalf("expected 3 clusters, got %d", len(clusters))
	}
	for _, name := range []string{"cluster-a", "cluster-b", "cluster-c"} {
		cluster, ok := clusters[name]
		if !ok {
			t.Errorf("expected %s in clusters", name)
			continue
		}
		if cluster == nil {
			t.Errorf("expected clusters object for %s", name)
		}
	}
}

func TestGetClustersFromPlacementDeduplicatesDecisions(t *testing.T) {
	scheme := newTestScheme()

	placement := &clusterv1beta1.Placement{
		ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"},
		Status:     clusterv1beta1.PlacementStatus{NumberOfSelectedClusters: 3},
	}

	// cluster-b is listed in both PlacementDecisions, as happens while OCM redistributes decisions one object at a time.
	pd1 := placementDecision("test-placement", "default", "cluster-a", "cluster-b")
	pd2 := placementDecision("test-placement", "default", "cluster-b", "cluster-c")
	pd2.Name = "test-placement-decision-2"

	expectedClusters := []clusterv1.ManagedCluster{
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-b"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c"}},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pd1, pd2, &expectedClusters[0], &expectedClusters[1], &expectedClusters[2]).
		Build()

	r := &Reconciler{Client: c, Scheme: scheme}

	clusters, err := r.getClustersFromPlacement(context.Background(), placement)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(clusters) != 3 {
		t.Fatalf("expected 3 clusters, got %d: %v", len(clusters), clusters)
	}
	for _, name := range []string{"cluster-a", "cluster-b", "cluster-c"} {
		if clusters[name] == nil {
			t.Errorf("expected cluster object for %s", name)
		}
	}
}

func TestDetermineStatus(t *testing.T) {
	mesh := &meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mesh", Namespace: "default", Generation: 1},
	}

	tests := []struct {
		name                string
		mesh                *meshv1alpha1.MultiClusterMesh
		clusters            []clusterv1.ManagedCluster
		placementMissing    bool
		mwrsets             []workv1alpha1.ManifestWorkReplicaSet
		works               []workv1.ManifestWork
		expectReadyStatus   metav1.ConditionStatus
		expectReason        string
		expectClusterStatus map[string]map[string]metav1.ConditionStatus
	}{
		{
			name:              "sets PlacementNotFound when the Placement is missing",
			mesh:              mesh.DeepCopy(),
			placementMissing:  true,
			expectReadyStatus: metav1.ConditionFalse,
			expectReason:      meshv1alpha1.ReasonPlacementNotFound,
		},
		{
			name:              "reports NoClustersSelected when the selection is empty",
			mesh:              mesh.DeepCopy(),
			expectReadyStatus: metav1.ConditionFalse,
			expectReason:      meshv1alpha1.ReasonNoClustersSelected,
		},
		{
			name:     "sets Ready when discovery is distributed without trust configured",
			mesh:     mesh.DeepCopy(),
			clusters: []clusterv1.ManagedCluster{clusterWithAPIEndpoint("cluster-a")},
			mwrsets: []workv1alpha1.ManifestWorkReplicaSet{
				mwrsetWithConditions(mesh, []string{"cluster-a"}, mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)),
			},
			works: []workv1.ManifestWork{
				rbacWorkWithConditions(mesh, "cluster-a", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)),
			},
			expectReadyStatus: metav1.ConditionTrue,
			expectReason:      meshv1alpha1.ReasonAllClustersReady,
			expectClusterStatus: map[string]map[string]metav1.ConditionStatus{
				"cluster-a": {
					meshv1alpha1.ConditionPlacementSelected:    metav1.ConditionTrue,
					meshv1alpha1.ConditionDiscoveryDistributed: metav1.ConditionTrue,
				},
			},
		},
		{
			name:     "stays pending when one cluster has discovery pending",
			mesh:     mesh.DeepCopy(),
			clusters: []clusterv1.ManagedCluster{clusterWithAPIEndpoint("cluster-a"), clusterWithAPIEndpoint("cluster-b")},
			mwrsets: []workv1alpha1.ManifestWorkReplicaSet{
				mwrsetWithConditions(mesh, []string{"cluster-a", "cluster-b"}, mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)),
			},
			works: []workv1.ManifestWork{
				rbacWorkWithConditions(mesh, "cluster-a", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)),
			},
			expectReadyStatus: metav1.ConditionFalse,
			expectReason:      meshv1alpha1.ReasonClustersNotReady,
			expectClusterStatus: map[string]map[string]metav1.ConditionStatus{
				"cluster-a": {
					meshv1alpha1.ConditionPlacementSelected:    metav1.ConditionTrue,
					meshv1alpha1.ConditionDiscoveryDistributed: metav1.ConditionTrue,
				},
				"cluster-b": {
					meshv1alpha1.ConditionPlacementSelected:    metav1.ConditionTrue,
					meshv1alpha1.ConditionDiscoveryDistributed: metav1.ConditionFalse,
				},
			},
		},
		{
			name:     "sets Ready when all clusters have trust and discovery distributed",
			mesh:     meshWithTrust(mesh),
			clusters: []clusterv1.ManagedCluster{clusterWithAPIEndpoint("cluster-a")},
			mwrsets: []workv1alpha1.ManifestWorkReplicaSet{
				mwrsetWithConditions(mesh, []string{"cluster-a"}, mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)),
			},
			works: []workv1.ManifestWork{
				cacertsWorkWithConditions(mesh, "cluster-a", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)),
				rbacWorkWithConditions(mesh, "cluster-a", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)),
			},
			expectReadyStatus: metav1.ConditionTrue,
			expectReason:      meshv1alpha1.ReasonAllClustersReady,
			expectClusterStatus: map[string]map[string]metav1.ConditionStatus{
				"cluster-a": {
					meshv1alpha1.ConditionPlacementSelected:    metav1.ConditionTrue,
					meshv1alpha1.ConditionTrustDistributed:     metav1.ConditionTrue,
					meshv1alpha1.ConditionDiscoveryDistributed: metav1.ConditionTrue,
				},
			},
		},
		{
			name:     "stays pending when cacerts ManifestWork is not found",
			mesh:     meshWithTrust(mesh),
			clusters: []clusterv1.ManagedCluster{clusterWithAPIEndpoint("cluster-a")},
			mwrsets: []workv1alpha1.ManifestWorkReplicaSet{
				mwrsetWithConditions(mesh, []string{"cluster-a"}, mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)),
			},
			works: []workv1.ManifestWork{
				rbacWorkWithConditions(mesh, "cluster-a", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)),
			},
			expectReadyStatus: metav1.ConditionFalse,
			expectReason:      meshv1alpha1.ReasonClustersNotReady,
			expectClusterStatus: map[string]map[string]metav1.ConditionStatus{
				"cluster-a": {
					meshv1alpha1.ConditionPlacementSelected:    metav1.ConditionTrue,
					meshv1alpha1.ConditionTrustDistributed:     metav1.ConditionFalse,
					meshv1alpha1.ConditionDiscoveryDistributed: metav1.ConditionTrue,
				},
			},
		},
		{
			name:     "stays pending when one of two clusters has trust pending",
			mesh:     meshWithTrust(mesh),
			clusters: []clusterv1.ManagedCluster{clusterWithAPIEndpoint("cluster-a"), clusterWithAPIEndpoint("cluster-b")},
			mwrsets: []workv1alpha1.ManifestWorkReplicaSet{
				mwrsetWithConditions(mesh, []string{"cluster-a", "cluster-b"}, mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)),
			},
			works: []workv1.ManifestWork{
				cacertsWorkWithConditions(mesh, "cluster-a", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)),
				rbacWorkWithConditions(mesh, "cluster-a", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)),
				rbacWorkWithConditions(mesh, "cluster-b", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)),
			},
			expectReadyStatus: metav1.ConditionFalse,
			expectReason:      meshv1alpha1.ReasonClustersNotReady,
			expectClusterStatus: map[string]map[string]metav1.ConditionStatus{
				"cluster-a": {
					meshv1alpha1.ConditionPlacementSelected:    metav1.ConditionTrue,
					meshv1alpha1.ConditionTrustDistributed:     metav1.ConditionTrue,
					meshv1alpha1.ConditionDiscoveryDistributed: metav1.ConditionTrue,
				},
				"cluster-b": {
					meshv1alpha1.ConditionPlacementSelected:    metav1.ConditionTrue,
					meshv1alpha1.ConditionTrustDistributed:     metav1.ConditionFalse,
					meshv1alpha1.ConditionDiscoveryDistributed: metav1.ConditionTrue,
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme()
			objs := make([]runtime.Object, len(tc.works))
			for i := range tc.works {
				objs[i] = &tc.works[i]
			}
			for i := range tc.mwrsets {
				objs = append(objs, &tc.mwrsets[i])
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
			r := &Reconciler{Client: c, Scheme: scheme}

			clusters := make(map[string]*clusterv1.ManagedCluster, len(tc.clusters))
			for i := range tc.clusters {
				clusters[tc.clusters[i].Name] = &tc.clusters[i]
			}

			placement := &clusterv1beta1.Placement{}
			if tc.placementMissing {
				placement = nil
			}

			err := r.determineStatus(context.Background(), tc.mesh, clusters, placement)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			cond := meta.FindStatusCondition(tc.mesh.Status.Conditions, meshv1alpha1.ConditionReady)
			if cond == nil {
				t.Fatal("expected Ready condition to be set")
			}
			if cond.Status != tc.expectReadyStatus {
				t.Errorf("expected Ready=%s, got %s", tc.expectReadyStatus, cond.Status)
			}
			if cond.Reason != tc.expectReason {
				t.Errorf("expected reason %s, got %s", tc.expectReason, cond.Reason)
			}

			if len(tc.mesh.Status.ClusterStatus) != len(tc.expectClusterStatus) {
				t.Fatalf("expected %d cluster statuses, got %d", len(tc.expectClusterStatus), len(tc.mesh.Status.ClusterStatus))
			}
			for _, cs := range tc.mesh.Status.ClusterStatus {
				expected, ok := tc.expectClusterStatus[cs.ClusterName]
				if !ok {
					t.Errorf("unexpected cluster status for %s", cs.ClusterName)
					continue
				}
				if len(cs.Conditions) != len(expected) {
					t.Errorf("expected %d conditions for cluster %s, got %d", len(expected), cs.ClusterName, len(cs.Conditions))
				}
				for conditionType, status := range expected {
					condition := meta.FindStatusCondition(cs.Conditions, conditionType)
					if condition == nil {
						t.Errorf("expected %s condition for cluster %s", conditionType, cs.ClusterName)
						continue
					}
					if condition.Status != status {
						t.Errorf("expected %s=%s for cluster %s, got %s", conditionType, status, cs.ClusterName, condition.Status)
					}
				}
			}
		})
	}
}

func TestDetermineStatusResetsPendingWindow(t *testing.T) {
	scheme := newTestScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &Reconciler{Client: c, Scheme: scheme}

	// A RemovalPending mark from long before the cluster reappeared.
	staleMark := time.Now().Add(-time.Hour)
	mesh := &meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mesh", Namespace: "default", Generation: 1},
		Status: meshv1alpha1.MultiClusterMeshStatus{
			ClusterStatus: []meshv1alpha1.ClusterMeshStatus{
				clusterPendingRemoval("cluster-a", staleMark),
			},
		},
	}

	// The cluster reappears, then leaves again.
	if err := r.determineStatus(context.Background(), mesh, clusterMap("cluster-a"), &clusterv1beta1.Placement{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := r.determineStatus(context.Background(), mesh, clusterMap(), &clusterv1beta1.Placement{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cond := findClusterCondition(mesh, "cluster-a", meshv1alpha1.ConditionPlacementSelected)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != meshv1alpha1.ReasonRemovalPending {
		t.Fatalf("expected False/RemovalPending, got %+v", cond)
	}
	if !cond.LastTransitionTime.After(staleMark) {
		t.Errorf("expected a fresh window, got stale LastTransitionTime %v", cond.LastTransitionTime)
	}
}

func TestDetermineStatusMarksPendingRemoval(t *testing.T) {
	scheme := newTestScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &Reconciler{Client: c, Scheme: scheme}

	mesh := &meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mesh", Namespace: "default", Generation: 1},
		Status: meshv1alpha1.MultiClusterMeshStatus{
			ClusterStatus: []meshv1alpha1.ClusterMeshStatus{
				{ClusterName: "cluster-a"},
				{ClusterName: "cluster-b"},
			},
		},
	}

	// cluster-b left the Placement decisions, so it has no key in clusters.
	clusters := clusterMap("cluster-a")

	if err := r.determineStatus(context.Background(), mesh, clusters, &clusterv1beta1.Placement{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	selected := findClusterCondition(mesh, "cluster-a", meshv1alpha1.ConditionPlacementSelected)
	if selected == nil || selected.Status != metav1.ConditionTrue || selected.Reason != meshv1alpha1.ReasonSelected {
		t.Errorf("expected cluster-a True/Selected, got %+v", selected)
	}

	pending := findClusterCondition(mesh, "cluster-b", meshv1alpha1.ConditionPlacementSelected)
	if pending == nil || pending.Status != metav1.ConditionFalse || pending.Reason != meshv1alpha1.ReasonRemovalPending {
		t.Errorf("expected cluster-b False/RemovalPending, got %+v", pending)
	}
}

func TestDetermineStatusAllUnresolved(t *testing.T) {
	scheme := newTestScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &Reconciler{Client: c, Scheme: scheme}

	mesh := &meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mesh", Namespace: "default", Generation: 1},
	}
	clusters := map[string]*clusterv1.ManagedCluster{"cluster-a": nil}

	if err := r.determineStatus(context.Background(), mesh, clusters, &clusterv1beta1.Placement{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cond := meta.FindStatusCondition(mesh.Status.Conditions, meshv1alpha1.ConditionReady)
	if cond == nil {
		t.Fatal("expected Ready condition to be set")
		return
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != meshv1alpha1.ReasonNoClustersSelected {
		t.Errorf("expected False/%s, got %s/%s", meshv1alpha1.ReasonNoClustersSelected, cond.Status, cond.Reason)
	}
}

func TestUpdateTrustStatusCondition(t *testing.T) {
	mesh := meshWithTrust(&meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mesh", Namespace: "mesh-ns", Generation: 1},
	})

	tests := []struct {
		name           string
		conditions     []metav1.Condition
		workGeneration int64
		workAbsent     bool
		expectStatus   metav1.ConditionStatus
		expectReason   string
	}{
		{
			name:         "reports certificate pending when the work does not exist",
			workAbsent:   true,
			expectStatus: metav1.ConditionFalse,
			expectReason: meshv1alpha1.ReasonCertificatePending,
		},
		{
			name:           "reports distributed when current trust is applied and available",
			conditions:     []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			workGeneration: 1,
			expectStatus:   metav1.ConditionTrue,
			expectReason:   meshv1alpha1.ReasonDistributed,
		},
		{
			name:           "reports pending when only the previous generation was applied",
			conditions:     []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			workGeneration: 2,
			expectStatus:   metav1.ConditionFalse,
			expectReason:   meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:           "reports pending when application fails despite availability",
			conditions:     []metav1.Condition{workApplied(metav1.ConditionFalse), workAvailable(metav1.ConditionTrue)},
			workGeneration: 1,
			expectStatus:   metav1.ConditionFalse,
			expectReason:   meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:           "reports pending when application is unknown despite availability",
			conditions:     []metav1.Condition{workApplied(metav1.ConditionUnknown), workAvailable(metav1.ConditionTrue)},
			workGeneration: 1,
			expectStatus:   metav1.ConditionFalse,
			expectReason:   meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:           "reports pending when application condition is missing",
			conditions:     []metav1.Condition{workAvailable(metav1.ConditionTrue)},
			workGeneration: 1,
			expectStatus:   metav1.ConditionFalse,
			expectReason:   meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:           "reports pending when applied trust is unavailable",
			conditions:     []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionFalse)},
			workGeneration: 1,
			expectStatus:   metav1.ConditionFalse,
			expectReason:   meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:           "reports pending when applied trust has unknown availability",
			conditions:     []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionUnknown)},
			workGeneration: 1,
			expectStatus:   metav1.ConditionFalse,
			expectReason:   meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:           "reports pending when availability condition is missing",
			conditions:     []metav1.Condition{workApplied(metav1.ConditionTrue)},
			workGeneration: 1,
			expectStatus:   metav1.ConditionFalse,
			expectReason:   meshv1alpha1.ReasonDistributionPending,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mesh := mesh.DeepCopy()
			var objs []client.Object
			if !tc.workAbsent {
				work := cacertsWorkWithConditions(mesh, "cluster-a", tc.conditions...)
				work.Generation = tc.workGeneration
				objs = append(objs, &work)
			}
			r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(objs...).Build()}

			ready, err := r.updateTrustStatusCondition(context.Background(), mesh, "cluster-a")
			if err != nil {
				t.Fatalf("updateTrustStatusCondition() returned error: %v", err)
			}
			expectReady := tc.expectStatus == metav1.ConditionTrue
			if ready != expectReady {
				t.Errorf("updateTrustStatusCondition() ready = %t, want %t", ready, expectReady)
			}
			if len(mesh.Status.ClusterStatus) != 1 {
				t.Fatalf("expected one cluster status, got %v", mesh.Status.ClusterStatus)
			}
			condition := findClusterCondition(mesh, "cluster-a", meshv1alpha1.ConditionTrustDistributed)
			if condition == nil {
				t.Fatal("expected TrustDistributed condition")
			}
			if condition.Status != tc.expectStatus || condition.Reason != tc.expectReason {
				t.Errorf("TrustDistributed = %s/%s, want %s/%s", condition.Status, condition.Reason, tc.expectStatus, tc.expectReason)
			}
		})
	}
}

func TestUpdateDiscoveryStatusCondition(t *testing.T) {
	mesh := &meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mesh", Namespace: "mesh-ns", Generation: 1},
	}

	tests := []struct {
		name                 string
		cluster              clusterv1.ManagedCluster
		workConditions       []metav1.Condition
		workGeneration       int64
		mwrsetConditions     []metav1.Condition
		remoteSecretClusters []string
		expectStatus         metav1.ConditionStatus
		expectReason         string
	}{
		{
			name:             "reports distributed when RBAC and remote secrets are ready",
			cluster:          clusterWithAPIEndpoint("cluster-a"),
			workConditions:   []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			mwrsetConditions: []metav1.Condition{mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)},
			workGeneration:   1,
			expectStatus:     metav1.ConditionTrue,
			expectReason:     meshv1alpha1.ReasonDistributed,
		},
		{
			name:                 "reports no API endpoint before checking the token",
			cluster:              clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}},
			remoteSecretClusters: []string{},
			expectStatus:         metav1.ConditionFalse,
			expectReason:         meshv1alpha1.ReasonNoAPIEndpoint,
		},
		{
			name:             "reports pending when RBAC is unavailable",
			cluster:          clusterWithAPIEndpoint("cluster-a"),
			workConditions:   []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionFalse)},
			mwrsetConditions: []metav1.Condition{mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)},
			workGeneration:   1,
			expectStatus:     metav1.ConditionFalse,
			expectReason:     meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:             "reports pending when the previous RBAC generation was applied",
			cluster:          clusterWithAPIEndpoint("cluster-a"),
			workConditions:   []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			mwrsetConditions: []metav1.Condition{mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)},
			workGeneration:   2,
			expectStatus:     metav1.ConditionFalse,
			expectReason:     meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:             "reports pending while remote secrets are rolling out despite availability",
			cluster:          clusterWithAPIEndpoint("cluster-a"),
			workConditions:   []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			mwrsetConditions: []metav1.Condition{mwrsRolledOut(metav1.ConditionFalse), mwrsApplied(metav1.ConditionTrue)},
			workGeneration:   1,
			expectStatus:     metav1.ConditionFalse,
			expectReason:     meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:             "reports pending when remote-secret rollout is unreported",
			cluster:          clusterWithAPIEndpoint("cluster-a"),
			workConditions:   []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			mwrsetConditions: []metav1.Condition{mwrsApplied(metav1.ConditionTrue)},
			workGeneration:   1,
			expectStatus:     metav1.ConditionFalse,
			expectReason:     meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:                 "reports token pending when the cluster's remote secret is missing from the MWRS",
			cluster:              clusterWithAPIEndpoint("cluster-a"),
			workConditions:       []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			mwrsetConditions:     []metav1.Condition{mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionTrue)},
			workGeneration:       1,
			remoteSecretClusters: []string{"cluster-b"},
			expectStatus:         metav1.ConditionFalse,
			expectReason:         meshv1alpha1.ReasonTokenPending,
		},
		{
			name:             "reports pending when remote secrets are unavailable",
			cluster:          clusterWithAPIEndpoint("cluster-a"),
			workConditions:   []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			mwrsetConditions: []metav1.Condition{mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionFalse)},
			workGeneration:   1,
			expectStatus:     metav1.ConditionFalse,
			expectReason:     meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:             "reports pending when remote-secret availability is unknown",
			cluster:          clusterWithAPIEndpoint("cluster-a"),
			workConditions:   []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			mwrsetConditions: []metav1.Condition{mwrsRolledOut(metav1.ConditionTrue), mwrsApplied(metav1.ConditionUnknown)},
			workGeneration:   1,
			expectStatus:     metav1.ConditionFalse,
			expectReason:     meshv1alpha1.ReasonDistributionPending,
		},
		{
			name:             "reports pending when remote-secret availability is unreported",
			cluster:          clusterWithAPIEndpoint("cluster-a"),
			workConditions:   []metav1.Condition{workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue)},
			mwrsetConditions: []metav1.Condition{mwrsRolledOut(metav1.ConditionTrue)},
			workGeneration:   1,
			expectStatus:     metav1.ConditionFalse,
			expectReason:     meshv1alpha1.ReasonDistributionPending,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mesh := mesh.DeepCopy()
			work := rbacWorkWithConditions(mesh, tc.cluster.Name, tc.workConditions...)
			work.Generation = tc.workGeneration
			remoteSecretClusters := tc.remoteSecretClusters
			if remoteSecretClusters == nil {
				remoteSecretClusters = []string{tc.cluster.Name}
			}
			mwrset := mwrsetWithConditions(mesh, remoteSecretClusters, tc.mwrsetConditions...)

			r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(&work).Build()}
			ready, err := r.updateDiscoveryStatusCondition(context.Background(), mesh, &tc.cluster, &mwrset, mwrsSecretNames(&mwrset))
			if err != nil {
				t.Fatalf("updateDiscoveryStatusCondition() returned error: %v", err)
			}
			if ready != (tc.expectStatus == metav1.ConditionTrue) {
				t.Errorf("unexpected readiness: %t", ready)
			}
			if len(mesh.Status.ClusterStatus) != 1 {
				t.Fatalf("expected one cluster status, got %v", mesh.Status.ClusterStatus)
			}
			condition := meta.FindStatusCondition(mesh.Status.ClusterStatus[0].Conditions, meshv1alpha1.ConditionDiscoveryDistributed)
			if condition == nil {
				t.Fatal("expected DiscoveryDistributed condition")
			}
			if condition.Status != tc.expectStatus || condition.Reason != tc.expectReason {
				t.Errorf("DiscoveryDistributed = %s/%s, want %s/%s", condition.Status, condition.Reason, tc.expectStatus, tc.expectReason)
			}
		})
	}
}

func clusterWithAPIEndpoint(name string) clusterv1.ManagedCluster {
	return clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: clusterv1.ManagedClusterSpec{
			ManagedClusterClientConfigs: []clusterv1.ClientConfig{{URL: "https://" + name + ":6443"}},
		},
	}
}

func mwrsetWithConditions(mesh *meshv1alpha1.MultiClusterMesh, clusterNames []string, conditions ...metav1.Condition) workv1alpha1.ManifestWorkReplicaSet {
	mwrset := workv1alpha1.ManifestWorkReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: mesh.Name, Namespace: mesh.Namespace},
	}
	for _, condition := range conditions {
		meta.SetStatusCondition(&mwrset.Status.Conditions, condition)
	}
	for _, name := range clusterNames {
		mwrset.Spec.ManifestWorkTemplate.Workload.Manifests = append(mwrset.Spec.ManifestWorkTemplate.Workload.Manifests, workv1.Manifest{
			RawExtension: runtime.RawExtension{Object: &corev1.Secret{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
				ObjectMeta: metav1.ObjectMeta{Name: RemoteSecretName(name), Namespace: mesh.GetControlPlaneNamespace()},
			}},
		})
	}
	return mwrset
}

func mwrsApplied(status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{Type: workv1alpha1.ManifestWorkReplicaSetConditionManifestworkApplied, Status: status}
}

func mwrsRolledOut(status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{Type: workv1alpha1.ManifestWorkReplicaSetConditionPlacementRolledOut, Status: status}
}

func clusterMap(names ...string) map[string]*clusterv1.ManagedCluster {
	m := make(map[string]*clusterv1.ManagedCluster, len(names))
	for _, name := range names {
		m[name] = &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	return m
}

func findClusterCondition(mesh *meshv1alpha1.MultiClusterMesh, clusterName, conditionType string) *metav1.Condition {
	for _, cs := range mesh.Status.ClusterStatus {
		if cs.ClusterName == clusterName {
			return meta.FindStatusCondition(cs.Conditions, conditionType)
		}
	}
	return nil
}

func meshWithTrust(mesh *meshv1alpha1.MultiClusterMesh) *meshv1alpha1.MultiClusterMesh {
	trustedMesh := mesh.DeepCopy()
	trustedMesh.Spec.Security.Trust.CertManager.IssuerRef.Name = "test-issuer"
	return trustedMesh
}

func cacertsWorkWithConditions(mesh *meshv1alpha1.MultiClusterMesh, clusterName string, conditions ...metav1.Condition) workv1.ManifestWork {
	return workWithConditions(mesh, CacertsManifestWorkName(mesh), clusterName, conditions...)
}

func rbacWorkWithConditions(mesh *meshv1alpha1.MultiClusterMesh, clusterName string, conditions ...metav1.Condition) workv1.ManifestWork {
	return workWithConditions(mesh, IstioReaderManifestWorkName(mesh), clusterName, conditions...)
}

func workWithConditions(mesh *meshv1alpha1.MultiClusterMesh, name, clusterName string, conditions ...metav1.Condition) workv1.ManifestWork {
	work := workv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  clusterName,
			Labels:     meshOwnedLabels(mesh, clusterName),
			Generation: 1,
		},
	}
	for _, condition := range conditions {
		condition.ObservedGeneration = work.Generation
		meta.SetStatusCondition(&work.Status.Conditions, condition)
	}
	return work
}

func workApplied(status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{Type: workv1.WorkApplied, Status: status}
}

func workAvailable(status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{Type: workv1.WorkAvailable, Status: status}
}

func clusterWithPlacementSelected(name string, status metav1.ConditionStatus, reason string, transitionTime time.Time) meshv1alpha1.ClusterMeshStatus {
	return meshv1alpha1.ClusterMeshStatus{
		ClusterName: name,
		Conditions: []metav1.Condition{{
			Type:               meshv1alpha1.ConditionPlacementSelected,
			Status:             status,
			Reason:             reason,
			LastTransitionTime: metav1.NewTime(transitionTime),
		}},
	}
}

func clusterPendingRemoval(name string, markedAt time.Time) meshv1alpha1.ClusterMeshStatus {
	return clusterWithPlacementSelected(name, metav1.ConditionFalse, meshv1alpha1.ReasonRemovalPending, markedAt)
}

// The rounding absorbs the time between a test capturing now and effectiveMembership reading it again.
func assertRequeueAfter(t *testing.T, expected, requeueAfter time.Duration) {
	t.Helper()
	if requeueAfter.Round(time.Second) != expected {
		t.Errorf("expected requeueAfter of %v, got %v", expected, requeueAfter)
	}
}

func TestGetClustersFromPlacementNoClustersSelected(t *testing.T) {
	scheme := newTestScheme()

	placement := &clusterv1beta1.Placement{
		ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &Reconciler{Client: c, Scheme: scheme}

	clusters, err := r.getClustersFromPlacement(context.Background(), placement)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(clusters) != 0 {
		t.Fatalf("expected 0 clusters, got %d", len(clusters))
	}
}

func TestGetClustersFromPlacementSkipsMissingCluster(t *testing.T) {
	scheme := newTestScheme()

	placement := &clusterv1beta1.Placement{
		ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"},
		Status:     clusterv1beta1.PlacementStatus{NumberOfSelectedClusters: 2},
	}

	pd := placementDecision("test-placement", "default", "cluster-exists", "cluster-missing")

	cluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-exists"},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pd, cluster).
		Build()

	r := &Reconciler{Client: c, Scheme: scheme}

	clusters, err := r.getClustersFromPlacement(context.Background(), placement)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if clusters["cluster-exists"] == nil {
		t.Error("expected cluster object for cluster-exists")
	}

	// clusters includes ALL PlacementDecision entries, even the missing cluster.
	// This prevents cleanup functions from prematurely deleting resources for clusters whose ManagedCluster is temporarily unavailable.
	if _, ok := clusters["cluster-missing"]; !ok {
		t.Error("expected cluster-missing in clusters")
	}
	if clusters["cluster-missing"] != nil {
		t.Error("expected nil object for cluster-missing")
	}
}

func TestGetClustersFromPlacementAllMissing(t *testing.T) {
	scheme := newTestScheme()

	placement := &clusterv1beta1.Placement{
		ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"},
		Status:     clusterv1beta1.PlacementStatus{NumberOfSelectedClusters: 2},
	}

	pd := placementDecision("test-placement", "default", "gone-cluster-1", "gone-cluster-2")

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pd).
		Build()

	r := &Reconciler{Client: c, Scheme: scheme}

	clusters, err := r.getClustersFromPlacement(context.Background(), placement)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// clusters includes the PlacementDecision entries even though all ManagedClusters are gone, preventing premature cleanup.
	if len(clusters) != 2 {
		t.Fatalf("expected 2 clusters, got %d: %v", len(clusters), clusters)
	}
	for _, name := range []string{"gone-cluster-1", "gone-cluster-2"} {
		if clusters[name] != nil {
			t.Errorf("expected nil object for %s", name)
		}
	}
}

func TestGetClustersFromPlacementErrorPaths(t *testing.T) {
	// test fixture objects needed for full recovery reconciliation
	placementWithSelected := func(count int32) *clusterv1beta1.Placement {
		return &clusterv1beta1.Placement{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-placement",
				Namespace: "default",
			},
			Status: clusterv1beta1.PlacementStatus{
				NumberOfSelectedClusters: count,
			},
		}
	}

	// The single decision entry catches up with the Placement, clearing the mismatch
	recoverDecisionCount := func(ctx context.Context, t *testing.T, c client.Client, _ *atomic.Bool) {
		placement := &clusterv1beta1.Placement{}
		placementKey := types.NamespacedName{Name: "test-placement", Namespace: "default"}
		if err := c.Get(ctx, placementKey, placement); err != nil {
			t.Fatalf("failed to get Placement during recovery: %v", err)
		}
		placement.Status.NumberOfSelectedClusters = 1
		if err := c.Status().Update(ctx, placement); err != nil {
			t.Fatalf("failed to update Placement status during recovery: %v", err)
		}
	}

	baseDecision := &clusterv1beta1.PlacementDecision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-placement-decision-1",
			Namespace: "default",
			Labels:    map[string]string{PlacementLabel: "test-placement"},
		},
		Status: clusterv1beta1.PlacementDecisionStatus{
			Decisions: []clusterv1beta1.ClusterDecision{
				{ClusterName: "cluster-a"},
			},
		},
	}

	baseManagedCluster := &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster-a",
		},
	}

	tests := []struct {
		name               string
		initObjs           []client.Object
		seedReady          bool
		interceptorFuncs   func(failToggle *atomic.Bool) interceptor.Funcs
		expectErr          bool
		expectRequeueAfter time.Duration
		expectReadyStatus  metav1.ConditionStatus
		expectReason       string
		expectMessage      string
		recover            func(ctx context.Context, t *testing.T, c client.Client, failToggle *atomic.Bool)
	}{
		{
			name: "Placement Get API Failure - flips a Ready mesh to ReconcileError",
			// include decision and cluster so recovery succeeds down to AllClustersReady
			initObjs:  []client.Object{placementWithSelected(1), baseDecision, baseManagedCluster},
			seedReady: true,
			interceptorFuncs: func(failToggle *atomic.Bool) interceptor.Funcs {
				return interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if failToggle.Load() {
							if _, ok := obj.(*clusterv1beta1.Placement); ok {
								return errors.New("etcd connection timeout")
							}
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}
			},
			expectErr:         true,
			expectReadyStatus: metav1.ConditionFalse,
			expectReason:      meshv1alpha1.ReasonReconcileError,
			expectMessage:     "failed to get Placement test-placement",
			recover: func(ctx context.Context, t *testing.T, c client.Client, failToggle *atomic.Bool) {
				failToggle.Store(false)
			},
		},
		{
			name:      "PlacementDecision List API Failure - flips a Ready mesh to ReconcileError",
			initObjs:  []client.Object{placementWithSelected(1), baseDecision, baseManagedCluster},
			seedReady: true,
			interceptorFuncs: func(failToggle *atomic.Bool) interceptor.Funcs {
				return interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if failToggle.Load() {
							if _, ok := list.(*clusterv1beta1.PlacementDecisionList); ok {
								return errors.New("failed to reach kube-apiserver")
							}
						}
						return c.List(ctx, list, opts...)
					},
				}
			},
			expectErr:         true,
			expectReadyStatus: metav1.ConditionFalse,
			expectReason:      meshv1alpha1.ReasonReconcileError,
			expectMessage:     "failed to list PlacementDecisions for Placement test-placement",
			recover: func(ctx context.Context, t *testing.T, c client.Client, failToggle *atomic.Bool) {
				failToggle.Store(false)
			},
		},
		{
			name:      "ManagedCluster Get API Failure - flips a Ready mesh to ReconcileError",
			initObjs:  []client.Object{placementWithSelected(1), baseDecision, baseManagedCluster},
			seedReady: true,
			interceptorFuncs: func(failToggle *atomic.Bool) interceptor.Funcs {
				return interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if failToggle.Load() {
							if _, ok := obj.(*clusterv1.ManagedCluster); ok {
								return apierrors.NewInternalError(errors.New("etcd disk full"))
							}
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}
			},
			expectErr:         true,
			expectReadyStatus: metav1.ConditionFalse,
			expectReason:      meshv1alpha1.ReasonReconcileError,
			expectMessage:     "failed to get ManagedCluster cluster-a",
			recover: func(ctx context.Context, t *testing.T, c client.Client, failToggle *atomic.Bool) {
				failToggle.Store(false)
			},
		},
		{
			name: "PlacementDecisions pending - requeues without error",
			// Placement claims 2 selected clusters but only one decision entry exists, simulating decisions still being redistributed.
			initObjs:           []client.Object{placementWithSelected(2), baseDecision, baseManagedCluster},
			seedReady:          false,
			expectErr:          false,
			expectRequeueAfter: 2 * time.Second,
			expectReadyStatus:  metav1.ConditionFalse,
			expectReason:       meshv1alpha1.ReasonPlacementDecisionPending,
			expectMessage:      "Waiting for PlacementDecisions for Placement test-placement",
			recover:            recoverDecisionCount,
		},
		{
			// Rescheduling briefly desyncs the decisions on a healthy mesh; that must not flap Ready,
			// so the condition is left alone instead of reporting pending.
			name:               "PlacementDecisions pending - keeps an already Ready mesh Ready",
			initObjs:           []client.Object{placementWithSelected(2), baseDecision, baseManagedCluster},
			seedReady:          true,
			expectErr:          false,
			expectRequeueAfter: 2 * time.Second,
			expectReadyStatus:  metav1.ConditionTrue,
			expectReason:       meshv1alpha1.ReasonAllClustersReady,
			expectMessage:      "All clusters are ready",
			recover:            recoverDecisionCount,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := newTestScheme()
			failToggle := &atomic.Bool{}
			failToggle.Store(true)

			mesh := meshWithTrust(&meshv1alpha1.MultiClusterMesh{
				ObjectMeta: metav1.ObjectMeta{Name: "test-mesh", Namespace: "default", Generation: 1},
			})

			mesh.Finalizers = []string{FinalizerName}
			mesh.Spec.PlacementRef = meshv1alpha1.PlacementReference{Name: "test-placement"}
			// defaulted by the CRD, set explicitly since there is no API server
			mesh.Spec.Security.Discovery.TokenValidity = &metav1.Duration{Duration: 360 * time.Hour}

			if tc.seedReady {
				mesh.SetReadyCondition(metav1.ConditionTrue, meshv1alpha1.ReasonAllClustersReady, "All clusters are ready")
			}

			existingWork := &workv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "mesh-work-cluster-a",
					Namespace: "cluster-a",
					Labels:    meshOwnedLabels(mesh, "cluster-a"),
				},
			}

			// Owned by a cluster that is not in the PlacementDecision, so a completed reconcile cleans it up while a failed one must leave it alone.
			staleWork := &workv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "mesh-work-cluster-gone",
					Namespace: "cluster-gone",
					Labels:    meshOwnedLabels(mesh, "cluster-gone"),
				},
			}

			// cert-manager has already issued the cacerts secret and the distributed cacerts ManifestWork is applied on cluster-a,
			// so a successful reconcile reaches AllClustersReady.
			cacertsSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      CacertsName(mesh, "cluster-a"),
					Namespace: mesh.Namespace,
				},
				Data: map[string][]byte{"tls.crt": []byte("cert"), "tls.key": []byte("key"), "ca.crt": []byte("ca")},
			}
			cacertsWork := cacertsWorkWithConditions(mesh, "cluster-a", workApplied(metav1.ConditionTrue), workAvailable(metav1.ConditionTrue))

			allInitObjs := append(tc.initObjs, mesh, existingWork, staleWork, cacertsSecret, &cacertsWork)
			var funcs interceptor.Funcs
			if tc.interceptorFuncs != nil {
				funcs = tc.interceptorFuncs(failToggle)
			}
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(allInitObjs...).
				WithStatusSubresource(&meshv1alpha1.MultiClusterMesh{}, &clusterv1beta1.Placement{}).
				WithInterceptorFuncs(funcs).
				Build()

			workApplier, workClient := newTestWorkApplier(existingWork.DeepCopy(), staleWork.DeepCopy(), cacertsWork.DeepCopy())
			r := &Reconciler{Client: c, Scheme: scheme, workApplier: workApplier}

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: mesh.Namespace,
					Name:      mesh.Name,
				},
			}

			result, err := r.Reconcile(ctx, req)
			if tc.expectErr && err == nil {
				t.Fatal("expected error on failure path, got nil")
			}
			if !tc.expectErr && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if result.RequeueAfter != tc.expectRequeueAfter {
				t.Errorf("expected RequeueAfter=%v, got %v", tc.expectRequeueAfter, result.RequeueAfter)
			}

			updatedMesh := &meshv1alpha1.MultiClusterMesh{}
			err = c.Get(ctx, req.NamespacedName, updatedMesh)
			if err != nil {
				t.Fatalf("unexpected error on getting the existing mesh: %v", err)
			}

			// Verify Ready Condition on failure
			cond := meta.FindStatusCondition(updatedMesh.Status.Conditions, meshv1alpha1.ConditionReady)
			if cond == nil {
				t.Fatal("expected Ready condition to be set during failure")
			}
			if cond.Status != tc.expectReadyStatus {
				t.Errorf("expected Ready=%s, got %s", tc.expectReadyStatus, cond.Status)
			}
			if cond.Reason != tc.expectReason {
				t.Errorf("expected reason %s, got %s", tc.expectReason, cond.Reason)
			}
			if !strings.Contains(cond.Message, tc.expectMessage) {
				t.Errorf("expected Ready message to contain %s, got %s", tc.expectMessage, cond.Message)
			}

			// Verify existing ManifestWork resources are preserved
			work, err := workClient.WorkV1().ManifestWorks(existingWork.Namespace).Get(ctx, existingWork.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("expected mesh resource %s/%s to be preserved during failure, but failed to get: %v",
					existingWork.Namespace, existingWork.Name, err)
			}
			if work.Labels[MeshNameLabel] != updatedMesh.Name {
				t.Errorf("mesh resource %s/%s metadata altered during failure", existingWork.Namespace, existingWork.Name)
			}

			// When a cluster is no longer selected, its ManifestWork survives until a reconcile completes
			if _, err := workClient.WorkV1().ManifestWorks(staleWork.Namespace).Get(ctx, staleWork.Name, metav1.GetOptions{}); err != nil {
				t.Errorf("expected stale mesh resource %s/%s to be preserved during failure, but failed to get: %v",
					staleWork.Namespace, staleWork.Name, err)
			}

			// When resolution is failing or decisions are pending, no cluster resources are applied
			cpNsWorkName := ManifestWorkNameCPNSPrefix + mesh.GetControlPlaneNamespace()
			if _, err := workClient.WorkV1().ManifestWorks("cluster-a").Get(ctx, cpNsWorkName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Errorf("expected no control plane namespace ManifestWork during pending, but got unexpected error: %v", err)
			}

			// Trigger recovery and verify Readiness recovers
			if tc.recover != nil {
				tc.recover(ctx, t, c, failToggle)

				recoveredResult, err := r.Reconcile(ctx, req)
				if err != nil {
					t.Fatalf("unexpected error during recovery reconciliation: %v", err)
				}
				if recoveredResult.RequeueAfter != 0 {
					t.Errorf("recovered path: expected no requeue, got %v", recoveredResult.RequeueAfter)
				}

				updatedMesh := &meshv1alpha1.MultiClusterMesh{}
				if err := c.Get(ctx, req.NamespacedName, updatedMesh); err != nil {
					t.Fatalf("unexpected error on getting the existing mesh: %v", err)
				}

				recoveredCond := meta.FindStatusCondition(updatedMesh.Status.Conditions, meshv1alpha1.ConditionReady)
				if recoveredCond == nil {
					t.Fatal("expected Ready condition to be set after recovery")
				}
				if recoveredCond.Status != metav1.ConditionTrue {
					t.Errorf("recovered path: expected Ready=%s, got %s (reason %s: %s)",
						metav1.ConditionTrue, recoveredCond.Status, recoveredCond.Reason, recoveredCond.Message)
				}
				if recoveredCond.Reason != meshv1alpha1.ReasonAllClustersReady {
					t.Errorf("recovered path: expected reason=%s, got %s", meshv1alpha1.ReasonAllClustersReady, recoveredCond.Reason)
				}

				// The recovered reconcile applied the cluster's resources
				cpNsWorkName := ManifestWorkNameCPNSPrefix + mesh.GetControlPlaneNamespace()
				if _, err := workClient.WorkV1().ManifestWorks("cluster-a").Get(ctx, cpNsWorkName, metav1.GetOptions{}); err != nil {
					t.Errorf("expected control plane namespace ManifestWork to be applied after recovery: %v", err)
				}

				// Verify mesh resources remain intact post-recovery
				if _, err := workClient.WorkV1().ManifestWorks(existingWork.Namespace).Get(ctx, existingWork.Name, metav1.GetOptions{}); err != nil {
					t.Errorf("expected mesh resource %s/%s to persist after recovery: %v",
						existingWork.Namespace, existingWork.Name, err)
				}

				// The recovered reconcile ran cleanup for the cluster that is no longer selected
				if _, err := workClient.WorkV1().ManifestWorks(staleWork.Namespace).Get(ctx, staleWork.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
					t.Errorf("expected stale mesh resource %s/%s to be deleted after recovery, got err %v",
						staleWork.Namespace, staleWork.Name, err)
				}
			}
		})
	}
}

func TestFindMeshesForCluster(t *testing.T) {
	scheme := newTestScheme()

	tests := []struct {
		name     string
		works    []workv1.ManifestWork
		expected []types.NamespacedName
	}{
		{
			name: "finds mesh from labeled ManifestWork",
			works: []workv1.ManifestWork{
				meshOwnedWork("cluster-a", "some-work", "mesh-a", "ns-a"),
			},
			expected: []types.NamespacedName{{Name: "mesh-a", Namespace: "ns-a"}},
		},
		{
			name: "skips ManifestWorks without mesh labels",
			works: []workv1.ManifestWork{{
				ObjectMeta: metav1.ObjectMeta{
					Name: "unlabeled-work", Namespace: "cluster-a",
					Labels: map[string]string{ManagedByLabel: ManagedByValue},
				},
			}},
			expected: nil,
		},
		{
			name: "deduplicates multiple ManifestWorks for same mesh",
			works: []workv1.ManifestWork{
				meshOwnedWork("cluster-a", "work-1", "mesh-a", "ns-a"),
				meshOwnedWork("cluster-a", "work-2", "mesh-a", "ns-a"),
			},
			expected: []types.NamespacedName{{Name: "mesh-a", Namespace: "ns-a"}},
		},
		{
			name: "returns multiple meshes from different ManifestWorks",
			works: []workv1.ManifestWork{
				meshOwnedWork("cluster-a", "work-1", "mesh-a", "ns-a"),
				meshOwnedWork("cluster-a", "work-2", "mesh-b", "ns-b"),
			},
			expected: []types.NamespacedName{
				{Name: "mesh-a", Namespace: "ns-a"},
				{Name: "mesh-b", Namespace: "ns-b"},
			},
		},
		{
			name:     "returns nil for no ManifestWorks",
			works:    nil,
			expected: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objs := make([]runtime.Object, len(tc.works))
			for i := range tc.works {
				objs[i] = &tc.works[i]
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
			r := &Reconciler{Client: c, Scheme: scheme}

			cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
			requests := r.findMeshesForCluster(context.Background(), cluster)

			if len(requests) != len(tc.expected) {
				t.Fatalf("expected %d requests, got %d", len(tc.expected), len(requests))
			}
			for i, exp := range tc.expected {
				if requests[i].NamespacedName != exp {
					t.Errorf("request[%d] = %v, want %v", i, requests[i].NamespacedName, exp)
				}
			}
		})
	}
}

func TestFindMeshesForManifestWork(t *testing.T) {
	scheme := newTestScheme()

	tests := []struct {
		name     string
		work     *workv1.ManifestWork
		expected []types.NamespacedName
	}{
		{
			name: "mesh-owned ManifestWork returns owning mesh directly",
			work: &workv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name: "some-mesh-work", Namespace: "cluster-a",
					Labels: map[string]string{
						ManagedByLabel:     ManagedByValue,
						MeshNameLabel:      "my-mesh",
						MeshNamespaceLabel: "my-ns",
					},
				},
			},
			expected: []types.NamespacedName{{Name: "my-mesh", Namespace: "my-ns"}},
		},
		{
			name: "ManifestWork without mesh labels returns empty",
			work: &workv1.ManifestWork{
				ObjectMeta: metav1.ObjectMeta{
					Name: "unlabeled-work", Namespace: "cluster-a",
					Labels: map[string]string{ManagedByLabel: ManagedByValue},
				},
			},
			expected: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tc.work).Build()
			r := &Reconciler{Client: c, Scheme: scheme}

			requests := r.findMeshesForManifestWork(context.Background(), tc.work)

			if len(requests) != len(tc.expected) {
				t.Fatalf("expected %d requests, got %d", len(tc.expected), len(requests))
			}
			for i, exp := range tc.expected {
				if requests[i].NamespacedName != exp {
					t.Errorf("request[%d] = %v, want %v", i, requests[i].NamespacedName, exp)
				}
			}
		})
	}
}

func TestFindMeshesForPlacementDecision(t *testing.T) {
	scheme := newTestScheme()

	mesh := &meshv1alpha1.MultiClusterMesh{
		ObjectMeta: metav1.ObjectMeta{Name: "my-mesh", Namespace: "default"},
		Spec: meshv1alpha1.MultiClusterMeshSpec{
			PlacementRef: meshv1alpha1.PlacementReference{Name: "my-placement"},
		},
	}

	tests := []struct {
		name     string
		pd       *clusterv1beta1.PlacementDecision
		expected int
	}{
		{
			name: "PlacementDecision with matching label returns mesh",
			pd: &clusterv1beta1.PlacementDecision{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-placement-decision-1", Namespace: "default",
					Labels: map[string]string{PlacementLabel: "my-placement"},
				},
			},
			expected: 1,
		},
		{
			name: "PlacementDecision without label returns empty",
			pd: &clusterv1beta1.PlacementDecision{
				ObjectMeta: metav1.ObjectMeta{Name: "no-label-pd", Namespace: "default"},
			},
			expected: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(mesh).
				WithIndex(&meshv1alpha1.MultiClusterMesh{}, "spec.placementRef.name", func(obj client.Object) []string {
					return []string{obj.(*meshv1alpha1.MultiClusterMesh).Spec.PlacementRef.Name}
				}).
				Build()

			r := &Reconciler{Client: c, Scheme: scheme}
			requests := r.findMeshesForPlacementDecision(context.Background(), tc.pd)

			if len(requests) != tc.expected {
				t.Fatalf("expected %d requests, got %d", tc.expected, len(requests))
			}
			if tc.expected > 0 {
				if requests[0].Name != "my-mesh" || requests[0].Namespace != "default" {
					t.Errorf("expected my-mesh/default, got %v", requests[0].NamespacedName)
				}
			}
		})
	}
}

func TestEffectiveMembership(t *testing.T) {
	now := time.Now()

	mesh := &meshv1alpha1.MultiClusterMesh{
		Status: meshv1alpha1.MultiClusterMeshStatus{
			ClusterStatus: []meshv1alpha1.ClusterMeshStatus{
				{ClusterName: "observed-a"},
				{ClusterName: "observed-b"},
				clusterPendingRemoval("pending-fresh", now),
				clusterPendingRemoval("pending-recent", now.Add(-RemovalGracePeriod/2)),
				clusterPendingRemoval("pending-expired", now.Add(-RemovalGracePeriod-time.Second)),
				{ClusterName: "missing-unmarked"},
			},
		},
	}

	effective, requeueAfter := effectiveMembership(mesh, clusterMap("observed-a", "observed-b"))

	expected := []string{"missing-unmarked", "observed-a", "observed-b", "pending-fresh", "pending-recent"}
	if len(effective) != len(expected) {
		t.Fatalf("expected %d effective clusters, got %d: %v", len(expected), len(effective), effective)
	}
	for _, name := range expected {
		if _, ok := effective[name]; !ok {
			t.Errorf("expected %s in effective", name)
		}
	}
	if _, ok := effective["pending-expired"]; ok {
		t.Error("expected pending-expired to be dropped")
	}

	assertRequeueAfter(t, RemovalGracePeriod/2, requeueAfter)
}

func TestEffectiveMembershipNothingPending(t *testing.T) {
	mesh := &meshv1alpha1.MultiClusterMesh{
		Status: meshv1alpha1.MultiClusterMeshStatus{
			ClusterStatus: []meshv1alpha1.ClusterMeshStatus{{ClusterName: "observed-a"}},
		},
	}

	effective, requeueAfter := effectiveMembership(mesh, clusterMap("observed-a"))

	if len(effective) != 1 || effective["observed-a"] == nil {
		t.Errorf("expected only observed-a with its object, got %v", effective)
	}
	if requeueAfter != 0 {
		t.Errorf("expected zero requeueAfter, got %v", requeueAfter)
	}
}

func TestEffectiveMembershipNewlyMissing(t *testing.T) {
	// A cluster selected long ago with no RemovalPending mark is newly missing:
	// its window starts now, not at the True condition's LastTransitionTime.
	mesh := &meshv1alpha1.MultiClusterMesh{
		Status: meshv1alpha1.MultiClusterMeshStatus{
			ClusterStatus: []meshv1alpha1.ClusterMeshStatus{
				clusterWithPlacementSelected("selected-stale", metav1.ConditionTrue, meshv1alpha1.ReasonSelected, time.Now().Add(-RemovalGracePeriod*2)),
			},
		},
	}

	effective, requeueAfter := effectiveMembership(mesh, nil)

	if _, ok := effective["selected-stale"]; !ok {
		t.Fatal("expected newly missing cluster to stay in the effective membership")
	}
	if effective["selected-stale"] != nil {
		t.Error("expected newly missing cluster to map to nil")
	}
	assertRequeueAfter(t, RemovalGracePeriod, requeueAfter)
}

func newTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = clusterv1.Install(scheme)
	_ = clusterv1beta1.Install(scheme)
	_ = meshv1alpha1.Install(scheme)
	_ = workv1.Install(scheme)
	_ = workv1alpha1.Install(scheme)
	_ = certmanagerv1.AddToScheme(scheme)
	_ = msav1beta1.AddToScheme(scheme)
	return scheme
}

// newTestWorkApplier returns a WorkApplier backed by a fake work clientset so tests can drive a full Reconcile.
// The lister is empty, so every Apply goes through create/patch against the returned clientset.
func newTestWorkApplier(objects ...runtime.Object) (*applier.WorkApplier, *workfake.Clientset) {
	workClient := workfake.NewSimpleClientset(objects...) //nolint:staticcheck // SA1019: no non-deprecated alternative exists
	informers := workinformers.NewSharedInformerFactory(workClient, 0)
	return applier.NewWorkApplierWithTypedClient(workClient, informers.Work().V1().ManifestWorks().Lister()), workClient
}

func meshOwnedWork(namespace, name, meshName, meshNamespace string) workv1.ManifestWork {
	return workv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				ManagedByLabel:     ManagedByValue,
				MeshNameLabel:      meshName,
				MeshNamespaceLabel: meshNamespace,
			},
		},
	}
}

func placementDecision(placementName, namespace string, clusterNames ...string) *clusterv1beta1.PlacementDecision {
	decisions := make([]clusterv1beta1.ClusterDecision, len(clusterNames))
	for i, name := range clusterNames {
		decisions[i] = clusterv1beta1.ClusterDecision{ClusterName: name}
	}
	return &clusterv1beta1.PlacementDecision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      placementName + "-decision-1",
			Namespace: namespace,
			Labels:    map[string]string{PlacementLabel: placementName},
		},
		Status: clusterv1beta1.PlacementDecisionStatus{Decisions: decisions},
	}
}
