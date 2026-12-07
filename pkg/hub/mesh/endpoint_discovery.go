package mesh

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	meshv1alpha1 "github.com/stolostron/multicluster-mesh-addon/pkg/apis/mesh/v1alpha1"
	"github.com/stolostron/multicluster-mesh-addon/pkg/key"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/tools/clientcmd/api/latest"
	"k8s.io/klog/v2"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1alpha1 "open-cluster-management.io/api/cluster/v1alpha1"
	workv1 "open-cluster-management.io/api/work/v1"
	workv1alpha1 "open-cluster-management.io/api/work/v1alpha1"
	msav1beta1 "open-cluster-management.io/managed-serviceaccount/apis/authentication/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	sigsyaml "sigs.k8s.io/yaml"
)

//go:embed manifests/istio-reader-clusterrole.yaml
var istioReaderClusterRoleYAML []byte

//go:embed manifests/istio-reader-clusterrolebinding.yaml
var istioReaderClusterRoleBindingYAML []byte

var (
	baseClusterRole        = mustUnmarshal[rbacv1.ClusterRole](istioReaderClusterRoleYAML, "ClusterRole")
	baseClusterRoleBinding = mustUnmarshal[rbacv1.ClusterRoleBinding](istioReaderClusterRoleBindingYAML, "ClusterRoleBinding")
)

const MSANamespace = "open-cluster-management-agent-addon"

func mustUnmarshal[T any](data []byte, name string) T {
	var obj T
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		panic(fmt.Sprintf("failed to unmarshal embedded istio-reader %s: %v", name, err))
	}
	return obj
}

// EndpointDiscoveryName is the identity for cross-cluster endpoint discovery.
func EndpointDiscoveryName(mesh *meshv1alpha1.MultiClusterMesh) string {
	return fmt.Sprintf("endpoint-discovery-%s.%s", mesh.Namespace, mesh.Name)
}

// IstioReaderName is the name for RBAC granting the "endpoint discovery" identity read access.
func IstioReaderName(mesh *meshv1alpha1.MultiClusterMesh) string {
	return fmt.Sprintf("istio-reader-%s.%s", mesh.Namespace, mesh.Name)
}

// RemoteSecretName returns the name of the Istio remote discovery secret for a cluster.
func RemoteSecretName(clusterName string) string {
	return "istio-remote-secret-" + clusterName
}

// IstioReaderManifestWorkName is the addon-prefixed name of the ManifestWork that delivers the istio-reader RBAC to a spoke.
func IstioReaderManifestWorkName(mesh *meshv1alpha1.MultiClusterMesh) string {
	return "multicluster-mesh-" + IstioReaderName(mesh)
}

// defaultTokenValidity mirrors the +kubebuilder:default marker on DiscoveryConfig.TokenValidity.
const defaultTokenValidity = 360 * time.Hour

// discoveryTokenValidity returns the mesh's configured token validity, defaulting
// to defaultTokenValidity when unset. The API server applies the CRD default only
// when security.discovery is present in the submitted object, so YAML that omits
// it creates the mesh with the field unset. The previous unconditional
// dereference only avoided a nil panic because the finalizer update's write-back
// happened to materialize the default before any cluster work, so guard here
// explicitly instead of depending on that ordering.
func discoveryTokenValidity(mesh *meshv1alpha1.MultiClusterMesh) metav1.Duration {
	if validity := mesh.Spec.Security.Discovery.TokenValidity; validity != nil {
		return *validity
	}
	return metav1.Duration{Duration: defaultTokenValidity}
}

// ensureManagedServiceAccount applies the desired ManagedServiceAccount state for a specific cluster using mesh's TokenValidity.
func (r *Reconciler) ensureManagedServiceAccount(ctx context.Context, mesh *meshv1alpha1.MultiClusterMesh, cluster *clusterv1.ManagedCluster) error {
	msaName := EndpointDiscoveryName(mesh)
	existing := &msav1beta1.ManagedServiceAccount{}
	if err := r.Get(ctx, key.Of(msaName, cluster.Name), existing); err == nil {
		return r.ensureManagedServiceAccountUpdated(ctx, mesh, existing)
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get ManagedServiceAccount %s/%s: %w", cluster.Name, msaName, err)
	}

	msa := &msav1beta1.ManagedServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      msaName,
			Namespace: cluster.Name,
			Labels:    meshOwnedLabels(mesh, cluster.Name),
		},
		Spec: msav1beta1.ManagedServiceAccountSpec{
			Rotation: msav1beta1.ManagedServiceAccountRotation{
				Validity: discoveryTokenValidity(mesh),
			},
		},
	}

	if err := r.Create(ctx, msa); err != nil {
		return fmt.Errorf("failed to create a ManagedServiceAccount %s/%s: %w", cluster.Name, msaName, err)
	}

	klog.Infof("Successfully created a ManagedServiceAccount %s/%s", cluster.Name, msaName)
	return nil
}

// cleanupManagedServiceAccounts deletes ManagedServiceAccounts for clusters outside the effective membership.
func (r *Reconciler) cleanupManagedServiceAccounts(ctx context.Context, mesh *meshv1alpha1.MultiClusterMesh, clusters map[string]*clusterv1.ManagedCluster) error {
	msaList := &msav1beta1.ManagedServiceAccountList{}
	if err := r.List(ctx, msaList,
		client.MatchingLabels{MeshNameLabel: mesh.Name, MeshNamespaceLabel: mesh.Namespace}); err != nil {
		return fmt.Errorf("failed to list ManagedServiceAccounts: %w", err)
	}

	for _, msa := range msaList.Items {
		clusterName := msa.Namespace
		if isMember(clusters, clusterName) {
			continue
		}

		klog.Infof("Deleting ManagedServiceAccount %s/%s (cluster %s no longer selected by Placement)", msa.Namespace, msa.Name, clusterName)
		if err := client.IgnoreNotFound(r.Delete(ctx, &msa)); err != nil {
			return fmt.Errorf("failed to delete ManagedServiceAccount %s/%s: %w", msa.Namespace, msa.Name, err)
		}
	}

	return nil
}

// deleteAllManagedServiceAccounts deletes all ManagedServiceAccount resources managed by a mesh
func (r *Reconciler) deleteAllManagedServiceAccounts(ctx context.Context, mesh *meshv1alpha1.MultiClusterMesh) error {
	msaList := &msav1beta1.ManagedServiceAccountList{}
	if err := r.List(ctx, msaList, client.MatchingLabels{MeshNameLabel: mesh.Name, MeshNamespaceLabel: mesh.Namespace}); err != nil {
		return fmt.Errorf("failed to list ManagedServiceAccount resources managed by mesh %s: %w", mesh.Name, err)
	}

	for _, msa := range msaList.Items {
		klog.Infof("Deleting ManagedServiceAccount %s/%s", msa.Namespace, msa.Name)
		if err := client.IgnoreNotFound(r.Delete(ctx, &msa)); err != nil {
			return fmt.Errorf("failed to delete ManagedServiceAccount %s/%s: %w", msa.Namespace, msa.Name, err)
		}
	}

	return nil
}

func (r *Reconciler) ensureManagedServiceAccountUpdated(ctx context.Context, mesh *meshv1alpha1.MultiClusterMesh, existing *msav1beta1.ManagedServiceAccount) error {
	desiredLabels := meshOwnedLabels(mesh, existing.Namespace)
	desiredValidity := discoveryTokenValidity(mesh)

	if maps.Equal(existing.Labels, desiredLabels) && existing.Spec.Rotation.Validity == desiredValidity {
		return nil
	}

	existing.Labels = desiredLabels
	existing.Spec.Rotation.Validity = desiredValidity

	if err := r.Update(ctx, existing); err != nil {
		return fmt.Errorf("failed to update ManagedServiceAccount %s/%s: %w", existing.Namespace, existing.Name, err)
	}

	klog.V(4).Infof("Updated ManagedServiceAccount %s/%s", existing.Namespace, existing.Name)
	return nil
}

// ensureRemoteSecretDistribution builds Istio remote discovery secrets from ManagedServiceAccount tokens and distributes them via ManifestWorkReplicaSet.
func (r *Reconciler) ensureRemoteSecretDistribution(ctx context.Context, mesh *meshv1alpha1.MultiClusterMesh, clusters map[string]*clusterv1.ManagedCluster) error {
	manifestsByCluster := make(map[string]workv1.Manifest, len(clusters))
	secretsToPreserve := make(map[string]string, len(clusters))

	// Sorted names keep the manifest list in the ReplicaSet spec stable across reconciles.
	names := slices.Sorted(maps.Keys(clusters))
	for _, name := range names {
		secretsToPreserve[RemoteSecretName(name)] = name
	}
	for _, cluster := range clusters {
		if cluster == nil {
			continue
		}
		if len(cluster.Spec.ManagedClusterClientConfigs) == 0 {
			klog.V(4).Infof("no API endpoint found, skipping secret distribution for cluster %s", cluster.Name)
			continue
		}
		server := cluster.Spec.ManagedClusterClientConfigs[0].URL

		tokenSecret, err := r.getMSATokenSecret(ctx, EndpointDiscoveryName(mesh), cluster.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				klog.V(4).Infof("managedServiceAccount secret not found yet for cluster %s, skipping", cluster.Name)
				continue
			}
			return err
		}
		if tokenSecret == nil {
			continue
		}

		remoteSecret, err := buildIstioRemoteSecret(tokenSecret, cluster.Name, server, mesh.GetControlPlaneNamespace())
		if err != nil {
			return fmt.Errorf("failed to build Istio remote secret for cluster %s: %w", cluster.Name, err)
		}
		manifestsByCluster[cluster.Name] = workv1.Manifest{
			RawExtension: runtime.RawExtension{Object: remoteSecret},
		}
		delete(secretsToPreserve, remoteSecret.Name)
	}

	mwrset := &workv1alpha1.ManifestWorkReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: mesh.Name, Namespace: mesh.Namespace},
	}

	result, err := controllerutil.CreateOrPatch(ctx, r.Client, mwrset, func() error {
		// During re-import, the ManagedCluster may return before its endpoint or
		// token is ready. Preserve selected clusters' credentials until replaced.
		if len(secretsToPreserve) > 0 {
			for _, manifest := range mwrset.Spec.ManifestWorkTemplate.Workload.Manifests {
				secret := &corev1.Secret{}
				if err := unmarshalManifest(manifest, secret); err != nil {
					return fmt.Errorf("failed to unmarshal existing remote secret manifest: %w", err)
				}
				if name, ok := secretsToPreserve[secret.Name]; ok &&
					secret.APIVersion == "v1" && secret.Kind == "Secret" && secret.Namespace == mesh.GetControlPlaneNamespace() {
					manifestsByCluster[name] = manifest
				}
			}
		}
		manifests := make([]workv1.Manifest, 0, len(clusters))
		manifestConfigs := make([]workv1.ManifestConfigOption, 0, len(clusters))
		for _, name := range names {
			if manifest, ok := manifestsByCluster[name]; ok {
				manifests = append(manifests, manifest)

				// Use MWRS rollout status to distinguish rotated credentials from still-available old Secrets.
				// Secrets need no rollout after application, so we use a simple Progressing=False condition here.
				// This lets MWRS report PlacementRolledOut=True once the latest Secrets are applied on all selected clusters.
				// The constant rule needs no Watch re-evaluation, so Poll scraping suffices.
				// Set the API-defaulted type explicitly to avoid reconcile loops.
				manifestConfigs = append(manifestConfigs, workv1.ManifestConfigOption{
					ResourceIdentifier: workv1.ResourceIdentifier{
						Resource:  "secrets",
						Name:      RemoteSecretName(name),
						Namespace: mesh.GetControlPlaneNamespace(),
					},
					FeedbackScrapeType: workv1.FeedbackPollType,
					ConditionRules: []workv1.ConditionRule{{
						Condition:      workv1.WorkProgressing,
						Type:           workv1.CelConditionExpressionsType,
						CelExpressions: []string{"false"},
					}},
				})
			}
		}
		if mwrset.Labels == nil {
			mwrset.Labels = make(map[string]string)
		}
		mwrset.Labels[ManagedByLabel] = ManagedByValue
		mwrset.Labels[MeshNameLabel] = mesh.Name
		mwrset.Labels[MeshNamespaceLabel] = mesh.Namespace
		mwrset.Spec.PlacementRefs = []workv1alpha1.LocalPlacementReference{{
			Name: mesh.Spec.PlacementRef.Name,

			// Match the stored rollout strategy: the API server defaults type to All and leaves the all field unset.
			// Leaving the strategy unset makes every reconcile send an update that changes nothing.
			RolloutStrategy: clusterv1alpha1.RolloutStrategy{Type: clusterv1alpha1.All},
		}}
		mwrset.Spec.ManifestWorkTemplate = workv1.ManifestWorkSpec{
			Workload:        workv1.ManifestsTemplate{Manifests: manifests},
			ManifestConfigs: manifestConfigs,
		}
		return controllerutil.SetControllerReference(mesh, mwrset, r.Scheme)
	})

	if err != nil {
		return fmt.Errorf("failed to ensure ManifestWorkReplicaSet %s/%s: %w", mesh.Namespace, mesh.Name, err)
	}

	if result != controllerutil.OperationResultNone {
		klog.Infof("Ensured ManifestWorkReplicaSet %s/%s state: %s", mesh.Namespace, mesh.Name, result)
	}
	return nil
}

func (r *Reconciler) getMSATokenSecret(ctx context.Context, msaName, clusterName string) (*corev1.Secret, error) {
	msa := &msav1beta1.ManagedServiceAccount{}
	if err := r.Get(ctx, key.Of(msaName, clusterName), msa); err != nil {
		return nil, err
	}
	if msa.Status.TokenSecretRef == nil {
		return nil, nil
	}
	secret := &corev1.Secret{}
	return secret, r.Get(ctx, key.Of(msa.Status.TokenSecretRef.Name, clusterName), secret)
}

// buildIstioRemoteSecret builds a remote API server access secret.
// The secret includes required label and annotation for Istio remote endpoint discovery and data from a ManagedServiceAccount secret.
func buildIstioRemoteSecret(tokenSecret *corev1.Secret, clusterName, server, namespace string) (*corev1.Secret, error) {
	ca, ok := tokenSecret.Data[corev1.ServiceAccountRootCAKey]
	if !ok {
		return nil, fmt.Errorf("no %q data found", corev1.ServiceAccountRootCAKey)
	}
	token, ok := tokenSecret.Data[corev1.ServiceAccountTokenKey]
	if !ok {
		return nil, fmt.Errorf("no %q data found", corev1.ServiceAccountTokenKey)
	}

	kubeconfig := &api.Config{
		Clusters:       map[string]*api.Cluster{clusterName: {CertificateAuthorityData: ca, Server: server}},
		AuthInfos:      map[string]*api.AuthInfo{clusterName: {Token: string(token)}},
		Contexts:       map[string]*api.Context{clusterName: {Cluster: clusterName, AuthInfo: clusterName}},
		CurrentContext: clusterName,
	}
	if err := clientcmd.Validate(*kubeconfig); err != nil {
		return nil, fmt.Errorf("invalid kubeconfig: %w", err)
	}

	var buf bytes.Buffer
	if err := latest.Codec.Encode(kubeconfig, &buf); err != nil {
		return nil, fmt.Errorf("failed to encode kubeconfig: %w", err)
	}

	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        RemoteSecretName(clusterName),
			Namespace:   namespace,
			Annotations: map[string]string{"networking.istio.io/cluster": clusterName},
			Labels:      map[string]string{"istio/multiCluster": "true"},
		},
		Data: map[string][]byte{clusterName: buf.Bytes()},
	}, nil
}

func buildIstioReaderManifestWork(mesh *meshv1alpha1.MultiClusterMesh, cluster *clusterv1.ManagedCluster) *workv1.ManifestWork {
	rbacName := IstioReaderName(mesh)

	cr := baseClusterRole.DeepCopy()
	cr.Name = rbacName

	crb := baseClusterRoleBinding.DeepCopy()
	crb.Name = rbacName
	crb.RoleRef.Name = rbacName
	crb.Subjects = []rbacv1.Subject{{
		Kind:      "ServiceAccount",
		Name:      EndpointDiscoveryName(mesh),
		Namespace: MSANamespace,
	}}

	return buildMeshOwnedManifestWork(mesh, cluster.Name, IstioReaderManifestWorkName(mesh), cr, crb)
}

func (r *Reconciler) updateDiscoveryStatusCondition(ctx context.Context, mesh *meshv1alpha1.MultiClusterMesh, cluster *clusterv1.ManagedCluster, mwrset *workv1alpha1.ManifestWorkReplicaSet, secretNames map[string]bool) (ready bool, err error) {
	if len(cluster.Spec.ManagedClusterClientConfigs) == 0 {
		mesh.SetClusterCondition(cluster.Name, meshv1alpha1.ConditionDiscoveryDistributed, metav1.ConditionFalse,
			meshv1alpha1.ReasonNoAPIEndpoint, "Cluster has no API endpoint configured")
		return false, nil
	}

	// ensureRemoteSecretDistribution omits clusters whose token secret is not available yet, so an absent remote secret means the token is the blocker.
	if !secretNames[RemoteSecretName(cluster.Name)] {
		mesh.SetClusterCondition(cluster.Name, meshv1alpha1.ConditionDiscoveryDistributed, metav1.ConditionFalse,
			meshv1alpha1.ReasonTokenPending, "Waiting for the endpoint discovery token to be available")
		return false, nil
	}

	rbacWork := &workv1.ManifestWork{}
	if err := r.Get(ctx, key.Of(IstioReaderManifestWorkName(mesh), cluster.Name), rbacWork); client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("failed to get istio-reader ManifestWork for cluster %s: %w", cluster.Name, err)
	}

	if isManifestWorkReady(rbacWork) &&
		mwrset.DeletionTimestamp.IsZero() &&
		meta.IsStatusConditionTrue(mwrset.Status.Conditions, workv1alpha1.ManifestWorkReplicaSetConditionPlacementRolledOut) &&
		meta.IsStatusConditionTrue(mwrset.Status.Conditions, workv1alpha1.ManifestWorkReplicaSetConditionManifestworkApplied) {
		mesh.SetClusterCondition(cluster.Name, meshv1alpha1.ConditionDiscoveryDistributed, metav1.ConditionTrue,
			meshv1alpha1.ReasonDistributed, "Discovery resources distributed")
		return true, nil
	}

	mesh.SetClusterCondition(cluster.Name, meshv1alpha1.ConditionDiscoveryDistributed, metav1.ConditionFalse,
		meshv1alpha1.ReasonDistributionPending, "Discovery distribution is pending")
	return false, nil
}

func mwrsSecretNames(mwrset *workv1alpha1.ManifestWorkReplicaSet) map[string]bool {
	names := make(map[string]bool)
	for _, manifest := range mwrset.Spec.ManifestWorkTemplate.Workload.Manifests {
		secret := &corev1.Secret{}
		if err := unmarshalManifest(manifest, secret); err == nil && secret.APIVersion == "v1" && secret.Kind == "Secret" {
			names[secret.Name] = true
		}
	}
	return names
}

func unmarshalManifest(manifest workv1.Manifest, into any) error {
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}
