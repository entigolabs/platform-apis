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
	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	googleServiceAccount = "biz@project.iam.gserviceaccount.com"
	googleKMSKey         = "projects/project/locations/europe-north1/keyRings/biz/cryptoKeys/data"
)

func googleRequired() map[string][]resource.Required {
	obj := func(o map[string]any) resource.Required {
		return resource.Required{Resource: &unstructured.Unstructured{Object: o}}
	}
	return map[string][]resource.Required{
		base.EnvironmentKey: {obj(map[string]any{
			"apiVersion": "apiextensions.crossplane.io/v1beta1",
			"kind":       "EnvironmentConfig",
			"metadata":   map[string]any{"name": "platform-apis-zone"},
			"data": map[string]any{
				"googleProvider":    "crossplane-google",
				"argoCDNamespace":   "argocd",
				"cluster":           "gke",
				"computeSubnetType": "private",
				"podSecurity":       "baseline",
				"tags":              map[string]any{"env": "test", "Cost Center": "R&D"},
				"namespaceRole":     map[string]any{"rules": []any{}},
			},
		})},
		ClusterKey: {obj(map[string]any{
			"apiVersion": "container.gcp.m.upbound.io/v1beta1", "kind": "Cluster",
			"metadata": map[string]any{
				"name": "gke", "namespace": "crossplane-google", "annotations": map[string]any{externalNameAnnotation: "biz"},
			},
			"status": map[string]any{"atProvider": map[string]any{"location": "europe-north1", "masterVersion": "1.36.2-gke.1000"}},
		})},
		TemplateNodePoolKey: {obj(map[string]any{
			"apiVersion": "container.gcp.m.upbound.io/v1beta1", "kind": "NodePool",
			"metadata": map[string]any{
				"name": TemplateNodePoolName, "namespace": "crossplane-google", "annotations": map[string]any{externalNameAnnotation: "main"},
			},
			"status": map[string]any{"atProvider": map[string]any{
				"cluster": "biz", "location": "europe-north1", "version": "1.36.2-gke.1000",
				"nodeLocations":    []any{"europe-north1-a", "europe-north1-b", "europe-north1-c"},
				"initialNodeCount": float64(1), "nodeCount": float64(1), "maxPodsPerNode": float64(64),
				"autoscaling":     map[string]any{"totalMinNodeCount": float64(2), "totalMaxNodeCount": float64(4), "locationPolicy": "BALANCED"},
				"management":      map[string]any{"autoRepair": true, "autoUpgrade": false},
				"upgradeSettings": map[string]any{"maxSurge": float64(1), "maxUnavailable": float64(0), "strategy": "SURGE"},
				"nodeConfig": map[string]any{
					"machineType": "e2-standard-2", "spot": false, "preemptible": false,
					"serviceAccount": googleServiceAccount, "oauthScopes": []any{"https://www.googleapis.com/auth/cloud-platform"},
					"imageType": "COS_CONTAINERD", "diskSizeGb": float64(100), "diskType": "pd-standard", "bootDiskKmsKey": googleKMSKey,
					"labels":                 map[string]any{"cluster_name": "biz", "node_pool": "main", "main": "true"},
					"metadata":               map[string]any{"disable-legacy-endpoints": "true", "cluster_name": "biz", "node_pool": "main"},
					"tags":                   []any{"gke-biz", "gke-biz-main", "k8s-nodes"},
					"workloadMetadataConfig": map[string]any{"mode": "GKE_METADATA"},
					"shieldedInstanceConfig": map[string]any{"enableIntegrityMonitoring": true, "enableSecureBoot": false},
					"loggingVariant":         "DEFAULT",
				},
			}},
		})},
	}
}

func TestGenerateZoneObjectsGoogle(t *testing.T) {
	zone := googleZone(
		googlePool("general", values("instance-type", "e2-standard-4"), value("min-size", intstr.FromInt32(1)),
			value("max-size", intstr.FromInt32(3))),
		googlePool("off", values("instance-type", "e2-standard-4"), value("max-size", intstr.FromInt32(0))),
	)
	zone.Spec.Namespaces = []v1alpha1.Namespace{{Name: "app"}}
	objs, err := GenerateZoneObjects(zone, googleRequired(), nil, logging.NewNopLogger(), apis.CloudProviderGoogle, apis.Authz{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := objs[GetGoogleNodePoolKey("off", false)]; ok {
		t.Error("a pool with max-size 0 must create no node pool")
	}
	np, ok := objs[GetGoogleNodePoolKey("general", false)].(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("no node pool for pool general, objects: %v", keys(objs))
	}
	if np.GetAPIVersion() != "container.gcp.m.upbound.io/v1beta1" || np.GetKind() != "NodePool" ||
		np.GetName() != "payments-general" || np.GetNamespace() != "crossplane-google" {
		t.Errorf("node pool %s %s %s/%s", np.GetAPIVersion(), np.GetKind(), np.GetNamespace(), np.GetName())
	}
	ref, _, _ := unstructured.NestedStringMap(np.Object, "spec", "providerConfigRef")
	if diff := cmp.Diff(map[string]string{"kind": "ClusterProviderConfig", "name": "crossplane-google"}, ref); diff != "" {
		t.Errorf("providerConfigRef (-want +got):\n%s", diff)
	}

	policy, ok := objs[GetMutatingPolicyKey("payments", "app")].(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("no nodeSelector policy for namespace app, objects: %v", keys(objs))
	}
	if mutations, _, _ := unstructured.NestedSlice(policy.Object, "spec", "mutations"); len(mutations) != 1 {
		t.Errorf("the nodeSelector policy has %d mutations, want 1: GKE taints no Spot node", len(mutations))
	}
}

func TestGetGoogleNodePool(t *testing.T) {
	nodeConfig := func(machineType string, spot bool) map[string]any {
		return map[string]any{
			"machineType": machineType, "spot": spot,
			"serviceAccount": googleServiceAccount, "oauthScopes": []any{"https://www.googleapis.com/auth/cloud-platform"},
			"imageType": "COS_CONTAINERD", "diskSizeGb": float64(100), "diskType": "pd-standard", "bootDiskKmsKey": googleKMSKey,
			"workloadMetadataConfig": map[string]any{"mode": "GKE_METADATA"},
			"shieldedInstanceConfig": map[string]any{"enableIntegrityMonitoring": true, "enableSecureBoot": false},
			"labels":                 map[string]any{"tenancy.entigo.com/zone": "payments", "tenancy.entigo.com/zone-pool": "payments-general"},
			"tags":                   []any{"gke-biz", "k8s-nodes"},
			"resourceLabels": map[string]any{
				"env": "test", "cost-center": "r-d", "tenancy-entigo-com-zone": "payments", "tenancy-entigo-com-zone-pool": "payments-general",
			},
		}
	}
	tests := map[string]struct {
		pool        v1alpha1.Pool
		want        map[string]any
		wantName    string
		wantInitial float64
		wantErr     string
	}{
		"regular": {
			pool: googlePool("general", values("instance-type", "e2-standard-4"),
				value("min-size", intstr.FromInt32(1)), value("max-size", intstr.FromInt32(3)),
				value("desired-size", intstr.FromInt32(2))),
			wantName:    "payments-general-53b80372",
			wantInitial: 1,
			want: map[string]any{
				"cluster": "biz", "location": "europe-north1", "version": "1.36.2-gke.1000",
				"nodeLocations":   []any{"europe-north1-a", "europe-north1-b", "europe-north1-c"},
				"autoscaling":     map[string]any{"totalMinNodeCount": float64(1), "totalMaxNodeCount": float64(3)},
				"maxPodsPerNode":  float64(64),
				"management":      map[string]any{"autoRepair": true, "autoUpgrade": false},
				"upgradeSettings": map[string]any{"maxSurge": float64(1), "maxUnavailable": float64(0), "strategy": "SURGE"},
				"nodeConfig":      nodeConfig("e2-standard-4", false),
			},
		},
		"spot in zones, max-size defaults to min-size": {
			pool: googlePool("general", values("instance-type", "e2-standard-4"), value("capacity-type", intstr.FromString("SPOT")),
				values("zone", "europe-north1-c", "europe-north1-a", "europe-north1-a"), value("min-size", intstr.FromInt32(5))),
			wantName:    "payments-general-ffd1812f",
			wantInitial: 2,
			want: map[string]any{
				"cluster": "biz", "location": "europe-north1", "version": "1.36.2-gke.1000",
				"nodeLocations":   []any{"europe-north1-a", "europe-north1-c"},
				"autoscaling":     map[string]any{"totalMinNodeCount": float64(5), "totalMaxNodeCount": float64(5)},
				"maxPodsPerNode":  float64(64),
				"management":      map[string]any{"autoRepair": true, "autoUpgrade": false},
				"upgradeSettings": map[string]any{"maxSurge": float64(1), "maxUnavailable": float64(0), "strategy": "SURGE"},
				"nodeConfig":      nodeConfig("e2-standard-4", true),
			},
		},
		"no instance-type": {
			pool:    googlePool("general", value("min-size", intstr.FromInt32(1))),
			wantErr: "pool general: instance-type is required on Google",
		},
		"several instance types": {
			pool:    googlePool("general", values("instance-type", "e2-standard-4", "e2-standard-8")),
			wantErr: "pool general: a GKE node pool takes exactly one instance-type",
		},
		"AWS requirement": {
			pool:    googlePool("general", values("instance-type", "e2-standard-4"), value("ami-type", intstr.FromString("AL2023_x86_64"))),
			wantErr: "pool general: requirement ami-type is not supported on Google",
		},
		"capacity-type in lower case": {
			pool:    googlePool("general", values("instance-type", "e2-standard-4"), value("capacity-type", intstr.FromString("spot"))),
			wantErr: `pool general: capacity-type must have the value SPOT or ON_DEMAND, not "spot"`,
		},
		"google/preserve-kubernetes-version not true or false": {
			pool: googlePool("general", values("instance-type", "e2-standard-4"),
				value("google/preserve-kubernetes-version", intstr.FromString("yes"))),
			wantErr: `pool general: google/preserve-kubernetes-version must have the value true or false, not "yes"`,
		},
		"max-size in values": {
			pool:    googlePool("general", values("instance-type", "e2-standard-4"), values("max-size", "3")),
			wantErr: "pool general: requirement max-size needs a value of 0 or more",
		},
		"negative min-size": {
			pool: googlePool("general", values("instance-type", "e2-standard-4"),
				value("min-size", intstr.FromInt32(-1)), value("max-size", intstr.FromInt32(3))),
			wantErr: "pool general: requirement min-size needs a value of 0 or more",
		},
		"max-size below the zone count": {
			pool:    googlePool("general", values("instance-type", "e2-standard-4"), value("max-size", intstr.FromInt32(2))),
			wantErr: "pool general: max-size 2 is less than its 3 zones, add a zone requirement or raise max-size",
		},
		"zone in value": {
			pool:    googlePool("general", values("instance-type", "e2-standard-4"), value("zone", intstr.FromString("europe-north1-a"))),
			wantErr: "pool general: requirement zone needs values",
		},
		"min-size 0 without max-size": {
			pool:    googlePool("general", values("instance-type", "e2-standard-4"), value("min-size", intstr.FromInt32(0))),
			wantErr: "pool general: min-size 0 needs a max-size",
		},
		"min-size above max-size": {
			pool: googlePool("general", values("instance-type", "e2-standard-4"), value("min-size", intstr.FromInt32(5)),
				value("max-size", intstr.FromInt32(2))),
			wantErr: "pool general: min-size 5 is greater than max-size 2",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g, err := newGoogleZoneGenerator(googleGenerator(googleZone(tc.pool)))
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
			policies, _, _ := unstructured.NestedStringSlice(np.Object, "spec", "managementPolicies")
			if diff := cmp.Diff([]string{"Observe", "Create", "Update", "Delete"}, policies); diff != "" {
				t.Errorf("managementPolicies (-want +got):\n%s", diff)
			}
			initProvider, _, _ := unstructured.NestedMap(np.Object, "spec", "initProvider")
			if diff := cmp.Diff(map[string]any{"initialNodeCount": tc.wantInitial}, initProvider); diff != "" {
				t.Errorf("initProvider (-want +got):\n%s", diff)
			}
		})
	}
}

func googleZone(pools ...v1alpha1.Pool) v1alpha1.Zone {
	return v1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec:       v1alpha1.ZoneSpec{Pools: pools},
	}
}

func googlePool(name string, requirements ...v1alpha1.Requirement) v1alpha1.Pool {
	return v1alpha1.Pool{Name: name, Requirements: requirements}
}

func googlePoolMaxSize3(name string, requirements ...v1alpha1.Requirement) v1alpha1.Pool {
	return googlePool(name, append([]v1alpha1.Requirement{value("max-size", intstr.FromInt32(3))}, requirements...)...)
}

func TestGoogleNodePoolNames(t *testing.T) {
	valid := regexp.MustCompile(`^[a-z]([-a-z0-9]{0,38}[a-z0-9])?$`)
	for zonePool, want := range map[string][2]string{
		"payments-general": {"payments-general-53b80372", "payments-general-ffd1812f"},
		"a-b":              {"a-b-d44362d6", "a-b-d925ce0c"},
		"9lives-default":   {"z9lives-default-14568996", "z9lives-default-936dcdb1"},
		"a-zone-with-a-long-name-and-a-pool-with-one-too": {"a-zone-with-a-long-name-and-a-p-39a952c0", "a-zone-with-a-long-name-and-a-p-b9e0e44a"},
		"a-zone-with-a-name-of-31-chars-and-more":         {"a-zone-with-a-name-of-31-chars-7598bef8", "a-zone-with-a-name-of-31-chars-5b49ae90"},
	} {
		got := [2]string{getGoogleNodePoolName(zonePool, false), getGoogleNodePoolName(zonePool, true)}
		if got != want {
			t.Errorf("%s: names %v, want %v", zonePool, got, want)
		}
		for _, name := range got {
			if !valid.MatchString(name) {
				t.Errorf("%s: %q is not a valid GKE node pool name", zonePool, name)
			}
		}
	}
}

func TestGoogleLabel(t *testing.T) {
	for value, want := range map[string]string{
		"tenancy.entigo.com/zone": "tenancy-entigo-com-zone",
		"Cost Center":             "cost-center",
		"snake_case-1":            "snake_case-1",
		strings.Repeat("a", 70):   strings.Repeat("a", 63),
		"":                        "",
	} {
		if got := googleLabel(value); got != want {
			t.Errorf("googleLabel(%q) = %q, want %q", value, got, want)
		}
	}
}

func googleGenerator(zone v1alpha1.Zone) zoneGenerator {
	required := googleRequired()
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

func googleObserved(t *testing.T, pools ...v1alpha1.Pool) map[resource.Name]resource.ObservedComposed {
	t.Helper()
	observed := map[resource.Name]resource.ObservedComposed{}
	for key, np := range googleNodePools(t, googleRequired(), nil, pools...) {
		atProvider, _, _ := unstructured.NestedMap(np.Object, "spec", "forProvider")
		np.Object["status"] = map[string]any{"atProvider": atProvider, "conditions": []any{
			map[string]any{"type": "Ready", "status": "True"},
			map[string]any{"type": "Synced", "status": "True"},
		}}
		observed[resource.Name(key)] = resource.ObservedComposed{Resource: &composed.Unstructured{Unstructured: *np}}
	}
	return observed
}

func googleNode(zonePool, nodePoolName string) resource.Required {
	return resource.Required{Resource: &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"labels": map[string]any{googleNodePoolLabel: nodePoolName, zonePoolAnnotation: zonePool}},
	}}}
}

func googleNodes(observed map[resource.Name]resource.ObservedComposed) []resource.Required {
	nodes := []resource.Required{}
	for _, np := range observed {
		nodes = append(nodes, googleNode(strings.TrimSuffix(np.Resource.GetName(), ".spot"), np.Resource.GetAnnotations()[externalNameAnnotation]))
	}
	return nodes
}

func googleNodePools(t *testing.T, required map[string][]resource.Required, observed map[resource.Name]resource.ObservedComposed,
	pools ...v1alpha1.Pool) map[string]*unstructured.Unstructured {
	t.Helper()
	objs, err := GenerateZoneObjects(googleZone(pools...), required, observed, logging.NewNopLogger(), apis.CloudProviderGoogle, apis.Authz{})
	if err != nil {
		t.Fatal(err)
	}
	nodePools := map[string]*unstructured.Unstructured{}
	for key, obj := range objs {
		if np, ok := obj.(*unstructured.Unstructured); ok && np.GetKind() == "NodePool" {
			nodePools[key] = np
		}
	}
	return nodePools
}

func TestGoogleNodePoolsRollOneAtATime(t *testing.T) {
	before := []v1alpha1.Requirement{values("instance-type", "e2-standard-2"), values("zone", "europe-north1-a", "europe-north1-b")}
	status := func(key string, value any, field ...string) func(map[string][]resource.Required) {
		return func(required map[string][]resource.Required) {
			_ = unstructured.SetNestedField(required[key][0].Resource.Object, value, append([]string{"status", "atProvider"}, field...)...)
		}
	}
	tests := map[string]struct {
		field  []string
		after  []v1alpha1.Requirement
		change func(map[string][]resource.Required)
	}{
		"machine type":       {field: []string{"nodeConfig", "machineType"}, after: []v1alpha1.Requirement{values("instance-type", "e2-standard-4"), before[1]}},
		"fewer zones":        {field: []string{"nodeLocations"}, after: []v1alpha1.Requirement{before[0], values("zone", "europe-north1-a")}},
		"zones removed":      {field: []string{"nodeLocations"}, after: before[:1]},
		"Kubernetes version": {field: []string{"version"}, after: before, change: status(ClusterKey, "1.36.3-gke.1000", "masterVersion")},
		"disk of the template node pool": {field: []string{"nodeConfig", "diskSizeGb"}, after: before,
			change: status(TemplateNodePoolKey, float64(200), "nodeConfig", "diskSizeGb")},
	}
	firstKey, secondKey := GetGoogleNodePoolKey("first", false), GetGoogleNodePoolKey("second", false)
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			required := googleRequired()
			if tt.change != nil {
				tt.change(required)
			}
			first, second := googlePoolMaxSize3("first", tt.after...), googlePoolMaxSize3("second", tt.after...)
			field := func(np *unstructured.Unstructured) any {
				v, _, _ := unstructured.NestedFieldNoCopy(np.Object, append([]string{"spec", "forProvider"}, tt.field...)...)
				return v
			}
			observed := googleObserved(t, googlePoolMaxSize3("first", before...), googlePoolMaxSize3("second", before...))
			required[ZoneNodesKey] = googleNodes(observed)
			oldValue := field(&observed[resource.Name(firstKey)].Resource.Unstructured)

			pools := googleNodePools(t, required, observed, first, second)
			newValue := field(pools[firstKey])
			if cmp.Equal(oldValue, newValue) {
				t.Fatalf("the first pool keeps %s %v", tt.field, oldValue)
			}
			if got := field(pools[secondKey]); !cmp.Equal(oldValue, got) {
				t.Errorf("both pools changed: second has %s %v", tt.field, got)
			}

			rolling := &observed[resource.Name(firstKey)].Resource.Unstructured
			rolling.Object["spec"] = pools[firstKey].Object["spec"]
			pools = googleNodePools(t, required, observed, first, second)
			if got := field(pools[secondKey]); !cmp.Equal(oldValue, got) {
				t.Errorf("second pool changed while the first is rolling: %s %v", tt.field, got)
			}

			_ = unstructured.SetNestedField(rolling.Object, newValue, append([]string{"status", "atProvider"}, tt.field...)...)
			pools = googleNodePools(t, required, observed, first, second)
			if got := field(pools[secondKey]); !cmp.Equal(newValue, got) {
				t.Errorf("second pool has %s %v after the first finished, want %v", tt.field, got, newValue)
			}
		})
	}
}

func TestGoogleNodePoolHeldWhileAnotherDrains(t *testing.T) {
	size := func(size string) v1alpha1.Requirement { return values("instance-type", size) }
	observed := googleObserved(t, googlePoolMaxSize3("first", size("e2-standard-2")), googlePoolMaxSize3("second", size("e2-standard-2")))
	required := googleRequired()
	required[ZoneNodesKey] = append(googleNodes(observed), resource.Required{Resource: &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "node", "labels": map[string]any{zonePoolAnnotation: "payments-first"}},
		"spec":     map[string]any{"unschedulable": true},
	}}})
	pools := googleNodePools(t, required, observed, googlePoolMaxSize3("first", size("e2-standard-2")), googlePoolMaxSize3("second", size("e2-standard-4")))
	if got := nestedString(pools[GetGoogleNodePoolKey("second", false)].Object, "spec", "forProvider", "nodeConfig", "machineType"); got != "e2-standard-2" {
		t.Errorf("second pool changed to %s while a node of the first is drained", got)
	}
}

func TestGoogleNodePoolHeldWhileAnotherIsDeleted(t *testing.T) {
	size := func(size string) v1alpha1.Requirement { return values("instance-type", size) }
	required := googleRequired()
	required[NodeGroupsKey] = []resource.Required{{Resource: &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "payments-first", "deletionTimestamp": "2026-01-01T00:00:00Z"},
	}}}}
	observed := googleObserved(t, googlePoolMaxSize3("second", size("e2-standard-2")))
	required[ZoneNodesKey] = googleNodes(observed)
	pools := googleNodePools(t, required, observed, googlePoolMaxSize3("second", size("e2-standard-4")))
	if got := nestedString(pools[GetGoogleNodePoolKey("second", false)].Object, "spec", "forProvider", "nodeConfig", "machineType"); got != "e2-standard-2" {
		t.Errorf("the pool changed to %s while another node pool is being deleted", got)
	}
}

func TestGoogleCapacityTypeChangeReplacesNodePool(t *testing.T) {
	pool := func(capacityType string) v1alpha1.Pool {
		return googlePoolMaxSize3("general", values("instance-type", "e2-standard-2"), value("capacity-type", intstr.FromString(capacityType)),
			value("min-size", intstr.FromInt32(2)), googlePreserve("true"))
	}
	for name, tt := range map[string]struct{ from, to string }{
		"to Spot": {from: "ON_DEMAND", to: "SPOT"}, "from Spot": {from: "SPOT", to: "ON_DEMAND"},
	} {
		t.Run(name, func(t *testing.T) {
			oldKey, newKey := GetGoogleNodePoolKey("general", tt.from == "SPOT"), GetGoogleNodePoolKey("general", tt.to == "SPOT")
			observed := googleObserved(t, pool(tt.from))
			old := observed[resource.Name(oldKey)].Resource
			required := googleUpgradedCluster()
			required[ZoneNodesKey] = googleNodes(observed)

			pools := googleNodePools(t, required, observed, pool(tt.to))
			if len(pools) != 1 || pools[newKey] == nil {
				t.Fatalf("want only the new node pool, got %v", keysOf(pools))
			}
			np := pools[newKey]
			if np.GetName() == old.GetName() || np.GetAnnotations()[externalNameAnnotation] == old.GetAnnotations()[externalNameAnnotation] {
				t.Error("the new node pool has the name of the one it replaces")
			}
			if got := googleVersion(np); got != "1.36.3-gke.1000" {
				t.Errorf("the new node pool has version %v, want the cluster's", got)
			}
			if count, _, _ := unstructured.NestedFloat64(np.Object, "spec", "initProvider", "initialNodeCount"); count != 1 {
				t.Errorf("the new node pool starts with %v nodes in a zone, want 1 for its min-size", count)
			}

			required[NodeGroupsKey] = []resource.Required{{Resource: &unstructured.Unstructured{Object: map[string]any{
				"metadata": map[string]any{"name": old.GetName(), "deletionTimestamp": "2026-01-01T00:00:00Z"},
			}}}}
			if pools = googleNodePools(t, required, observed, pool(tt.to)); len(pools) != 1 || pools[newKey] == nil {
				t.Errorf("want the new node pool while the old one is being deleted, got %v", keysOf(pools))
			}
		})
	}
}

func TestGoogleNodePoolKeepsWhatGKECannotChange(t *testing.T) {
	pool := func(capacityType string) v1alpha1.Pool {
		return googlePoolMaxSize3("general", values("instance-type", "e2-standard-2"), value("capacity-type", intstr.FromString(capacityType)))
	}
	observed := googleObserved(t, pool("ON_DEMAND"))
	required := googleRequired()
	required[ZoneNodesKey] = googleNodes(observed)
	template := required[TemplateNodePoolKey][0].Resource.Object
	_ = unstructured.SetNestedField(template, "other@project.iam.gserviceaccount.com", "status", "atProvider", "nodeConfig", "serviceAccount")
	_ = unstructured.SetNestedField(template, "", "status", "atProvider", "nodeConfig", "bootDiskKmsKey")
	_ = unstructured.SetNestedField(template, float64(110), "status", "atProvider", "maxPodsPerNode")
	_ = unstructured.SetNestedField(template, "pd-balanced", "status", "atProvider", "nodeConfig", "diskType")
	settings := func(np *unstructured.Unstructured) [4]any {
		forProvider, _, _ := unstructured.NestedMap(np.Object, "spec", "forProvider")
		nodeConfig := forProvider["nodeConfig"].(map[string]any)
		return [4]any{nodeConfig["serviceAccount"], nodeConfig["bootDiskKmsKey"], forProvider["maxPodsPerNode"], nodeConfig["diskType"]}
	}
	kept := googleNodePools(t, required, observed, pool("ON_DEMAND"))[GetGoogleNodePoolKey("general", false)]
	if diff := cmp.Diff([4]any{googleServiceAccount, googleKMSKey, float64(64), "pd-balanced"}, settings(kept)); diff != "" {
		t.Errorf("settings of the existing node pool (-want +got):\n%s", diff)
	}
	replacement := googleNodePools(t, required, observed, pool("SPOT"))[GetGoogleNodePoolKey("general", true)]
	if diff := cmp.Diff([4]any{"other@project.iam.gserviceaccount.com", nil, float64(110), "pd-balanced"}, settings(replacement)); diff != "" {
		t.Errorf("settings of the replacement (-want +got):\n%s", diff)
	}
}

func TestGoogleNodePoolWithoutObserverStatusFails(t *testing.T) {
	pool := googlePoolMaxSize3("general", values("instance-type", "e2-standard-2"))
	for name, tt := range map[string]struct {
		change func(map[string][]resource.Required)
		want   string
	}{
		"cluster": {
			change: func(required map[string][]resource.Required) {
				delete(required[ClusterKey][0].Resource.Object, "status")
			},
			want: "pool general: cluster gke has no Kubernetes version in its status yet",
		},
		"template node pool": {
			change: func(required map[string][]resource.Required) {
				delete(required[TemplateNodePoolKey][0].Resource.Object, "status")
			},
			want: "pool general: node pool template has no cluster, location, zones or service account in its status yet",
		},
		"no template node pool": {
			change: func(required map[string][]resource.Required) { delete(required, TemplateNodePoolKey) },
			want:   "NodePool template not found in required resources",
		},
	} {
		required := googleRequired()
		tt.change(required)
		_, err := GenerateZoneObjects(googleZone(pool), required, nil, logging.NewNopLogger(), apis.CloudProviderGoogle, apis.Authz{})
		if err == nil || err.Error() != tt.want {
			t.Errorf("%s without status: error = %v, want %q", name, err, tt.want)
		}
	}
	required := googleRequired()
	delete(required, TemplateNodePoolKey)
	if _, err := GenerateZoneObjects(googleZone(), required, nil, logging.NewNopLogger(), apis.CloudProviderGoogle, apis.Authz{}); err != nil {
		t.Errorf("a Zone without pools needs no template node pool: %v", err)
	}
}

func googlePreserve(preserve string) v1alpha1.Requirement {
	return value("google/preserve-kubernetes-version", intstr.FromString(preserve))
}

func googleVersion(np *unstructured.Unstructured) any {
	version, _, _ := unstructured.NestedFieldNoCopy(np.Object, "spec", "forProvider", "version")
	return version
}

func googleUpgradedCluster() map[string][]resource.Required {
	required := googleRequired()
	_ = unstructured.SetNestedField(required[ClusterKey][0].Resource.Object, "1.36.3-gke.1000", "status", "atProvider", "masterVersion")
	return required
}

func TestGooglePreservedNodePoolKeepsItsVersion(t *testing.T) {
	size := values("instance-type", "e2-standard-2")
	key := GetGoogleNodePoolKey("general", false)
	for name, tt := range map[string]struct {
		preserve []v1alpha1.Requirement
		created  bool
		want     any
	}{
		"an existing node pool has no version to move to": {preserve: []v1alpha1.Requirement{googlePreserve("true")}, created: true},
		"a node pool GKE has not reported yet":            {preserve: []v1alpha1.Requirement{googlePreserve("true")}, want: "1.36.3-gke.1000"},
		"false":                                           {preserve: []v1alpha1.Requirement{googlePreserve("false")}, created: true, want: "1.36.3-gke.1000"},
		"not set":                                         {created: true, want: "1.36.3-gke.1000"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := googlePoolMaxSize3("general", append([]v1alpha1.Requirement{size}, tt.preserve...)...)
			observed := googleObserved(t, pool)
			if !tt.created {
				delete(observed[resource.Name(key)].Resource.Object, "status")
			}
			required := googleUpgradedCluster()
			required[ZoneNodesKey] = googleNodes(observed)
			if got := googleVersion(googleNodePools(t, required, observed, pool)[key]); got != tt.want {
				t.Errorf("version = %v, want %v", got, tt.want)
			}
		})
	}
	pool := googlePoolMaxSize3("general", size, googlePreserve("true"))
	if got := googleVersion(googleNodePools(t, googleUpgradedCluster(), nil, pool)[key]); got != "1.36.3-gke.1000" {
		t.Errorf("a new node pool gets version %v, want the cluster's", got)
	}
}

func TestGooglePreservedNodePoolDoesNotHoldOthers(t *testing.T) {
	size := values("instance-type", "e2-standard-2")
	paused, following := googlePoolMaxSize3("paused", size, googlePreserve("true")), googlePoolMaxSize3("following", size)
	observed := googleObserved(t, paused, following)
	required := googleUpgradedCluster()
	required[ZoneNodesKey] = googleNodes(observed)
	pools := googleNodePools(t, required, observed, paused, following)
	if got := googleVersion(pools[GetGoogleNodePoolKey("following", false)]); got != "1.36.3-gke.1000" {
		t.Errorf("the other pool has version %v, want the cluster's", got)
	}
	if got := googleVersion(pools[GetGoogleNodePoolKey("paused", false)]); got != nil {
		t.Errorf("the preserved pool is moved to version %v", got)
	}
}

func TestGooglePreservedNodePoolStillRolls(t *testing.T) {
	pool := func(machineType string) v1alpha1.Pool {
		return googlePoolMaxSize3("general", values("instance-type", machineType), googlePreserve("true"))
	}
	observed := googleObserved(t, pool("e2-standard-2"))
	required := googleUpgradedCluster()
	required[ZoneNodesKey] = googleNodes(observed)
	np := googleNodePools(t, required, observed, pool("e2-standard-4"))[GetGoogleNodePoolKey("general", false)]
	if got := nestedString(np.Object, "spec", "forProvider", "nodeConfig", "machineType"); got != "e2-standard-4" {
		t.Errorf("machine type = %s, want the new one", got)
	}
	if got := googleVersion(np); got != nil {
		t.Errorf("the machine type change moves the pool to version %v", got)
	}
}

func TestGoogleNodePoolsFollowTheClusterAgainOneAtATime(t *testing.T) {
	size := values("instance-type", "e2-standard-2")
	firstKey, secondKey := GetGoogleNodePoolKey("first", false), GetGoogleNodePoolKey("second", false)
	observed := googleObserved(t, googlePoolMaxSize3("first", size), googlePoolMaxSize3("second", size))
	for _, np := range observed {
		unstructured.RemoveNestedField(np.Resource.Object, "spec", "forProvider", "version")
	}
	required := googleUpgradedCluster()
	required[ZoneNodesKey] = googleNodes(observed)
	pools := googleNodePools(t, required, observed, googlePoolMaxSize3("first", size, googlePreserve("false")), googlePoolMaxSize3("second", size))
	if got := googleVersion(pools[firstKey]); got != "1.36.3-gke.1000" {
		t.Errorf("the first pool has version %v, want the cluster's", got)
	}
	if got := googleVersion(pools[secondKey]); got != nil {
		t.Errorf("the second pool is moved to version %v while the first rolls", got)
	}
}

func TestGoogleTaintZoneNodes(t *testing.T) {
	size := values("instance-type", "e2-standard-2")
	firstKey, secondKey := GetGoogleNodePoolKey("first", false), GetGoogleNodePoolKey("second", false)
	observed := googleObserved(t, googlePoolMaxSize3("first", size), googlePoolMaxSize3("second", size))
	required := googleRequired()
	required[ZoneNodesKey] = googleNodes(observed)
	_ = unstructured.SetNestedField(required[base.EnvironmentKey][0].Resource.Object, true, "data", "taintZoneNodes")
	taint := []any{map[string]any{"key": "tenancy.entigo.com/zone", "value": googleZone().Name, "effect": "NO_SCHEDULE"}}
	taintOf := func(pools map[string]*unstructured.Unstructured, key string) []any {
		got, _, _ := unstructured.NestedSlice(pools[key].Object, "spec", "forProvider", "nodeConfig", "taint")
		return got
	}
	created := googleNodePools(t, required, nil, googlePoolMaxSize3("first", size))
	if got := taintOf(created, firstKey); !reflect.DeepEqual(got, taint) {
		t.Errorf("a new pool has taint %v, want %v", got, taint)
	}
	pools := googleNodePools(t, required, observed, googlePoolMaxSize3("first", size), googlePoolMaxSize3("second", size))
	if got := taintOf(pools, firstKey); !reflect.DeepEqual(got, taint) {
		t.Errorf("the first existing pool has taint %v, want %v", got, taint)
	}
	if got := taintOf(pools, secondKey); got != nil {
		t.Errorf("both pools were changed at once, the second has taint %v", got)
	}
}

func TestGoogleRemovedResourceLabelRollsOneAtATime(t *testing.T) {
	size := values("instance-type", "e2-standard-2")
	firstKey, secondKey := GetGoogleNodePoolKey("first", false), GetGoogleNodePoolKey("second", false)
	observed := googleObserved(t, googlePoolMaxSize3("first", size), googlePoolMaxSize3("second", size))
	required := googleRequired()
	required[ZoneNodesKey] = googleNodes(observed)
	unstructured.RemoveNestedField(required[base.EnvironmentKey][0].Resource.Object, "data", "tags", "env")
	pools := googleNodePools(t, required, observed, googlePoolMaxSize3("first", size), googlePoolMaxSize3("second", size))
	labelled := func(key string) bool {
		_, found, _ := unstructured.NestedString(pools[key].Object, "spec", "forProvider", "nodeConfig", "resourceLabels", "env")
		return found
	}
	if labelled(firstKey) {
		t.Error("the first pool keeps the label of the removed tag")
	}
	if !labelled(secondKey) {
		t.Error("both pools lost the label at once, which recreates the nodes of both")
	}
}

func TestGoogleEmptyNodePoolWithRaisedMinimumHoldsNoOther(t *testing.T) {
	scaledToZero := func(minSize int32) v1alpha1.Pool {
		return googlePoolMaxSize3("idle", values("instance-type", "e2-standard-2"), value("min-size", intstr.FromInt32(minSize)))
	}
	other := func(machineType string) v1alpha1.Pool {
		return googlePoolMaxSize3("other", values("instance-type", machineType))
	}
	observed := googleObserved(t, scaledToZero(0), other("e2-standard-2"))
	required := googleRequired()
	required[ZoneNodesKey] = googleNodes(map[resource.Name]resource.ObservedComposed{"": observed[resource.Name(GetGoogleNodePoolKey("other", false))]})
	pools := googleNodePools(t, required, observed, scaledToZero(1), other("e2-standard-4"))
	if got := nestedString(pools[GetGoogleNodePoolKey("other", false)].Object, "spec", "forProvider", "nodeConfig", "machineType"); got != "e2-standard-4" {
		t.Errorf("the other pool keeps %s: GKE adds no node to the empty pool just for its min-size", got)
	}
}

func TestGoogleNodePoolBeingCreatedHoldsOthers(t *testing.T) {
	size := func(machineType string) v1alpha1.Requirement { return values("instance-type", machineType) }
	observed := googleObserved(t, googlePoolMaxSize3("new", size("e2-standard-2")), googlePoolMaxSize3("other", size("e2-standard-2")))
	creating := observed[resource.Name(GetGoogleNodePoolKey("new", false))].Resource
	creating.Object["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": "False", "reason": "Creating"},
		map[string]any{"type": "Synced", "status": "True"},
	}}
	required := googleRequired()
	required[ZoneNodesKey] = googleNodes(map[resource.Name]resource.ObservedComposed{"": observed[resource.Name(GetGoogleNodePoolKey("other", false))]})
	pools := googleNodePools(t, required, observed, googlePoolMaxSize3("new", size("e2-standard-2")), googlePoolMaxSize3("other", size("e2-standard-4")))
	if got := nestedString(pools[GetGoogleNodePoolKey("other", false)].Object, "spec", "forProvider", "nodeConfig", "machineType"); got != "e2-standard-2" {
		t.Errorf("the other pool changed to %s while a node pool is being created", got)
	}
}

func TestGoogleNodePoolLabelKeys(t *testing.T) {
	required := googleRequired()
	_ = unstructured.SetNestedField(required[base.EnvironmentKey][0].Resource.Object, map[string]any{
		"team": "lower", "Team": "upper", "a.b": "dot", "a/b": "slash", "1st": "digit", "": "empty", "_x": "underscore",
	}, "data", "tags")
	want := map[string]any{
		"team": "lower", "a-b": "slash",
		"tenancy-entigo-com-zone": "payments", "tenancy-entigo-com-zone-pool": "payments-general",
	}
	for range 20 {
		np := googleNodePools(t, required, nil, googlePoolMaxSize3("general", values("instance-type", "e2-standard-2")))[GetGoogleNodePoolKey("general", false)]
		labels, _, _ := unstructured.NestedMap(np.Object, "spec", "forProvider", "nodeConfig", "resourceLabels")
		if diff := cmp.Diff(want, labels); diff != "" {
			t.Fatalf("resourceLabels (-want +got):\n%s", diff)
		}
	}
}

func TestGoogleNodePoolSettlesWithTheStatusOfTheProvider(t *testing.T) {
	size := func(machineType string) v1alpha1.Requirement { return values("instance-type", machineType) }
	observed := googleObserved(t, googlePoolMaxSize3("first", size("e2-standard-2")), googlePoolMaxSize3("second", size("e2-standard-2")))
	first := observed[resource.Name(GetGoogleNodePoolKey("first", false))].Resource
	name := first.GetAnnotations()[externalNameAnnotation]
	_ = unstructured.SetNestedField(first.Object, map[string]any{
		"id":      "projects/project/locations/europe-north1/clusters/biz/nodePools/" + name,
		"cluster": "biz", "location": "europe-north1", "project": "project", "version": "1.36.2-gke.1000",
		"initialNodeCount": float64(1), "nodeCount": float64(1), "maxPodsPerNode": float64(64),
		"nodeLocations":            []any{"europe-north1-a", "europe-north1-b", "europe-north1-c"},
		"instanceGroupUrls":        []any{"https://www.googleapis.com/compute/v1/projects/project/zones/europe-north1-a/instanceGroupManagers/gke-biz-" + name},
		"managedInstanceGroupUrls": []any{"https://www.googleapis.com/compute/v1/projects/project/zones/europe-north1-a/instanceGroups/gke-biz-" + name},
		"autoscaling": map[string]any{
			"locationPolicy": "BALANCED", "minNodeCount": float64(0), "maxNodeCount": float64(0),
			"totalMinNodeCount": float64(1), "totalMaxNodeCount": float64(3),
		},
		"management":      map[string]any{"autoRepair": true, "autoUpgrade": false},
		"upgradeSettings": map[string]any{"maxSurge": float64(1), "maxUnavailable": float64(0), "strategy": "SURGE"},
		"networkConfig": map[string]any{
			"createPodRange": false, "enablePrivateNodes": true, "podIpv4CidrBlock": "10.4.0.0/14", "podRange": "pods",
			"subnetwork": "projects/project/regions/europe-north1/subnetworks/biz-private-0",
		},
		"nodeConfig": map[string]any{
			"machineType": "e2-standard-2", "spot": false, "preemptible": false, "minCpuPlatform": "", "localSsdCount": float64(0),
			"serviceAccount": googleServiceAccount, "oauthScopes": []any{"https://www.googleapis.com/auth/cloud-platform"},
			"imageType": "COS_CONTAINERD", "diskSizeGb": float64(100), "diskType": "pd-standard", "bootDiskKmsKey": googleKMSKey,
			"bootDisk":       map[string]any{"diskType": "pd-standard", "sizeGb": float64(100)},
			"labels":         map[string]any{"tenancy.entigo.com/zone": "payments", "tenancy.entigo.com/zone-pool": "payments-first"},
			"metadata":       map[string]any{"disable-legacy-endpoints": "true"},
			"tags":           []any{"gke-biz", "k8s-nodes"},
			"loggingVariant": "DEFAULT",
			"resourceLabels": map[string]any{
				"env": "test", "cost-center": "r-d", "tenancy-entigo-com-zone": "payments", "tenancy-entigo-com-zone-pool": "payments-first",
				"goog-gke-node-pool-provisioning-model": "on-demand",
			},
			"kubeletConfig":          map[string]any{"insecureKubeletReadonlyPortEnabled": "FALSE"},
			"workloadMetadataConfig": map[string]any{"mode": "GKE_METADATA"},
			"shieldedInstanceConfig": map[string]any{"enableIntegrityMonitoring": true, "enableSecureBoot": false},
		},
	}, "status", "atProvider")
	required := googleRequired()
	required[ZoneNodesKey] = googleNodes(observed)
	pools := googleNodePools(t, required, observed, googlePoolMaxSize3("first", size("e2-standard-2")), googlePoolMaxSize3("second", size("e2-standard-4")))
	if got := nestedString(pools[GetGoogleNodePoolKey("second", false)].Object, "spec", "forProvider", "nodeConfig", "machineType"); got != "e2-standard-4" {
		t.Errorf("the second pool keeps %s: the first is not settled with the status the provider writes", got)
	}
}

func TestGoogleNodePoolsThatFailedToCreateCanBeCorrected(t *testing.T) {
	pool := func(name, machineType string) v1alpha1.Pool {
		return googlePoolMaxSize3(name, values("instance-type", machineType))
	}
	failed := map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": "False"},
		map[string]any{"type": "Synced", "status": "False"},
	}}
	firstKey, secondKey := GetGoogleNodePoolKey("first", false), GetGoogleNodePoolKey("second", false)
	machineType := func(np *unstructured.Unstructured) string {
		return nestedString(np.Object, "spec", "forProvider", "nodeConfig", "machineType")
	}

	observed := googleObserved(t, pool("first", "wrong"), pool("second", "wrong"))
	observed[resource.Name(firstKey)].Resource.Object["status"] = failed
	observed[resource.Name(secondKey)].Resource.Object["status"] = failed
	required := googleRequired()
	required[ZoneNodesKey] = []resource.Required{}
	pools := googleNodePools(t, required, observed, pool("first", "right"), pool("second", "right"))
	for _, key := range []string{firstKey, secondKey} {
		if got := machineType(pools[key]); got != "right" {
			t.Errorf("%s keeps machine type %s: each waits for the other, which never settles", key, got)
		}
	}

	observed = googleObserved(t, pool("first", "wrong"), pool("second", "right"))
	observed[resource.Name(firstKey)].Resource.Object["status"] = failed
	required[ZoneNodesKey] = googleNodes(map[resource.Name]resource.ObservedComposed{"": observed[resource.Name(secondKey)]})
	pools = googleNodePools(t, required, observed, pool("first", "right"), pool("second", "right"))
	if got := machineType(pools[firstKey]); got != "right" {
		t.Errorf("the failed pool next to a healthy one keeps machine type %s", got)
	}
}
