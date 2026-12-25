package rbac

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

func newAddon(name string) *addonapiv1beta1.ManagedClusterAddOn {
	return &addonapiv1beta1.ManagedClusterAddOn{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "cluster1"},
		Status: addonapiv1beta1.ManagedClusterAddOnStatus{
			Registrations: []addonapiv1beta1.RegistrationConfig{
				{
					Type: addonapiv1beta1.KubeClient,
					KubeClient: &addonapiv1beta1.KubeClientConfig{
						Subject: addonapiv1beta1.KubeClientSubject{
							BaseSubject: addonapiv1beta1.BaseSubject{Groups: []string{"group-" + name}},
						},
					},
				},
			},
		},
	}
}

func TestExampleAddonsDoNotShareRole(t *testing.T) {
	ctx := context.Background()
	kubeClient := fake.NewSimpleClientset()
	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	addonNames := []string{"helloworld", "helloworldhelm"}

	for _, name := range addonNames {
		if err := bindAgentRole(kubeClient, name)(ctx, cluster, newAddon(name)); err != nil {
			t.Fatalf("failed to bind role for addon %s: %v", name, err)
		}
	}

	for _, name := range addonNames {
		roleName := "open-cluster-management:" + name + ":agent"

		role, err := kubeClient.RbacV1().Roles(cluster.Name).Get(ctx, roleName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get role: %v", err)
		}
		if len(role.OwnerReferences) != 1 || role.OwnerReferences[0].Name != name {
			t.Errorf("expected role %s to be owned only by addon %s, got %v", roleName, name, role.OwnerReferences)
		}

		binding, err := kubeClient.RbacV1().RoleBindings(cluster.Name).Get(ctx, roleName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get role binding: %v", err)
		}
		if len(binding.OwnerReferences) != 1 || binding.OwnerReferences[0].Name != name {
			t.Errorf("expected role binding %s to be owned only by addon %s, got %v", roleName, name, binding.OwnerReferences)
		}
		if len(binding.Subjects) != 1 || binding.Subjects[0].Name != "group-"+name {
			t.Errorf("expected role binding %s to have only the subject of addon %s, got %v", roleName, name, binding.Subjects)
		}
	}
}
