package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	ec2v1beta1 "github.com/upbound/provider-aws/v2/apis/cluster/ec2/v1beta1"
	eksv1beta1 "github.com/upbound/provider-aws/v2/apis/cluster/eks/v1beta1"
	eksv1beta2 "github.com/upbound/provider-aws/v2/apis/cluster/eks/v1beta2"
	iamv1beta1 "github.com/upbound/provider-aws/v2/apis/cluster/iam/v1beta1"
	kmsv1beta1 "github.com/upbound/provider-aws/v2/apis/cluster/kms/v1beta1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type awsZoneGenerator struct {
	zoneGenerator
	vpc            ec2v1beta1.VPC
	kmsDataAlias   kmsv1beta1.Alias
	securityGroup  ec2v1beta1.SecurityGroup
	cluster        eksv1beta2.Cluster
	subnets        []*ec2v1beta1.Subnet
	computeSubnets []*ec2v1beta1.Subnet
}

func newAWSZoneGenerator(common zoneGenerator) (awsZoneGenerator, error) {
	g := awsZoneGenerator{zoneGenerator: common}
	if err := base.ExtractRequiredResource(g.required, VPCKey, &g.vpc); err != nil {
		return g, err
	}
	if _, err := base.ExtractOptionalResource(g.required, KMSDataAliasKey, &g.kmsDataAlias); err != nil {
		return g, err
	}
	if err := base.ExtractRequiredResource(g.required, SecurityGroupKey, &g.securityGroup); err != nil {
		return g, err
	}
	if err := base.ExtractRequiredResource(g.required, ClusterKey, &g.cluster); err != nil {
		return g, err
	}
	subnets, err := base.ExtractResources[*ec2v1beta1.Subnet](g.required, SubnetsKey)
	if err != nil {
		return g, err
	}
	g.subnets = subnets
	g.computeSubnets = filterSubnetsByType(subnets, g.env.ComputeSubnetType)
	return g, nil
}

func (g awsZoneGenerator) generate() (map[string]client.Object, error) {
	objs, err := g.generateCommon()
	if err != nil {
		return nil, err
	}
	maps.Copy(objs, g.generateLaunchTemplates())
	nodePools, err := g.generateNodePools()
	if err != nil {
		return nil, err
	}
	maps.Copy(objs, nodePools)
	secretStore, err := g.generateSecretStore()
	if err != nil {
		return nil, err
	}
	maps.Copy(objs, secretStore)
	networkPolicies, err := g.generateTargetNetworkPolicies()
	if err != nil {
		return nil, err
	}
	maps.Copy(objs, networkPolicies)
	return objs, nil
}

const (
	albActionAnnotationPrefix = "alb.ingress.kubernetes.io/actions."
	nodeAssumeRolePolicy      = `{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {
        "Service": "ec2.amazonaws.com"
      },
      "Action": "sts:AssumeRole"
    }
  ]
}`
)

type albAction struct {
	Type          string            `json:"type"`
	ForwardConfig *albForwardConfig `json:"forwardConfig"`
}

type albForwardConfig struct {
	TargetGroups []albTargetGroup `json:"targetGroups"`
}

type albTargetGroup struct {
	ServiceName string             `json:"serviceName"`
	ServicePort intstr.IntOrString `json:"servicePort"`
}

func GetLaunchTemplateKey(zone, poolName string) string {
	return "launchtemplate-" + zone + "-" + poolName
}

func GetRoleKey(zone string) string {
	return "role-" + zone
}

func GetRoleWNAttachmentKey(zone string) string {
	return "rpa-wn-" + zone
}

func GetRoleECRROAttachmentKey(zone string) string {
	return "rpa-ecr-ro-" + zone
}

func GetRoleSSMAttachmentKey(zone string) string {
	return "rpa-ssm-" + zone
}

func GetRoleECRProxyAttachmentKey(zone string) string {
	return "rpa-ecr-proxy-" + zone
}

func GetAccessentryKey(zone string) string {
	return "ae-" + zone
}

func GetNodeGroupKey(poolName, hash string) string {
	return "nodepool-" + poolName + "-" + hash
}

func (g awsZoneGenerator) generateLaunchTemplates() map[string]client.Object {
	objs := make(map[string]client.Object)
	zoneName := g.zone.GetName()
	labels := map[string]string{
		base.TenancyZoneLabel: zoneName,
	}
	emptyString := ""
	ZoneResourceTags := base.GetObjectTags(&g.zone)

	for _, pool := range g.zone.Spec.Pools {
		zonePool := fmt.Sprintf("%s-%s", zoneName, pool.Name)
		annotations := g.getPoolAnnotations(zonePool)
		tags := make(map[string]*string)
		maps.Copy(tags, g.env.Tags)
		tags[base.TenancyZoneLabel] = &zoneName
		tags[zonePoolAnnotation] = &zonePool
		instanceTags := make(map[string]*string)
		maps.Copy(instanceTags, tags)
		instanceTags["Name"] = &zonePool
		instanceTags[base.TenancyZoneAWSTag] = &g.zone.Name
		volumeTags := make(map[string]*string)
		maps.Copy(volumeTags, tags)
		volumeTags["Name"] = base.StringPtr(zonePool + "-root")
		volumeTags[base.TenancyZoneAWSTag] = &g.zone.Name
		for key, value := range ZoneResourceTags {
			instanceTags[key] = &value
			volumeTags[key] = &value
		}

		var securityGroupIds []*string
		if g.securityGroup.Status.AtProvider.ID != nil {
			securityGroupIds = []*string{g.securityGroup.Status.AtProvider.ID}
		}
		for _, requirement := range pool.Requirements {
			switch requirement.Key {
			case "security-groups":
				for _, sg := range requirement.Values {
					securityGroupIds = append(securityGroupIds, &sg)
				}
			}
		}

		lt := &ec2v1beta1.LaunchTemplate{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "ec2.aws.upbound.io/v1beta1",
				Kind:       "LaunchTemplate",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:        zonePool,
				Annotations: annotations,
				Labels:      labels,
			},
			Spec: ec2v1beta1.LaunchTemplateSpec{
				ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
					ManagementPolicies: []xpv2.ManagementAction{xpv2.ManagementActionAll},
					ProviderConfigReference: &xpv2.Reference{
						Name: g.env.AWSProvider,
					},
					DeletionPolicy: "Delete",
				},
				ForProvider: ec2v1beta1.LaunchTemplateParameters_2{
					Name:                  &zonePool,
					UserData:              &emptyString,
					Description:           &zonePool,
					Region:                g.vpc.Spec.ForProvider.Region,
					DisableAPITermination: base.BoolPtr(false),
					DisableAPIStop:        base.BoolPtr(false),
					UpdateDefaultVersion:  base.BoolPtr(true),
					MetadataOptions: []ec2v1beta1.LaunchTemplateMetadataOptionsParameters{{
						HTTPEndpoint:            base.StringPtr("enabled"),
						HTTPProtocolIPv6:        &emptyString,
						HTTPPutResponseHopLimit: base.Float64Ptr(1),
						HTTPTokens:              base.StringPtr("required"),
						InstanceMetadataTags:    &emptyString,
					}},
					VPCSecurityGroupIds: securityGroupIds,
					Tags:                tags,
					TagSpecifications: []ec2v1beta1.TagSpecificationsParameters{
						{
							ResourceType: base.StringPtr("instance"),
							Tags:         instanceTags,
						},
						{
							ResourceType: base.StringPtr("volume"),
							Tags:         volumeTags,
						},
					},
				},
				InitProvider: ec2v1beta1.LaunchTemplateInitParameters_2{
					BlockDeviceMappings: []ec2v1beta1.BlockDeviceMappingsInitParameters{{
						DeviceName: base.StringPtr("/dev/xvda"),
						EBS: []ec2v1beta1.EBSInitParameters{{
							DeleteOnTermination:      base.StringPtr("true"),
							VolumeSize:               base.Float64Ptr(50),
							Throughput:               base.Float64Ptr(0),
							VolumeInitializationRate: base.Float64Ptr(0),
							SnapshotID:               &emptyString,
							Iops:                     base.Float64Ptr(0),
							VolumeType:               base.StringPtr("gp3"),
							Encrypted:                base.StringPtr("true"),
							KMSKeyID:                 g.kmsDataAlias.Status.AtProvider.Arn,
						}},
						NoDevice:    &emptyString,
						VirtualName: &emptyString,
					}},
				},
			},
		}
		objs[GetLaunchTemplateKey(g.zone.Name, pool.Name)] = lt
	}
	return objs
}

func (g awsZoneGenerator) generateNodePools() (map[string]client.Object, error) {
	objs := make(map[string]client.Object)
	objs[GetRoleKey(g.zone.Name)] = g.getIAMRole(g.zone.Name, nodeAssumeRolePolicy)
	objs[GetRoleWNAttachmentKey(g.zone.Name)] = g.getIAMRolePolicyAttachment(g.zone.Name+"-wn",
		"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy")
	objs[GetRoleECRROAttachmentKey(g.zone.Name)] = g.getIAMRolePolicyAttachment(g.zone.Name+"-ecr-ro",
		"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly")
	objs[GetRoleSSMAttachmentKey(g.zone.Name)] = g.getIAMRolePolicyAttachment(g.zone.Name+"-ssm",
		"arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore")
	objs[GetRoleECRProxyAttachmentKey(g.zone.Name)] = g.getIAMRolePolicyAttachmentWithArnRef(g.zone.Name+"-ecr-proxy",
		"ecr-proxy")
	accessEntry := g.getAccessEntry(g.zone.Name)
	objs[GetAccessentryKey(g.zone.Name)] = accessEntry
	rollout := nodePoolRollout{
		log:        g.log,
		fields:     awsNodeGroupRolloutFields,
		stateField: awsNodeGroupStateField,
		busy:       g.hasDeletingNodeGroups() || g.launchTemplatesUpdating(),
		draining:   drainingPools(g.required[ZoneNodesKey], eksNodeGroupLabel, g.nodeGroupNames()),
	}
	subnetsResolved := g.computeSubnetsResolved()
	var candidates []nodePoolCandidate
	for _, pool := range g.zone.Spec.Pools {
		observedGroups := g.observedNodeGroups(pool.Name)
		launchTemplateObj, err := g.getObservedLaunchTemplate(pool.Name)
		if err != nil {
			return nil, err
		}
		if launchTemplateObj == nil || launchTemplateObj.Status.AtProvider.LatestVersion == nil || !subnetsResolved {
			// The NodeGroup can't be generated yet, keep the existing ones as they are.
			retained, err := g.retainNodeGroups(pool, observedGroups)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, retained...)
			continue
		}
		candidate, err := g.getNodeGroupCandidate(pool, *launchTemplateObj, observedGroups)
		if err != nil {
			return nil, err
		}
		if candidate != nil {
			candidates = append(candidates, *candidate)
		}
	}
	rollout.apply(objs, candidates)
	return objs, nil
}

var nodeGroupHashPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)

func (g awsZoneGenerator) getObservedLaunchTemplate(poolName string) (*ec2v1beta1.LaunchTemplate, error) {
	observed, ok := g.observed[resource.Name(GetLaunchTemplateKey(g.zone.Name, poolName))]
	if !ok || observed.Resource == nil || observed.Resource.Object == nil {
		return nil, nil
	}
	var launchTemplate ec2v1beta1.LaunchTemplate
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(observed.Resource.Object, &launchTemplate); err != nil {
		return nil, err
	}
	return &launchTemplate, nil
}

// observedNodeGroups returns the pool's observed NodeGroups by resource name.
func (g awsZoneGenerator) observedNodeGroups(poolName string) map[string]*unstructured.Unstructured {
	prefix := GetNodeGroupKey(poolName, "")
	groups := make(map[string]*unstructured.Unstructured)
	for name, observed := range g.observed {
		key := string(name)
		if observed.Resource == nil || !strings.HasPrefix(key, prefix) ||
			!nodeGroupHashPattern.MatchString(strings.TrimPrefix(key, prefix)) {
			continue
		}
		groups[key] = &observed.Resource.Unstructured
	}
	return groups
}

// hasDeletingNodeGroups reports whether a NodeGroup of the zone, or an AKS node pool, is being deleted.
// Crossplane stops observing it once it's removed from desired, while its nodes are still drained.
func (g zoneGenerator) hasDeletingNodeGroups() bool {
	for _, ng := range g.required[NodeGroupsKey] {
		if ng.Resource != nil && ng.Resource.GetDeletionTimestamp() != nil {
			return true
		}
	}
	return false
}

// launchTemplatesUpdating reports whether a pool's LaunchTemplate is getting a new version. Holding
// until all are done keeps the release order fixed. Otherwise a later pool can be released before an
// earlier pool's change shows up, and the next reconcile, reading the released NodeGroup's old spec
// from Crossplane's cache, releases the earlier pool too and reverts the later one.
func (g awsZoneGenerator) launchTemplatesUpdating() bool {
	for _, pool := range g.zone.Spec.Pools {
		observed, ok := g.observed[resource.Name(GetLaunchTemplateKey(g.zone.Name, pool.Name))]
		if ok && observed.Resource != nil && updating(&observed.Resource.Unstructured) {
			return true
		}
	}
	return false
}

// nodeGroupNames returns the EKS names of the zone's NodeGroups, including the ones being deleted.
func (g awsZoneGenerator) nodeGroupNames() map[string]bool {
	names := make(map[string]bool)
	for _, ng := range g.required[NodeGroupsKey] {
		if ng.Resource == nil {
			continue
		}
		name := ng.Resource.GetAnnotations()[externalNameAnnotation]
		if name == "" {
			name = ng.Resource.GetName()
		}
		names[name] = true
	}
	return names
}

// computeSubnetsResolved reports whether every compute subnet has the status needed to select the
// NodeGroup subnets, as a missing one would change the subnets and so replace the NodeGroups.
func (g awsZoneGenerator) computeSubnetsResolved() bool {
	for _, subnet := range g.computeSubnets {
		if subnet.Status.AtProvider.ID == nil || subnet.Status.AtProvider.AvailabilityZone == nil {
			return false
		}
	}
	return true
}

func (g awsZoneGenerator) retainNodeGroups(pool v1alpha1.Pool, observedGroups map[string]*unstructured.Unstructured) ([]nodePoolCandidate, error) {
	var candidates []nodePoolCandidate
	for _, key := range slices.Sorted(maps.Keys(observedGroups)) {
		ng, err := g.retainedNodeGroup(pool, observedGroups[key])
		if err != nil {
			return nil, err
		}
		if ng == nil {
			continue
		}
		candidates = append(candidates, nodePoolCandidate{key: key, pool: g.zonePool(pool), desired: ng, observed: observedGroups[key]})
	}
	return candidates, nil
}

func (g awsZoneGenerator) getNodeGroupCandidate(pool v1alpha1.Pool, launchTemplate ec2v1beta1.LaunchTemplate,
	observedGroups map[string]*unstructured.Unstructured) (*nodePoolCandidate, error) {
	key, ng, err := g.getNodeGroup(pool, launchTemplate)
	if err != nil || ng == nil {
		return nil, err
	}
	key = g.selectNodeGroupKey(pool.Name, key, ng, observedGroups)
	candidate := nodePoolCandidate{key: key, pool: g.zonePool(pool), desired: ng, observed: observedGroups[key]}
	if candidate.observed != nil {
		ng.SetName(candidate.observed.GetName())
	}
	var replacedSize float64
	for _, oldKey := range slices.Sorted(maps.Keys(observedGroups)) {
		if oldKey == key {
			continue
		}
		old := observedGroups[oldKey]
		retained, err := g.retainedNodeGroup(pool, old)
		if err != nil {
			return nil, err
		}
		if candidate.replaced == nil {
			candidate.replaced = make(map[string]replacedNodePool)
		}
		candidate.replaced[oldKey] = replacedNodePool{retained: retained, observed: old}
		replacedSize += nodeGroupDesiredSize(old)
	}
	if candidate.observed == nil && replacedSize > 0 {
		seedDesiredSize(ng, replacedSize)
	}
	return &candidate, nil
}

// selectNodeGroupKey keeps the observed NodeGroup that has the fields EKS can't update in place.
// Otherwise a new NodeGroup replaces the observed ones.
func (g awsZoneGenerator) selectNodeGroupKey(poolName, key string, desired *unstructured.Unstructured,
	observedGroups map[string]*unstructured.Unstructured) string {
	for _, observedKey := range slices.Sorted(maps.Keys(observedGroups)) {
		if forceNewFieldsMatch(desired, observedGroups[observedKey]) {
			return observedKey
		}
	}
	if _, taken := observedGroups[key]; !taken {
		return key
	}
	hash := forceNewFieldsHash(desired)
	desired.SetName(fmt.Sprintf("%s-%s-%s", g.zone.GetName(), poolName, hash))
	return GetNodeGroupKey(poolName, hash)
}

func forceNewFieldsMatch(desired, observed *unstructured.Unstructured) bool {
	for _, field := range awsNodeGroupForceNewFields {
		path := append(slices.Clone(forProviderPath), field)
		d, found, _ := unstructured.NestedFieldNoCopy(desired.Object, path...)
		if !found {
			continue
		}
		o, _, _ := unstructured.NestedFieldNoCopy(observed.Object, path...)
		if field == awsNodeGroupSubnetIDsField {
			d, o = sortedStrings(d), sortedStrings(o)
		}
		if !containsValue(d, o) {
			return false
		}
	}
	return true
}

func forceNewFieldsHash(desired *unstructured.Unstructured) string {
	var values []any
	for _, field := range awsNodeGroupForceNewFields {
		value, _, _ := unstructured.NestedFieldNoCopy(desired.Object, append(slices.Clone(forProviderPath), field)...)
		if field == awsNodeGroupSubnetIDsField {
			value = sortedStrings(value)
		}
		values = append(values, value)
	}
	data, _ := json.Marshal(values)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])[:8]
}

func sortedStrings(value any) any {
	items, ok := value.([]any)
	if !ok {
		return value
	}
	var values []string
	for _, item := range items {
		if s, ok := item.(string); ok {
			values = append(values, s)
		}
	}
	slices.Sort(values)
	sorted := make([]any, len(values))
	for i, v := range values {
		sorted[i] = v
	}
	return sorted
}

func nodeGroupDesiredSize(observed *unstructured.Unstructured) float64 {
	configs, _, _ := unstructured.NestedSlice(observed.Object, append(slices.Clone(atProviderPath), "scalingConfig")...)
	if len(configs) == 0 {
		return 0
	}
	config, _ := configs[0].(map[string]any)
	return float64(toInt64(config["desiredSize"]))
}

// seedDesiredSize creates the replacing NodeGroup with the size of the replaced ones, within its limits.
func seedDesiredSize(ng *unstructured.Unstructured, size float64) {
	configs, _, _ := unstructured.NestedSlice(ng.Object, append(slices.Clone(forProviderPath), "scalingConfig")...)
	if len(configs) == 0 {
		return
	}
	config, _ := configs[0].(map[string]any)
	minSize, maxSize := float64(toInt64(config["minSize"])), float64(toInt64(config["maxSize"]))
	size = min(max(size, minSize), maxSize)
	_ = unstructured.SetNestedSlice(ng.Object, []any{map[string]any{"desiredSize": size}}, "spec", "initProvider", "scalingConfig")
}

// retainedNodeGroup generates the pool's NodeGroup with the observed values of the fields that would
// replace its nodes or the group itself, so that only the other pool changes reach it.
func (g awsZoneGenerator) retainedNodeGroup(pool v1alpha1.Pool, observed *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	launchTemplate := ec2v1beta1.LaunchTemplate{}
	launchTemplate.Status.AtProvider.LatestVersion = base.Float64Ptr(0)
	_, ng, err := g.getNodeGroup(pool, launchTemplate)
	if err != nil || ng == nil {
		return nil, err
	}
	copyFields(ng, observed, slices.Concat(awsNodeGroupRolloutFields, awsNodeGroupForceNewFields))
	unstructured.RemoveNestedField(ng.Object, "spec", "initProvider")
	ng.SetName(observed.GetName())
	return ng, nil
}

func (g awsZoneGenerator) getIAMRole(name, assumeRolePolicy string) *iamv1beta1.Role {
	return &iamv1beta1.Role{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "iam.aws.upbound.io/v1beta1",
			Kind:       "Role",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: g.zoneAnnotations,
		},
		Spec: iamv1beta1.RoleSpec{
			ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
				ManagementPolicies: []xpv2.ManagementAction{xpv2.ManagementActionAll},
				ProviderConfigReference: &xpv2.Reference{
					Name: g.env.AWSProvider,
				},
			},
			ForProvider: iamv1beta1.RoleParameters{
				AssumeRolePolicy: base.StringPtr(assumeRolePolicy),
				Tags:             g.zoneTags,
			},
		},
	}
}

func (g awsZoneGenerator) getIAMRolePolicyAttachment(name, policyArn string) *iamv1beta1.RolePolicyAttachment {
	return &iamv1beta1.RolePolicyAttachment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "iam.aws.upbound.io/v1beta1",
			Kind:       "RolePolicyAttachment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: g.zoneAnnotations,
		},
		Spec: iamv1beta1.RolePolicyAttachmentSpec{
			ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
				ProviderConfigReference: &xpv2.Reference{
					Name: g.env.AWSProvider,
				},
			},
			ForProvider: iamv1beta1.RolePolicyAttachmentParameters{
				PolicyArn: &policyArn,
				RoleRef: &xpv2.Reference{
					Name: g.zone.Name,
				},
			},
		},
	}
}

func (g awsZoneGenerator) getIAMRolePolicyAttachmentWithArnRef(name, policyArnRef string) *iamv1beta1.RolePolicyAttachment {
	return &iamv1beta1.RolePolicyAttachment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "iam.aws.upbound.io/v1beta1",
			Kind:       "RolePolicyAttachment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: g.zoneAnnotations,
		},
		Spec: iamv1beta1.RolePolicyAttachmentSpec{
			ForProvider: iamv1beta1.RolePolicyAttachmentParameters{
				PolicyArnRef: &xpv2.Reference{Name: policyArnRef},
				RoleRef: &xpv2.Reference{
					Name: g.zone.Name,
				},
			},
			ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
				ProviderConfigReference: &xpv2.Reference{
					Name: g.env.AWSProvider,
				},
			},
		},
	}
}

func (g awsZoneGenerator) getAccessEntry(name string) client.Object {
	return &eksv1beta1.AccessEntry{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "eks.aws.upbound.io/v1beta1",
			Kind:       "AccessEntry",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: eksv1beta1.AccessEntrySpec{
			ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
				ProviderConfigReference: &xpv2.Reference{
					Name: g.env.AWSProvider,
				},
			},
			ForProvider: eksv1beta1.AccessEntryParameters{
				ClusterNameRef: &xpv2.Reference{
					Name: g.cluster.GetName(),
				},
				PrincipalArnFromRoleRef: &xpv2.Reference{
					Name: name,
				},
				Type:   base.StringPtr("EC2_LINUX"),
				Region: g.vpc.Status.AtProvider.Region,
			},
		},
	}
}

func (g awsZoneGenerator) getNodeGroup(pool v1alpha1.Pool, launchTemplateObj ec2v1beta1.LaunchTemplate) (string, *unstructured.Unstructured, error) {
	zoneName := g.zone.GetName()
	zonePool := fmt.Sprintf("%s-%s", zoneName, pool.Name)
	version := strconv.FormatFloat(*launchTemplateObj.Status.AtProvider.LatestVersion, 'f', -1, 64)

	var instanceTypes []string
	var zoneFilter base.Set[string]
	var capacityType = "ON_DEMAND"
	var minSize float64 = 1
	var maxSize float64 = -1
	var amiType *string
	var amiReleaseVersion string

	for _, requirement := range pool.Requirements {
		switch requirement.Key {
		case "instance-type":
			instanceTypes = requirement.Values
		case "zone":
			zoneFilter = base.ToSet(requirement.Values)
		case "capacity-type":
			capacityType = requirement.Value.String()
		case "min-size":
			val, err := getIntOrFloat(requirement.Value)
			if err != nil {
				return "", nil, err
			}
			minSize = val
		case "max-size":
			val, err := getIntOrFloat(requirement.Value)
			if err != nil {
				return "", nil, err
			}
			maxSize = val
		case "ami-type":
			value := requirement.Value.String()
			amiType = &value
		case "ami-release-version":
			amiReleaseVersion = requirement.Value.String()
		}
	}

	if maxSize == -1 {
		maxSize = minSize
	}
	if maxSize < 1 {
		return "", nil, nil
	}

	releaseVersion, err := resolveReleaseVersion(amiReleaseVersion, g.env.AMIReleaseVersion)
	if err != nil {
		return "", nil, err
	}

	hash := GetInstanceTypesHash(instanceTypes, capacityType)
	name := fmt.Sprintf("%s-%s", zonePool, hash)

	var subnetIds []*string
	for _, subnet := range g.computeSubnets {
		subnetId := subnet.Status.AtProvider.ID
		if subnetId == nil {
			continue
		}
		if zoneFilter.Size() > 0 {
			if subnet.Status.AtProvider.AvailabilityZone != nil && zoneFilter.Contains(*subnet.Status.AtProvider.AvailabilityZone) {
				subnetIds = append(subnetIds, subnetId)
			}
		} else {
			subnetIds = append(subnetIds, subnetId)
		}
	}

	annotations := g.getPoolAnnotations(zonePool)
	tags := map[string]*string{
		base.TenancyZoneLabel: &zoneName,
		zonePoolAnnotation:    &zonePool,
	}
	maps.Copy(tags, g.env.Tags)
	eksLabels := make(map[string]*string)
	for key, value := range g.getPoolLabels(zonePool) {
		eksLabels[key] = &value
	}

	ng := &eksv1beta1.NodeGroup{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "eks.aws.upbound.io/v1beta1",
			Kind:       "NodeGroup",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: annotations,
		},
		Spec: eksv1beta1.NodeGroupSpec{
			ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
				ManagementPolicies: []xpv2.ManagementAction{xpv2.ManagementActionAll},
				ProviderConfigReference: &xpv2.Reference{
					Name: g.env.AWSProvider,
				},
			},
			ForProvider: eksv1beta1.NodeGroupParameters{
				LaunchTemplate: []eksv1beta1.LaunchTemplateParameters{{
					Name:    base.StringPtr(zonePool),
					Version: &version,
				}},
				ClusterNameRef: &xpv2.Reference{
					Name: g.cluster.GetName(),
				},
				Version:        g.cluster.Status.AtProvider.Version,
				Region:         g.vpc.Status.AtProvider.Region,
				UpdateConfig:   []eksv1beta1.UpdateConfigParameters{{MaxUnavailable: base.Float64Ptr(1)}},
				AMIType:        amiType,
				ReleaseVersion: releaseVersion,
				InstanceTypes:  toInstanceTypePointers(instanceTypes),
				SubnetIds:      subnetIds,
				Labels:         eksLabels,
				NodeRoleArnRef: &xpv2.Reference{
					Name: zoneName,
				},
				Tags:         tags,
				CapacityType: base.StringPtr(capacityType),
				ScalingConfig: []eksv1beta1.ScalingConfigParameters{{
					MaxSize: &maxSize,
					MinSize: &minSize,
				}},
			},
			InitProvider: eksv1beta1.NodeGroupInitParameters{
				ScalingConfig: []eksv1beta1.ScalingConfigInitParameters{{
					DesiredSize: &minSize,
				}},
			},
		},
	}
	if g.env.TaintZoneNodes {
		ng.Spec.ForProvider.Taint = []eksv1beta1.TaintParameters{{
			Key:    base.StringPtr(base.TenancyZoneLabel),
			Value:  &zoneName,
			Effect: base.StringPtr("NO_SCHEDULE"),
		}}
	}
	u, err := base.ToUnstructured(ng)
	if err != nil {
		return "", nil, err
	}
	configs, found, _ := unstructured.NestedSlice(u.Object, "spec", "forProvider", "scalingConfig")
	if found {
		for _, cfg := range configs {
			if c, ok := cfg.(map[string]any); ok {
				if val, exists := c["desiredSize"]; exists && val == nil {
					delete(c, "desiredSize")
				}
			}
		}
		err = unstructured.SetNestedSlice(u.Object, configs, "spec", "forProvider", "scalingConfig")
		if err != nil {
			return "", nil, err
		}
	}
	return GetNodeGroupKey(pool.Name, hash), u, nil
}

func toInstanceTypePointers(types []string) []*string {
	ptrTypes := make([]*string, len(types))
	for i, t := range types {
		ptrTypes[i] = &t
	}
	return ptrTypes
}

var releaseVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+-[0-9a-z]+$`)

// resolveReleaseVersion maps the ami-release-version pool requirement to the NodeGroup's
// releaseVersion: ""/"latest" unset (EKS latest), "infralib" the env-supplied version, else a pin.
func resolveReleaseVersion(value, infralibVersion string) (*string, error) {
	switch value {
	case "", "latest":
		return nil, nil
	case "infralib":
		if infralibVersion == "" {
			return nil, fmt.Errorf("ami-release-version \"infralib\" requested but no infralib release version is configured in the environment")
		}
		return &infralibVersion, nil
	default:
		if !releaseVersionPattern.MatchString(value) {
			return nil, fmt.Errorf("invalid ami-release-version %q: expected \"latest\", \"infralib\", or a release version such as 1.36.5-20261119", value)
		}
		v := value
		return &v, nil
	}
}

func (g awsZoneGenerator) generateTargetNetworkPolicies() (map[string]client.Object, error) {
	classBlocks := g.getIngressClassBlocks()
	gatewayBlocks := g.getGatewayBlocks()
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
			if ingress.Spec.IngressClassName == nil {
				continue
			}
			blocks := classBlocks[*ingress.Spec.IngressClassName]
			if len(blocks) == 0 {
				continue
			}
			for _, rule := range ingress.Spec.Rules {
				if rule.HTTP == nil {
					continue
				}
				for _, path := range rule.HTTP.Paths {
					addTargetNetworkPolicy(objs, ns, ingress.Name, path.Backend.Service.Name,
						path.Backend.Service.Port.Name, path.Backend.Service.Port.Number, services, blocks)
				}
			}
			for _, tg := range g.collectAlbActionTargetGroups(ingress) {
				portName, portNumber, ok := albServicePortRef(tg.ServicePort)
				if !ok {
					continue
				}
				addTargetNetworkPolicy(objs, ns, ingress.Name, tg.ServiceName,
					portName, portNumber, services, blocks)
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

func (g awsZoneGenerator) collectAlbActionTargetGroups(ingress *networkingv1.Ingress) []albTargetGroup {
	var tgs []albTargetGroup
	for key, value := range ingress.Annotations {
		if !strings.HasPrefix(key, albActionAnnotationPrefix) {
			continue
		}
		var action albAction
		if err := json.Unmarshal([]byte(value), &action); err != nil {
			g.log.Debug("Failed to parse ALB action annotation", "ingress", ingress.Name, "key", key, "error", err)
			continue
		}
		if action.Type != "forward" || action.ForwardConfig == nil {
			continue
		}
		for _, tg := range action.ForwardConfig.TargetGroups {
			if tg.ServiceName == "" {
				continue
			}
			tgs = append(tgs, tg)
		}
	}
	return tgs
}

func albServicePortRef(p intstr.IntOrString) (name string, number int32, ok bool) {
	if p.Type == intstr.Int {
		return "", p.IntVal, p.IntVal != 0
	}
	if p.StrVal == "" {
		return "", 0, false
	}
	if n, err := strconv.Atoi(p.StrVal); err == nil {
		return "", int32(n), true
	}
	return p.StrVal, 0, true
}

// getIngressClassBlocks resolves ingress class name -> network policy peers by following
// IngressClass.spec.parameters -> IngressClassParams.spec.subnets.ids -> Subnet external-name.
// Classes without resolvable subnets are left out of the map.

func (g awsZoneGenerator) getIngressClassBlocks() map[string][]networkingv1.NetworkPolicyPeer {
	paramSubnetIds := g.getIngressClassParamsSubnetIds()
	subnetsByExternalName := g.subnetsByExternalName()
	classBlocks := make(map[string][]networkingv1.NetworkPolicyPeer)
	for _, ingressClass := range g.ingressClasses {
		params := ingressClass.Spec.Parameters
		if params == nil || params.Kind != ingressClassParamsKind ||
			params.APIGroup == nil || *params.APIGroup != ingressClassParamsGroup {
			continue
		}
		blocks := getSubnetsBlocks(resolveSubnets(subnetsByExternalName, paramSubnetIds[params.Name]))
		if len(blocks) == 0 {
			g.log.Debug("No subnets resolved for ingress class", "ingressClass", ingressClass.Name,
				"ingressClassParams", params.Name)
			continue
		}
		classBlocks[ingressClass.Name] = blocks
	}
	return classBlocks
}

func (g awsZoneGenerator) getIngressClassParamsSubnetIds() map[string][]string {
	subnetIds := make(map[string][]string)
	for _, params := range g.required[IngressClassParamsKey] {
		ids, found, err := unstructured.NestedStringSlice(params.Resource.Object, "spec", "subnets", "ids")
		if err != nil {
			g.log.Debug("Failed to read ingress class params subnet ids", "ingressClassParams",
				params.Resource.GetName(), "error", err)
			continue
		}
		if !found {
			continue
		}
		subnetIds[params.Resource.GetName()] = ids
	}
	return subnetIds
}

// getGatewayBlocks resolves gateway namespace/name -> network policy peers by following
// Gateway.spec.infrastructure.parametersRef -> LoadBalancerConfiguration.spec.loadBalancerSubnets
// -> Subnet external-name. Gateways without resolvable subnets are left out of the map.

func (g awsZoneGenerator) getGatewayBlocks() map[string][]networkingv1.NetworkPolicyPeer {
	configSubnetIds := g.getLoadBalancerConfigurationSubnetIds()
	subnetsByExternalName := g.subnetsByExternalName()
	gatewayBlocks := make(map[string][]networkingv1.NetworkPolicyPeer)
	for _, gateway := range g.required[GatewayKey] {
		obj := gateway.Resource.Object
		group, _, _ := unstructured.NestedString(obj, "spec", "infrastructure", "parametersRef", "group")
		kind, _, _ := unstructured.NestedString(obj, "spec", "infrastructure", "parametersRef", "kind")
		name, _, _ := unstructured.NestedString(obj, "spec", "infrastructure", "parametersRef", "name")
		if group != lbConfigGroup || kind != lbConfigKind || name == "" {
			continue
		}
		// parametersRef has no namespace, it always points inside the gateway namespace
		namespace := gateway.Resource.GetNamespace()
		subnetIds := configSubnetIds[getNamespacedName(namespace, name)]
		blocks := getSubnetsBlocks(resolveSubnets(subnetsByExternalName, subnetIds))
		if len(blocks) == 0 {
			g.log.Debug("No subnets resolved for gateway", "gateway", gateway.Resource.GetName(),
				"loadBalancerConfiguration", name)
			continue
		}
		gatewayBlocks[getNamespacedName(namespace, gateway.Resource.GetName())] = blocks
	}
	return gatewayBlocks
}

func (g awsZoneGenerator) getLoadBalancerConfigurationSubnetIds() map[string][]string {
	subnetIds := make(map[string][]string)
	for _, config := range g.required[LoadBalancerConfigurationKey] {
		subnets, found, err := unstructured.NestedSlice(config.Resource.Object, "spec", "loadBalancerSubnets")
		if err != nil {
			g.log.Debug("Failed to read load balancer configuration subnets", "loadBalancerConfiguration",
				config.Resource.GetName(), "error", err)
			continue
		}
		if !found {
			continue
		}
		var ids []string
		for _, subnet := range subnets {
			subnetMap, ok := subnet.(map[string]any)
			if !ok {
				continue
			}
			if id, ok := subnetMap["identifier"].(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
		subnetIds[getNamespacedName(config.Resource.GetNamespace(), config.Resource.GetName())] = ids
	}
	return subnetIds
}

func (g awsZoneGenerator) subnetsByExternalName() map[string]*ec2v1beta1.Subnet {
	subnets := make(map[string]*ec2v1beta1.Subnet, len(g.subnets))
	for _, subnet := range g.subnets {
		if externalName := subnet.GetAnnotations()[externalNameAnnotation]; externalName != "" {
			subnets[externalName] = subnet
		}
	}
	return subnets
}

func resolveSubnets(subnetsByExternalName map[string]*ec2v1beta1.Subnet, subnetIds []string) []*ec2v1beta1.Subnet {
	var subnets []*ec2v1beta1.Subnet
	for _, subnetId := range subnetIds {
		if subnet, found := subnetsByExternalName[subnetId]; found {
			subnets = append(subnets, subnet)
		}
	}
	return subnets
}

func filterSubnetsByType(subnets []*ec2v1beta1.Subnet, subnetType string) []*ec2v1beta1.Subnet {
	var filtered []*ec2v1beta1.Subnet
	for _, subnet := range subnets {
		if subnet.GetLabels()[subnetTypeLabel] == subnetType {
			filtered = append(filtered, subnet)
		}
	}
	return filtered
}

func getSubnetsBlocks(subnets []*ec2v1beta1.Subnet) []networkingv1.NetworkPolicyPeer {
	var blocks []networkingv1.NetworkPolicyPeer
	for _, subnet := range subnets {
		if cidr := subnet.Status.AtProvider.CidrBlock; cidr != nil {
			blocks = append(blocks, networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{CIDR: *cidr},
			})
		}
	}

	return blocks
}

func GetInstanceTypesHash(instanceTypes []string, capacityType string) string {
	hash := sha256.Sum256([]byte(strings.Join(instanceTypes, "-") + "-" + capacityType))
	return hex.EncodeToString(hash[:])[:8]
}
