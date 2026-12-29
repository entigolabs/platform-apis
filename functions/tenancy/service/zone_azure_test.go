package service

import (
	"maps"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/crossplane/function-sdk-go/resource/composed"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/go-cmp/cmp"
	policyv1 "github.com/kyverno/api/api/policies.kyverno.io/v1"
	"google.golang.org/protobuf/types/known/structpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apiserver/pkg/cel/common"
	"k8s.io/apiserver/pkg/cel/mutation"
)

const azureClusterID = "/subscriptions/0/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/aks"

func azureSubnetID(name string) string {
	return "/subscriptions/0/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/" + name
}

func azureRequired() map[string][]resource.Required {
	obj := func(o map[string]any) resource.Required {
		return resource.Required{Resource: &unstructured.Unstructured{Object: o}}
	}
	subnet := func(name, subnetType string) resource.Required {
		return obj(map[string]any{
			"apiVersion": "network.azure.m.upbound.io/v1beta1", "kind": "Subnet",
			"metadata": map[string]any{
				"name": name, "namespace": "crossplane-azure", "labels": map[string]any{subnetTypeLabel: subnetType},
			},
			"status": map[string]any{"atProvider": map[string]any{"id": azureSubnetID(name)}},
		})
	}
	return map[string][]resource.Required{
		base.EnvironmentKey: {obj(map[string]any{
			"apiVersion": "apiextensions.crossplane.io/v1beta1",
			"kind":       "EnvironmentConfig",
			"metadata":   map[string]any{"name": "platform-apis-zone"},
			"data": map[string]any{
				"azureProvider":     "crossplane-azure",
				"argoCDNamespace":   "argocd",
				"cluster":           "aks",
				"computeSubnetType": "private",
				"podSecurity":       "baseline",
				"tags":              map[string]any{"env": "test"},
				"namespaceRole":     map[string]any{"rules": []any{}},
			},
		})},
		ClusterKey: {obj(map[string]any{
			"apiVersion": "containerservice.azure.m.upbound.io/v1beta1", "kind": "KubernetesCluster",
			"metadata": map[string]any{"name": "aks", "namespace": "crossplane-azure"},
			"status": map[string]any{"atProvider": map[string]any{
				"id": azureClusterID, "kubernetesVersion": "1.34",
				"defaultNodePool": map[string]any{"osSku": "AzureLinux"},
			}},
		})},
		// listed out of order: the pools take the first by name
		SubnetsKey: {subnet("private-1", "private"), subnet("public-0", "public"), subnet("private-0", "private")},
	}
}

func azureZone(pools ...v1alpha1.Pool) v1alpha1.Zone {
	return v1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.ZoneSpec{Pools: pools},
	}
}

func azurePool(name string, requirements ...v1alpha1.Requirement) v1alpha1.Pool {
	return v1alpha1.Pool{Name: name, Requirements: requirements}
}

func values(key string, values ...string) v1alpha1.Requirement {
	return v1alpha1.Requirement{Key: key, Values: values}
}

func value(key string, value intstr.IntOrString) v1alpha1.Requirement {
	return v1alpha1.Requirement{Key: key, Value: value}
}

func TestGenerateZoneObjectsAzure(t *testing.T) {
	zone := azureZone(
		azurePool("general", values("instance-type", "Standard_D4s_v5"), value("min-size", intstr.FromInt32(1)),
			value("max-size", intstr.FromInt32(3))),
		azurePool("off", values("instance-type", "Standard_D4s_v5"), value("max-size", intstr.FromInt32(0))),
	)
	zone.Spec.Namespaces = []v1alpha1.Namespace{{Name: "app"}}
	objs, err := GenerateZoneObjects(zone, azureRequired(), nil, logging.NewNopLogger(), apis.CloudProviderAzure, apis.Authz{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := objs[GetAzureNodePoolKey("off", false)]; ok {
		t.Error("a pool with max-size 0 must create no node pool")
	}
	np, ok := objs[GetAzureNodePoolKey("general", false)].(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("no node pool for pool general, objects: %v", keys(objs))
	}
	if np.GetKind() != "KubernetesClusterNodePool" || np.GetName() != "payments-general" || np.GetNamespace() != "crossplane-azure" {
		t.Errorf("node pool %s %s/%s", np.GetKind(), np.GetNamespace(), np.GetName())
	}
	ref, _, _ := unstructured.NestedStringMap(np.Object, "spec", "providerConfigRef")
	if diff := cmp.Diff(map[string]string{"kind": "ClusterProviderConfig", "name": "crossplane-azure"}, ref); diff != "" {
		t.Errorf("providerConfigRef (-want +got):\n%s", diff)
	}

	policy, ok := objs[GetMutatingPolicyKey("payments", "app")].(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("no nodeSelector policy for namespace app, objects: %v", keys(objs))
	}
	mutations, _, _ := unstructured.NestedSlice(policy.Object, "spec", "mutations")
	if len(mutations) != 2 || nestedString(mutations[1].(map[string]any), "jsonPatch", "expression") != tolerationsMutation([2]string{azureSpotTaintKey, azureSpotTaintValue}) {
		t.Errorf("the nodeSelector policy has no Spot toleration mutation: %v", mutations)
	}
}

func TestZoneObjectsOutsideAzureGetNoSpotToleration(t *testing.T) {
	zone := v1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: "team"}}
	g := zoneGenerator{zone: zone}
	if n := len(g.getMutatingPolicy("app", "").(*policyv1.MutatingPolicy).Spec.Mutations); n != 1 {
		t.Errorf("AWS and OCI policies have %d mutations, want 1", n)
	}
}

func TestGetAzureNodePool(t *testing.T) {
	tests := map[string]struct {
		pool     v1alpha1.Pool
		want     map[string]any
		wantName string
		wantErr  string
	}{
		"regular": {
			pool: azurePool("general", values("instance-type", "Standard_D4s_v5"),
				value("min-size", intstr.FromInt32(1)), value("max-size", intstr.FromInt32(3)),
				value("desired-size", intstr.FromInt32(2))),
			wantName: "paym53b80372",
			want: map[string]any{
				"kubernetesClusterId":      azureClusterID,
				"mode":                     "User",
				"vmSize":                   "Standard_D4s_v5",
				"autoScalingEnabled":       true,
				"minCount":                 float64(1),
				"maxCount":                 float64(3),
				"osSku":                    "AzureLinux",
				"orchestratorVersion":      "1.34",
				"vnetSubnetId":             azureSubnetID("private-0"),
				"temporaryNameForRotation": "payr53b80372",
				"upgradeSettings":          map[string]any{"maxSurge": "10%"},
				"nodeLabels": map[string]any{
					"tenancy.entigo.com/zone": "payments", "tenancy.entigo.com/zone-pool": "payments-general",
				},
				"tags": map[string]any{
					"env": "test", "tenancy.entigo.com-zone": "payments", "tenancy.entigo.com-zone-pool": "payments-general",
				},
			},
		},
		"spot in zones, max-size defaults to min-size": {
			pool: azurePool("general", values("instance-type", "Standard_D4s_v5"), value("capacity-type", intstr.FromString("SPOT")),
				values("zone", "3", "1", "1"), value("min-size", intstr.FromInt32(2))),
			wantName: "paymffd1812f",
			want: map[string]any{
				"kubernetesClusterId":      azureClusterID,
				"mode":                     "User",
				"vmSize":                   "Standard_D4s_v5",
				"autoScalingEnabled":       true,
				"minCount":                 float64(2),
				"maxCount":                 float64(2),
				"osSku":                    "AzureLinux",
				"orchestratorVersion":      "1.34",
				"vnetSubnetId":             azureSubnetID("private-0"),
				"temporaryNameForRotation": "payrffd1812f",
				"zones":                    []any{"1", "3"},
				"priority":                 "Spot",
				"evictionPolicy":           "Delete",
				"spotMaxPrice":             float64(-1),
				"nodeLabels": map[string]any{
					"tenancy.entigo.com/zone": "payments", "tenancy.entigo.com/zone-pool": "payments-general",
					azureSpotTaintKey: azureSpotTaintValue,
				},
				"nodeTaints": []any{"kubernetes.azure.com/scalesetpriority=spot:NoSchedule"},
				"tags": map[string]any{
					"env": "test", "tenancy.entigo.com-zone": "payments", "tenancy.entigo.com-zone-pool": "payments-general",
				},
			},
		},
		"no instance-type": {
			pool:    azurePool("general", value("min-size", intstr.FromInt32(1))),
			wantErr: "pool general: instance-type is required on Azure",
		},
		"several instance types": {
			pool:    azurePool("general", values("instance-type", "Standard_D4s_v5", "Standard_D8s_v5")),
			wantErr: "pool general: an AKS node pool takes exactly one instance-type",
		},
		"AWS requirement": {
			pool:    azurePool("general", values("instance-type", "Standard_D4s_v5"), value("ami-type", intstr.FromString("AL2023_x86_64"))),
			wantErr: "pool general: requirement ami-type is not supported on Azure",
		},
		"capacity-type in lower case": {
			pool:    azurePool("general", values("instance-type", "Standard_D4s_v5"), value("capacity-type", intstr.FromString("spot"))),
			wantErr: `pool general: capacity-type must have the value SPOT or ON_DEMAND, not "spot"`,
		},
		"capacity-type in values": {
			pool:    azurePool("general", values("instance-type", "Standard_D4s_v5"), values("capacity-type", "SPOT")),
			wantErr: `pool general: capacity-type must have the value SPOT or ON_DEMAND, not "0"`,
		},
		"zone in value": {
			pool:    azurePool("general", values("instance-type", "Standard_D4s_v5"), value("zone", intstr.FromString("1"))),
			wantErr: "pool general: requirement zone needs values",
		},
		"max-size in values": {
			pool:    azurePool("general", values("instance-type", "Standard_D4s_v5"), values("max-size", "5")),
			wantErr: "pool general: requirement max-size needs a value, not values",
		},
		"min-size 0 without max-size": {
			pool:    azurePool("general", values("instance-type", "Standard_D4s_v5"), value("min-size", intstr.FromInt32(0))),
			wantErr: "pool general: min-size 0 needs a max-size",
		},
		"negative max-size": {
			pool:    azurePool("general", values("instance-type", "Standard_D4s_v5"), value("max-size", intstr.FromInt32(-5))),
			wantErr: "pool general: requirement max-size can't be negative",
		},
		"min-size above max-size": {
			pool: azurePool("general", values("instance-type", "Standard_D4s_v5"), value("min-size", intstr.FromInt32(5)),
				value("max-size", intstr.FromInt32(2))),
			wantErr: "pool general: min-size 5 is greater than max-size 2",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g, err := newAzureZoneGenerator(azureGenerator(azureZone(tc.pool)))
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := g.getNodePoolCandidate(tc.pool)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			np := candidate.desired
			forProvider, _, _ := unstructured.NestedMap(np.Object, "spec", "forProvider")
			if diff := cmp.Diff(tc.want, forProvider); diff != "" {
				t.Errorf("forProvider (-want +got):\n%s", diff)
			}
			if got := np.GetAnnotations()[externalNameAnnotation]; got != tc.wantName {
				t.Errorf("external name = %q, want %s", got, tc.wantName)
			}
			// "*" would let the provider fill in spec fields, which the rollout takes for removed ones
			policies, _, _ := unstructured.NestedStringSlice(np.Object, "spec", "managementPolicies")
			if diff := cmp.Diff([]string{"Observe", "Create", "Update", "Delete"}, policies); diff != "" {
				t.Errorf("managementPolicies (-want +got):\n%s", diff)
			}
			nodeCount, _, _ := unstructured.NestedFloat64(np.Object, "spec", "initProvider", "nodeCount")
			if nodeCount != tc.want["minCount"] {
				t.Errorf("initProvider.nodeCount = %v, want minCount %v", nodeCount, tc.want["minCount"])
			}
		})
	}
}

func TestAzureNodePoolWithoutComputeSubnetFails(t *testing.T) {
	required := azureRequired()
	delete(required, SubnetsKey)
	pool := azurePool("general", values("instance-type", "Standard_D4s_v5"))
	common := azureGenerator(azureZone(pool))
	common.required = required
	g, err := newAzureZoneGenerator(common)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.getNodePoolCandidate(pool); err == nil || err.Error() != "pool general: no private subnets observed" {
		t.Errorf("error = %v", err)
	}
}

// The name of every existing AKS pool is derived by this rule: a change to it replaces them all.
func TestAzureNodePoolNames(t *testing.T) {
	valid := regexp.MustCompile(`^[a-z][a-z0-9]{0,11}$`)
	for zonePool, want := range map[string][2]string{
		"payments-general": {"paym53b80372", "payr53b80372"},
		"a-b":              {"abd44362d6", "abrd44362d6"},
		"9lives-default":   {"z9li14568996", "z9lr14568996"},
		"team-spot":        {"team5e50c57e", "tear5e50c57e"},
	} {
		got := [2]string{getAzureNodePoolName(zonePool), getAzureNodePoolRotationName(zonePool)}
		if got != want {
			t.Errorf("%s: names %v, want %v", zonePool, got, want)
		}
		for _, name := range got {
			if !valid.MatchString(name) {
				t.Errorf("%s: %q is not a valid AKS node pool name", zonePool, name)
			}
		}
	}
}

func TestTaintZoneNodes(t *testing.T) {
	g := azureGenerator(azureZone())
	g.env.TaintZoneNodes = true
	mutations := g.getMutatingPolicy("app", "").(*policyv1.MutatingPolicy).Spec.Mutations
	if len(mutations) != 2 || !strings.Contains(mutations[1].JSONPatch.Expression, `key: "tenancy.entigo.com/zone"`) {
		t.Errorf("the nodeSelector policy has no Zone toleration mutation: %v", mutations)
	}
	g.env.OCIProvider, g.env.SecurityGroup = "oci", "nsg"
	if err := g.env.ValidateFor(apis.CloudProviderOCI, apis.Authz{}); err == nil || !strings.Contains(err.Error(), "taintZoneNodes") {
		t.Errorf("OCI must refuse taintZoneNodes, got %v", err)
	}
}

func TestTolerationsMutation(t *testing.T) {
	zone := map[string]any{"key": "tenancy.entigo.com/zone", "operator": "Equal", "value": "team", "effect": "NoSchedule"}
	otherZone := map[string]any{"key": "tenancy.entigo.com/zone", "operator": "Equal", "value": "other", "effect": "NoSchedule"}
	anyZone := map[string]any{"key": "tenancy.entigo.com/zone", "operator": "Exists"}
	spot := map[string]any{"key": azureSpotTaintKey, "operator": "Equal", "value": azureSpotTaintValue, "effect": "NoSchedule"}
	other := map[string]any{"key": "dedicated", "operator": "Exists"}
	tests := map[string]struct {
		tolerations []any
		want        []any
	}{
		"no tolerations":    {want: []any{zone, spot}},
		"other toleration":  {tolerations: []any{other}, want: []any{other, zone, spot}},
		"already tolerated": {tolerations: []any{other, spot, zone}, want: []any{other, spot, zone}},
		"one tolerated":     {tolerations: []any{spot}, want: []any{spot, zone}},
		"key tolerated":     {tolerations: []any{anyZone}, want: []any{anyZone, spot}},
		"other zone":        {tolerations: []any{otherZone}, want: []any{otherZone, zone, spot}},
	}
	env, err := cel.NewEnv(
		common.ResolverEnvOption(&mutation.DynamicTypeResolver{}),
		cel.Variable("object", cel.DynType),
	)
	if err != nil {
		t.Fatalf("cel env: %v", err)
	}
	ast, iss := env.Compile(tolerationsMutation(
		[2]string{"tenancy.entigo.com/zone", "team"}, [2]string{azureSpotTaintKey, azureSpotTaintValue}))
	if iss.Err() != nil {
		t.Fatalf("compile: %v", iss.Err())
	}
	prg, err := env.Program(ast)
	if err != nil {
		t.Fatalf("program: %v", err)
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			spec := map[string]any{}
			if tc.tolerations != nil {
				spec["tolerations"] = tc.tolerations
			}
			var out ref.Val
			out, _, err = prg.Eval(map[string]any{"object": map[string]any{"spec": spec}})
			if err != nil {
				t.Fatalf("eval: %v", err)
			}
			patches, err := out.ConvertToNative(reflect.TypeFor[[]*mutation.JSONPatchVal]())
			if err != nil {
				t.Fatalf("convert patches: %v", err)
			}
			got := append([]any{}, tc.tolerations...)
			for _, p := range patches.([]*mutation.JSONPatchVal) {
				native, err := p.Val.ConvertToNative(reflect.TypeFor[*structpb.Value]())
				if err != nil {
					t.Fatalf("patch value: %v", err)
				}
				value := native.(*structpb.Value).AsInterface()
				switch p.Path {
				case "/spec/tolerations":
					got = value.([]any)
				case "/spec/tolerations/-":
					got = append(got, value)
				default:
					t.Fatalf("unexpected patch path %s", p.Path)
				}
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("tolerations after mutation (-want +got):\n%s", diff)
			}
		})
	}
}

func azureGenerator(zone v1alpha1.Zone) zoneGenerator {
	required := azureRequired()
	env, err := GetEnvironment(required)
	if err != nil {
		panic(err)
	}
	return zoneGenerator{
		log:             logging.NewNopLogger(),
		zone:            zone,
		required:        required,
		env:             env,
		zoneAnnotations: map[string]string{base.TenancyZoneLabel: zone.Name},
	}
}

// azureObserved gives the node pools of a Zone with these pools as AKS reports them once they are settled.
func azureObserved(t *testing.T, pools ...v1alpha1.Pool) map[resource.Name]resource.ObservedComposed {
	t.Helper()
	observed := map[resource.Name]resource.ObservedComposed{}
	for key, np := range azureNodePools(t, azureRequired(), nil, pools...) {
		atProvider, _, _ := unstructured.NestedMap(np.Object, "spec", "forProvider")
		atProvider["nodeCount"] = float64(2)
		np.Object["status"] = map[string]any{"atProvider": atProvider, "conditions": []any{
			map[string]any{"type": "Ready", "status": "True"},
			map[string]any{"type": "Synced", "status": "True"},
		}}
		observed[resource.Name(key)] = resource.ObservedComposed{Resource: &composed.Unstructured{Unstructured: *np}}
	}
	return observed
}

func azureNode(zonePool, nodePoolName, ready string) resource.Required {
	return resource.Required{Resource: &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"labels": map[string]any{azureNodePoolLabel: nodePoolName, zonePoolAnnotation: zonePool}},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}},
	}}}
}

// azureNodes returns a Ready node for each node pool.
func azureNodes(observed map[resource.Name]resource.ObservedComposed) []resource.Required {
	nodes := []resource.Required{}
	for _, np := range observed {
		nodes = append(nodes, azureNode(strings.TrimSuffix(np.Resource.GetName(), ".spot"), np.Resource.GetAnnotations()[externalNameAnnotation], "True"))
	}
	return nodes
}

func azureNodePools(t *testing.T, required map[string][]resource.Required, observed map[resource.Name]resource.ObservedComposed,
	pools ...v1alpha1.Pool) map[string]*unstructured.Unstructured {
	t.Helper()
	objs, err := GenerateZoneObjects(azureZone(pools...), required, observed, logging.NewNopLogger(), apis.CloudProviderAzure, apis.Authz{})
	if err != nil {
		t.Fatal(err)
	}
	nodePools := map[string]*unstructured.Unstructured{}
	for key, obj := range objs {
		if np, ok := obj.(*unstructured.Unstructured); ok && np.GetKind() == "KubernetesClusterNodePool" {
			nodePools[key] = np
		}
	}
	return nodePools
}

func TestAzureNodePoolsRollOneAtATime(t *testing.T) {
	before := []v1alpha1.Requirement{values("instance-type", "Standard_D2s_v6"), values("zone", "1", "2", "3")}
	cluster := func(field []string, value string) func(map[string][]resource.Required) {
		return func(required map[string][]resource.Required) {
			_ = unstructured.SetNestedField(required[ClusterKey][0].Resource.Object, value, append([]string{"status", "atProvider"}, field...)...)
		}
	}
	tests := map[string]struct {
		field  string
		after  []v1alpha1.Requirement
		change func(map[string][]resource.Required)
	}{
		"VM size":            {field: "vmSize", after: []v1alpha1.Requirement{values("instance-type", "Standard_D4s_v6"), before[1]}},
		"fewer zones":        {field: "zones", after: []v1alpha1.Requirement{before[0], values("zone", "1")}},
		"zones removed":      {field: "zones", after: before[:1]},
		"Kubernetes version": {field: "orchestratorVersion", after: before, change: cluster([]string{"kubernetesVersion"}, "1.35")},
		"OS SKU":             {field: "osSku", after: before, change: cluster([]string{"defaultNodePool", "osSku"}, "Ubuntu")},
		"subnet type": {field: "vnetSubnetId", after: before, change: func(required map[string][]resource.Required) {
			for _, subnet := range required[SubnetsKey] {
				labels := map[string]string{subnetTypeLabel: "private"}
				if subnet.Resource.GetLabels()[subnetTypeLabel] == "private" {
					labels[subnetTypeLabel] = "control"
				}
				subnet.Resource.SetLabels(labels)
			}
		}},
	}
	firstKey, secondKey := GetAzureNodePoolKey("first", false), GetAzureNodePoolKey("second", false)
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			required := azureRequired()
			if tt.change != nil {
				tt.change(required)
			}
			first, second := azurePool("first", tt.after...), azurePool("second", tt.after...)
			field := func(np *unstructured.Unstructured) any {
				v, _, _ := unstructured.NestedFieldNoCopy(np.Object, "spec", "forProvider", tt.field)
				return v
			}
			observed := azureObserved(t, azurePool("first", before...), azurePool("second", before...))
			required[ZoneNodesKey] = azureNodes(observed)
			oldValue := field(&observed[resource.Name(firstKey)].Resource.Unstructured)

			pools := azureNodePools(t, required, observed, first, second)
			newValue := field(pools[firstKey])
			if cmp.Equal(oldValue, newValue) {
				t.Fatalf("the first pool keeps %s %v", tt.field, oldValue)
			}
			if got := field(pools[secondKey]); !cmp.Equal(oldValue, got) {
				t.Errorf("both pools changed: second has %s %v", tt.field, got)
			}

			// the first pool has its new spec, and AKS still reports the old value
			rolling := &observed[resource.Name(firstKey)].Resource.Unstructured
			rolling.Object["spec"] = pools[firstKey].Object["spec"]
			pools = azureNodePools(t, required, observed, first, second)
			if got := field(pools[secondKey]); !cmp.Equal(oldValue, got) {
				t.Errorf("second pool changed while the first is rolling: %s %v", tt.field, got)
			}

			if newValue == nil {
				unstructured.RemoveNestedField(rolling.Object, "status", "atProvider", tt.field)
			} else {
				_ = unstructured.SetNestedField(rolling.Object, newValue, "status", "atProvider", tt.field)
			}
			withoutFirst := maps.Clone(required)
			withoutFirst[ZoneNodesKey] = azureNodes(map[resource.Name]resource.ObservedComposed{"": observed[resource.Name(secondKey)]})
			pools = azureNodePools(t, withoutFirst, observed, first, second)
			if got := field(pools[secondKey]); !cmp.Equal(oldValue, got) {
				t.Errorf("second pool changed while the first has no nodes: %s %v", tt.field, got)
			}

			pools = azureNodePools(t, required, observed, first, second)
			if got := field(pools[secondKey]); !cmp.Equal(newValue, got) {
				t.Errorf("second pool has %s %v after the first finished, want %v", tt.field, got, newValue)
			}
		})
	}
}

func TestAzureNodePoolHeldWhileAnotherDrains(t *testing.T) {
	size := func(size string) v1alpha1.Requirement { return values("instance-type", size) }
	observed := azureObserved(t, azurePool("first", size("Standard_D2s_v6")), azurePool("second", size("Standard_D2s_v6")))
	required := azureRequired()
	required[ZoneNodesKey] = append(azureNodes(observed), resource.Required{Resource: &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "node", "labels": map[string]any{zonePoolAnnotation: "payments-first"}},
		"spec":     map[string]any{"unschedulable": true},
	}}})
	pools := azureNodePools(t, required, observed, azurePool("first", size("Standard_D2s_v6")), azurePool("second", size("Standard_D4s_v6")))
	if got := nestedString(pools[GetAzureNodePoolKey("second", false)].Object, "spec", "forProvider", "vmSize"); got != "Standard_D2s_v6" {
		t.Errorf("second pool changed to %s while a node of the first is drained", got)
	}
}

func TestAzureNodePoolHeldUntilAnotherIsUpgraded(t *testing.T) {
	size := values("instance-type", "Standard_D2s_v6")
	firstKey, secondKey := GetAzureNodePoolKey("first", false), GetAzureNodePoolKey("second", false)
	required := azureRequired()
	_ = unstructured.SetNestedField(required[ClusterKey][0].Resource.Object, "1.35", "status", "atProvider", "kubernetesVersion")
	observed := azureObserved(t, azurePool("first", size), azurePool("second", size))
	// the provider restarted during the upgrade of the first pool, and reports the new version
	first := observed[resource.Name(firstKey)].Resource
	for _, path := range [][]string{{"spec", "forProvider", "orchestratorVersion"}, {"status", "atProvider", "orchestratorVersion"}} {
		_ = unstructured.SetNestedField(first.Object, "1.35", path...)
	}
	node := func(key, kubelet string) resource.Required {
		np := observed[resource.Name(key)].Resource
		n := azureNode(np.GetName(), np.GetAnnotations()[externalNameAnnotation], "True")
		_ = unstructured.SetNestedField(n.Resource.Object, kubelet, "status", "nodeInfo", "kubeletVersion")
		return n
	}
	for name, tt := range map[string]struct {
		kubelet string
		marked  bool
		want    string
	}{
		"a node left on the old version":      {kubelet: "v1.34.9", want: "1.34"},
		"a node AKS marks as being upgraded":  {kubelet: "v1.35.2", marked: true, want: "1.34"},
		"every node upgraded and none marked": {kubelet: "v1.35.2", want: "1.35"},
	} {
		last := node(firstKey, tt.kubelet)
		if tt.marked {
			last.Resource.SetAnnotations(map[string]string{azureScaleDownDisabledReason: azureUpgradeReason})
		}
		required[ZoneNodesKey] = []resource.Required{node(firstKey, "v1.35.2"), last, node(secondKey, "v1.34.9")}
		pools := azureNodePools(t, required, observed, azurePool("first", size), azurePool("second", size))
		if got := nestedString(pools[secondKey].Object, "spec", "forProvider", "orchestratorVersion"); got != tt.want {
			t.Errorf("%s in the first pool: the second has version %s, want %s", name, got, tt.want)
		}
	}
}

func TestAzureCapacityTypeChangeReplacesNodePool(t *testing.T) {
	// the VM size changes in the same edit, which must not reach the old node pool
	pool := func(capacityType, vmSize string) v1alpha1.Pool {
		return azurePool("general", values("instance-type", vmSize), value("capacity-type", intstr.FromString(capacityType)),
			value("min-size", intstr.FromInt32(1)), value("max-size", intstr.FromInt32(3)))
	}
	for name, tt := range map[string]struct{ from, to string }{
		"to Spot": {from: "ON_DEMAND", to: "SPOT"}, "from Spot": {from: "SPOT", to: "ON_DEMAND"},
	} {
		t.Run(name, func(t *testing.T) {
			oldKey, newKey := GetAzureNodePoolKey("general", tt.from == "SPOT"), GetAzureNodePoolKey("general", tt.to == "SPOT")
			before, after := pool(tt.from, "Standard_D2s_v6"), pool(tt.to, "Standard_D4s_v6")
			observed, replacement := azureObserved(t, before), azureObserved(t, after)[resource.Name(newKey)]
			node := func(of resource.ObservedComposed, ready string) resource.Required {
				return azureNode("payments-general", of.Resource.GetAnnotations()[externalNameAnnotation], ready)
			}
			required := azureRequired()
			required[ZoneNodesKey] = []resource.Required{node(observed[resource.Name(oldKey)], "True")}

			pools := azureNodePools(t, required, observed, after)
			if len(pools) != 2 || pools[oldKey] == nil || pools[newKey] == nil {
				t.Fatalf("want the old node pool and its replacement, got %v", keysOf(pools))
			}
			if pools[oldKey].GetName() == pools[newKey].GetName() ||
				pools[oldKey].GetAnnotations()[externalNameAnnotation] == pools[newKey].GetAnnotations()[externalNameAnnotation] {
				t.Error("the replacement has the name of the node pool it replaces")
			}
			oldSpec, _, _ := unstructured.NestedMap(pools[oldKey].Object, "spec", "forProvider")
			wantSpec, _, _ := unstructured.NestedMap(observed[resource.Name(oldKey)].Resource.Object, "spec", "forProvider")
			if diff := cmp.Diff(wantSpec, oldSpec); diff != "" {
				t.Errorf("the old node pool changed (-want +got):\n%s", diff)
			}

			// AKS has the replacement, but no Ready node in it
			observed[resource.Name(newKey)] = replacement
			for _, nodes := range [][]resource.Required{nil, {node(replacement, "False")}} {
				waiting := azureRequired()
				waiting[ZoneNodesKey] = append(nodes, required[ZoneNodesKey]...)
				pools = azureNodePools(t, waiting, observed, after)
				if len(pools) != 2 {
					t.Errorf("want the old node pool kept until the replacement has a Ready node, got %v", keysOf(pools))
				}
				if count, _, _ := unstructured.NestedFloat64(pools[newKey].Object, "spec", "initProvider", "nodeCount"); count != 2 {
					t.Errorf("the replacement starts with %v nodes, want the 2 it takes over", count)
				}
			}

			// the old node pool is being rotated, so its nodes are in the temporary one
			rotating := azureRequired()
			temporaryName := nestedString(observed[resource.Name(oldKey)].Resource.Object, "spec", "forProvider", "temporaryNameForRotation")
			rotating[ZoneNodesKey] = []resource.Required{azureNode("payments-general", temporaryName, "True")}
			for name, required := range map[string]map[string][]resource.Required{"in the temporary pool": rotating, "not read yet": azureRequired()} {
				if pools = azureNodePools(t, required, observed, after); len(pools) != 2 {
					t.Errorf("nodes %s: want the old node pool kept, got %v", name, keysOf(pools))
				}
			}

			required[ZoneNodesKey] = append(required[ZoneNodesKey], node(replacement, "True"))
			pools = azureNodePools(t, required, observed, after)
			if len(pools) != 1 || pools[newKey] == nil {
				t.Errorf("want only the replacement once it has a Ready node, got %v", keysOf(pools))
			}
		})
	}
}

func TestAzureEmptyNodePoolIsReplacedWithoutNodes(t *testing.T) {
	pool := func(capacityType string) v1alpha1.Pool {
		return azurePool("general", values("instance-type", "Standard_D2s_v6"), value("capacity-type", intstr.FromString(capacityType)))
	}
	observed := azureObserved(t, pool("ON_DEMAND"))
	maps.Copy(observed, azureObserved(t, pool("SPOT")))
	required := azureRequired()
	required[ZoneNodesKey] = []resource.Required{}
	pools := azureNodePools(t, required, observed, pool("SPOT"))
	if len(pools) != 1 || pools[GetAzureNodePoolKey("general", true)] == nil {
		t.Errorf("want only the replacement of a node pool without nodes, got %v", keysOf(pools))
	}
}

func TestAzureCapacityTypeChangesOneAtATime(t *testing.T) {
	pool := func(name, capacityType string) v1alpha1.Pool {
		return azurePool(name, values("instance-type", "Standard_D2s_v6"), value("capacity-type", intstr.FromString(capacityType)))
	}
	observed := azureObserved(t, pool("first", "ON_DEMAND"), pool("second", "ON_DEMAND"))
	required := azureRequired()
	required[ZoneNodesKey] = azureNodes(observed)
	pools := azureNodePools(t, required, observed, pool("first", "SPOT"), pool("second", "SPOT"))
	if len(pools) != 3 || pools[GetAzureNodePoolKey("first", true)] == nil {
		t.Errorf("want both node pools and the first one's replacement, got %v", keysOf(pools))
	}
}

func TestAzureReplacementStartsWithANode(t *testing.T) {
	pool := func(capacityType string) v1alpha1.Pool {
		return azurePool("general", values("instance-type", "Standard_D2s_v6"), value("capacity-type", intstr.FromString(capacityType)),
			value("min-size", intstr.FromInt32(0)), value("max-size", intstr.FromInt32(3)))
	}
	// the pool scaled up from 0 after the provider last read its node count
	observed := azureObserved(t, pool("ON_DEMAND"))
	_ = unstructured.SetNestedField(observed[resource.Name(GetAzureNodePoolKey("general", false))].Resource.Object, float64(0), "status", "atProvider", "nodeCount")
	required := azureRequired()
	required[ZoneNodesKey] = azureNodes(observed)
	replacement := azureNodePools(t, required, observed, pool("SPOT"))[GetAzureNodePoolKey("general", true)]
	if count, _, _ := unstructured.NestedFloat64(replacement.Object, "spec", "initProvider", "nodeCount"); count != 1 {
		t.Errorf("the replacement starts with %v nodes, want 1", count)
	}
}

func TestAzureEmptyNodePoolsChangeTogether(t *testing.T) {
	pool := func(name, size, capacityType string) v1alpha1.Pool {
		return azurePool(name, values("instance-type", size), value("capacity-type", intstr.FromString(capacityType)))
	}
	observed := azureObserved(t, pool("first", "wrong", "ON_DEMAND"), pool("second", "wrong", "ON_DEMAND"))
	for _, np := range observed {
		np.Resource.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Synced", "status": "False"}}}
	}
	for _, capacityType := range []string{"ON_DEMAND", "SPOT"} {
		changed := func(required map[string][]resource.Required) int {
			pools, n := azureNodePools(t, required, observed, pool("first", "right", capacityType), pool("second", "right", capacityType)), 0
			for _, name := range []string{"first", "second"} {
				np := pools[GetAzureNodePoolKey(name, capacityType == "SPOT")]
				if np != nil && nestedString(np.Object, "spec", "forProvider", "vmSize") == "right" {
					n++
				}
			}
			return n
		}
		required := azureRequired()
		if n := changed(required); n != 0 {
			t.Errorf("%s: %d pools changed before the nodes are read", capacityType, n)
		}
		required[ZoneNodesKey] = []resource.Required{}
		if n := changed(required); n != 2 {
			t.Errorf("%s: %d of 2 pools without nodes took the corrected size", capacityType, n)
		}
	}
}

func TestAzureNodePoolHeldWhileAnotherIsDeleted(t *testing.T) {
	size := func(size string) v1alpha1.Requirement { return values("instance-type", size) }
	required := azureRequired()
	required[NodeGroupsKey] = []resource.Required{{Resource: &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "payments-first", "deletionTimestamp": "2026-01-01T00:00:00Z"},
	}}}}
	observed := azureObserved(t, azurePool("second", size("Standard_D2s_v6")))
	required[ZoneNodesKey] = azureNodes(observed)
	pools := azureNodePools(t, required, observed, azurePool("second", size("Standard_D4s_v6")))
	if got := nestedString(pools[GetAzureNodePoolKey("second", false)].Object, "spec", "forProvider", "vmSize"); got != "Standard_D2s_v6" {
		t.Errorf("the pool changed to %s while another node pool is being deleted", got)
	}
}

func TestAzureNodePoolKeepsItsSubnet(t *testing.T) {
	pool := azurePool("general", values("instance-type", "Standard_D2s_v6"))
	key := GetAzureNodePoolKey("general", false)
	subnet := func(required map[string][]resource.Required) string {
		np := azureNodePools(t, required, azureObserved(t, pool), pool)[key]
		return nestedString(np.Object, "spec", "forProvider", "vnetSubnetId")
	}
	noStatus := azureRequired()
	for _, s := range noStatus[SubnetsKey] {
		if s.Resource.GetName() == "private-0" {
			delete(s.Resource.Object, "status")
		}
	}
	missing := azureRequired()
	missing[SubnetsKey] = missing[SubnetsKey][:2]
	for name, required := range map[string]map[string][]resource.Required{"no status": noStatus, "missing": missing} {
		if got := subnet(required); got != azureSubnetID("private-0") {
			t.Errorf("subnet observer %s: pool moves to %s", name, got)
		}
	}
}

func TestAzureReplacementStaysInTheSubnet(t *testing.T) {
	size := values("instance-type", "Standard_D2s_v6")
	observed := azureObserved(t, azurePool("general", size))
	old := observed[resource.Name(GetAzureNodePoolKey("general", false))].Resource.Object
	for _, path := range [][]string{{"spec", "forProvider", "vnetSubnetId"}, {"status", "atProvider", "vnetSubnetId"}} {
		_ = unstructured.SetNestedField(old, azureSubnetID("private-1"), path...)
	}
	spot := azurePool("general", size, value("capacity-type", intstr.FromString("SPOT")))
	replacement := azureNodePools(t, azureRequired(), observed, spot)[GetAzureNodePoolKey("general", true)]
	if got := nestedString(replacement.Object, "spec", "forProvider", "vnetSubnetId"); got != azureSubnetID("private-1") {
		t.Errorf("the replacement is in %s", got)
	}
}

func TestAzureSubnetIDsDifferingInCaseAreTheSame(t *testing.T) {
	pool := azurePool("general", values("instance-type", "Standard_D2s_v6"))
	required := azureRequired()
	for _, s := range required[SubnetsKey] {
		if s.Resource.GetName() == "private-0" {
			s.Resource.SetLabels(map[string]string{subnetTypeLabel: "control"})
			_ = unstructured.SetNestedField(s.Resource.Object, strings.ToUpper(azureSubnetID("private-0")), "status", "atProvider", "id")
		}
	}
	np := azureNodePools(t, required, azureObserved(t, pool), pool)[GetAzureNodePoolKey("general", false)]
	if got := nestedString(np.Object, "spec", "forProvider", "vnetSubnetId"); got != azureSubnetID("private-1") {
		t.Errorf("the pool stays in %s, whose type changed", got)
	}
}

func TestAzureNodePoolWithoutClusterStatusFails(t *testing.T) {
	required := azureRequired()
	delete(required[ClusterKey][0].Resource.Object, "status")
	_, err := GenerateZoneObjects(azureZone(azurePool("general", values("instance-type", "Standard_D2s_v6"))), required, nil,
		logging.NewNopLogger(), apis.CloudProviderAzure, apis.Authz{})
	if err == nil || !strings.Contains(err.Error(), "cluster aks has no ID, Kubernetes version or OS SKU in its status yet") {
		t.Errorf("error = %v", err)
	}
}

func TestAzureRotationNameDiffersFromPoolName(t *testing.T) {
	// the 4th letter is the one the rotation name replaces
	for _, zonePool := range []string{"azure-default", "azurt-default", "team-default", "a-r", "r-r", "1-r"} {
		name, rotation := getAzureNodePoolName(zonePool), getAzureNodePoolRotationName(zonePool)
		if name == rotation {
			t.Errorf("%s: pool and temporary pool are both named %s", zonePool, name)
		}
		if len(rotation) > azureNodePoolNameMaxLength {
			t.Errorf("%s: temporary pool name %s is longer than %d", zonePool, rotation, azureNodePoolNameMaxLength)
		}
	}
}
