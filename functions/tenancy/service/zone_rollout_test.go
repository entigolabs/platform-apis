package service

import (
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/crossplane/function-sdk-go/resource/composed"
	"github.com/entigolabs/platform-apis/apis"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const testAMIType = "AL2023_x86_64_STANDARD"

// nodeGroupState models an observed NodeGroup the way provider-aws reports it: while an update runs
// status.atProvider keeps the previous values and no AsyncOperation condition is set.
type nodeGroupState struct {
	name               string
	version            string
	atVersion          string
	state              string
	synced             string
	lastAsync          string
	generation         int64
	observedGeneration int64
	instanceType       string
	amiType            string
	subnets            []any
	maxSize            float64
	desiredSize        float64
}

func (s nodeGroupState) object() *unstructured.Unstructured {
	if s.atVersion == "" {
		s.atVersion = s.version
	}
	if s.state == "" {
		s.state = nodePoolActiveState
	}
	if s.synced == "" {
		s.synced = conditionTrue
	}
	if s.lastAsync == "" {
		s.lastAsync = conditionTrue
	}
	if s.generation == 0 {
		s.generation, s.observedGeneration = 1, 1
	}
	if s.instanceType == "" {
		s.instanceType = "t3.large"
	}
	if s.amiType == "" {
		s.amiType = testAMIType
	}
	if s.subnets == nil {
		s.subnets = []any{"subnet-a-id"}
	}
	if s.maxSize == 0 {
		s.maxSize = 2
	}
	if s.desiredSize == 0 {
		s.desiredSize = 1
	}
	launchTemplate := []any{map[string]any{"name": "test-zone-default", "version": "1", "id": "lt-1"}}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "eks.aws.upbound.io/v1beta1",
		"kind":       "NodeGroup",
		"metadata":   map[string]any{"name": s.name, "generation": s.generation},
		"spec": map[string]any{"forProvider": map[string]any{
			"version":        s.version,
			"launchTemplate": launchTemplate,
			"instanceTypes":  []any{s.instanceType},
			"capacityType":   "ON_DEMAND",
			"amiType":        s.amiType,
			"subnetIds":      s.subnets,
			"tags":           map[string]any{"crossplane-kind": "nodegroup.eks.aws.upbound.io"},
			"scalingConfig": []any{map[string]any{
				"minSize": float64(1), "maxSize": s.maxSize, "desiredSize": s.desiredSize,
			}},
		}},
		"status": map[string]any{
			"atProvider": map[string]any{
				"status":         s.state,
				"version":        s.atVersion,
				"launchTemplate": launchTemplate,
				"scalingConfig":  []any{map[string]any{"desiredSize": s.desiredSize}},
			},
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "True"},
				map[string]any{"type": "Synced", "status": s.synced, "observedGeneration": float64(s.observedGeneration)},
				map[string]any{"type": "LastAsyncOperation", "status": s.lastAsync},
			},
		},
	}}
}

func (s nodeGroupState) composed() resource.ObservedComposed {
	return resource.ObservedComposed{Resource: &composed.Unstructured{Unstructured: *s.object()}}
}

func rolloutDesired(version string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"forProvider": map[string]any{
			"version":        version,
			"launchTemplate": []any{map[string]any{"name": "test-zone-default", "version": "1"}},
			"labels":         map[string]any{"a": "b"},
		}},
	}}
}

func testRollout() nodePoolRollout {
	return nodePoolRollout{log: logging.NewNopLogger(), fields: awsNodeGroupRolloutFields, stateField: awsNodeGroupStateField}
}

func version(obj client.Object) string {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return ""
	}
	return nestedString(u.Object, "spec", "forProvider", "version")
}

func TestNodePoolRolloutInPlace(t *testing.T) {
	tests := []struct {
		name     string
		observed map[string]*nodeGroupState
		busy     bool
		want     map[string]string
	}{
		{
			name: "new pools are created together",
			want: map[string]string{"a": "1.35", "b": "1.35", "c": "1.35"},
		},
		{
			name: "only the first pending pool rolls when all are settled",
			observed: map[string]*nodeGroupState{
				"a": {version: "1.34"}, "b": {version: "1.34"}, "c": {version: "1.34"},
			},
			want: map[string]string{"a": "1.35", "b": "1.34", "c": "1.34"},
		},
		{
			name: "pool still updating with the old atProvider holds the rest",
			observed: map[string]*nodeGroupState{
				"a": {version: "1.35", atVersion: "1.34", generation: 2, observedGeneration: 2},
				"b": {version: "1.34"}, "c": {version: "1.34"},
			},
			want: map[string]string{"a": "1.35", "b": "1.34", "c": "1.34"},
		},
		{
			name: "applied spec not yet observed holds the rest",
			observed: map[string]*nodeGroupState{
				"a": {version: "1.35", atVersion: "1.34", generation: 2},
				"b": {version: "1.34"},
			},
			want: map[string]string{"a": "1.35", "b": "1.34", "c": "1.35"},
		},
		{
			name: "next pool rolls once the previous one has settled",
			observed: map[string]*nodeGroupState{
				"a": {version: "1.35"}, "b": {version: "1.34"}, "c": {version: "1.34"},
			},
			want: map[string]string{"a": "1.35", "b": "1.35", "c": "1.34"},
		},
		{
			name: "failed async operation holds the rest even when synced",
			observed: map[string]*nodeGroupState{
				"a": {version: "1.35", lastAsync: conditionFalse}, "b": {version: "1.34"},
			},
			want: map[string]string{"a": "1.35", "b": "1.34", "c": "1.35"},
		},
		{
			name: "failed pool takes its own fix",
			observed: map[string]*nodeGroupState{
				"a": {version: "1.36", atVersion: "1.34", synced: conditionFalse}, "b": {version: "1.35"},
			},
			want: map[string]string{"a": "1.35", "b": "1.35", "c": "1.35"},
		},
		{
			name: "degraded pool takes its own fix but holds the others",
			observed: map[string]*nodeGroupState{
				"a": {version: "1.34", state: "DEGRADED"}, "b": {version: "1.34"},
			},
			want: map[string]string{"a": "1.35", "b": "1.34", "c": "1.35"},
		},
		{
			name: "deleting node group holds every pool",
			observed: map[string]*nodeGroupState{
				"a": {version: "1.34"}, "b": {version: "1.34"},
			},
			busy: true,
			want: map[string]string{"a": "1.34", "b": "1.34", "c": "1.35"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var candidates []nodePoolCandidate
			for _, key := range []string{"a", "b", "c"} {
				c := nodePoolCandidate{key: key, desired: rolloutDesired("1.35")}
				if s, ok := tt.observed[key]; ok {
					c.observed = s.object()
				}
				candidates = append(candidates, c)
			}
			rollout := testRollout()
			rollout.busy = tt.busy
			objs := map[string]client.Object{}
			rollout.apply(objs, candidates)
			got := map[string]string{}
			for key, obj := range objs {
				got[key] = version(obj)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("versions (-want +got):\n%s", diff)
			}
		})
	}
}

func TestNodePoolRolloutHoldsOnlyRolloutFields(t *testing.T) {
	desired := rolloutDesired("1.35")
	testRollout().hold(desired, nodeGroupState{version: "1.34"}.object())
	want := map[string]any{
		"version":        "1.34",
		"launchTemplate": []any{map[string]any{"name": "test-zone-default", "version": "1"}},
		"labels":         map[string]any{"a": "b"},
	}
	got, _, _ := unstructured.NestedMap(desired.Object, "spec", "forProvider")
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("held forProvider (-want +got):\n%s", diff)
	}
}

func TestContainsValue(t *testing.T) {
	tests := []struct {
		name     string
		desired  any
		observed any
		want     bool
	}{
		{"late initialized field", map[string]any{"a": "1"}, map[string]any{"a": "1", "b": "2"}, true},
		{"number types", map[string]any{"a": int64(2)}, map[string]any{"a": float64(2)}, true},
		{"changed value", []any{map[string]any{"v": "1"}}, []any{map[string]any{"v": "2"}}, false},
		{"missing field", map[string]any{"a": "1"}, map[string]any{}, false},
		{"different length", []any{"a"}, []any{"a", "b"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containsValue(tt.desired, tt.observed); got != tt.want {
				t.Errorf("containsValue() = %v, want %v", got, tt.want)
			}
		})
	}
}

func poolWithSize(name string, maxSize int32) v1alpha1.Pool {
	pool := testPool(nil)
	pool.Name = name
	for i, r := range pool.Requirements {
		if r.Key == "max-size" {
			pool.Requirements[i].Value = intstr.FromInt32(maxSize)
		}
	}
	return pool
}

func testLaunchTemplate() resource.ObservedComposed {
	return resource.ObservedComposed{Resource: &composed.Unstructured{Unstructured: unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{"atProvider": map[string]any{"latestVersion": float64(1)}},
	}}}}
}

func newRolloutAWSGenerator(pools ...v1alpha1.Pool) awsZoneGenerator {
	g := newTestAWSGenerator(apis.Environment{AWSProvider: "aws-provider"})
	g.log = logging.NewNopLogger()
	az := "eu-north-1a"
	g.computeSubnets[0].Status.AtProvider.AvailabilityZone = &az
	g.zone.Spec.Pools = pools
	g.observed = map[resource.Name]resource.ObservedComposed{}
	for _, pool := range pools {
		g.observed[resource.Name(GetLaunchTemplateKey("test-zone", pool.Name))] = testLaunchTemplate()
	}
	return g
}

func legacyKey(pool string) string {
	return GetNodeGroupKey(pool, GetInstanceTypesHash([]string{"t3.large"}, "ON_DEMAND"))
}

func generateNodeGroups(t *testing.T, g awsZoneGenerator) map[string]*unstructured.Unstructured {
	t.Helper()
	objs, err := g.generateNodePools()
	if err != nil {
		t.Fatalf("generateNodePools: %v", err)
	}
	groups := map[string]*unstructured.Unstructured{}
	for key, obj := range objs {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "NodeGroup" {
			groups[key] = u
		}
	}
	return groups
}

func keysOf(m map[string]*unstructured.Unstructured) []string {
	var keys []string
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

func TestNodeGroupKeepsObservedGroupWithMatchingFields(t *testing.T) {
	g := newRolloutAWSGenerator(testPool(nil))
	g.observed[resource.Name(legacyKey("default"))] = nodeGroupState{name: "existing", version: "1.34"}.composed()
	groups := generateNodeGroups(t, g)
	if len(groups) != 1 || groups[legacyKey("default")] == nil {
		t.Fatalf("expected only %s, got %v", legacyKey("default"), keysOf(groups))
	}
	if name := groups[legacyKey("default")].GetName(); name != "existing" {
		t.Errorf("name = %s, want the observed name", name)
	}
}

func TestForceNewFieldsMatchIgnoresSubnetOrder(t *testing.T) {
	desired := nodeGroupState{subnets: []any{"a", "b"}}.object()
	if !forceNewFieldsMatch(desired, nodeGroupState{subnets: []any{"b", "a"}}.object()) {
		t.Error("subnet order changed the match")
	}
	if forceNewFieldsMatch(desired, nodeGroupState{subnets: []any{"a"}}.object()) {
		t.Error("changed subnets matched")
	}
}

func TestNodeGroupReplacement(t *testing.T) {
	oldKey := legacyKey("default")
	otherKey := legacyKey("other")
	old := nodeGroupState{name: "test-zone-default-old", version: "1.34", amiType: "AL2_x86_64", desiredSize: 2}
	g := newRolloutAWSGenerator(testPool(nil), poolWithSize("other", 2))
	g.observed[resource.Name(oldKey)] = old.composed()
	g.observed[resource.Name(otherKey)] = nodeGroupState{name: "other", version: "1.33"}.composed()

	groups := generateNodeGroups(t, g)
	var newKey string
	for key := range groups {
		if key != oldKey && key != otherKey {
			newKey = key
		}
	}
	if newKey == "" {
		t.Fatalf("replacing node group not generated, got %v", keysOf(groups))
	}
	replacement := groups[newKey]
	if got := nestedString(replacement.Object, "spec", "forProvider", "amiType"); got != testAMIType {
		t.Errorf("replacement amiType = %s", got)
	}
	size, _, _ := unstructured.NestedSlice(replacement.Object, "spec", "initProvider", "scalingConfig")
	if diff := cmp.Diff([]any{map[string]any{"desiredSize": float64(2)}}, size); diff != "" {
		t.Errorf("replacement size (-want +got):\n%s", diff)
	}
	retained := groups[oldKey]
	if retained == nil {
		t.Fatal("replaced node group not retained")
	}
	if got := nestedString(retained.Object, "spec", "forProvider", "amiType"); got != "AL2_x86_64" {
		t.Errorf("retained amiType = %s, want the observed one", got)
	}
	if v := version(groups[otherKey]); v != "1.33" {
		t.Errorf("other pool rolled to %s while a replacement was released", v)
	}

	t.Run("replacement waits while another pool is busy", func(t *testing.T) {
		g.observed[resource.Name(otherKey)] = nodeGroupState{name: "other", version: "1.34", atVersion: "1.33"}.composed()
		groups := generateNodeGroups(t, g)
		if _, ok := groups[newKey]; ok {
			t.Error("replacement created while another pool is rolling")
		}
		if _, ok := groups[oldKey]; !ok {
			t.Error("replaced node group not retained")
		}
	})

	t.Run("replacement in progress holds other pools", func(t *testing.T) {
		g.observed[resource.Name(otherKey)] = nodeGroupState{name: "other", version: "1.33"}.composed()
		g.observed[resource.Name(newKey)] = nodeGroupState{name: "new", version: "1.34", state: "CREATING"}.composed()
		groups := generateNodeGroups(t, g)
		if _, ok := groups[oldKey]; !ok {
			t.Error("replaced node group dropped before the replacement settled")
		}
		if v := version(groups[otherKey]); v != "1.33" {
			t.Errorf("other pool rolled to %s during a replacement", v)
		}
	})

	t.Run("settled replacement drops the old group and holds the rest this round", func(t *testing.T) {
		g.observed[resource.Name(newKey)] = nodeGroupState{name: "new", version: "1.34"}.composed()
		groups := generateNodeGroups(t, g)
		if _, ok := groups[oldKey]; ok {
			t.Error("replaced node group kept after the replacement settled")
		}
		if v := version(groups[otherKey]); v != "1.33" {
			t.Errorf("other pool rolled to %s while the replaced group drains", v)
		}
	})

	t.Run("deleting node group holds the rest", func(t *testing.T) {
		delete(g.observed, resource.Name(oldKey))
		deleting := composed.New()
		now := metav1.Now()
		deleting.SetDeletionTimestamp(&now)
		g.required = map[string][]resource.Required{NodeGroupsKey: {{Resource: &unstructured.Unstructured{Object: deleting.Object}}}}
		groups := generateNodeGroups(t, g)
		if v := version(groups[otherKey]); v != "1.33" {
			t.Errorf("other pool rolled to %s while a node group drains", v)
		}
		g.required = nil
		groups = generateNodeGroups(t, g)
		if v := version(groups[otherKey]); v != "1.34" {
			t.Errorf("other pool = %s, want rolled once nothing drains", v)
		}
	})

	t.Run("node of a deleted node group holds the rest", func(t *testing.T) {
		g.required = map[string][]resource.Required{ZoneNodesKey: {zoneNode("test-zone-default", old.name, false)}}
		groups := generateNodeGroups(t, g)
		if v := version(groups[otherKey]); v != "1.33" {
			t.Errorf("other pool rolled to %s while the old nodes of a deleted group remain", v)
		}
		g.required = nil
	})
}

func zoneNode(zonePool, nodeGroup string, cordoned bool) resource.Required {
	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata": map[string]any{"name": "node", "labels": map[string]any{
			zonePoolAnnotation: zonePool,
			eksNodeGroupLabel:  nodeGroup,
		}},
		"spec": map[string]any{"unschedulable": cordoned},
	}}
	return resource.Required{Resource: node}
}

func TestDrainingPools(t *testing.T) {
	deleting := zoneNode("z-deleting", "group", false)
	now := metav1.Now()
	deleting.Resource.SetDeletionTimestamp(&now)
	nodes := []resource.Required{
		zoneNode("z-settled", "group", false),
		zoneNode("z-cordoned", "group", true),
		zoneNode("z-gone", "gone", false),
		deleting,
		{},
	}
	got := drainingPools(nodes, eksNodeGroupLabel, map[string]bool{"group": true})
	want := map[string]bool{"z-cordoned": true, "z-gone": true, "z-deleting": true}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("draining pools (-want +got):\n%s", diff)
	}
	got = drainingPools(nodes, "", nil)
	delete(want, "z-gone")
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("draining pools without node groups (-want +got):\n%s", diff)
	}
}

func TestDrainingPoolHoldsOtherPools(t *testing.T) {
	candidates := func() []nodePoolCandidate {
		var c []nodePoolCandidate
		for _, pool := range []string{"z-a", "z-b"} {
			c = append(c, nodePoolCandidate{key: pool, pool: pool, desired: rolloutDesired("1.35"),
				observed: nodeGroupState{name: pool, version: "1.34"}.object()})
		}
		return c
	}
	r := testRollout()
	r.draining = map[string]bool{"z-a": true}
	objs := map[string]client.Object{}
	r.apply(objs, candidates())
	if version(objs["z-a"]) != "1.35" || version(objs["z-b"]) != "1.34" {
		t.Errorf("a = %s, b = %s, want only the draining pool's own change", version(objs["z-a"]), version(objs["z-b"]))
	}

	r.draining = map[string]bool{"z-removed": true}
	objs = map[string]client.Object{}
	r.apply(objs, candidates())
	if version(objs["z-a"]) != "1.34" || version(objs["z-b"]) != "1.34" {
		t.Errorf("a = %s, b = %s, want both held while a removed pool drains", version(objs["z-a"]), version(objs["z-b"]))
	}
}

func TestRetainedNodeGroupFollowsPoolChanges(t *testing.T) {
	g := newRolloutAWSGenerator(poolWithSize("default", 5))
	retained, err := g.retainedNodeGroup(g.zone.Spec.Pools[0], nodeGroupState{name: "old", version: "1.33", amiType: "AL2_x86_64"}.object())
	if err != nil {
		t.Fatalf("retainedNodeGroup: %v", err)
	}
	forProvider, _, _ := unstructured.NestedMap(retained.Object, "spec", "forProvider")
	if forProvider["version"] != "1.33" || forProvider["amiType"] != "AL2_x86_64" {
		t.Errorf("frozen fields not kept: version %v amiType %v", forProvider["version"], forProvider["amiType"])
	}
	scaling := forProvider["scalingConfig"].([]any)[0].(map[string]any)
	if toInt64(scaling["maxSize"]) != 5 {
		t.Errorf("maxSize = %v, want the pool's 5", scaling["maxSize"])
	}
	if _, ok := forProvider["tags"].(map[string]any)["crossplane-kind"]; ok {
		t.Error("provider injected tag re-emitted")
	}
	if retained.GetName() != "old" {
		t.Errorf("name = %s", retained.GetName())
	}
}

func TestLaunchTemplateUpdateHoldsRollouts(t *testing.T) {
	launchTemplate := func(generation int64, observedGeneration float64, asyncReason string) resource.ObservedComposed {
		return resource.ObservedComposed{Resource: &composed.Unstructured{Unstructured: unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"generation": generation},
			"status": map[string]any{
				"atProvider": map[string]any{"latestVersion": float64(2)},
				"conditions": []any{
					map[string]any{"type": "Synced", "status": "True", "observedGeneration": observedGeneration},
					map[string]any{"type": "AsyncOperation", "status": "True", "reason": asyncReason},
				},
			},
		}}}}
	}
	tests := []struct {
		name        string
		other       resource.ObservedComposed
		wantVersion string
	}{
		{name: "other launch template settled", other: launchTemplate(2, 2, "Finished"), wantVersion: "2"},
		{name: "other launch template spec not observed yet", other: launchTemplate(2, 1, "Finished"), wantVersion: "1"},
		{name: "other launch template async update running", other: launchTemplate(2, 2, asyncOperationOngoing), wantVersion: "1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			other := testPool(nil)
			other.Name = "other"
			g := newRolloutAWSGenerator(testPool(nil), other)
			g.observed[resource.Name(GetLaunchTemplateKey("test-zone", "default"))] = launchTemplate(2, 2, "Finished")
			g.observed[resource.Name(GetLaunchTemplateKey("test-zone", "other"))] = tt.other
			g.observed[resource.Name(legacyKey("default"))] = nodeGroupState{name: "existing", version: "1.34"}.composed()
			ng := generateNodeGroups(t, g)[legacyKey("default")]
			launchTemplates, _, _ := unstructured.NestedSlice(ng.Object, "spec", "forProvider", "launchTemplate")
			if got := launchTemplates[0].(map[string]any)["version"]; got != tt.wantVersion {
				t.Errorf("launch template version = %v, want %s", got, tt.wantVersion)
			}
		})
	}
}

func TestNodeGroupsKeptWithoutLaunchTemplateVersion(t *testing.T) {
	key := legacyKey("default")
	tests := []struct {
		name           string
		pool           v1alpha1.Pool
		launchTemplate map[string]any
		wantKept       bool
	}{
		{name: "launch template not observed", pool: testPool(nil), wantKept: true},
		{name: "launch template without version", pool: testPool(nil), launchTemplate: map[string]any{"status": map[string]any{}}, wantKept: true},
		{name: "pool scaled to zero", pool: poolWithSize("default", 0), wantKept: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newRolloutAWSGenerator(tt.pool)
			delete(g.observed, resource.Name(GetLaunchTemplateKey("test-zone", "default")))
			if tt.launchTemplate != nil {
				g.observed[resource.Name(GetLaunchTemplateKey("test-zone", "default"))] = resource.ObservedComposed{
					Resource: &composed.Unstructured{Unstructured: unstructured.Unstructured{Object: tt.launchTemplate}},
				}
			}
			g.observed[resource.Name(key)] = nodeGroupState{name: "existing", version: "1.33"}.composed()
			_, kept := generateNodeGroups(t, g)[key]
			if kept != tt.wantKept {
				t.Errorf("kept = %v, want %v", kept, tt.wantKept)
			}
		})
	}
}

func TestNodeGroupsKeptWithUnresolvedSubnets(t *testing.T) {
	g := newRolloutAWSGenerator(testPool(nil))
	g.computeSubnets[0].Status.AtProvider.AvailabilityZone = nil
	g.observed[resource.Name(legacyKey("default"))] = nodeGroupState{name: "existing", version: "1.33"}.composed()
	groups := generateNodeGroups(t, g)
	if len(groups) != 1 || version(groups[legacyKey("default")]) != "1.33" {
		t.Errorf("expected the observed node group kept as is, got %v", keysOf(groups))
	}
}

func ociNodePool(nodeStates ...string) *unstructured.Unstructured {
	var nodes []any
	for _, state := range nodeStates {
		nodes = append(nodes, map[string]any{"state": state})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"generation": int64(1)},
		"spec":     map[string]any{"forProvider": map[string]any{"kubernetesVersion": "v1.36.4"}},
		"status": map[string]any{
			"atProvider": map[string]any{"kubernetesVersion": "v1.36.4", "state": nodePoolActiveState, "nodes": nodes},
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "True"},
				map[string]any{"type": "Synced", "status": "True", "observedGeneration": float64(1)},
			},
		},
	}}
}

func TestOCINodePoolSettledWithNodeStates(t *testing.T) {
	r := nodePoolRollout{log: logging.NewNopLogger(), fields: ociNodePoolRolloutFields,
		stateField: ociNodePoolStateField, nodesField: ociNodePoolNodesField}
	tests := map[string]struct {
		nodes []string
		want  bool
	}{
		"active":                  {nodes: []string{"ACTIVE"}, want: true},
		"cycled":                  {nodes: []string{"DELETED", "ACTIVE"}, want: true},
		"no nodes reported":       {want: true},
		"surge node creating":     {nodes: []string{"ACTIVE", "CREATING"}},
		"old node deleting":       {nodes: []string{"DELETING", "ACTIVE"}},
		"failing node":            {nodes: []string{"FAILING"}},
		"node updating in cycles": {nodes: []string{"UPDATING"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := r.isSettled(ociNodePool(tt.nodes...)); got != tt.want {
				t.Errorf("isSettled = %v, want %v", got, tt.want)
			}
		})
	}
}
