package kube

import (
	"context"
	"fmt"

	"github.com/onsi/ginkgo"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/rand"
	"open-cluster-management.io/addon-framework/pkg/addonmanager/constants"
	"open-cluster-management.io/addon-framework/pkg/utils"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"
)

var _ = ginkgo.Describe("Agent deploy with cluster-scoped hosting resources", func() {
	var hostingClusterName string
	var managedClusterNames []string
	addonName := "test-hosted-claims"

	ginkgo.BeforeEach(func() {
		suffix := rand.String(5)
		hostingClusterName = fmt.Sprintf("hostingcluster-%s", suffix)
		managedClusterNames = []string{fmt.Sprintf("managedcluster1-%s", suffix), fmt.Sprintf("managedcluster2-%s", suffix)}

		for _, name := range append([]string{hostingClusterName}, managedClusterNames...) {
			_, err := hubClusterClient.ClusterV1().ManagedClusters().Create(context.Background(), &clusterv1.ManagedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec:       clusterv1.ManagedClusterSpec{HubAcceptsClient: true},
			}, metav1.CreateOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			_, err = hubKubeClient.CoreV1().Namespaces().Create(context.Background(),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
		}
		_, err := hubAddonClient.AddonV1beta1().ClusterManagementAddOns().Create(context.Background(),
			newClusterManagementAddon(addonName), metav1.CreateOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
	})

	ginkgo.AfterEach(func() {
		for _, name := range append([]string{hostingClusterName}, managedClusterNames...) {
			err := hubKubeClient.CoreV1().Namespaces().Delete(context.Background(), name, metav1.DeleteOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			err = hubClusterClient.ClusterV1().ManagedClusters().Delete(context.Background(), name, metav1.DeleteOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
		}
		err := hubAddonClient.AddonV1beta1().ClusterManagementAddOns().Delete(context.Background(), addonName, metav1.DeleteOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
	})

	ginkgo.It("Should send read-only claims and hold back the runtime manifests of two addons on one hosting cluster", func() {
		hostingAnnotations := map[string]string{
			addonapiv1beta1.HostedManifestLocationAnnotationKey: addonapiv1beta1.HostedManifestLocationHostingValue,
		}
		claimWorkName := func(clusterName string) string {
			return fmt.Sprintf("%s-0", constants.DeployHostingClaimWorkNamePrefix(clusterName, addonName))
		}

		for _, clusterName := range managedClusterNames {
			testHostedClaimsAddonImpl.manifests[clusterName] = []runtime.Object{
				&rbacv1.ClusterRoleBinding{
					TypeMeta: metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRoleBinding"},
					ObjectMeta: metav1.ObjectMeta{
						Name:        "agent-" + utils.HostedInstanceID(clusterName, addonName),
						Annotations: hostingAnnotations,
					},
					RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
				},
				&corev1.ConfigMap{
					TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
					ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: "default", Annotations: hostingAnnotations},
				},
			}
		}
		for _, clusterName := range managedClusterNames {
			_, err := hubAddonClient.AddonV1beta1().ManagedClusterAddOns(clusterName).Create(context.Background(),
				&addonapiv1beta1.ManagedClusterAddOn{ObjectMeta: metav1.ObjectMeta{
					Name:        addonName,
					Namespace:   clusterName,
					Annotations: map[string]string{addonapiv1beta1.HostingClusterNameAnnotationKey: hostingClusterName},
				}}, metav1.CreateOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			addon, err := hubAddonClient.AddonV1beta1().ManagedClusterAddOns(clusterName).Get(
				context.Background(), addonName, metav1.GetOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			meta.SetStatusCondition(&addon.Status.Conditions, metav1.Condition{
				Type: addonapiv1beta1.ManagedClusterAddOnRegistrationApplied, Status: metav1.ConditionTrue, Reason: "Test",
			})
			_, err = hubAddonClient.AddonV1beta1().ManagedClusterAddOns(clusterName).UpdateStatus(
				context.Background(), addon, metav1.UpdateOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
		}

		assertPending := func(clusterName, message string) {
			gomega.Eventually(func() (string, error) {
				addon, err := hubAddonClient.AddonV1beta1().ManagedClusterAddOns(clusterName).Get(
					context.Background(), addonName, metav1.GetOptions{})
				if err != nil {
					return "", err
				}
				condition := meta.FindStatusCondition(addon.Status.Conditions, addonapiv1beta1.ManagedClusterAddOnHostingManifestApplied)
				if condition == nil {
					return "", fmt.Errorf("condition is not found")
				}
				return fmt.Sprintf("%s %s %s", condition.Status, condition.Reason, condition.Message), nil
			}, eventuallyTimeout, eventuallyInterval).Should(gomega.And(
				gomega.HavePrefix("False HostingResourceClaimsPending "), gomega.ContainSubstring(message)))
		}

		ginkgo.By("one read-only claim work for each addon")
		for _, clusterName := range managedClusterNames {
			assertPending(clusterName, "does not report condition HostingResourceClaimSupported")

			work, err := hubWorkClient.WorkV1().ManifestWorks(hostingClusterName).Get(
				context.Background(), claimWorkName(clusterName), metav1.GetOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			gomega.Expect(work.Spec.ManifestConfigs).To(gomega.HaveLen(1))
			config := work.Spec.ManifestConfigs[0]
			gomega.Expect(config.ResourceIdentifier).To(gomega.Equal(workapiv1.ResourceIdentifier{
				Group:    rbacv1.GroupName,
				Resource: "clusterrolebindings",
				Name:     "agent-" + utils.HostedInstanceID(clusterName, addonName),
			}))
			gomega.Expect(config.UpdateStrategy.Type).To(gomega.Equal(workapiv1.UpdateStrategyTypeReadOnly))
			// the hub API server keeps the expected owner
			gomega.Expect(config.ExpectedOwner).ToNot(gomega.BeNil())
			gomega.Expect(config.ExpectedOwner.Value).To(gomega.Equal(clusterName + "/" + addonName))
		}

		ginkgo.By("the runtime manifests are still held back after the agent reports the support")
		for _, clusterName := range managedClusterNames {
			work, err := hubWorkClient.WorkV1().ManifestWorks(hostingClusterName).Get(
				context.Background(), claimWorkName(clusterName), metav1.GetOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			for conditionType, reason := range map[string]string{
				workapiv1.WorkApplied:                       "Applied",
				workapiv1.WorkHostingResourceClaimSupported: workapiv1.WorkHostingResourceClaimSupportedReason,
			} {
				meta.SetStatusCondition(&work.Status.Conditions, metav1.Condition{
					Type: conditionType, Status: metav1.ConditionTrue, Reason: reason, ObservedGeneration: work.Generation,
				})
			}
			_, err = hubWorkClient.WorkV1().ManifestWorks(hostingClusterName).UpdateStatus(
				context.Background(), work, metav1.UpdateOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			assertPending(clusterName, "is not implemented yet")
		}
		works, err := hubWorkClient.WorkV1().ManifestWorks(hostingClusterName).List(context.Background(), metav1.ListOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Expect(works.Items).To(gomega.HaveLen(len(managedClusterNames)))
		for _, work := range works.Items {
			// the reconciles above did not change the spec
			gomega.Expect(work.Generation).To(gomega.Equal(int64(1)))
		}

		ginkgo.By("deleting one addon keeps the claim work of the other addon")
		err = hubAddonClient.AddonV1beta1().ManagedClusterAddOns(managedClusterNames[0]).Delete(
			context.Background(), addonName, metav1.DeleteOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Eventually(func() bool {
			_, err := hubAddonClient.AddonV1beta1().ManagedClusterAddOns(managedClusterNames[0]).Get(
				context.Background(), addonName, metav1.GetOptions{})
			return errors.IsNotFound(err)
		}, eventuallyTimeout, eventuallyInterval).Should(gomega.BeTrue())
		_, err = hubWorkClient.WorkV1().ManifestWorks(hostingClusterName).Get(
			context.Background(), claimWorkName(managedClusterNames[0]), metav1.GetOptions{})
		gomega.Expect(errors.IsNotFound(err)).To(gomega.BeTrue())
		_, err = hubWorkClient.WorkV1().ManifestWorks(hostingClusterName).Get(
			context.Background(), claimWorkName(managedClusterNames[1]), metav1.GetOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
	})
})
