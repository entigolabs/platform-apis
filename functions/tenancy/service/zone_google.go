package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/crossplane/function-sdk-go/resource"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	googleNodePoolNameMaxLength = 40
	googleNodePoolHashLength    = 8

	googleNodePoolLabel = "cloud.google.com/gke-nodepool"

	// GKE can't change a node pool between Spot and on-demand, so each has a node pool of its own
	googleSpotSuffix = ".spot"

	googleLabelMaxLength = 63

	googleGatewayClassPrefix     = "gke-l7-"
	googleIngressClassAnnotation = "kubernetes.io/ingress.class"
)

var (
	// GKE can't change these, so a node pool keeps the ones it was created with
	googleNodePoolImmutableFields   = []string{"maxPodsPerNode"}
	googleNodeConfigImmutableFields = []string{"serviceAccount", "oauthScopes", "bootDiskKmsKey", "shieldedInstanceConfig"}

	googleNodePoolTemplateFields   = []string{"management", "upgradeSettings"}
	googleNodeConfigTemplateFields = []string{"imageType", "diskSizeGb", "diskType", "workloadMetadataConfig", "resourceManagerTags"}
)

type googleZoneGenerator struct {
	zoneGenerator
	cluster      *unstructured.Unstructured
	templatePool *unstructured.Unstructured
}

type googlePoolSpec struct {
	machineType     string
	spot            bool
	zones           []string
	minSize         float64
	maxSize         float64
	preserveVersion bool
}

func GetGoogleNodePoolKey(poolName string, spot bool) string {
	return "nodepool-" + googleVariantName(poolName, spot)
}

func googleVariantName(name string, spot bool) string {
	if spot {
		return name + googleSpotSuffix
	}
	return name
}

func newGoogleZoneGenerator(common zoneGenerator) (googleZoneGenerator, error) {
	g := googleZoneGenerator{zoneGenerator: common}
	g.cluster = firstRequired(g.required, ClusterKey)
	if g.cluster == nil {
		return g, fmt.Errorf("%s not found in required resources", ClusterKey)
	}
	g.templatePool = firstRequired(g.required, TemplateNodePoolKey)
	return g, nil
}

func (g googleZoneGenerator) generate() (map[string]client.Object, error) {
	objs, err := g.generateCommon()
	if err != nil {
		return nil, err
	}
	nodePools, err := g.generateNodePools()
	if err != nil {
		return nil, err
	}
	maps.Copy(objs, nodePools)
	networkPolicies, err := g.generateTargetNetworkPolicies()
	if err != nil {
		return nil, err
	}
	maps.Copy(objs, networkPolicies)
	return objs, nil
}

func (g googleZoneGenerator) generateNodePools() (map[string]client.Object, error) {
	objs := make(map[string]client.Object)
	if len(g.zone.Spec.Pools) == 0 {
		return objs, nil
	}
	if g.templatePool == nil {
		return nil, fmt.Errorf("NodePool %s not found in required resources", TemplateNodePoolName)
	}
	var candidates []nodePoolCandidate
	for _, pool := range g.zone.Spec.Pools {
		candidate, err := g.getNodePoolCandidate(pool)
		if err != nil {
			return nil, err
		}
		if candidate != nil {
			candidates = append(candidates, *candidate)
		}
	}
	nodePoolRollout{
		log:         g.log,
		fields:      googleNodePoolRolloutFields,
		exactFields: googleNodePoolExactFields,
		busy:        g.hasDeletingNodeGroups(),
		draining:    drainingPools(g.required[ZoneNodesKey], "", nil),
	}.apply(objs, candidates)
	return objs, nil
}

func (g googleZoneGenerator) getNodePoolCandidate(pool v1alpha1.Pool) (*nodePoolCandidate, error) {
	spec, err := parseGooglePool(pool)
	if err != nil {
		return nil, err
	}
	if spec.maxSize < 1 {
		return nil, nil
	}
	candidate := nodePoolCandidate{key: GetGoogleNodePoolKey(pool.Name, spec.spot), pool: g.zonePool(pool)}
	if observed, ok := g.observed[resource.Name(candidate.key)]; ok && observed.Resource != nil {
		candidate.observed = &observed.Resource.Unstructured
	}
	candidate.desired, err = g.getNodePool(pool, spec, candidate.observed)
	if err != nil {
		return nil, err
	}
	candidate.empty = g.isEmpty(candidate.desired)
	return &candidate, nil
}

func (g googleZoneGenerator) isEmpty(nodePool *unstructured.Unstructured) bool {
	nodes, known := g.required[ZoneNodesKey]
	name := nodePool.GetAnnotations()[externalNameAnnotation]
	return known && !slices.ContainsFunc(nodes, func(node resource.Required) bool {
		return node.Resource != nil && node.Resource.GetLabels()[googleNodePoolLabel] == name
	})
}

func parseGooglePool(pool v1alpha1.Pool) (googlePoolSpec, error) {
	spec := googlePoolSpec{minSize: 1, maxSize: -1}
	for _, requirement := range pool.Requirements {
		switch requirement.Key {
		case "instance-type":
			if len(requirement.Values) != 1 {
				return spec, fmt.Errorf("pool %s: a GKE node pool takes exactly one instance-type", pool.Name)
			}
			spec.machineType = requirement.Values[0]
		case "zone":
			if len(requirement.Values) == 0 {
				return spec, fmt.Errorf("pool %s: requirement zone needs values", pool.Name)
			}
			spec.zones = slices.Sorted(maps.Keys(base.ToSet(requirement.Values)))
		case "capacity-type":
			switch capacityType := requirement.Value.String(); capacityType {
			case "SPOT":
				spec.spot = true
			case "ON_DEMAND":
				spec.spot = false
			default:
				return spec, fmt.Errorf("pool %s: capacity-type must have the value SPOT or ON_DEMAND, not %q", pool.Name, capacityType)
			}
		case "min-size", "max-size":
			val, err := getIntOrFloat(requirement.Value)
			if err != nil || len(requirement.Values) > 0 || val < 0 {
				return spec, fmt.Errorf("pool %s: requirement %s needs a value of 0 or more", pool.Name, requirement.Key)
			}
			if requirement.Key == "min-size" {
				spec.minSize = val
			} else {
				spec.maxSize = val
			}
		case "google/preserve-kubernetes-version":
			switch preserve := requirement.Value.String(); preserve {
			case "true":
				spec.preserveVersion = true
			case "false":
				spec.preserveVersion = false
			default:
				return spec, fmt.Errorf("pool %s: google/preserve-kubernetes-version must have the value true or false, not %q", pool.Name, preserve)
			}
		case "desired-size":
		default:
			return spec, fmt.Errorf("pool %s: requirement %s is not supported on Google", pool.Name, requirement.Key)
		}
	}
	if spec.machineType == "" {
		return spec, fmt.Errorf("pool %s: instance-type is required on Google", pool.Name)
	}
	if spec.maxSize == -1 && spec.minSize == 0 {
		return spec, fmt.Errorf("pool %s: min-size 0 needs a max-size", pool.Name)
	}
	if spec.maxSize == -1 {
		spec.maxSize = spec.minSize
	}
	if spec.maxSize >= 1 && spec.minSize > spec.maxSize {
		return spec, fmt.Errorf("pool %s: min-size %v is greater than max-size %v", pool.Name, spec.minSize, spec.maxSize)
	}
	return spec, nil
}

func (g googleZoneGenerator) getNodePool(pool v1alpha1.Pool, spec googlePoolSpec, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	version := nestedString(g.cluster.Object, "status", atProviderStatusSection, "masterVersion")
	if version == "" {
		return nil, fmt.Errorf("pool %s: cluster %s has no Kubernetes version in its status yet", pool.Name, g.cluster.GetName())
	}
	template, _, _ := unstructured.NestedMap(g.templatePool.Object, "status", atProviderStatusSection)
	templateConfig, _ := template["nodeConfig"].(map[string]any)
	cluster, location := nestedString(template, "cluster"), nestedString(template, "location")
	zones := spec.zones
	if len(zones) == 0 {
		zones, _, _ = unstructured.NestedStringSlice(template, "nodeLocations")
		slices.Sort(zones)
	}
	if cluster == "" || location == "" || len(zones) == 0 || nestedString(templateConfig, "serviceAccount") == "" {
		return nil, fmt.Errorf("pool %s: node pool %s has no cluster, location, zones or service account in its status yet",
			pool.Name, g.templatePool.GetName())
	}
	if spec.maxSize < float64(len(zones)) {
		return nil, fmt.Errorf("pool %s: max-size %v is less than its %d zones, add a zone requirement or raise max-size",
			pool.Name, spec.maxSize, len(zones))
	}
	zonePool := g.zonePool(pool)
	nodeConfig := map[string]any{
		"machineType":    spec.machineType,
		"spot":           spec.spot,
		"resourceLabels": g.getNodePoolLabels(zonePool),
	}
	copySetFields(nodeConfig, templateConfig, googleNodeConfigTemplateFields)
	if tags := g.getNetworkTags(cluster, templateConfig); len(tags) > 0 {
		nodeConfig["tags"] = tags
	}
	if g.env.TaintZoneNodes {
		nodeConfig["taint"] = []any{map[string]any{"key": base.TenancyZoneLabel, "value": g.zone.Name, "effect": "NO_SCHEDULE"}}
	}
	forProvider := map[string]any{
		"cluster":     cluster,
		"location":    location,
		"autoscaling": map[string]any{"totalMinNodeCount": spec.minSize, "totalMaxNodeCount": spec.maxSize},
		"nodeConfig":  nodeConfig,
	}
	// without a version in its spec the provider leaves a node pool on the one it runs
	if !spec.preserveVersion || current == nil || nestedString(current.Object, "status", atProviderStatusSection, "version") == "" {
		forProvider["version"] = version
	}
	copySetFields(forProvider, template, googleNodePoolTemplateFields)
	immutable, immutableConfig := template, templateConfig
	if current != nil {
		immutable, _, _ = unstructured.NestedMap(current.Object, "spec", forProviderSpecSection)
		immutableConfig, _ = immutable["nodeConfig"].(map[string]any)
	}
	copySetFields(forProvider, immutable, googleNodePoolImmutableFields)
	copySetFields(nodeConfig, immutableConfig, googleNodeConfigImmutableFields)
	annotations := map[string]any{externalNameAnnotation: getGoogleNodePoolName(zonePool, spec.spot)}
	for key, value := range g.getPoolAnnotations(zonePool) {
		annotations[key] = value
	}
	// GKE takes the count per zone: rounded down where rounding up would start above max-size
	perZone := min(math.Ceil(spec.minSize/float64(len(zones))), math.Floor(spec.maxSize/float64(len(zones))))
	np := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "container.gcp.m.upbound.io/v1beta1",
		"kind":       "NodePool",
		"metadata": map[string]any{
			"name":        googleVariantName(zonePool, spec.spot),
			"namespace":   g.env.GoogleProvider,
			"annotations": annotations,
		},
		"spec": map[string]any{
			"managementPolicies": []any{"Observe", "Create", "Update", "Delete"},
			"providerConfigRef":  map[string]any{"kind": "ClusterProviderConfig", "name": g.env.GoogleProvider},
			"forProvider":        forProvider,
			"initProvider":       map[string]any{"initialNodeCount": perZone},
		},
	}}
	// set without a zone requirement too: unset, the node pool keeps the zones it has
	_ = unstructured.SetNestedStringSlice(np.Object, zones, "spec", forProviderSpecSection, "nodeLocations")
	_ = unstructured.SetNestedStringMap(np.Object, g.getPoolLabels(zonePool), "spec", forProviderSpecSection, "nodeConfig", "labels")
	return np, nil
}

func copySetFields(to, from map[string]any, fields []string) {
	for _, field := range fields {
		if value, ok := from[field]; ok && value != nil && value != "" {
			to[field] = value
		}
	}
}

// infralib's GKE module tags a node pool gke-<cluster>-<node pool>, which is the template's own
func (g googleZoneGenerator) getNetworkTags(cluster string, templateConfig map[string]any) []any {
	own := fmt.Sprintf("gke-%s-%s", cluster, g.templatePool.GetAnnotations()[externalNameAnnotation])
	tags, _ := templateConfig["tags"].([]any)
	return slices.DeleteFunc(tags, func(tag any) bool { return tag == own })
}

func (g googleZoneGenerator) getNodePoolLabels(zonePool string) map[string]any {
	labels := map[string]any{}
	set := func(key, value string) {
		if key = googleLabel(key); key != "" && key[0] >= 'a' && key[0] <= 'z' {
			labels[key] = googleLabel(value)
		}
	}
	// sorted, as two keys can become one label; GCP refuses a key that doesn't start with a letter
	for _, key := range slices.Sorted(maps.Keys(g.env.Tags)) {
		if value := g.env.Tags[key]; value != nil {
			set(key, *value)
		}
	}
	zoneTags := base.GetObjectTags(&g.zone)
	for _, key := range slices.Sorted(maps.Keys(zoneTags)) {
		set(key, zoneTags[key])
	}
	set(base.TenancyZoneLabel, g.zone.GetName())
	set(zonePoolAnnotation, zonePool)
	return labels
}

func googleLabel(value string) string {
	value = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(value))
	if len(value) > googleLabelMaxLength {
		value = value[:googleLabelMaxLength]
	}
	return value
}

// changing this rule replaces every existing node pool
func getGoogleNodePoolName(zonePool string, spot bool) string {
	hash := sha256.Sum256([]byte(googleVariantName(zonePool, spot)))
	suffix := "-" + hex.EncodeToString(hash[:])[:googleNodePoolHashLength]
	prefix := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return -1
	}, strings.ToLower(zonePool))
	if prefix == "" || prefix[0] < 'a' || prefix[0] > 'z' {
		prefix = "z" + prefix
	}
	if length := googleNodePoolNameMaxLength - len(suffix); len(prefix) > length {
		prefix = prefix[:length]
	}
	return strings.TrimRight(prefix, "-") + suffix
}

func (g googleZoneGenerator) generateTargetNetworkPolicies() (map[string]client.Object, error) {
	objs := make(map[string]client.Object)
	var peers []networkingv1.NetworkPolicyPeer
	for _, cidr := range g.env.LoadBalancerCIDRs {
		peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	if len(peers) == 0 {
		return objs, nil
	}
	gatewayBlocks := make(map[string][]networkingv1.NetworkPolicyPeer)
	for _, gateway := range g.required[GatewayKey] {
		if gateway.Resource != nil && strings.HasPrefix(nestedString(gateway.Resource.Object, "spec", "gatewayClassName"), googleGatewayClassPrefix) {
			gatewayBlocks[getNamespacedName(gateway.Resource.GetNamespace(), gateway.Resource.GetName())] = peers
		}
	}
	for _, ns := range g.uqNamespaces {
		if ns == "" {
			continue
		}
		ingresses, err := base.ExtractResources[*networkingv1.Ingress](g.required, ns+IngressKey)
		if err != nil {
			return nil, err
		}
		services, err := base.ExtractResources[*corev1.Service](g.required, ns+ServiceKey)
		if err != nil {
			return nil, err
		}
		for _, ingress := range ingresses {
			if !isGKEIngress(ingress) {
				continue
			}
			if backend := ingress.Spec.DefaultBackend; backend != nil && backend.Service != nil {
				addTargetNetworkPolicy(objs, ns, ingress.Name, backend.Service.Name,
					backend.Service.Port.Name, backend.Service.Port.Number, services, peers)
			}
			for _, rule := range ingress.Spec.Rules {
				if rule.HTTP == nil {
					continue
				}
				for _, path := range rule.HTTP.Paths {
					if path.Backend.Service == nil {
						continue
					}
					addTargetNetworkPolicy(objs, ns, ingress.Name, path.Backend.Service.Name,
						path.Backend.Service.Port.Name, path.Backend.Service.Port.Number, services, peers)
				}
			}
		}
		for _, route := range g.required[ns+HTTPRouteKey] {
			routeBlocks := g.getRouteBlocks(route.Resource, gatewayBlocks, ns)
			if len(routeBlocks) == 0 {
				continue
			}
			for _, backend := range g.getHTTPRouteBackends(route.Resource, ns) {
				addTargetNetworkPolicy(objs, ns, route.Resource.GetName(), backend.name,
					"", backend.port, services, routeBlocks)
			}
		}
	}
	return objs, nil
}

// GKE's Ingress controller selects by the annotation and, without one, takes an Ingress with no ingressClassName
func isGKEIngress(ingress *networkingv1.Ingress) bool {
	switch ingress.Annotations[googleIngressClassAnnotation] {
	case "":
		return ingress.Spec.IngressClassName == nil
	case "gce", "gce-internal":
		return true
	}
	return false
}
