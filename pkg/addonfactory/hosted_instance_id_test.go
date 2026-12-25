package addonfactory

import (
	"testing"

	"open-cluster-management.io/addon-framework/pkg/addonmanager/addontesting"
	"open-cluster-management.io/addon-framework/pkg/agent"
	"open-cluster-management.io/addon-framework/pkg/utils"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

func TestHostedInstanceIDValue(t *testing.T) {
	hostedAddon := addontesting.NewHostedModeAddon("helloworld", "cluster1", "cluster2")
	defaultAddon := addontesting.NewAddon("helloworld", "cluster1")
	instanceID := utils.HostedInstanceID("cluster1", "helloworld")

	enableHosted := (*AgentAddonFactory).WithAgentHostedModeEnabledOption
	enableClusterScoped := (*AgentAddonFactory).WithHostedClusterScopedResourcesEnabledOption

	cases := []struct {
		name    string
		options []func(*AgentAddonFactory) *AgentAddonFactory
		addon   *addonapiv1beta1.ManagedClusterAddOn
		want    string
	}{
		{
			name:    "injected when the option is enabled and the addon is hosted",
			options: []func(*AgentAddonFactory) *AgentAddonFactory{enableHosted, enableClusterScoped},
			addon:   hostedAddon,
			want:    instanceID,
		},
		{
			name:    "user value is kept when the option is disabled",
			options: []func(*AgentAddonFactory) *AgentAddonFactory{enableHosted},
			addon:   hostedAddon,
			want:    "user-value",
		},
		{
			name:    "user value is kept when hosted mode is disabled",
			options: []func(*AgentAddonFactory) *AgentAddonFactory{enableClusterScoped},
			addon:   hostedAddon,
			want:    "user-value",
		},
		{
			name:    "user value is kept when the addon is in default mode",
			options: []func(*AgentAddonFactory) *AgentAddonFactory{enableHosted, enableClusterScoped},
			addon:   defaultAddon,
			want:    "user-value",
		},
	}

	cluster := addontesting.NewManagedCluster("cluster1")
	cluster.Status.Version.Kubernetes = "1.30.0"

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			newFactory := func(dir, valueName string) *AgentAddonFactory {
				factory := NewAgentAddonFactory("helloworld", templateFS, dir).
					WithGetValuesFuncs(func(*clusterv1.ManagedCluster, *addonapiv1beta1.ManagedClusterAddOn) (Values, error) {
						return Values{valueName: "user-value"}, nil
					})
				for _, option := range c.options {
					factory = option(factory)
				}
				return factory
			}
			build := func(agentAddon agent.AgentAddon, err error) agent.AgentAddon {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				return agentAddon
			}

			template := build(newFactory("testmanifests/template", "HostedInstanceID").BuildTemplateAgentAddon()).(*TemplateAgentAddon)
			values, err := template.getValues(cluster, c.addon)
			if err != nil {
				t.Fatal(err)
			}
			if values["HostedInstanceID"] != c.want {
				t.Errorf("template: expected %q, got %v", c.want, values["HostedInstanceID"])
			}

			helm := build(newFactory("testmanifests/chart", "hostedInstanceID").BuildHelmAgentAddon()).(*HelmAgentAddon)
			renderValues, err := helm.getValues(cluster, c.addon)
			if err != nil {
				t.Fatal(err)
			}
			chartValues, err := renderValues.Table("Values")
			if err != nil {
				t.Fatal(err)
			}
			if chartValues["hostedInstanceID"] != c.want {
				t.Errorf("helm: expected %q, got %v", c.want, chartValues["hostedInstanceID"])
			}
		})
	}
}
