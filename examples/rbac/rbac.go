package rbac

import (
	"context"
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"open-cluster-management.io/addon-framework/pkg/agent"
	"open-cluster-management.io/addon-framework/pkg/utils"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

func AddonRBAC(kubeConfig *rest.Config) agent.PermissionConfigFunc {
	return func(ctx context.Context, cluster *clusterv1.ManagedCluster, addon *addonapiv1beta1.ManagedClusterAddOn) error {
		kubeclient, err := kubernetes.NewForConfig(kubeConfig)
		if err != nil {
			return err
		}

		return bindAgentRole(kubeclient, addon.Name)(ctx, cluster, addon)
	}
}

// bindAgentRole names the role after the addon. The example addons can run on the same cluster, and the
// role and its binding are owned by the addon, so a shared name lets one addon take over or delete the
// permissions of another.
func bindAgentRole(kubeClient kubernetes.Interface, addonName string) agent.PermissionConfigFunc {
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("open-cluster-management:%s:agent", addonName),
		},
		Rules: []rbacv1.PolicyRule{
			{Verbs: []string{"get", "list", "watch"}, Resources: []string{"configmaps"}, APIGroups: []string{""}},
			{Verbs: []string{"get", "list", "watch"}, Resources: []string{"managedclusteraddons"}, APIGroups: []string{"addon.open-cluster-management.io"}},
		},
	}

	return utils.NewRBACPermissionConfigBuilder(kubeClient).
		BindKubeClientRole(role).
		Build()
}
