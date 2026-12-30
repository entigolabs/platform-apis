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
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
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

	azureNodePoolKind = "KubernetesClusterNodePool"

	// AKS labels every node with its node pool's name
	azureNodePoolLabel = "kubernetes.azure.com/agentpool"
	// AKS keeps the autoscaler from removing the nodes of an upgrade, until the node pool is upgraded
	azureScaleDownDisabledReason = "kubernetes.azure.com/azure-cluster-autoscaler-scale-down-disabled-reason"
	azureUpgradeReason           = "upgrade"

	// tells a pool's Spot node pool from its regular one; pool names can't contain a dot
	azureSpotSuffix = ".spot"

	// The ALB controller reads which Application Gateway for Containers (AGC) serves a Gateway or an
	// Ingress from these annotations: an ApplicationLoadBalancer it manages, by name and namespace, or
	// an AGC deployed outside it, by Azure resource ID.
	azureALBNameAnnotation      = "alb.networking.azure.io/alb-name"
	azureALBNamespaceAnnotation = "alb.networking.azure.io/alb-namespace"
	azureALBIDAnnotation        = "alb.networking.azure.io/alb-id"
	azureALBController          = "alb.networking.azure.io/alb-controller"
	// infralib types the subnets delegated to AGCs public-agc, private-agc, control-agc and service-agc
	azureAGCSubnetTypeSuffix = "-agc"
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

func GetAzureNodePoolKey(poolName string, spot bool) string {
	return "nodepool-" + azureVariantName(poolName, spot)
}

// azureVariantName gives the Spot node pool of a pool a name of its own. AKS can't change the
// priority of a node pool, so the two replace each other.
func azureVariantName(name string, spot bool) string {
	if spot {
		return name + azureSpotSuffix
	}
	return name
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
	networkPolicies, err := g.generateTargetNetworkPolicies()
	if err != nil {
		return nil, err
	}
	maps.Copy(objs, networkPolicies)
	return objs, nil
}

func (g azureZoneGenerator) generateNodePools() (map[string]client.Object, error) {
	objs := make(map[string]client.Object)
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
		log:      g.log,
		fields:   azureNodePoolRolloutFields,
		removals: true,
		busy:     g.hasDeletingNodeGroups(),
		draining: g.replacingPools(),
	}.apply(objs, candidates)
	return objs, nil
}

func (g azureZoneGenerator) getNodePoolCandidate(pool v1alpha1.Pool) (*nodePoolCandidate, error) {
	spec, err := parseAzurePool(pool)
	if err != nil {
		return nil, err
	}
	if spec.maxSize < 1 {
		return nil, nil
	}
	key, otherKey := GetAzureNodePoolKey(pool.Name, spec.spot), GetAzureNodePoolKey(pool.Name, !spec.spot)
	observed, other := g.observedNodePool(key), g.observedNodePool(otherKey)
	current := observed
	if current == nil {
		current = other
	}
	np, err := g.getNodePool(pool, spec, current)
	if err != nil {
		return nil, err
	}
	// The provider doesn't report a node pool for which Azure had no VMs as failed.
	candidate := nodePoolCandidate{key: key, pool: g.zonePool(pool), desired: np, observed: observed,
		lacksNodes: spec.minSize >= 1 && g.isEmpty(np), empty: g.isEmpty(np)}
	if other == nil {
		return &candidate, nil
	}
	otherSpec := spec
	otherSpec.spot = !spec.spot
	retained, err := g.getNodePool(pool, otherSpec, other)
	if err != nil {
		return nil, err
	}
	copyFields(retained, other, azureNodePoolRolloutFields)
	candidate.replaced = map[string]replacedNodePool{otherKey: {retained: retained, observed: other}}
	candidate.empty = candidate.empty && g.isEmpty(other)
	candidate.awaitingNodes = !g.isEmpty(other) && !g.hasReadyNode(np)
	// The replacement starts with as many nodes as it takes over, and at least one: the old node pool
	// stays until it has one, and the autoscaler adds none while the pods fit on the old nodes.
	nodeCount, _, _ := unstructured.NestedFieldNoCopy(other.Object, "status", atProviderStatusSection, "nodeCount")
	size := min(max(float64(toInt64(nodeCount)), spec.minSize, 1), spec.maxSize)
	_ = unstructured.SetNestedField(np.Object, size, "spec", "initProvider", "nodeCount")
	return &candidate, nil
}

// replacingPools returns the zone pools that still replace nodes. A provider that restarts during an
// upgrade, as its own node is upgraded too, reports the pool as upgraded while AKS still works on it.
// So the nodes tell: one has the old version, or AKS marks it as part of an upgrade.
func (g azureZoneGenerator) replacingPools() map[string]bool {
	nodes := g.required[ZoneNodesKey]
	pools := drainingPools(nodes, "", nil)
	for _, node := range nodes {
		if node.Resource != nil && node.Resource.GetAnnotations()[azureScaleDownDisabledReason] == azureUpgradeReason {
			pools[node.Resource.GetLabels()[zonePoolAnnotation]] = true
		}
	}
	for _, observed := range g.observed {
		if observed.Resource == nil || observed.Resource.GetKind() != azureNodePoolKind {
			continue
		}
		name := observed.Resource.GetAnnotations()[externalNameAnnotation]
		version := nestedString(observed.Resource.Object, "spec", forProviderSpecSection, "orchestratorVersion")
		for _, node := range nodes {
			if isNodeOf(node, name) && !runsVersion(node.Resource, version) {
				pools[node.Resource.GetLabels()[zonePoolAnnotation]] = true
			}
		}
	}
	return pools
}

// runsVersion reports whether the node runs version, which may leave out the patch version.
func runsVersion(node *unstructured.Unstructured, version string) bool {
	kubelet := strings.TrimPrefix(nestedString(node.Object, "status", "nodeInfo", "kubeletVersion"), "v")
	return kubelet == "" || version == "" || kubelet == version || strings.HasPrefix(kubelet, version+".")
}

// isEmpty reports whether the cluster has no node of the AKS node pool, nor of the temporary one that
// holds its nodes during a rotation. It isn't known before Crossplane has read the nodes.
func (g azureZoneGenerator) isEmpty(nodePool *unstructured.Unstructured) bool {
	nodes, known := g.required[ZoneNodesKey]
	name := nodePool.GetAnnotations()[externalNameAnnotation]
	temporaryName := nestedString(nodePool.Object, "spec", forProviderSpecSection, "temporaryNameForRotation")
	return known && !slices.ContainsFunc(nodes, func(node resource.Required) bool {
		return isNodeOf(node, name) || isNodeOf(node, temporaryName)
	})
}

func (g azureZoneGenerator) hasReadyNode(nodePool *unstructured.Unstructured) bool {
	name := nodePool.GetAnnotations()[externalNameAnnotation]
	return slices.ContainsFunc(g.required[ZoneNodesKey], func(node resource.Required) bool {
		return isNodeOf(node, name) && isNodeReady(node.Resource)
	})
}

func isNodeOf(node resource.Required, nodePoolName string) bool {
	return nodePoolName != "" && node.Resource != nil && node.Resource.GetLabels()[azureNodePoolLabel] == nodePoolName
}

func isNodeReady(node *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(node.Object, "status", "conditions")
	return slices.ContainsFunc(conditions, func(c any) bool {
		condition, _ := c.(map[string]any)
		return condition[conditionTypeKey] == conditionTypeReady && condition[conditionStatusKey] == conditionTrue
	})
}

func (g azureZoneGenerator) observedNodePool(key string) *unstructured.Unstructured {
	if observed, ok := g.observed[resource.Name(key)]; ok && observed.Resource != nil {
		return &observed.Resource.Unstructured
	}
	return nil
}

// nodePoolSubnetID keeps a pool in its subnet unless that is known to be of another type, as moving it
// replaces its nodes. A subnet whose observer has no status yet, or is gone, isn't known.
func (g azureZoneGenerator) nodePoolSubnetID(current *unstructured.Unstructured) string {
	if current != nil {
		id := nestedString(current.Object, "spec", forProviderSpecSection, "vnetSubnetId")
		if id != "" && !g.hasOtherSubnetType(id) {
			return id
		}
	}
	if len(g.subnetIDs) == 0 {
		return ""
	}
	return g.subnetIDs[0]
}

func (g azureZoneGenerator) hasOtherSubnetType(id string) bool {
	return slices.ContainsFunc(g.required[SubnetsKey], func(subnet resource.Required) bool {
		return subnet.Resource != nil && subnet.Resource.GetLabels()[subnetTypeLabel] != g.env.ComputeSubnetType &&
			strings.EqualFold(nestedString(subnet.Resource.Object, "status", atProviderStatusSection, "id"), id)
	})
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
		case "min-size":
			val, err := getAzurePoolSize(pool.Name, requirement)
			if err != nil {
				return spec, err
			}
			spec.minSize = val
		case "max-size":
			val, err := getAzurePoolSize(pool.Name, requirement)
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

func getAzurePoolSize(poolName string, requirement v1alpha1.Requirement) (float64, error) {
	if len(requirement.Values) > 0 {
		return 0, fmt.Errorf("pool %s: requirement %s needs a value, not values", poolName, requirement.Key)
	}
	size, err := getIntOrFloat(requirement.Value)
	if err != nil {
		return 0, fmt.Errorf("pool %s: requirement %s: %w", poolName, requirement.Key, err)
	}
	if size < 0 {
		return 0, fmt.Errorf("pool %s: requirement %s can't be negative", poolName, requirement.Key)
	}
	return size, nil
}

// getNodePool generates the pool's node pool. current is the one whose subnet it stays in, if any.
func (g azureZoneGenerator) getNodePool(pool v1alpha1.Pool, spec azurePoolSpec, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	subnetID := g.nodePoolSubnetID(current)
	if subnetID == "" {
		return nil, fmt.Errorf("pool %s: no %s subnets observed", pool.Name, g.env.ComputeSubnetType)
	}
	clusterID := nestedString(g.cluster.Object, "status", atProviderStatusSection, "id")
	version := nestedString(g.cluster.Object, "status", atProviderStatusSection, "kubernetesVersion")
	osSKU := nestedString(g.cluster.Object, "status", atProviderStatusSection, "defaultNodePool", "osSku")
	if clusterID == "" || version == "" || osSKU == "" {
		return nil, fmt.Errorf("pool %s: cluster %s has no ID, Kubernetes version or OS SKU in its status yet", pool.Name, g.cluster.GetName())
	}
	zonePool := g.zonePool(pool)
	name := azureVariantName(zonePool, spec.spot)
	labels := g.getPoolLabels(zonePool)
	var taints []any
	if g.env.TaintZoneNodes {
		taints = append(taints, fmt.Sprintf("%s=%s:NoSchedule", base.TenancyZoneLabel, g.zone.Name))
	}
	forProvider := map[string]any{
		"kubernetesClusterId": clusterID,
		"mode":                "User",
		"vmSize":              spec.vmSize,
		"autoScalingEnabled":  true,
		"minCount":            spec.minSize,
		"maxCount":            spec.maxSize,
		// AKS builds a pool without an OS SKU on Ubuntu, so the Zone's pools follow the cluster's own
		"osSku":                    osSKU,
		"orchestratorVersion":      version,
		"vnetSubnetId":             subnetID,
		"temporaryNameForRotation": getAzureNodePoolRotationName(name),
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
	annotations := map[string]any{externalNameAnnotation: getAzureNodePoolName(name)}
	for key, value := range g.getPoolAnnotations(zonePool) {
		annotations[key] = value
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "containerservice.azure.m.upbound.io/v1beta1",
		"kind":       azureNodePoolKind,
		"metadata": map[string]any{
			"name":        name,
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

// generateTargetNetworkPolicies lets the AGC in front of a Zone's Ingress or HTTPRoute reach its
// backends. An AGC sends the traffic to the pods from the addresses of the subnet it is associated with.
func (g azureZoneGenerator) generateTargetNetworkPolicies() (map[string]client.Object, error) {
	agc := g.getAGCSubnets()
	gatewayBlocks := make(map[string][]networkingv1.NetworkPolicyPeer)
	for _, gateway := range g.required[GatewayKey] {
		if gateway.Resource == nil {
			continue
		}
		namespace := gateway.Resource.GetNamespace()
		if blocks := agc.blocks(gateway.Resource.GetAnnotations(), namespace); len(blocks) > 0 {
			gatewayBlocks[getNamespacedName(namespace, gateway.Resource.GetName())] = blocks
		}
	}
	albClasses := make(map[string]bool)
	for _, ingressClass := range g.ingressClasses {
		if ingressClass.Spec.Controller == azureALBController {
			albClasses[ingressClass.Name] = true
		}
	}
	objs := make(map[string]client.Object)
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
			if ingress.Spec.IngressClassName == nil || !albClasses[*ingress.Spec.IngressClassName] {
				continue
			}
			blocks := agc.blocks(ingress.Annotations, ns)
			if len(blocks) == 0 {
				continue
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
						path.Backend.Service.Port.Name, path.Backend.Service.Port.Number, services, blocks)
				}
			}
		}
		for _, route := range g.required[ns+HTTPRouteKey] {
			blocks := g.getRouteBlocks(route.Resource, gatewayBlocks, ns)
			if len(blocks) == 0 {
				continue
			}
			for _, backend := range g.getHTTPRouteBackends(route.Resource, ns) {
				addTargetNetworkPolicy(objs, ns, route.Resource.GetName(), backend.name,
					"", backend.port, services, blocks)
			}
		}
	}
	return objs, nil
}

// agcSubnets holds the address ranges an AGC's traffic can come from.
type agcSubnets struct {
	// observed subnet ID, lowercased as Azure IDs are case-insensitive -> address prefixes
	prefixes map[string][]string
	// ApplicationLoadBalancer namespace/name -> IDs of the subnets it is associated with
	associations map[string][]string
	// the AGC subnets no ApplicationLoadBalancer is associated with, used by AGCs deployed outside the ALB controller
	unmanaged []networkingv1.NetworkPolicyPeer
}

func (g azureZoneGenerator) getAGCSubnets() agcSubnets {
	agc := agcSubnets{prefixes: make(map[string][]string), associations: make(map[string][]string)}
	associated := make(map[string]bool)
	for _, alb := range g.required[ApplicationLoadBalancerKey] {
		if alb.Resource == nil {
			continue
		}
		ids, _, _ := unstructured.NestedStringSlice(alb.Resource.Object, "spec", "associations")
		key := getNamespacedName(alb.Resource.GetNamespace(), alb.Resource.GetName())
		for _, id := range ids {
			agc.associations[key] = append(agc.associations[key], strings.ToLower(id))
			associated[strings.ToLower(id)] = true
		}
	}
	var unmanaged []string
	for _, subnet := range g.required[SubnetsKey] {
		if subnet.Resource == nil {
			continue
		}
		id := strings.ToLower(nestedString(subnet.Resource.Object, "status", atProviderStatusSection, "id"))
		prefixes, _, _ := unstructured.NestedStringSlice(subnet.Resource.Object, "status", atProviderStatusSection, "addressPrefixes")
		if id == "" || len(prefixes) == 0 {
			continue
		}
		agc.prefixes[id] = prefixes
		if strings.HasSuffix(subnet.Resource.GetLabels()[subnetTypeLabel], azureAGCSubnetTypeSuffix) && !associated[id] {
			unmanaged = append(unmanaged, prefixes...)
		}
	}
	agc.unmanaged = ipBlockPeers(unmanaged)
	return agc
}

// blocks gives the address ranges of the AGC that the annotations of a Gateway or an Ingress in
// namespace name. An ApplicationLoadBalancer without a namespace annotation is in the object's own.
func (a agcSubnets) blocks(annotations map[string]string, namespace string) []networkingv1.NetworkPolicyPeer {
	if name := annotations[azureALBNameAnnotation]; name != "" {
		if ns := annotations[azureALBNamespaceAnnotation]; ns != "" {
			namespace = ns
		}
		var prefixes []string
		for _, id := range a.associations[getNamespacedName(namespace, name)] {
			prefixes = append(prefixes, a.prefixes[id]...)
		}
		return ipBlockPeers(prefixes)
	}
	if annotations[azureALBIDAnnotation] != "" {
		return a.unmanaged
	}
	return nil
}

// ipBlockPeers sorts the prefixes and drops repeats, so the policy doesn't change with the order
// the subnets are read in.
func ipBlockPeers(prefixes []string) []networkingv1.NetworkPolicyPeer {
	slices.Sort(prefixes)
	var peers []networkingv1.NetworkPolicyPeer
	for _, prefix := range slices.Compact(prefixes) {
		peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: prefix}})
	}
	return peers
}
