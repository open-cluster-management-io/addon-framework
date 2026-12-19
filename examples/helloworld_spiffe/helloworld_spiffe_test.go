package helloworld_spiffe //nolint:revive

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"open-cluster-management.io/addon-framework/pkg/agent"
	addonapiv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

// TestManifestsOnSPIFFECluster renders the add-on as the add-on manager does for a cluster whose
// add-ons use the spiffe driver: the agent gets the <addon>-spiffe ConfigMap instead of a hub
// kubeconfig Secret,
// the SPIRE Workload API, the spiffe-role addon label and the add-on name label.
func TestManifestsOnSPIFFECluster(t *testing.T) {
	agentAddon, err := NewAgentAddon(fake.NewSimpleClientset())
	if err != nil {
		t.Fatal(err)
	}
	if prober := agentAddon.GetAgentAddonOptions().HealthProber; prober == nil ||
		prober.Type != agent.HealthProberTypeDeploymentAvailability {
		t.Errorf("health prober %+v, want deployment availability", prober)
	}
	if reg := agentAddon.GetAgentAddonOptions().Registration; reg == nil || reg.SPIFFESupported == nil {
		t.Error("the example doesn't declare SPIFFE support")
	}
	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster2"}}
	// The add-on framework sets the annotation from SPIFFESupported.
	addon := &addonapiv1beta1.ManagedClusterAddOn{
		ObjectMeta: metav1.ObjectMeta{Name: AddonName, Namespace: "cluster2",
			Annotations: map[string]string{addonapiv1alpha1.SPIFFESupportedAnnotationKey: "true"}},
		Status: addonapiv1beta1.ManagedClusterAddOnStatus{Registrations: []addonapiv1beta1.RegistrationConfig{{
			Type:       addonapiv1beta1.KubeClient,
			KubeClient: &addonapiv1beta1.KubeClientConfig{Driver: agent.SPIFFEDriver},
		}}},
	}

	objects, err := agent.WithSPIFFE(agentAddon).Manifests(context.Background(), cluster, addon)
	if err != nil {
		t.Fatal(err)
	}
	var ns *corev1.Namespace
	var deploy *appsv1.Deployment
	for _, o := range objects {
		switch o := o.(type) {
		case *corev1.Namespace:
			ns = o
		case *appsv1.Deployment:
			deploy = o
		}
	}
	if ns == nil || ns.Name != InstallNamespace {
		t.Fatalf("no install namespace %s: %+v", InstallNamespace, ns)
	}
	if deploy == nil {
		t.Fatal("no Deployment")
	}
	pod := deploy.Spec.Template
	if pod.Labels[agent.SPIFFERoleLabel] != "addon" || pod.Labels[addonapiv1alpha1.AddonLabelKey] != AddonName {
		t.Errorf("pod labels %v, want %s=addon and %s=%s", pod.Labels, agent.SPIFFERoleLabel, addonapiv1alpha1.AddonLabelKey, AddonName)
	}
	var hubConfig, workloadAPI bool
	for _, v := range pod.Spec.Volumes {
		if v.Secret != nil {
			t.Errorf("volume %s still mounts Secret %s", v.Name, v.Secret.SecretName)
		}
		hubConfig = hubConfig || (v.Name == "hub-config" && v.ConfigMap != nil && v.ConfigMap.Name == agent.SPIFFEConfigMapName(AddonName))
		workloadAPI = workloadAPI || (v.CSI != nil && v.CSI.Driver == "csi.spiffe.io")
	}
	if !hubConfig || !workloadAPI {
		t.Errorf("volumes %+v: want hub-config from ConfigMap %s and the SPIRE Workload API",
			pod.Spec.Volumes, agent.SPIFFEConfigMapName(AddonName))
	}
}

// The agent reads the add-ons of its cluster namespace but may change only its own.
func TestAgentRole(t *testing.T) {
	kube := fake.NewSimpleClientset()
	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}}
	addon := &addonapiv1beta1.ManagedClusterAddOn{ObjectMeta: metav1.ObjectMeta{Name: AddonName, Namespace: "cluster1"},
		Status: addonapiv1beta1.ManagedClusterAddOnStatus{Registrations: []addonapiv1beta1.RegistrationConfig{{
			Type: addonapiv1beta1.KubeClient, KubeClient: &addonapiv1beta1.KubeClientConfig{
				Subject: addonapiv1beta1.KubeClientSubject{BaseSubject: addonapiv1beta1.BaseSubject{
					User: "system:open-cluster-management:cluster:cluster1:addon:" + AddonName + ":agent:" + AgentName}}}}}}}
	if err := NewRegistrationOption(kube).PermissionConfig(context.TODO(), cluster, addon); err != nil {
		t.Fatal(err)
	}
	role, err := kube.RbacV1().Roles("cluster1").Get(context.TODO(), "open-cluster-management:helloworld-spiffe:agent", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range role.Rules {
		for _, v := range r.Verbs {
			if (v == "update" || v == "patch") && (len(r.ResourceNames) != 1 || r.ResourceNames[0] != AddonName) {
				t.Errorf("rule %+v lets the agent change add-ons other than its own", r)
			}
		}
	}
}
