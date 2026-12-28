package agentdeploy

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"open-cluster-management.io/addon-framework/pkg/addonmanager/addontesting"
	"open-cluster-management.io/addon-framework/pkg/addonmanager/constants"
	"open-cluster-management.io/addon-framework/pkg/agent"
	"open-cluster-management.io/addon-framework/pkg/index"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	fakeaddon "open-cluster-management.io/api/client/addon/clientset/versioned/fake"
	addoninformers "open-cluster-management.io/api/client/addon/informers/externalversions"
	fakecluster "open-cluster-management.io/api/client/cluster/clientset/versioned/fake"
	clusterv1informers "open-cluster-management.io/api/client/cluster/informers/externalversions"
	fakework "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"
)

const (
	testClaimWork   = "addon-test-deploy-claim-cluster1-0"
	testRuntimeWork = "addon-test-deploy-hosting-cluster1-0"
	testOwner       = "cluster1/test"
	rbacAPIVersion  = "rbac.authorization.k8s.io/v1"
)

type claimsAgent struct {
	objects []runtime.Object
	options agent.AgentAddonOptions
	// render replaces objects when it is set. It gets the number of the Manifests call, starting at 1.
	render func(call int) []runtime.Object
	calls  int
}

func (a *claimsAgent) Manifests(context.Context, *clusterv1.ManagedCluster,
	*addonapiv1beta1.ManagedClusterAddOn) ([]runtime.Object, error) {
	a.calls++
	if a.render != nil {
		return a.render(a.calls), nil
	}
	return a.objects, nil
}

func (a *claimsAgent) GetAgentAddonOptions() agent.AgentAddonOptions {
	return a.options
}

func newClaimsAgent(enabled bool, objects ...runtime.Object) *claimsAgent {
	return &claimsAgent{
		objects: objects,
		options: agent.AgentAddonOptions{
			AddonName:                           "test",
			HostedModeEnabled:                   true,
			HostedModeInfoFunc:                  constants.GetHostedModeInfo,
			HostedClusterScopedResourcesEnabled: enabled,
		},
	}
}

func claimObject(apiVersion, kind, name string) *unstructured.Unstructured {
	object := addontesting.NewHostingUnstructured(apiVersion, kind, "", name)
	unstructured.RemoveNestedField(object.Object, "metadata", "namespace")
	return object
}

func runtimeObject() *unstructured.Unstructured {
	return addontesting.NewHostingUnstructured("v1", "ConfigMap", "default", "test")
}

func declaredConfig(group, resource, name string) workapiv1.ManifestConfigOption {
	return workapiv1.ManifestConfigOption{
		ResourceIdentifier: workapiv1.ResourceIdentifier{Group: group, Resource: resource, Name: name},
	}
}

func hostingWork(name, namespace string, objects ...*unstructured.Unstructured) *workapiv1.ManifestWork {
	work := addontesting.NewManifestWork(name, namespace, objects...)
	work.Generation = 1
	work.Labels = map[string]string{
		addonapiv1beta1.AddonLabelKey:          "test",
		addonapiv1beta1.AddonNamespaceLabelKey: "cluster1",
	}
	return work
}

// claimsHub runs the deploy controller against fake clients, and copies what it wrote back into the informers.
type claimsHub struct {
	t          *testing.T
	agent      *claimsAgent
	workClient *fakework.Clientset
	addons     *fakeaddon.Clientset
	clusters   []*clusterv1.ManagedCluster
}

func newClaimsHub(t *testing.T, testAgent *claimsAgent, addon *addonapiv1beta1.ManagedClusterAddOn,
	works ...*workapiv1.ManifestWork) *claimsHub {
	t.Helper()
	var workObjects []runtime.Object
	for _, work := range works {
		workObjects = append(workObjects, work)
	}
	return &claimsHub{
		t:          t,
		agent:      testAgent,
		workClient: fakework.NewSimpleClientset(workObjects...),
		addons:     fakeaddon.NewSimpleClientset(addon),
		clusters: []*clusterv1.ManagedCluster{
			addontesting.NewManagedCluster("cluster1"), addontesting.NewManagedCluster("cluster2"),
		},
	}
}

func (h *claimsHub) sync() error {
	h.t.Helper()
	ctx := context.Background()

	workFactory := workinformers.NewSharedInformerFactory(h.workClient, 10*time.Minute)
	addonFactory := addoninformers.NewSharedInformerFactory(h.addons, 10*time.Minute)
	clusterFactory := clusterv1informers.NewSharedInformerFactory(fakecluster.NewSimpleClientset(), 10*time.Minute)

	workInformer := workFactory.Work().V1().ManifestWorks()
	if err := workInformer.Informer().AddIndexers(cache.Indexers{
		index.ManifestWorkByAddon:           index.IndexManifestWorkByAddon,
		index.ManifestWorkByHostedAddon:     index.IndexManifestWorkByHostedAddon,
		index.ManifestWorkHookByHostedAddon: index.IndexManifestWorkHookByHostedAddon,
	}); err != nil {
		h.t.Fatal(err)
	}
	works, err := h.workClient.WorkV1().ManifestWorks("").List(ctx, metav1.ListOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	for i := range works.Items {
		if err := workInformer.Informer().GetStore().Add(&works.Items[i]); err != nil {
			h.t.Fatal(err)
		}
	}
	addonInformer := addonFactory.Addon().V1beta1().ManagedClusterAddOns()
	if err := addonInformer.Informer().GetStore().Add(h.addon()); err != nil {
		h.t.Fatal(err)
	}
	clusterInformer := clusterFactory.Cluster().V1().ManagedClusters()
	for _, cluster := range h.clusters {
		if err := clusterInformer.Informer().GetStore().Add(cluster); err != nil {
			h.t.Fatal(err)
		}
	}
	h.workClient.ClearActions()

	controller := NewAddonDeployController(h.workClient, h.addons, clusterInformer, addonInformer, workInformer,
		map[string]agent.AgentAddon{"test": h.agent}, nil)
	return controller.Sync(ctx, addontesting.NewFakeSyncContext(h.t), "cluster1/test")
}

func (h *claimsHub) mustSync(times int) {
	h.t.Helper()
	for i := 0; i < times; i++ {
		if err := h.sync(); err != nil {
			h.t.Fatalf("sync %d: %v", i, err)
		}
	}
}

func (h *claimsHub) addon() *addonapiv1beta1.ManagedClusterAddOn {
	h.t.Helper()
	addon, err := h.addons.AddonV1beta1().ManagedClusterAddOns("cluster1").Get(context.Background(), "test", metav1.GetOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	return addon
}

// work returns nil when the ManifestWork does not exist.
func (h *claimsHub) work(namespace, name string) *workapiv1.ManifestWork {
	h.t.Helper()
	work, err := h.workClient.WorkV1().ManifestWorks(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return work
}

func (h *claimsHub) assertHostingCondition(status metav1.ConditionStatus, reason, message string) {
	h.t.Helper()
	condition := meta.FindStatusCondition(h.addon().Status.Conditions, addonapiv1beta1.ManagedClusterAddOnHostingManifestApplied)
	if condition == nil {
		h.t.Fatalf("expected condition %s", addonapiv1beta1.ManagedClusterAddOnHostingManifestApplied)
	}
	if condition.Status != status || condition.Reason != reason || !strings.Contains(condition.Message, message) {
		h.t.Errorf("expected %s/%s with message %q, got %+v", status, reason, message, condition)
	}
}

func (h *claimsHub) assertNoWorkWrites() {
	h.t.Helper()
	addontesting.AssertNoActions(h.t, h.workClient.Actions())
}

func (h *claimsHub) hostingCondition() *metav1.Condition {
	h.t.Helper()
	return meta.FindStatusCondition(h.addon().Status.Conditions, addonapiv1beta1.ManagedClusterAddOnHostingManifestApplied)
}

func (h *claimsHub) updateWork(work *workapiv1.ManifestWork) {
	h.t.Helper()
	if _, err := h.workClient.WorkV1().ManifestWorks(work.Namespace).Update(
		context.Background(), work, metav1.UpdateOptions{}); err != nil {
		h.t.Fatal(err)
	}
}

// completeHook reports the job "default/hook" of the hook work as completed.
func (h *claimsHub) completeHook(hookWork *workapiv1.ManifestWork) {
	h.t.Helper()
	meta.SetStatusCondition(&hookWork.Status.Conditions,
		metav1.Condition{Type: workapiv1.WorkAvailable, Status: metav1.ConditionTrue})
	completed := "True"
	hookWork.Status.ResourceStatus.Manifests = []workapiv1.ManifestCondition{{
		ResourceMeta: workapiv1.ManifestResourceMeta{
			Group: "batch", Resource: "jobs", Name: "hook", Namespace: "default"},
		StatusFeedbacks: workapiv1.StatusFeedbackResult{Values: []workapiv1.FeedbackValue{{
			Name: "JobComplete", Value: workapiv1.FieldValue{Type: workapiv1.String, String: &completed}}}},
	}}
	h.updateWork(hookWork)
}

func hostedAddon(hostingCluster string) *addonapiv1beta1.ManagedClusterAddOn {
	return addontesting.NewHostedModeAddonWithFinalizer("test", "cluster1", hostingCluster, registrationAppliedCondition)
}

func TestNewHostingClaims(t *testing.T) {
	withOwner := func(value string) *unstructured.Unstructured {
		object := claimObject("v1", "Namespace", "ns1")
		annotations := object.GetAnnotations()
		annotations[addonapiv1beta1.HostingAddonAnnotationKey] = value
		object.SetAnnotations(annotations)
		return object
	}
	policy := claimObject("policy.example.io/v1", "ClusterPolicy", "p1")

	cases := []struct {
		name    string
		objects []runtime.Object
		configs []workapiv1.ManifestConfigOption
		want    []workapiv1.ResourceIdentifier
		wantErr string
	}{
		{
			name: "built-in kinds, sorted",
			objects: []runtime.Object{
				claimObject(rbacAPIVersion, "ClusterRoleBinding", "b"),
				claimObject(rbacAPIVersion, "ClusterRole", "z"),
				claimObject(rbacAPIVersion, "ClusterRole", "a"),
				claimObject("v1", "Namespace", "ns1"),
			},
			want: []workapiv1.ResourceIdentifier{
				{Resource: "namespaces", Name: "ns1"},
				{Group: rbacv1.GroupName, Resource: "clusterrolebindings", Name: "b"},
				{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "a"},
				{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "z"},
			},
		},
		{
			name: "typed object without annotations",
			objects: []runtime.Object{&corev1.Namespace{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
				ObjectMeta: metav1.ObjectMeta{Name: "ns1"},
			}},
			want: []workapiv1.ResourceIdentifier{{Resource: "namespaces", Name: "ns1"}},
		},
		{
			name:    "same owner is already set",
			objects: []runtime.Object{withOwner(testOwner)},
			want:    []workapiv1.ResourceIdentifier{{Resource: "namespaces", Name: "ns1"}},
		},
		{
			name:    "empty owner is replaced",
			objects: []runtime.Object{withOwner("")},
			want:    []workapiv1.ResourceIdentifier{{Resource: "namespaces", Name: "ns1"}},
		},
		{
			name:    "another owner is rejected",
			objects: []runtime.Object{withOwner("cluster9/test")},
			wantErr: `to "cluster9/test", expected "cluster1/test"`,
		},
		{
			name:    "no name",
			objects: []runtime.Object{claimObject("v1", "Namespace", "")},
			wantErr: "has no name",
		},
		{
			name:    "rendered twice",
			objects: []runtime.Object{claimObject("v1", "Namespace", "ns1"), claimObject("v1", "Namespace", "ns1")},
			wantErr: "rendered more than once",
		},
		{
			name:    "custom kind with an exact declaration",
			objects: []runtime.Object{policy},
			configs: []workapiv1.ManifestConfigOption{
				declaredConfig("policy.example.io", "clusterpolicies", "p1"),
				declaredConfig("policy.example.io", "clusterpolicies", "p2"),
				declaredConfig("other.example.io", "clusterpolicies", "p1"),
			},
			want: []workapiv1.ResourceIdentifier{{Group: "policy.example.io", Resource: "clusterpolicies", Name: "p1"}},
		},
		{
			name:    "custom kind without a declaration",
			objects: []runtime.Object{policy},
			wantErr: "found 0",
		},
		{
			name:    "custom kind with a wildcard name",
			objects: []runtime.Object{policy},
			configs: []workapiv1.ManifestConfigOption{declaredConfig("policy.example.io", "clusterpolicies", "*")},
			wantErr: "found 0",
		},
		{
			name:    "custom kind declared with a namespace",
			objects: []runtime.Object{policy},
			configs: []workapiv1.ManifestConfigOption{{ResourceIdentifier: workapiv1.ResourceIdentifier{
				Group: "policy.example.io", Resource: "clusterpolicies", Name: "p1", Namespace: "default"}}},
			wantErr: "found 0",
		},
		{
			name:    "custom kind declared twice",
			objects: []runtime.Object{policy},
			configs: []workapiv1.ManifestConfigOption{
				declaredConfig("policy.example.io", "clusterpolicies", "p1"),
				declaredConfig("policy.example.io", "clusterpolicies", "p1"),
			},
			wantErr: "found 2",
		},
		{
			name:    "custom kind with a wildcard resource",
			objects: []runtime.Object{policy},
			configs: []workapiv1.ManifestConfigOption{declaredConfig("policy.example.io", "*", "p1")},
			wantErr: "must set the exact resource",
		},
		{
			name:    "custom kind with an empty resource",
			objects: []runtime.Object{policy},
			configs: []workapiv1.ManifestConfigOption{declaredConfig("policy.example.io", "", "p1")},
			wantErr: "must set the exact resource",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var originals []runtime.Object
			for _, object := range c.objects {
				originals = append(originals, object.DeepCopyObject())
			}

			claims, err := newHostingClaims(c.objects, testOwner, c.configs)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("expected error %q, got %v", c.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

			var identifiers []workapiv1.ResourceIdentifier
			for _, claim := range claims {
				identifiers = append(identifiers, claim.identifier)
				accessor, err := meta.Accessor(claim.object)
				if err != nil {
					t.Fatal(err)
				}
				if owner := accessor.GetAnnotations()[addonapiv1beta1.HostingAddonAnnotationKey]; owner != testOwner {
					t.Errorf("unexpected owner annotation %q on %s", owner, accessor.GetName())
				}
			}
			if !equality.Semantic.DeepEqual(identifiers, c.want) {
				t.Errorf("expected %v, got %v", c.want, identifiers)
			}
			if !equality.Semantic.DeepEqual(c.objects, originals) {
				t.Error("the rendered objects must not be changed")
			}
		})
	}
}

func TestHostingClaimWork(t *testing.T) {
	role := claimObject(rbacAPIVersion, "ClusterRole", "role1")
	testAgent := newClaimsAgent(true, role, runtimeObject(),
		// not on the hosting cluster
		addontesting.NewUnstructured("v1", "Namespace", "", "managed-ns"))
	feedback := []workapiv1.FeedbackRule{{Type: workapiv1.WellKnownStatusType}}
	testAgent.options.ManifestConfigs = []workapiv1.ManifestConfigOption{{
		ResourceIdentifier: workapiv1.ResourceIdentifier{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "role1"},
		FeedbackRules:      feedback,
		FeedbackScrapeType: workapiv1.FeedbackWatchType,
		UpdateStrategy:     &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeUpdate},
	}}
	addon := hostedAddon("cluster2")
	addon.Status.ConfigReferences = []addonapiv1beta1.ConfigReference{{
		ConfigGroupResource: addonapiv1beta1.ConfigGroupResource{Group: "g", Resource: "r"},
		DesiredConfig: &addonapiv1beta1.ConfigSpecHash{
			ConfigReferent: addonapiv1beta1.ConfigReferent{Name: "c"}, SpecHash: "hash1"},
	}}

	hub := newClaimsHub(t, testAgent, addon)
	hub.mustSync(1)

	work := hub.work("cluster2", testClaimWork)
	if work == nil {
		t.Fatal("expected a claim work")
	}
	if len(work.OwnerReferences) != 0 {
		t.Errorf("unexpected owner references %v", work.OwnerReferences)
	}
	if work.Annotations[workapiv1.ManifestConfigSpecHashAnnotationKey] == "" {
		t.Error("expected the config hash annotation")
	}
	if len(work.Spec.Workload.Manifests) != 1 {
		t.Fatalf("expected only the cluster role, got %d manifests", len(work.Spec.Workload.Manifests))
	}
	wantConfigs := []workapiv1.ManifestConfigOption{{
		ResourceIdentifier: workapiv1.ResourceIdentifier{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "role1"},
		FeedbackRules:      feedback,
		FeedbackScrapeType: workapiv1.FeedbackWatchType,
		UpdateStrategy:     &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeReadOnly},
		ExpectedOwner: &workapiv1.ExpectedOwner{
			AnnotationKey:  addonapiv1beta1.HostingAddonAnnotationKey,
			Value:          testOwner,
			AdoptionPolicy: workapiv1.ExpectedOwnerAdoptionPolicyNone,
		},
	}}
	if !equality.Semantic.DeepEqual(work.Spec.ManifestConfigs, wantConfigs) {
		t.Errorf("unexpected manifest configs %+v", work.Spec.ManifestConfigs)
	}
	wantDelete := &workapiv1.DeleteOption{
		PropagationPolicy: workapiv1.DeletePropagationPolicyTypeSelectivelyOrphan,
		SelectivelyOrphan: &workapiv1.SelectivelyOrphan{OrphaningRules: []workapiv1.OrphaningRule{
			{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "role1"},
		}},
	}
	if !equality.Semantic.DeepEqual(work.Spec.DeleteOption, wantDelete) {
		t.Errorf("unexpected delete option %+v", work.Spec.DeleteOption)
	}
	if hub.work("cluster2", testRuntimeWork) != nil {
		t.Error("the runtime work must be held back")
	}
	hub.assertHostingCondition(metav1.ConditionFalse, addonapiv1beta1.AddonHostingManifestAppliedReasonClaimsPending,
		"cluster2/"+testClaimWork+" does not report condition HostingResourceClaimSupported")
}

func TestHostingClaimWorkIsStable(t *testing.T) {
	role1 := claimObject(rbacAPIVersion, "ClusterRole", "role1")
	role2 := claimObject(rbacAPIVersion, "ClusterRole", "role2")
	testAgent := newClaimsAgent(true, role1, role2)
	hub := newClaimsHub(t, testAgent, hostedAddon("cluster2"))
	hub.mustSync(1)
	if hub.work("cluster2", testClaimWork) == nil {
		t.Fatal("expected a claim work")
	}

	// helm renders templates in a random order
	testAgent.objects = []runtime.Object{role2, role1}
	hub.mustSync(1)
	hub.assertNoWorkWrites()
}

func TestHostingClaimSupportedCondition(t *testing.T) {
	supported := metav1.Condition{
		Type:               workapiv1.WorkHostingResourceClaimSupported,
		Status:             metav1.ConditionTrue,
		Reason:             workapiv1.WorkHostingResourceClaimSupportedReason,
		ObservedGeneration: 2,
	}
	applied := metav1.Condition{Type: workapiv1.WorkApplied, Status: metav1.ConditionTrue, ObservedGeneration: 2}
	change := func(f func(*metav1.Condition)) metav1.Condition {
		condition := supported
		f(&condition)
		return condition
	}

	cases := []struct {
		name      string
		condition metav1.Condition
		message   string
	}{
		{name: "supported", condition: supported, message: "is not implemented yet"},
		{
			name:      "only applied, as an old agent reports a read-only work",
			condition: applied,
			message:   "does not report condition",
		},
		{
			name:      "not supported",
			condition: change(func(c *metav1.Condition) { c.Status = metav1.ConditionFalse }),
			message:   "does not report condition",
		},
		{
			name:      "unknown reason",
			condition: change(func(c *metav1.Condition) { c.Reason = "Other" }),
			message:   "does not report condition",
		},
		{
			name:      "old generation",
			condition: change(func(c *metav1.Condition) { c.ObservedGeneration = 1 }),
			message:   "does not report condition",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hub := newClaimsHub(t, newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"), runtimeObject()),
				hostedAddon("cluster2"))
			hub.mustSync(1)
			work := hub.work("cluster2", testClaimWork)
			if work == nil {
				t.Fatal("expected a claim work")
			}
			work.Generation = 2
			work.Status.Conditions = []metav1.Condition{applied}
			meta.SetStatusCondition(&work.Status.Conditions, c.condition)
			if _, err := hub.workClient.WorkV1().ManifestWorks("cluster2").Update(
				context.Background(), work, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}

			hub.mustSync(1)
			hub.assertHostingCondition(metav1.ConditionFalse,
				addonapiv1beta1.AddonHostingManifestAppliedReasonClaimsPending, c.message)
			if hub.work("cluster2", testRuntimeWork) != nil {
				t.Error("the runtime work must be held back")
			}
		})
	}
}

func TestHostingClaimsKeepRunningRuntime(t *testing.T) {
	old := addontesting.NewHostingUnstructured("v1", "ConfigMap", "default", "old")
	hub := newClaimsHub(t, newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"), runtimeObject()),
		hostedAddon("cluster2"), hostingWork(testRuntimeWork, "cluster2", old))
	before := hub.work("cluster2", testRuntimeWork)

	hub.mustSync(2)
	if hub.work("cluster2", testClaimWork) == nil {
		t.Error("expected a claim work")
	}
	if !equality.Semantic.DeepEqual(before, hub.work("cluster2", testRuntimeWork)) {
		t.Error("the runtime work must not be changed")
	}
}

func TestHostingClaimsInvalid(t *testing.T) {
	existing := hostingWork(testClaimWork, "cluster2", claimObject("v1", "Namespace", "ns1"))
	for _, works := range [][]*workapiv1.ManifestWork{nil, {existing}} {
		t.Run(fmt.Sprintf("%d existing works", len(works)), func(t *testing.T) {
			hub := newClaimsHub(t, newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"),
				claimObject("policy.example.io/v1", "ClusterPolicy", "p1"), runtimeObject()), hostedAddon("cluster2"), works...)
			if err := hub.sync(); err == nil {
				t.Error("expected an error")
			}
			hub.assertNoWorkWrites()
			hub.assertHostingCondition(metav1.ConditionFalse, addonapiv1beta1.AddonManifestAppliedReasonWorkApplyFailed,
				"needs exactly one ManifestConfigs entry")
		})
	}
}

// A built-in cluster-scoped kind with a namespace must not be deployed with the runtime manifests, where nothing checks
// its owner.
func TestHostingClaimsWithNamespace(t *testing.T) {
	kinds := []struct{ apiVersion, kind string }{
		{"v1", "Namespace"}, {rbacAPIVersion, "ClusterRole"}, {rbacAPIVersion, "ClusterRoleBinding"},
	}
	for _, k := range kinds {
		hosting := addontesting.NewHostingUnstructured(k.apiVersion, k.kind, "ns1", "obj1")

		t.Run(k.kind+" is rejected", func(t *testing.T) {
			hub := newClaimsHub(t, newClaimsAgent(true, hosting, runtimeObject()), hostedAddon("cluster2"))
			if err := hub.sync(); err == nil {
				t.Error("expected an error")
			}
			hub.assertNoWorkWrites()
			hub.assertHostingCondition(metav1.ConditionFalse, addonapiv1beta1.AddonManifestAppliedReasonWorkApplyFailed,
				fmt.Sprintf(`Kind=%s "obj1" is cluster-scoped but sets metadata.namespace to "ns1"`, k.kind))
		})

		t.Run(k.kind+" on the managed cluster", func(t *testing.T) {
			hub := newClaimsHub(t, newClaimsAgent(true,
				addontesting.NewUnstructured(k.apiVersion, k.kind, "ns1", "obj1"), runtimeObject()), hostedAddon("cluster2"))
			hub.mustSync(1)
			if hub.work("cluster1", "addon-test-deploy-0") == nil || hub.work("cluster2", testRuntimeWork) == nil {
				t.Error("expected the works of the managed and the runtime manifests")
			}
		})

		t.Run(k.kind+" with the option off", func(t *testing.T) {
			hub := newClaimsHub(t, newClaimsAgent(false, hosting, runtimeObject()), hostedAddon("cluster2"))
			hub.mustSync(1)
			work := hub.work("cluster2", testRuntimeWork)
			if work == nil {
				t.Fatal("expected a runtime work")
			}
			if len(work.Spec.Workload.Manifests) != 2 {
				t.Errorf("expected 2 manifests, got %d", len(work.Spec.Workload.Manifests))
			}
		})
	}
}

func TestHostingClaimsWithNamespaceDeletion(t *testing.T) {
	invalid := addontesting.NewHostingUnstructured("v1", "Namespace", "ns1", "obj1")
	hook := addontesting.NewHostedHookJob("hook", "default")
	hookWorkName := constants.PreDeleteHookHostingWorkName("cluster1", "test")

	deletingAddon := func(finalizers ...string) *addonapiv1beta1.ManagedClusterAddOn {
		addon := addontesting.SetAddonDeletionTimestamp(hostedAddon("cluster2"), time.Now())
		return addontesting.SetAddonFinalizers(addon, finalizers...)
	}
	// the syncs of a deleting addon may return the error of the invalid manifest, only the outcome matters
	assertDeleted := func(t *testing.T, hub *claimsHub) {
		t.Helper()
		for i := 0; i < 3; i++ {
			_ = hub.sync()
		}
		if finalizers := hub.addon().Finalizers; len(finalizers) != 0 {
			t.Errorf("unexpected finalizers %v", finalizers)
		}
		for _, name := range []string{testRuntimeWork, testClaimWork, hookWorkName} {
			if hub.work("cluster2", name) != nil {
				t.Errorf("expected work %s to be deleted", name)
			}
		}
	}

	t.Run("without a hook", func(t *testing.T) {
		assertDeleted(t, newClaimsHub(t, newClaimsAgent(true, invalid, runtimeObject()),
			deletingAddon(addonapiv1beta1.AddonHostingManifestFinalizer),
			hostingWork(testRuntimeWork, "cluster2", runtimeObject())))
	})

	t.Run("with a hook, nothing is running", func(t *testing.T) {
		assertDeleted(t, newClaimsHub(t, newClaimsAgent(true, invalid, runtimeObject(), hook),
			deletingAddon(addonapiv1beta1.AddonHostingManifestFinalizer, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer)))
	})

	t.Run("with a hook and a running runtime", func(t *testing.T) {
		hub := newClaimsHub(t, newClaimsAgent(true, invalid, runtimeObject(), hook),
			deletingAddon(addonapiv1beta1.AddonHostingManifestFinalizer, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer),
			hostingWork(testRuntimeWork, "cluster2", runtimeObject()))
		_ = hub.sync()
		hookWork := hub.work("cluster2", hookWorkName)
		if hookWork == nil {
			t.Fatal("expected the pre-delete hook work")
		}
		hub.completeHook(hookWork)
		assertDeleted(t, hub)
	})
}

func TestHostingClaimsCustomKind(t *testing.T) {
	config := declaredConfig("policy.example.io", "clusterpolicies", "p1")
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("declared %d times", count), func(t *testing.T) {
			testAgent := newClaimsAgent(true, claimObject("policy.example.io/v1", "ClusterPolicy", "p1"))
			for i := 0; i < count; i++ {
				testAgent.options.ManifestConfigs = append(testAgent.options.ManifestConfigs, config)
			}
			hub := newClaimsHub(t, testAgent, hostedAddon("cluster2"))
			err := hub.sync()
			if created := hub.work("cluster2", testClaimWork) != nil; created != (count == 1) || (err == nil) != (count == 1) {
				t.Errorf("claim work created: %v, error: %v", created, err)
			}
		})
	}
}

func TestHostingClaimWorkApplyFailed(t *testing.T) {
	hub := newClaimsHub(t, newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"), runtimeObject()), hostedAddon("cluster2"))
	hub.workClient.PrependReactor("create", "manifestworks", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("create failed")
	})
	if err := hub.sync(); err == nil {
		t.Error("expected an error")
	}
	hub.assertHostingCondition(metav1.ConditionFalse, addonapiv1beta1.AddonManifestAppliedReasonWorkApplyFailed, "create failed")
	if hub.work("cluster2", testRuntimeWork) != nil {
		t.Error("the runtime work must be held back")
	}
}

func TestHostingClaimsRemoved(t *testing.T) {
	testAgent := newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"), runtimeObject())
	hub := newClaimsHub(t, testAgent, hostedAddon("cluster2"))
	hub.mustSync(1)

	testAgent.objects = []runtime.Object{runtimeObject()}
	hub.mustSync(1)
	if hub.work("cluster2", testClaimWork) != nil {
		t.Error("expected the claim work to be deleted")
	}
	if hub.work("cluster2", testRuntimeWork) == nil {
		t.Error("expected a runtime work")
	}
}

func TestHostingClaimsNotConfigured(t *testing.T) {
	testAgent := newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"))
	testAgent.options.ConfigCheckEnabled = true
	hub := newClaimsHub(t, testAgent, hostedAddon("cluster2"),
		hostingWork(testClaimWork, "cluster2", claimObject("v1", "Namespace", "ns1")))
	hub.mustSync(1)
	hub.assertNoWorkWrites()
}

func TestHostingClaimsHostingClusterMismatch(t *testing.T) {
	assertMismatch := func(t *testing.T, hub *claimsHub) {
		t.Helper()
		condition := meta.FindStatusCondition(hub.addon().Status.Conditions,
			addonapiv1beta1.ManagedClusterAddOnHostingClusterValidity)
		if condition == nil || condition.Reason != addonapiv1beta1.HostingClusterValidityReasonMismatch {
			t.Errorf("expected a mismatch, got %+v", condition)
		}
		hub.assertNoWorkWrites()
	}

	t.Run("claims are in another hosting cluster", func(t *testing.T) {
		hub := newClaimsHub(t, newClaimsAgent(true, claimObject("v1", "Namespace", "ns1")), hostedAddon("cluster2"),
			hostingWork(testClaimWork, "cluster3", claimObject("v1", "Namespace", "ns1")))
		hub.mustSync(1)
		assertMismatch(t, hub)
	})

	// Claims are read-only, so an addon with only claims is not deployed yet and must not start its runtime manifests.
	t.Run("managed cluster reports another hosting cluster", func(t *testing.T) {
		hub := newClaimsHub(t, newClaimsAgent(true, runtimeObject()), hostedAddon("cluster2"),
			hostingWork(testClaimWork, "cluster2", claimObject("v1", "Namespace", "ns1")))
		hub.clusters[0].Status.ClusterClaims = []clusterv1.ManagedClusterClaim{{Name: hostingClusterClaimName, Value: "cluster3"}}
		hub.mustSync(1)
		assertMismatch(t, hub)
	})
}

// The cluster hosts its own addon, so the claim work is in the same namespace as the works of the default mode.
func TestHostingClaimsOnManagedCluster(t *testing.T) {
	hub := newClaimsHub(t, newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"), runtimeObject(),
		addontesting.NewUnstructured("v1", "ConfigMap", "default", "managed")), hostedAddon("cluster1"))
	hub.mustSync(1)
	work := hub.work("cluster1", testClaimWork)
	if work == nil {
		t.Fatal("expected a claim work")
	}
	if work.Labels[addonapiv1beta1.AddonNamespaceLabelKey] != "cluster1" || len(work.OwnerReferences) != 0 {
		t.Errorf("unexpected labels %v or owner references %v", work.Labels, work.OwnerReferences)
	}
	if hub.work("cluster1", "addon-test-deploy-0") == nil {
		t.Error("expected the work of the managed manifests")
	}

	hub.mustSync(1)
	hub.assertNoWorkWrites()
	hub.assertHostingCondition(metav1.ConditionFalse, addonapiv1beta1.AddonHostingManifestAppliedReasonClaimsPending, "")
}

func TestHostingClaimsLifecycleWithHook(t *testing.T) {
	addon := addontesting.NewHostedModeAddon("test", "cluster1", "cluster2", registrationAppliedCondition)
	hub := newClaimsHub(t, newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"), runtimeObject(),
		addontesting.NewHostedHookJob("hook", "default")), addon)

	// the cleanup finalizer is saved before the first work is created
	hub.mustSync(1)
	hub.assertNoWorkWrites()
	if !addonHasFinalizer(hub.addon(), addonapiv1beta1.AddonHostingManifestFinalizer) {
		t.Fatal("expected the hosting manifest finalizer")
	}

	hub.mustSync(2)
	if hub.work("cluster2", testClaimWork) == nil {
		t.Fatal("expected a claim work")
	}
	if addonHasFinalizer(hub.addon(), addonapiv1beta1.AddonHostingPreDeleteHookFinalizer) {
		t.Error("nothing runs yet, so the hook must not block the deletion")
	}

	deleting := addontesting.SetAddonDeletionTimestamp(hub.addon(), time.Now())
	if _, err := hub.addons.AddonV1beta1().ManagedClusterAddOns("cluster1").Update(
		context.Background(), deleting, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	hub.mustSync(1)
	if hub.work("cluster2", testClaimWork) != nil {
		t.Error("expected the claim work to be deleted")
	}
	if len(hub.addon().Finalizers) != 0 {
		t.Errorf("unexpected finalizers %v", hub.addon().Finalizers)
	}
}

func TestHostingClaimsHookWithRunningRuntime(t *testing.T) {
	hub := newClaimsHub(t, newClaimsAgent(true, claimObject("v1", "Namespace", "ns1"), runtimeObject(),
		addontesting.NewHostedHookJob("hook", "default")), hostedAddon("cluster2"),
		hostingWork(testRuntimeWork, "cluster2", runtimeObject()))
	hub.mustSync(1)
	if !addonHasFinalizer(hub.addon(), addonapiv1beta1.AddonHostingPreDeleteHookFinalizer) {
		t.Error("a running addon must keep its pre-delete hook")
	}
}

func TestHostedHookNotAddedOnMismatch(t *testing.T) {
	hub := newClaimsHub(t, newClaimsAgent(false, runtimeObject(), addontesting.NewHostedHookJob("hook", "default")),
		hostedAddon("cluster2"))
	hub.clusters[0].Status.ClusterClaims = []clusterv1.ManagedClusterClaim{{Name: hostingClusterClaimName, Value: "cluster3"}}
	hub.mustSync(1)
	if addonHasFinalizer(hub.addon(), addonapiv1beta1.AddonHostingPreDeleteHookFinalizer) {
		t.Error("a rejected deployment must not gain the pre-delete hook finalizer")
	}
}

// Without the option, or outside of Hosted mode, cluster-scoped resources are deployed as before.
func TestHostingClaimsDisabled(t *testing.T) {
	hub := newClaimsHub(t, newClaimsAgent(false, claimObject("v1", "Namespace", "ns1"),
		// needs no declaration
		claimObject("policy.example.io/v1", "ClusterPolicy", "p1"), runtimeObject(),
		addontesting.NewHostedHookJob("hook", "default")), hostedAddon("cluster2"))
	hub.mustSync(2)
	if hub.work("cluster2", testClaimWork) != nil {
		t.Error("unexpected claim work")
	}
	work := hub.work("cluster2", testRuntimeWork)
	if work == nil {
		t.Fatal("expected a runtime work")
	}
	if len(work.Spec.Workload.Manifests) != 3 || len(work.Spec.ManifestConfigs) != 0 || work.Spec.DeleteOption != nil {
		t.Errorf("unexpected work spec %+v", work.Spec)
	}
	for _, manifest := range work.Spec.Workload.Manifests {
		if strings.Contains(string(manifest.Raw), addonapiv1beta1.HostingAddonAnnotationKey) {
			t.Errorf("unexpected owner annotation in %s", manifest.Raw)
		}
	}
	if !addonHasFinalizer(hub.addon(), addonapiv1beta1.AddonHostingPreDeleteHookFinalizer) {
		t.Error("expected the pre-delete hook finalizer")
	}

	defaultMode := addontesting.NewAddonWithConditions("test", "cluster1", registrationAppliedCondition)
	hub = newClaimsHub(t, newClaimsAgent(true, claimObject("policy.example.io/v1", "ClusterPolicy", "p1")), defaultMode)
	hub.mustSync(1)
	if hub.work("cluster1", "addon-test-deploy-0") == nil {
		t.Error("expected the work of the default mode")
	}
}

// The config of an addon can change between two renders of the same sync.
func TestHostingClaimsRenderedDuringSync(t *testing.T) {
	namespace := claimObject("v1", "Namespace", "ns1")
	// In one sync the managed works are rendered first, then the claims, the runtime works and the hook.
	const runtimeRender = 3

	for _, running := range []bool{false, true} {
		for firstCall := 1; firstCall <= 5; firstCall++ {
			t.Run(fmt.Sprintf("running %v, namespace since render %d", running, firstCall), func(t *testing.T) {
				var works []*workapiv1.ManifestWork
				if running {
					works = append(works, hostingWork(testRuntimeWork, "cluster2",
						addontesting.NewHostingUnstructured("v1", "ConfigMap", "default", "old")))
				}
				testAgent := newClaimsAgent(true)
				testAgent.render = func(call int) []runtime.Object {
					if call < firstCall {
						return []runtime.Object{runtimeObject()}
					}
					return []runtime.Object{runtimeObject(), namespace}
				}
				hub := newClaimsHub(t, testAgent, hostedAddon("cluster2"), works...)
				assertNoWritableNamespace := func() {
					t.Helper()
					work := hub.work("cluster2", testRuntimeWork)
					if work == nil {
						return
					}
					for _, manifest := range work.Spec.Workload.Manifests {
						if strings.Contains(string(manifest.Raw), `"kind":"Namespace"`) {
							t.Errorf("unexpected namespace in the runtime work: %s", manifest.Raw)
						}
					}
				}

				err := hub.sync()
				if (err != nil) != (firstCall == runtimeRender) {
					t.Errorf("unexpected sync result: %v", err)
				}
				if firstCall == runtimeRender {
					hub.assertNoWorkWrites()
					hub.assertHostingCondition(metav1.ConditionFalse,
						addonapiv1beta1.AddonManifestAppliedReasonWorkApplyFailed, "cluster-scoped")
				}
				assertNoWritableNamespace()

				hub.mustSync(1)
				assertNoWritableNamespace()
				work := hub.work("cluster2", testClaimWork)
				if work == nil {
					t.Fatal("expected a claim work")
				}
				if len(work.Spec.ManifestConfigs) != 1 ||
					work.Spec.ManifestConfigs[0].UpdateStrategy.Type != workapiv1.UpdateStrategyTypeReadOnly {
					t.Errorf("expected a read-only claim, got %+v", work.Spec.ManifestConfigs)
				}
				hub.assertHostingCondition(metav1.ConditionFalse,
					addonapiv1beta1.AddonHostingManifestAppliedReasonClaimsPending, "")
			})
		}
	}
}

func TestHostingRuntimeWithoutClaims(t *testing.T) {
	hub := newClaimsHub(t, newClaimsAgent(true, runtimeObject()), hostedAddon("cluster2"))
	hub.mustSync(1)
	if hub.work("cluster2", testRuntimeWork) == nil {
		t.Error("expected a runtime work")
	}
	if hub.work("cluster2", testClaimWork) != nil {
		t.Error("unexpected claim work")
	}
}

func TestHostingClaimsPendingWithHook(t *testing.T) {
	hookWorkName := constants.PreDeleteHookHostingWorkName("cluster1", "test")
	newDeletingHub := func(t *testing.T, enabled bool, objects ...runtime.Object) *claimsHub {
		addon := addontesting.SetAddonDeletionTimestamp(hostedAddon("cluster2"), time.Now())
		addon = addontesting.SetAddonFinalizers(addon,
			addonapiv1beta1.AddonHostingManifestFinalizer, addonapiv1beta1.AddonHostingPreDeleteHookFinalizer)
		objects = append(objects, runtimeObject(), addontesting.NewHostedHookJob("hook", "default"))
		return newClaimsHub(t, newClaimsAgent(enabled, objects...), addon,
			hostingWork(testRuntimeWork, "cluster2", runtimeObject()))
	}
	hookWork := func(t *testing.T, hub *claimsHub) *workapiv1.ManifestWork {
		t.Helper()
		work := hub.work("cluster2", hookWorkName)
		if work == nil {
			t.Fatal("expected the pre-delete hook work")
		}
		return work
	}
	namespace := claimObject("v1", "Namespace", "ns1")
	pending := addonapiv1beta1.AddonHostingManifestAppliedReasonClaimsPending
	pendingMessage := "cluster2/" + testClaimWork + " does not report condition HostingResourceClaimSupported"

	cases := []struct {
		name        string
		hookApplied metav1.ConditionStatus
		reason      string
		message     string
	}{
		{name: "hook is not reported yet", reason: pending, message: pendingMessage},
		{name: "hook is applied", hookApplied: metav1.ConditionTrue, reason: pending, message: pendingMessage},
		{
			name:        "hook is not applied",
			hookApplied: metav1.ConditionFalse,
			reason:      addonapiv1beta1.AddonManifestAppliedReasonManifestsApplyFailed,
			message:     "failed to apply the manifests of addon",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hub := newDeletingHub(t, true, namespace)
			hub.mustSync(1)
			work := hookWork(t, hub)
			if c.hookApplied != "" {
				work.Status.Conditions = []metav1.Condition{{Type: workapiv1.WorkApplied, Status: c.hookApplied}}
				hub.updateWork(work)
				hub.mustSync(1)
			}
			hub.assertHostingCondition(metav1.ConditionFalse, c.reason, c.message)

			// move the transition into the past, so that a change of it is visible
			addon := hub.addon()
			condition := meta.FindStatusCondition(addon.Status.Conditions,
				addonapiv1beta1.ManagedClusterAddOnHostingManifestApplied)
			condition.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
			if _, err := hub.addons.AddonV1beta1().ManagedClusterAddOns("cluster1").Update(
				context.Background(), addon, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			hub.mustSync(2)
			if got := hub.hostingCondition(); !equality.Semantic.DeepEqual(got, condition) {
				t.Errorf("expected the condition to stay %+v, got %+v", condition, got)
			}

			hub.completeHook(hookWork(t, hub))
			hub.mustSync(3)
			if finalizers := hub.addon().Finalizers; len(finalizers) != 0 {
				t.Errorf("unexpected finalizers %v", finalizers)
			}
			for _, name := range []string{testRuntimeWork, testClaimWork, hookWorkName} {
				if hub.work("cluster2", name) != nil {
					t.Errorf("expected work %s to be deleted", name)
				}
			}
		})
	}

	t.Run("hook apply error", func(t *testing.T) {
		hub := newDeletingHub(t, true, namespace)
		hub.workClient.PrependReactor("create", "manifestworks",
			func(action clienttesting.Action) (bool, runtime.Object, error) {
				work := action.(clienttesting.CreateAction).GetObject().(*workapiv1.ManifestWork)
				if work.Name != hookWorkName {
					return false, nil, nil
				}
				return true, nil, fmt.Errorf("create hook failed")
			})
		if err := hub.sync(); err == nil {
			t.Error("expected an error")
		}
		hub.assertHostingCondition(metav1.ConditionFalse,
			addonapiv1beta1.AddonManifestAppliedReasonWorkApplyFailed, "create hook failed")
	})

	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("no claims, option enabled %v", enabled), func(t *testing.T) {
			var objects []runtime.Object
			if !enabled {
				// not a claim without the option
				objects = append(objects, namespace)
			}
			hub := newDeletingHub(t, enabled, objects...)
			hub.mustSync(1)
			if condition := hub.hostingCondition(); condition != nil {
				t.Errorf("unexpected condition %+v", condition)
			}
			work := hookWork(t, hub)
			work.Status.Conditions = []metav1.Condition{{Type: workapiv1.WorkApplied, Status: metav1.ConditionTrue}}
			hub.updateWork(work)
			hub.mustSync(1)
			hub.assertHostingCondition(metav1.ConditionTrue,
				addonapiv1beta1.AddonManifestAppliedReasonManifestsApplied, "")
		})
	}
}
