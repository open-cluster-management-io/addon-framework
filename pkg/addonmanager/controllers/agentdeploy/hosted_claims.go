package agentdeploy

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"
	workbuilder "open-cluster-management.io/sdk-go/pkg/apis/work/v1/builder"

	"open-cluster-management.io/addon-framework/pkg/addonmanager/constants"
)

// A claim is a cluster-scoped manifest of a hosted addon that is deployed on the hosting cluster. Claims are sent
// in their own ManifestWorks, separate from the namespaced (runtime) manifests, and each one names the addon
// instance that is expected to own the object.

// builtinClaimResources maps the cluster-scoped kinds whose resource name is known to the framework. The hub cannot
// discover the resources of a hosting cluster, and guessing the plural of any other kind could miss the real object.
var builtinClaimResources = map[schema.GroupVersionKind]string{
	corev1.SchemeGroupVersion.WithKind("Namespace"):          "namespaces",
	rbacv1.SchemeGroupVersion.WithKind("ClusterRole"):        "clusterroles",
	rbacv1.SchemeGroupVersion.WithKind("ClusterRoleBinding"): "clusterrolebindings",
}

type hostingClaim struct {
	object     runtime.Object
	identifier workapiv1.ResourceIdentifier
}

// filterHostingClaimObjects returns the objects that are deployed on the hosting cluster and have no namespace. A
// built-in cluster-scoped kind that sets a namespace is returned too, newHostingClaims rejects it. It is not rejected
// here, because the pre-delete hook calls this function and an error would block the deletion of the addon.
// It must be called only for an addon in Hosted mode.
func filterHostingClaimObjects(objects []runtime.Object) ([]runtime.Object, error) {
	processor := &hostingManifest{}
	var claimObjects []runtime.Object
	for _, object := range objects {
		deployable, err := processor.deployable(true, constants.InstallModeHosted, object)
		if err != nil {
			return nil, err
		}
		if !deployable {
			continue
		}
		accessor, err := meta.Accessor(object)
		if err != nil {
			return nil, err
		}
		_, builtin := builtinClaimResources[object.GetObjectKind().GroupVersionKind()]
		if accessor.GetNamespace() == "" || builtin {
			claimObjects = append(claimObjects, object)
		}
	}
	return claimObjects, nil
}

// rejectHostingClaimObjects returns an error when the objects of the runtime ManifestWorks contain a claim. The claims
// are looked up in an earlier render, and the config of the addon may have changed since then. A claim must not get into
// a runtime ManifestWork, where nothing checks its owner. The retry sends it in a claim ManifestWork.
func rejectHostingClaimObjects(objects []runtime.Object) error {
	claimObjects, err := filterHostingClaimObjects(objects)
	if err != nil {
		return err
	}
	if len(claimObjects) > 0 {
		return fmt.Errorf("the rendered manifests changed during the sync and now contain %d cluster-scoped hosting "+
			"manifests", len(claimObjects))
	}
	return nil
}

// newHostingClaims resolves the resource of each claim object and stamps the owner annotation on a copy of it.
// The result is sorted, because the order of rendered manifests is not stable and must not change the ManifestWork.
func newHostingClaims(claimObjects []runtime.Object, owner string,
	declaredConfigs []workapiv1.ManifestConfigOption) ([]hostingClaim, error) {
	claims := make([]hostingClaim, 0, len(claimObjects))
	seen := map[workapiv1.ResourceIdentifier]bool{}
	for _, object := range claimObjects {
		object = object.DeepCopyObject()
		accessor, err := meta.Accessor(object)
		if err != nil {
			return nil, err
		}

		gvk := object.GetObjectKind().GroupVersionKind()
		if namespace := accessor.GetNamespace(); namespace != "" {
			return nil, fmt.Errorf("hosting manifest %s %q is cluster-scoped but sets metadata.namespace to %q, "+
				"remove metadata.namespace", gvk, accessor.GetName(), namespace)
		}
		identifier, err := claimResourceIdentifier(gvk, accessor.GetName(), declaredConfigs)
		if err != nil {
			return nil, err
		}
		if seen[identifier] {
			return nil, fmt.Errorf("cluster-scoped hosting manifest %s %q is rendered more than once",
				identifier.Resource, identifier.Name)
		}
		seen[identifier] = true

		annotations := accessor.GetAnnotations()
		if existing := annotations[addonapiv1beta1.HostingAddonAnnotationKey]; existing != "" && existing != owner {
			return nil, fmt.Errorf("cluster-scoped hosting manifest %s %q sets annotation %s to %q, expected %q",
				identifier.Resource, identifier.Name, addonapiv1beta1.HostingAddonAnnotationKey, existing, owner)
		}
		// never nil: a hosting manifest may be selected by its label only
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[addonapiv1beta1.HostingAddonAnnotationKey] = owner
		accessor.SetAnnotations(annotations)

		claims = append(claims, hostingClaim{object: object, identifier: identifier})
	}

	sort.Slice(claims, func(i, j int) bool {
		a, b := claims[i].identifier, claims[j].identifier
		if a.Group != b.Group {
			return a.Group < b.Group
		}
		if a.Resource != b.Resource {
			return a.Resource < b.Resource
		}
		return a.Name < b.Name
	})
	return claims, nil
}

// claimResourceIdentifier returns the identifier of a claim. A kind without a built-in resource name must be declared
// by exactly one ManifestConfigOption with the exact group and name, an empty namespace and an explicit resource.
func claimResourceIdentifier(gvk schema.GroupVersionKind, name string,
	declaredConfigs []workapiv1.ManifestConfigOption) (workapiv1.ResourceIdentifier, error) {
	if name == "" {
		return workapiv1.ResourceIdentifier{}, fmt.Errorf("cluster-scoped hosting manifest %s has no name", gvk)
	}
	if resource, ok := builtinClaimResources[gvk]; ok {
		return workapiv1.ResourceIdentifier{Group: gvk.Group, Resource: resource, Name: name}, nil
	}

	var matched []workapiv1.ResourceIdentifier
	for _, config := range declaredConfigs {
		identifier := config.ResourceIdentifier
		if identifier.Group == gvk.Group && identifier.Name == name && identifier.Namespace == "" {
			matched = append(matched, identifier)
		}
	}
	if len(matched) != 1 {
		return workapiv1.ResourceIdentifier{}, fmt.Errorf(
			"hosting manifest %s %q has no namespace and needs exactly one ManifestConfigs entry with its group, "+
				"resource and name, found %d; set metadata.namespace if the resource is namespaced", gvk, name, len(matched))
	}
	if matched[0].Resource == "" || matched[0].Resource == "*" {
		return workapiv1.ResourceIdentifier{}, fmt.Errorf(
			"the ManifestConfigs entry of hosting manifest %s %q must set the exact resource, got %q",
			gvk, name, matched[0].Resource)
	}
	return matched[0], nil
}

// claimManifestConfigs returns one config per claim. Only the feedback settings are taken from manifestOptions, the
// update strategy is always set by the framework.
func claimManifestConfigs(claims []hostingClaim, owner string,
	manifestOptions []workapiv1.ManifestConfigOption) []workapiv1.ManifestConfigOption {
	configs := make([]workapiv1.ManifestConfigOption, 0, len(claims))
	for _, claim := range claims {
		config := workapiv1.ManifestConfigOption{
			ResourceIdentifier: claim.identifier,
			// A work agent without expectedOwner support ignores that field, so nothing may be written before the
			// agent reports the support.
			// TODO: switch to ServerSideApply once the ManifestWork reports HostingResourceClaimSupported.
			UpdateStrategy: &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeReadOnly},
			ExpectedOwner: &workapiv1.ExpectedOwner{
				AnnotationKey:  addonapiv1beta1.HostingAddonAnnotationKey,
				Value:          owner,
				AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyNone,
			},
		}
		if index := containsResourceIdentifier(manifestOptions, claim.identifier); index != -1 {
			config.FeedbackRules = manifestOptions[index].FeedbackRules
			config.FeedbackScrapeType = manifestOptions[index].FeedbackScrapeType
		}
		configs = append(configs, config)
	}
	return configs
}

// getHostingClaimObjects renders the addon and returns its claims, or nothing when the addon is not configured yet. It
// must be called only for an addon in Hosted mode that sets HostedClusterScopedResourcesEnabled.
func (c *addonDeployController) getHostingClaimObjects(ctx context.Context,
	cluster *clusterv1.ManagedCluster, addon *addonapiv1beta1.ManagedClusterAddOn) ([]runtime.Object, error) {
	agentAddon := c.agentAddons[addon.Name]
	if agentAddon == nil {
		return nil, fmt.Errorf("failed to get agentAddon")
	}
	if !isAddonConfigured(agentAddon, addon) {
		return nil, nil
	}

	objects, err := agentAddon.Manifests(ctx, cluster, addon)
	if err != nil {
		return nil, fmt.Errorf("failed to get manifest from agent interface: %w", err)
	}
	return filterHostingClaimObjects(objects)
}

// buildHostingClaimWorks builds the ManifestWorks of the claims. existingWorks must contain claim ManifestWorks only.
func (c *addonDeployController) buildHostingClaimWorks(
	ctx context.Context,
	workNamespace string,
	cluster *clusterv1.ManagedCluster, existingWorks []*workapiv1.ManifestWork,
	addon *addonapiv1beta1.ManagedClusterAddOn) (appliedWorks, deleteWorks []*workapiv1.ManifestWork, err error) {
	defer func() {
		if err != nil {
			meta.SetStatusCondition(&addon.Status.Conditions, metav1.Condition{
				Type:    addonapiv1beta1.ManagedClusterAddOnHostingManifestApplied,
				Status:  metav1.ConditionFalse,
				Reason:  addonapiv1beta1.AddonManifestAppliedReasonWorkApplyFailed,
				Message: fmt.Sprintf("failed to build manifestwork for cluster-scoped resources: %v", err),
			})
		}
	}()

	agentAddon := c.agentAddons[addon.Name]
	if agentAddon == nil {
		return nil, nil, fmt.Errorf("failed to get agentAddon")
	}
	if !isAddonConfigured(agentAddon, addon) {
		// the manifests are unknown, keep the existing works
		return nil, nil, nil
	}

	claimObjects, err := c.getHostingClaimObjects(ctx, cluster, addon)
	if err != nil {
		return nil, nil, err
	}
	if len(claimObjects) == 0 {
		return nil, existingWorks, nil
	}

	owner := fmt.Sprintf("%s/%s", addon.Namespace, addon.Name)
	// Use the declared configs here, getManifestConfigOption merges duplicates and would hide an ambiguous declaration.
	claims, err := newHostingClaims(claimObjects, owner, agentAddon.GetAgentAddonOptions().ManifestConfigs)
	if err != nil {
		return nil, nil, err
	}
	manifestOptions, err := getManifestConfigOption(ctx, agentAddon, cluster, addon)
	if err != nil {
		return nil, nil, fmt.Errorf("get manifest config option error: %w", err)
	}
	annotations, err := configsToAnnotations(addon.Status.ConfigReferences)
	if err != nil {
		return nil, nil, err
	}

	objects := make([]runtime.Object, 0, len(claims))
	orphaningRules := make([]workapiv1.OrphaningRule, 0, len(claims))
	for _, claim := range claims {
		objects = append(objects, claim.object)
		orphaningRules = append(orphaningRules, workapiv1.OrphaningRule{
			Group:    claim.identifier.Group,
			Resource: claim.identifier.Resource,
			Name:     claim.identifier.Name,
		})
	}
	existingWorksCopy := make([]workapiv1.ManifestWork, 0, len(existingWorks))
	for _, work := range existingWorks {
		existingWorksCopy = append(existingWorksCopy, *work)
	}

	return c.workBuilder.Build(objects,
		newHostingClaimWorkObjectMeta(addon.Namespace, addon.Name, workNamespace),
		workbuilder.ExistingManifestWorksOption(existingWorksCopy),
		workbuilder.ManifestConfigOption(claimManifestConfigs(claims, owner, manifestOptions)),
		workbuilder.ManifestAnnotations(annotations),
		workbuilder.DeletionOption(&workapiv1.DeleteOption{
			PropagationPolicy: workapiv1.DeletePropagationPolicyTypeSelectivelyOrphan,
			SelectivelyOrphan: &workapiv1.SelectivelyOrphan{OrphaningRules: orphaningRules},
		}))
}

func newHostingClaimWorkObjectMeta(addonNamespace, addonName, workNamespace string) workbuilder.GenerateManifestWorkObjectMeta {
	generate := newAddonWorkObjectMeta(
		constants.DeployHostingClaimWorkNamePrefix(addonNamespace, addonName), addonName, addonNamespace, workNamespace, nil)
	return func(index int) metav1.ObjectMeta {
		objectMeta := generate(index)
		// Always set the addon namespace label. Without it, a claim work in the namespace of the managed cluster (the
		// cluster hosts its own addon) is handled as a work of the default mode.
		objectMeta.Labels[addonapiv1beta1.AddonNamespaceLabelKey] = addonNamespace
		return objectMeta
	}
}

// setHostingClaimsPending reports that the runtime manifests are held back, and why.
func setHostingClaimsPending(addon *addonapiv1beta1.ManagedClusterAddOn, hostingClusterName string,
	claimWorks []*workapiv1.ManifestWork) {
	message := fmt.Sprintf("runtime manifests are held back: the work agent of hosting cluster %s supports the "+
		"ownership checks, but applying cluster-scoped resources is not implemented yet", hostingClusterName)
	for _, work := range claimWorks {
		if !hostingClaimSupported(work) {
			message = fmt.Sprintf("runtime manifests are held back: manifestWork %s/%s does not report condition %s; "+
				"the work agent of the hosting cluster needs the ManifestWorkExpectedOwner feature gate",
				work.Namespace, work.Name, workapiv1.WorkHostingResourceClaimSupported)
			break
		}
	}
	meta.SetStatusCondition(&addon.Status.Conditions, metav1.Condition{
		Type:    addonapiv1beta1.ManagedClusterAddOnHostingManifestApplied,
		Status:  metav1.ConditionFalse,
		Reason:  addonapiv1beta1.AddonHostingManifestAppliedReasonClaimsPending,
		Message: message,
	})
}

func hostingClaimSupported(work *workapiv1.ManifestWork) bool {
	condition := meta.FindStatusCondition(work.Status.Conditions, workapiv1.WorkHostingResourceClaimSupported)
	return condition != nil &&
		condition.Status == metav1.ConditionTrue &&
		condition.Reason == workapiv1.WorkHostingResourceClaimSupportedReason &&
		condition.ObservedGeneration == work.Generation
}
