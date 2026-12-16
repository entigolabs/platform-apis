package service

import (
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
	objs, err := GenerateZoneObjects(zone, azureRequired(), nil, logging.NewNopLogger(), apis.CloudProviderAzure, apis.Authz{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := objs[GetAzureNodePoolKey("off")]; ok {
		t.Error("a pool with max-size 0 must create no node pool")
	}
	np, ok := objs[GetAzureNodePoolKey("general")].(*unstructured.Unstructured)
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

	// the nodeSelector policy of every Zone namespace also tolerates the Spot taint on Azure
	for _, obj := range objs {
		if policy, ok := obj.(*policyv1.MutatingPolicy); ok && strings.HasSuffix(policy.Name, "-add-nodeselector") {
			mutations := policy.Spec.Mutations
			if len(mutations) != 2 || mutations[1].JSONPatch.Expression != spotTolerationMutation {
				t.Errorf("policy %s has no Spot toleration mutation", policy.Name)
			}
		}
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
		pool    v1alpha1.Pool
		want    map[string]any
		wantErr string
	}{
		"regular": {
			pool: azurePool("general", values("instance-type", "Standard_D4s_v5"),
				value("min-size", intstr.FromInt32(1)), value("max-size", intstr.FromInt32(3)),
				value("desired-size", intstr.FromInt32(2))),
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
				"temporaryNameForRotation": "payr53b80372",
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
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g, err := newAzureZoneGenerator(azureGenerator(azureZone(tc.pool)))
			if err != nil {
				t.Fatal(err)
			}
			np, err := g.getNodePool(tc.pool)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			forProvider, _, _ := unstructured.NestedMap(np.Object, "spec", "forProvider")
			if diff := cmp.Diff(tc.want, forProvider); diff != "" {
				t.Errorf("forProvider (-want +got):\n%s", diff)
			}
			if got := np.GetAnnotations()[externalNameAnnotation]; got != "paym53b80372" {
				t.Errorf("external name = %q, want paym53b80372", got)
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
	if _, err := g.getNodePool(pool); err == nil || err.Error() != "pool general: no private subnets observed" {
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

func TestSpotTolerationMutation(t *testing.T) {
	spot := map[string]any{"key": azureSpotTaintKey, "operator": "Equal", "value": azureSpotTaintValue, "effect": "NoSchedule"}
	other := map[string]any{"key": "dedicated", "operator": "Exists"}
	tests := map[string]struct {
		tolerations []any
		want        []any
	}{
		"no tolerations":    {want: []any{spot}},
		"other toleration":  {tolerations: []any{other}, want: []any{other, spot}},
		"already tolerated": {tolerations: []any{other, spot}, want: []any{other, spot}},
	}
	env, err := cel.NewEnv(
		common.ResolverEnvOption(&mutation.DynamicTypeResolver{}),
		cel.Variable("object", cel.DynType),
	)
	if err != nil {
		t.Fatalf("cel env: %v", err)
	}
	ast, iss := env.Compile(spotTolerationMutation)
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

func TestAzureNodePoolsRollOneAtATime(t *testing.T) {
	const oldSize, newSize = "Standard_D2s_v6", "Standard_D4s_v6"
	// specSize is the size the pool was last told to take, runningSize the one its nodes have
	type observedPool struct{ specSize, runningSize string }
	tests := map[string]struct {
		first, second         observedPool
		wantFirst, wantSecond string
	}{
		"both pools changed": {
			first: observedPool{oldSize, oldSize}, second: observedPool{oldSize, oldSize},
			wantFirst: newSize, wantSecond: oldSize,
		},
		"first pool rolling": {
			first: observedPool{newSize, oldSize}, second: observedPool{oldSize, oldSize},
			wantFirst: newSize, wantSecond: oldSize,
		},
		"first pool finished": {
			first: observedPool{newSize, newSize}, second: observedPool{oldSize, oldSize},
			wantFirst: newSize, wantSecond: newSize,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pool := func(name, size string) v1alpha1.Pool {
				return azurePool(name, values("instance-type", size), values("zone", "1", "2", "3"))
			}
			observed := map[resource.Name]resource.ObservedComposed{}
			for name, state := range map[string]observedPool{"first": tt.first, "second": tt.second} {
				objs, err := GenerateZoneObjects(azureZone(pool(name, state.specSize)), azureRequired(), nil,
					logging.NewNopLogger(), apis.CloudProviderAzure, apis.Authz{})
				if err != nil {
					t.Fatal(err)
				}
				np := objs[GetAzureNodePoolKey(name)].(*unstructured.Unstructured)
				atProvider, _, _ := unstructured.NestedMap(np.Object, "spec", "forProvider")
				atProvider["vmSize"] = state.runningSize
				np.Object["status"] = map[string]any{"atProvider": atProvider, "conditions": []any{
					map[string]any{"type": "Ready", "status": "True"},
					map[string]any{"type": "Synced", "status": "True"},
				}}
				observed[resource.Name(GetAzureNodePoolKey(name))] = resource.ObservedComposed{
					Resource: &composed.Unstructured{Unstructured: *np},
				}
			}
			objs, err := GenerateZoneObjects(azureZone(pool("first", newSize), pool("second", newSize)), azureRequired(),
				observed, logging.NewNopLogger(), apis.CloudProviderAzure, apis.Authz{})
			if err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{"first": tt.wantFirst, "second": tt.wantSecond} {
				np := objs[GetAzureNodePoolKey(name)].(*unstructured.Unstructured)
				if got := nestedString(np.Object, "spec", "forProvider", "vmSize"); got != want {
					t.Errorf("pool %s gets vmSize %s, want %s", name, got, want)
				}
			}
		})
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
