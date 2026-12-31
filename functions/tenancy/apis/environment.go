package apis

import (
	"errors"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type CloudProvider string

const (
	CloudProviderAWS    CloudProvider = "aws"
	CloudProviderOCI    CloudProvider = "oracle"
	CloudProviderAzure  CloudProvider = "azure"
	CloudProviderGoogle CloudProvider = "google"
)

type Environment struct {
	AppProject                     AppProject         `json:"appProject"`
	ArgoCDNamespace                string             `json:"argoCDNamespace"`
	AWSProvider                    string             `json:"awsProvider"`
	AMIReleaseVersion              string             `json:"amiReleaseVersion,omitempty"`
	AzureProvider                  string             `json:"azureProvider,omitempty"` // crossplane-azure ClusterProviderConfig, also the namespace of its observers
	Cluster                        string             `json:"cluster"`
	CreateAppsNamespace            bool               `json:"createAppsNamespace"`
	ComputeSubnetType              string             `json:"computeSubnetType"`
	ConfigKMSKeyArn                string             `json:"configKMSKeyArn,omitempty"`
	DataKMSAlias                   string             `json:"dataKMSAlias"`
	DataKMSKey                     string             `json:"dataKMSKey,omitempty"`
	GoogleProvider                 string             `json:"googleProvider,omitempty"`
	GranularEgress                 bool               `json:"granularEgress,omitempty"`
	GranularEgressExclude          []string           `json:"granularEgressExclude,omitempty"`
	GranularNamespaceNetworkPolicy bool               `json:"granularNamespaceNetworkPolicy,omitempty"`
	LoadBalancerCIDRs              []string           `json:"loadBalancerCidrs,omitempty"`
	NamespaceRole                  NamespaceRole      `json:"namespaceRole,omitempty"`
	OCIProvider                    string             `json:"oracleProvider,omitempty"`
	PodSecurity                    string             `json:"podSecurity"`
	RoleMapping                    []RoleMapping      `json:"roleMapping,omitempty"`
	SecretStoreNamespace           string             `json:"secretStoreNamespace,omitempty"`
	SecurityGroup                  string             `json:"securityGroup"`
	Tags                           map[string]*string `json:"tags,omitempty"`
	TaintZoneNodes                 bool               `json:"taintZoneNodes,omitempty"`
	VPC                            string             `json:"vpc"`
	Workspace                      string             `json:"workspace,omitempty"`
}

type AppProject struct {
	NamespaceResourceBlacklist []metav1.GroupKind `json:"namespaceResourceBlacklist,omitempty"`
	NamespaceResourceWhitelist []metav1.GroupKind `json:"namespaceResourceWhitelist,omitempty"`
	SourceRepos                []string           `json:"sourceRepos,omitempty"`
}

// NamespaceRole configures the Role bound to maintainers and contributors in Zone Namespaces.
type NamespaceRole struct {
	Rules []rbacv1.PolicyRule `json:"rules,omitempty"`
	// AdditionalRules are appended to Rules, extending the default set without restating it.
	AdditionalRules []rbacv1.PolicyRule `json:"additionalRules,omitempty"`
}

type RoleMapping struct {
	RoleRef string   `json:"roleRef"`
	Groups  []string `json:"groups"`
}

type Authz struct {
	Grants       bool
	Organization string
	Workspace    string
}

func (a Authz) Enabled() bool {
	return a.Grants
}

func (e Environment) ValidateFor(provider CloudProvider, settings Authz) error {
	if settings.Enabled() {
		if settings.Organization == "" {
			return errors.New("authz.enabled needs authz.organization")
		}
	} else if e.NamespaceRole.Rules == nil {
		// stop instead of emptying every Zone Namespace Role, e.g. when an upgrade applies the function first
		return errors.New("namespaceRole.rules is required")
	}
	switch provider {
	case CloudProviderOCI:
		if e.OCIProvider == "" {
			return errors.New("oracleProvider is required")
		}
		if e.SecurityGroup == "" {
			return errors.New("securityGroup is required")
		}
		if e.TaintZoneNodes {
			// an OKE node pool has no taints of its own, stop instead of leaving the nodes open
			return errors.New("taintZoneNodes is not supported on OCI")
		}
	case CloudProviderAzure:
		if e.AzureProvider == "" {
			return errors.New("azureProvider is required")
		}
	case CloudProviderGoogle:
		if e.GoogleProvider == "" {
			return errors.New("googleProvider is required")
		}
	default:
		if e.AWSProvider == "" {
			return errors.New("awsProvider is required")
		}
		if e.VPC == "" {
			return errors.New("vpc is required")
		}
		if e.SecurityGroup == "" {
			return errors.New("securityGroup is required")
		}
	}
	return nil
}

func (e Environment) Validate() error {
	if e.ArgoCDNamespace == "" {
		return errors.New("argoCDNamespace is required")
	}
	if e.Cluster == "" {
		return errors.New("cluster is required")
	}
	if e.ComputeSubnetType == "" {
		return errors.New("computeSubnetType is required")
	}
	if e.PodSecurity == "" {
		return errors.New("podSecurity is required")
	}
	return nil
}
