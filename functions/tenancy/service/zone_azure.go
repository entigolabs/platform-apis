package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/crossplane/function-sdk-go/resource"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// AKS takes a Linux node pool name of 1-12 lowercase letters and digits, starting with a letter
	azureNodePoolNameMaxLength = 12
	azureNodePoolHashLength    = 8

	// AKS adds this taint and label to every Spot node
	azureSpotTaintKey   = "kubernetes.azure.com/scalesetpriority"
	azureSpotTaintValue = "spot"

	// the AKS default
	azureNodePoolMaxSurge = "10%"
)

type azureZoneGenerator struct {
	zoneGenerator
	cluster   *unstructured.Unstructured
	subnetIDs []string
}

type azurePoolSpec struct {
	vmSize  string
	spot    bool
	zones   []string
	minSize float64
	maxSize float64
}

func GetAzureNodePoolKey(poolName string) string {
	return "nodepool-" + poolName
}

func newAzureZoneGenerator(common zoneGenerator) (azureZoneGenerator, error) {
	g := azureZoneGenerator{zoneGenerator: common}
	g.cluster = firstRequired(g.required, ClusterKey)
	if g.cluster == nil {
		return g, fmt.Errorf("%s not found in required resources", ClusterKey)
	}
	g.subnetIDs = computeSubnetIDs(g.required, g.env.ComputeSubnetType)
	return g, nil
}

func (g azureZoneGenerator) generate() (map[string]client.Object, error) {
	objs, err := g.generateCommon()
	if err != nil {
		return nil, err
	}
	nodePools, err := g.generateNodePools()
	if err != nil {
		return nil, err
	}
	maps.Copy(objs, nodePools)
	return objs, nil
}

func (g azureZoneGenerator) generateNodePools() (map[string]client.Object, error) {
	objs := make(map[string]client.Object)
	var candidates []nodePoolCandidate
	for _, pool := range g.zone.Spec.Pools {
		np, err := g.getNodePool(pool)
		if err != nil {
			return nil, err
		}
		if np == nil {
			continue
		}
		key := GetAzureNodePoolKey(pool.Name)
		candidate := nodePoolCandidate{key: key, pool: g.zonePool(pool), desired: np}
		if observed, ok := g.observed[resource.Name(key)]; ok && observed.Resource != nil {
			candidate.observed = &observed.Resource.Unstructured
		}
		candidates = append(candidates, candidate)
	}
	nodePoolRollout{
		log:      g.log,
		fields:   azureNodePoolRolloutFields,
		draining: drainingPools(g.required[ZoneNodesKey], "", nil),
	}.apply(objs, candidates)
	return objs, nil
}

func parseAzurePool(pool v1alpha1.Pool) (azurePoolSpec, error) {
	spec := azurePoolSpec{minSize: 1, maxSize: -1}
	for _, requirement := range pool.Requirements {
		switch requirement.Key {
		case "instance-type":
			if len(requirement.Values) != 1 {
				return spec, fmt.Errorf("pool %s: an AKS node pool takes exactly one instance-type", pool.Name)
			}
			spec.vmSize = requirement.Values[0]
		case "zone":
			spec.zones = slices.Sorted(maps.Keys(base.ToSet(requirement.Values)))
		case "capacity-type":
			spec.spot = requirement.Value.String() == "SPOT"
		case "min-size":
			val, err := getIntOrFloat(requirement.Value)
			if err != nil {
				return spec, err
			}
			spec.minSize = val
		case "max-size":
			val, err := getIntOrFloat(requirement.Value)
			if err != nil {
				return spec, err
			}
			spec.maxSize = val
		case "desired-size":
			// AKS autoscaling owns the node count
		default:
			return spec, fmt.Errorf("pool %s: requirement %s is not supported on Azure", pool.Name, requirement.Key)
		}
	}
	if spec.vmSize == "" {
		return spec, fmt.Errorf("pool %s: instance-type is required on Azure", pool.Name)
	}
	if spec.maxSize == -1 {
		spec.maxSize = spec.minSize
	}
	return spec, nil
}

func (g azureZoneGenerator) getNodePool(pool v1alpha1.Pool) (*unstructured.Unstructured, error) {
	spec, err := parseAzurePool(pool)
	if err != nil {
		return nil, err
	}
	if spec.maxSize < 1 {
		return nil, nil
	}
	if len(g.subnetIDs) == 0 {
		return nil, fmt.Errorf("pool %s: no %s subnets observed", pool.Name, g.env.ComputeSubnetType)
	}
	zonePool := g.zonePool(pool)
	labels := g.getPoolLabels(zonePool)
	var taints []any
	forProvider := map[string]any{
		"kubernetesClusterId": nestedString(g.cluster.Object, "status", "atProvider", "id"),
		"mode":                "User",
		"vmSize":              spec.vmSize,
		"autoScalingEnabled":  true,
		"minCount":            spec.minSize,
		"maxCount":            spec.maxSize,
		// AKS builds a pool without an OS SKU on Ubuntu, so the Zone's pools follow the cluster's own
		"osSku":                    nestedString(g.cluster.Object, "status", "atProvider", "defaultNodePool", "osSku"),
		"orchestratorVersion":      nestedString(g.cluster.Object, "status", "atProvider", "kubernetesVersion"),
		"vnetSubnetId":             g.subnetIDs[0],
		"temporaryNameForRotation": getAzureNodePoolRotationName(zonePool),
		"tags":                     g.getNodePoolTags(zonePool),
	}
	if len(spec.zones) > 0 {
		forProvider["zones"] = toAnySlice(spec.zones)
	}
	if spec.spot {
		forProvider["priority"] = "Spot"
		forProvider["evictionPolicy"] = "Delete"
		forProvider["spotMaxPrice"] = float64(-1)
		// declared as AKS sets them, so the pool doesn't drift from its spec
		labels[azureSpotTaintKey] = azureSpotTaintValue
		taints = append(taints, fmt.Sprintf("%s=%s:NoSchedule", azureSpotTaintKey, azureSpotTaintValue))
	} else {
		// AKS sets it on every pool but a Spot one, which can't have it. Left out of the spec, the
		// provider removes it on every reconcile, and each update undoes the autoscaler's scale-up.
		forProvider["upgradeSettings"] = map[string]any{"maxSurge": azureNodePoolMaxSurge}
	}
	forProvider["nodeLabels"] = toAnyMap(labels)
	if len(taints) > 0 {
		forProvider["nodeTaints"] = taints
	}
	annotations := map[string]any{externalNameAnnotation: getAzureNodePoolName(zonePool)}
	for key, value := range g.getPoolAnnotations(zonePool) {
		annotations[key] = value
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "containerservice.azure.m.upbound.io/v1beta1",
		"kind":       "KubernetesClusterNodePool",
		"metadata": map[string]any{
			"name":        zonePool,
			"namespace":   g.env.AzureProvider,
			"annotations": annotations,
		},
		"spec": map[string]any{
			"managementPolicies": []any{"Observe", "Create", "Update", "Delete"},
			"providerConfigRef":  map[string]any{"kind": "ClusterProviderConfig", "name": g.env.AzureProvider},
			"forProvider":        forProvider,
			"initProvider":       map[string]any{"nodeCount": spec.minSize},
		},
	}}, nil
}

func (g azureZoneGenerator) getNodePoolTags(zonePool string) map[string]any {
	tags := map[string]any{}
	for key, value := range g.env.Tags {
		if value != nil {
			tags[azureTagKey(key)] = *value
		}
	}
	for key, value := range base.GetObjectTags(&g.zone) {
		tags[azureTagKey(key)] = value
	}
	tags[azureTagKey(base.TenancyZoneLabel)] = g.zone.GetName()
	tags[azureTagKey(zonePoolAnnotation)] = zonePool
	return tags
}

// azureTagKey replaces the characters Azure doesn't allow in a tag name: < > % & \ ? /
func azureTagKey(key string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>%&\?/`, r) {
			return '-'
		}
		return r
	}, key)
}

// getAzureNodePoolName derives the AKS name from <zone>-<pool>: its first letters and digits, to
// recognize it, and a hash, to keep it unique. It depends on nothing else, so requirement changes
// rotate the pool instead of replacing it; changing this rule replaces every existing pool.
func getAzureNodePoolName(zonePool string) string {
	return azureNodePoolName(zonePool, "")
}

// getAzureNodePoolRotationName is the name AKS gives the temporary pool while it rotates the nodes. It
// must differ from the pool's own name: with the same one, the pool is deleted before its replacement
// exists.
func getAzureNodePoolRotationName(zonePool string) string {
	if name := azureNodePoolName(zonePool, "r"); name != getAzureNodePoolName(zonePool) {
		return name
	}
	return azureNodePoolName(zonePool, "t")
}

func azureNodePoolName(zonePool, marker string) string {
	hash := sha256.Sum256([]byte(zonePool))
	suffix := marker + hex.EncodeToString(hash[:])[:azureNodePoolHashLength]
	prefix := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, strings.ToLower(zonePool))
	if prefix == "" || prefix[0] < 'a' || prefix[0] > 'z' {
		prefix = "z" + prefix
	}
	if length := azureNodePoolNameMaxLength - len(suffix); len(prefix) > length {
		prefix = prefix[:length]
	}
	return prefix + suffix
}

func toAnySlice(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func toAnyMap(values map[string]string) map[string]any {
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}
