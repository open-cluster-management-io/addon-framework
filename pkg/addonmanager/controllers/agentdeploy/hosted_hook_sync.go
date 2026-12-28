package agentdeploy

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/addon-framework/pkg/addonmanager/constants"
	"open-cluster-management.io/addon-framework/pkg/agent"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
)

type hostedHookSyncer struct {
	buildWorks buildDeployHookFunc

	applyWork func(ctx context.Context, appliedType string,
		work *workapiv1.ManifestWork, addon *addonapiv1beta1.ManagedClusterAddOn) (*workapiv1.ManifestWork, error)

	deleteWork func(ctx context.Context, workNamespace, workName string) error

	getWorkByAddon       func(addonName, addonNamespace string) ([]*workapiv1.ManifestWork, error)
	getDeployWorkByAddon func(addonName, addonNamespace string) ([]*workapiv1.ManifestWork, error)

	// getClaimObjects returns the cluster-scoped resources of the addon on the hosting cluster.
	getClaimObjects func(ctx context.Context, cluster *clusterv1.ManagedCluster,
		addon *addonapiv1beta1.ManagedClusterAddOn) ([]runtime.Object, error)

	getCluster func(clusterName string) (*clusterv1.ManagedCluster, error)

	agentAddon agent.AgentAddon
}

func (s *hostedHookSyncer) sync(ctx context.Context,
	syncCtx factory.SyncContext,
	cluster *clusterv1.ManagedCluster,
	addon *addonapiv1beta1.ManagedClusterAddOn) (*addonapiv1beta1.ManagedClusterAddOn, error) {

	// Hosted mode is not enabled, will not deploy any resource on the hosting cluster
	if !s.agentAddon.GetAgentAddonOptions().HostedModeEnabled {
		return addon, nil
	}

	if s.agentAddon.GetAgentAddonOptions().HostedModeInfoFunc == nil {
		return addon, nil
	}
	installMode, hostingClusterName := s.agentAddon.GetAgentAddonOptions().HostedModeInfoFunc(addon, cluster)
	if installMode != constants.InstallModeHosted {
		if err := s.cleanupHookWork(ctx, addon); err != nil {
			return addon, err
		}
		addonRemoveFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer)
		return addon, nil
	}

	// Get Hosting Cluster, check whether the hosting cluster is a managed cluster of the hub
	// TODO: check whether the hosting cluster of the addon is the same hosting cluster of the klusterlet
	hostingCluster, err := s.getCluster(hostingClusterName)
	if errors.IsNotFound(err) {
		if err = s.cleanupHookWork(ctx, addon); err != nil {
			return addon, err
		}

		addonRemoveFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer)
		return addon, nil
	}
	if err != nil {
		return addon, err
	}

	if !hostingCluster.DeletionTimestamp.IsZero() {
		if err = s.cleanupHookWork(ctx, addon); err != nil {
			return addon, err
		}
		addonRemoveFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer)
		return addon, nil
	}

	// A newly rejected deployment, or one held back by its cluster-scoped resources, must not gain a
	// pre-delete hook finalizer. Existing deployments retain their hook behavior so explicit deletion
	// can still complete normally.
	heldBack := false
	if s.agentAddon.GetAgentAddonOptions().HostedClusterScopedResourcesEnabled {
		claimObjects, err := s.getClaimObjects(ctx, cluster, addon)
		if err != nil {
			return addon, err
		}
		heldBack = len(claimObjects) > 0
	}
	validity := meta.FindStatusCondition(addon.Status.Conditions,
		addonapiv1beta1.ManagedClusterAddOnHostingClusterValidity)
	if validity != nil && validity.Reason == addonapiv1beta1.HostingClusterValidityReasonMismatch {
		heldBack = true
	}
	if heldBack {
		deployWorks, err := s.getDeployWorkByAddon(addon.Name, addon.Namespace)
		if err != nil {
			return addon, err
		}
		if len(deployWorksInHostingCluster(deployWorks, hostingClusterName, addon)) == 0 {
			if err := s.cleanupHookWork(ctx, addon); err != nil {
				return addon, err
			}
			addonRemoveFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer)
			return addon, nil
		}
	}
	hookWork, err := s.buildWorks(ctx, hostingClusterName, cluster, addon)
	if err != nil {
		return addon, err
	}

	if hookWork == nil {
		addonRemoveFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer)
		return addon, nil
	}

	if addon.DeletionTimestamp.IsZero() {
		addonAddFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer)
		return addon, nil
	}

	if !addonHasFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer) {
		return addon, nil
	}

	// apply the pre-delete hook manifestWork when the addon is deleting and HookManifestCompleted condition is not true.
	// there are 2 cases:
	// 1. the HookManifestCompleted condition is false.
	// 2. there is no this condition.
	if !meta.IsStatusConditionTrue(addon.Status.Conditions, addonapiv1beta1.ManagedClusterAddOnHookManifestCompleted) {
		hookWork, err = s.applyHookWork(ctx, hookWork, addon)
		if err != nil {
			return addon, err
		}
	} else {
		// cleanup is safe here since there is no case which HookManifestCompleted condition is changed from true to false.
		if err = s.cleanupHookWork(ctx, addon); err != nil {
			return addon, err
		}
		if addonRemoveFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer) {
			return addon, err
		}
		return addon, nil
	}

	// TODO: will surface more message here
	switch {
	case hookWorkIsCompleted(hookWork):
		meta.SetStatusCondition(&addon.Status.Conditions, metav1.Condition{
			Type:    addonapiv1beta1.ManagedClusterAddOnHookManifestCompleted,
			Status:  metav1.ConditionTrue,
			Reason:  "HookManifestIsCompleted",
			Message: fmt.Sprintf("hook manifestWork %v is completed.", hookWork.Name),
		})
	case hookWorkIsFailed(hookWork) && hookWork.DeletionTimestamp.IsZero():
		// The hook resource has reached a terminal failed state (e.g. the pod was
		// evicted due to node pressure, its node became unreachable, or the job
		// exhausted its backoffLimit). The work-agent will not recreate it on its
		// own because the resource still exists with an unchanged spec. Delete the
		// hook manifestWork so it is rebuilt and re-applied on a subsequent
		// reconcile, recreating a fresh hook pod/job and retrying indefinitely
		// until it succeeds.
		if err = s.deleteWork(ctx, hookWork.Namespace, hookWork.Name); err != nil {
			return addon, err
		}
		meta.SetStatusCondition(&addon.Status.Conditions, metav1.Condition{
			Type:    addonapiv1beta1.ManagedClusterAddOnHookManifestCompleted,
			Status:  metav1.ConditionFalse,
			Reason:  "HookManifestFailedRetrying",
			Message: fmt.Sprintf("hook manifestWork %v failed and is being recreated to retry.", hookWork.Name),
		})
	default:
		meta.SetStatusCondition(&addon.Status.Conditions, metav1.Condition{
			Type:    addonapiv1beta1.ManagedClusterAddOnHookManifestCompleted,
			Status:  metav1.ConditionFalse,
			Reason:  "HookManifestIsNotCompleted",
			Message: fmt.Sprintf("hook manifestWork %v is not completed.", hookWork.Name),
		})
	}

	return addon, nil
}

// applyHookWork applies the hook manifestWork. The runtime manifests may still be held back by the cluster-scoped
// resources, so an applied or not yet reported hook must not replace the ClaimsPending condition of the hostedSyncer.
func (s *hostedHookSyncer) applyHookWork(ctx context.Context, hookWork *workapiv1.ManifestWork,
	addon *addonapiv1beta1.ManagedClusterAddOn) (*workapiv1.ManifestWork, error) {
	appliedType := addonapiv1beta1.ManagedClusterAddOnHostingManifestApplied
	condition := meta.FindStatusCondition(addon.Status.Conditions, appliedType)
	if !s.agentAddon.GetAgentAddonOptions().HostedClusterScopedResourcesEnabled || condition == nil ||
		condition.Reason != addonapiv1beta1.AddonHostingManifestAppliedReasonClaimsPending {
		return s.applyWork(ctx, appliedType, hookWork, addon)
	}

	// copy it, applyWork changes the condition in place
	claimsPending := *condition
	hookWork, err := s.applyWork(ctx, appliedType, hookWork, addon)
	// the condition is False only when the hook failed, keep that failure visible
	if err == nil && !meta.IsStatusConditionFalse(addon.Status.Conditions, appliedType) {
		meta.SetStatusCondition(&addon.Status.Conditions, claimsPending)
	}
	return hookWork, err
}

// cleanupHookWork will delete the hosting pre-delete hook manifestWork and remove the finalizer,
// if the hostingClusterName is empty, will try to find out the hosting cluster by manifestWork labels and do the cleanup
func (s *hostedHookSyncer) cleanupHookWork(ctx context.Context,
	addon *addonapiv1beta1.ManagedClusterAddOn) (err error) {
	if !addonHasFinalizer(addon, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer) {
		return nil
	}

	currentWorks, err := s.getWorkByAddon(addon.Name, addon.Namespace)
	if err != nil {
		return err
	}

	var errs []error
	for _, work := range currentWorks {
		err = s.deleteWork(ctx, work.Namespace, work.Name)
		if err != nil {
			errs = append(errs, err)
		}
	}

	return utilerrors.NewAggregate(errs)
}
