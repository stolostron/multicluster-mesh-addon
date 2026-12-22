//go:build e2e_multicluster

package e2e

import (
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"

	meshv1alpha1 "github.com/stolostron/multicluster-mesh-addon/pkg/apis/mesh/v1alpha1"
	meshcontroller "github.com/stolostron/multicluster-mesh-addon/pkg/hub/mesh"
	"github.com/stolostron/multicluster-mesh-addon/pkg/key"
	"github.com/stolostron/multicluster-mesh-addon/test/util"
)

// When users handle trust separately (for example with cert-manager or ZTWIM), the policy must not wait for certificates from the add-on.
// This tests policy installation only, not the external integrations or cross-cluster traffic.
var _ = Describe("Istio policy without add-on trust distribution", Serial, func() {
	var meshNS, cpNamespace string

	BeforeEach(func(ctx SpecContext) {
		meshNS = util.UniqueName("no-trust")
		util.CreateNamespace(ctx, hubClient, meshNS)

		Step("Creating a mesh without add-on trust distribution")
		hubClient.ApplyFile(ctx, filepath.Join(samplesDir, "mesh-placement.yaml"), nil, meshNS)
		mesh := util.CreateMultiClusterMesh(ctx, hubClient, "sample-mesh", meshNS, "mesh-placement")
		Eventually(func(g Gomega) {
			g.Expect(hubClient.Get(ctx, key.For(mesh), mesh)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(mesh.Status.Conditions, meshv1alpha1.ConditionReady)).To(BeTrue())
			g.Expect(mesh.Status.ControlPlaneNamespace).NotTo(BeEmpty())
		}).Should(Succeed())
		cpNamespace = mesh.Status.ControlPlaneNamespace
	})

	AfterEach(func(ctx SpecContext) {
		collectArtifacts(ctx, "no-trust-"+meshNS, []string{meshNS}, []string{cpNamespace})
		hubClient.Cleanup(ctx)
		waitForPrunedResource(ctx, istioGVK, spokeClients)
		util.DeleteResource(ctx, hubClient, &corev1.Namespace{}, meshNS, "")
	})

	It("does not wait for cacerts when the add-on does not distribute trust", func(ctx SpecContext) {
		hubClient.ApplyFile(ctx, filepath.Join(samplesDir, "policy-istio-control-plane.yaml"), nil, meshNS)
		waitForPolicyCompliance(ctx, "policy-istio-sample-mesh", meshNS, "Compliant", spokeClients)

		Step("Verifying cacerts remains absent after policy compliance")
		for cluster, spokeClient := range spokeClients {
			Expect(apierrors.IsNotFound(spokeClient.Get(ctx,
				key.Of(meshcontroller.CacertsSecretName, cpNamespace), &corev1.Secret{}))).To(BeTrue(),
				"cacerts should be absent on %s without addon-managed trust", cluster)
		}
	})
})
