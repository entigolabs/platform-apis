package service

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis"
	"github.com/entigolabs/platform-apis/apis/argocd"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/go-cmp/cmp"
	policyv1 "github.com/kyverno/api/api/policies.kyverno.io/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/cel/common"
	"k8s.io/apiserver/pkg/cel/mutation"
	"k8s.io/component-helpers/auth/rbac/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

func TestMergeRoleMappings(t *testing.T) {
	tests := map[string]struct {
		zone v1alpha1.Zone
		env  apis.Environment
		want map[string][]string
	}{
		"env only": {
			zone: v1alpha1.Zone{},
			env: apis.Environment{
				RoleMapping: []apis.RoleMapping{
					{RoleRef: "contributor", Groups: []string{"env-contrib"}},
					{RoleRef: "maintainer", Groups: []string{"env-maintainer"}},
					{RoleRef: "observer", Groups: []string{"env-observer"}},
				},
			},
			want: map[string][]string{
				"contributor": {"env-contrib"},
				"maintainer":  {"env-maintainer"},
				"observer":    {"env-observer"},
			},
		},
		"zone only": {
			zone: v1alpha1.Zone{
				Spec: v1alpha1.ZoneSpec{
					RoleMapping: []v1alpha1.RoleMapping{
						{RoleRef: "contributor", Groups: []string{"zone-contrib"}},
						{RoleRef: "maintainer", Groups: []string{"zone-maintainer"}},
					},
				},
			},
			env: apis.Environment{},
			want: map[string][]string{
				"contributor": {"zone-contrib"},
				"maintainer":  {"zone-maintainer"},
			},
		},
		"both merged and deduplicated": {
			zone: v1alpha1.Zone{
				Spec: v1alpha1.ZoneSpec{
					RoleMapping: []v1alpha1.RoleMapping{
						{RoleRef: "contributor", Groups: []string{"group-a", "group-b"}},
						{RoleRef: "maintainer", Groups: []string{"group-m"}},
					},
				},
			},
			env: apis.Environment{
				RoleMapping: []apis.RoleMapping{
					{RoleRef: "contributor", Groups: []string{"group-b", "group-c"}},
					{RoleRef: "maintainer", Groups: []string{"group-m", "group-n"}},
				},
			},
			want: map[string][]string{
				"contributor": {"group-a", "group-b", "group-c"},
				"maintainer":  {"group-m", "group-n"},
			},
		},
		"contributor includes AppProject groups": {
			zone: v1alpha1.Zone{
				Spec: v1alpha1.ZoneSpec{
					AppProject: &v1alpha1.AppProject{
						ContributorGroups: []string{"oidc-group"},
					},
					RoleMapping: []v1alpha1.RoleMapping{
						{RoleRef: "contributor", Groups: []string{"zone-contrib"}},
					},
				},
			},
			env: apis.Environment{
				RoleMapping: []apis.RoleMapping{
					{RoleRef: "contributor", Groups: []string{"env-contrib"}},
				},
			},
			want: map[string][]string{
				"contributor": {"env-contrib", "oidc-group", "zone-contrib"},
			},
		},
		"AppProject groups without env role mappings": {
			zone: v1alpha1.Zone{
				Spec: v1alpha1.ZoneSpec{
					AppProject: &v1alpha1.AppProject{
						ContributorGroups: []string{"oidc-group"},
					},
					RoleMapping: []v1alpha1.RoleMapping{
						{RoleRef: "contributor", Groups: []string{"zone-contrib"}},
					},
				},
			},
			env: apis.Environment{},
			want: map[string][]string{
				"contributor": {"oidc-group", "zone-contrib"},
			},
		},
		"non-overlapping roles preserved": {
			zone: v1alpha1.Zone{
				Spec: v1alpha1.ZoneSpec{
					RoleMapping: []v1alpha1.RoleMapping{
						{RoleRef: "custom-role", Groups: []string{"custom-group"}},
					},
				},
			},
			env: apis.Environment{
				RoleMapping: []apis.RoleMapping{
					{RoleRef: "maintainer", Groups: []string{"env-maintainer"}},
				},
			},
			want: map[string][]string{
				"custom-role": {"custom-group"},
				"maintainer":  {"env-maintainer"},
			},
		},
		"empty AppProject does not affect contributor": {
			zone: v1alpha1.Zone{
				Spec: v1alpha1.ZoneSpec{
					AppProject: &v1alpha1.AppProject{},
				},
			},
			env: apis.Environment{
				RoleMapping: []apis.RoleMapping{
					{RoleRef: "contributor", Groups: []string{"env-contrib"}},
				},
			},
			want: map[string][]string{
				"contributor": {"env-contrib"},
			},
		},
		"no role mappings anywhere": {
			zone: v1alpha1.Zone{},
			env:  apis.Environment{},
			want: map[string][]string{},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := mergeRoleMappings(tc.zone, tc.env)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("mergeRoleMappings() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetNamespaceIstioInjection(t *testing.T) {
	tests := map[string]struct {
		granularEgress bool
		exclude        []string
		wantLabel      bool
	}{
		"granularEgress off": {
			granularEgress: false,
			wantLabel:      false,
		},
		"granularEgress on": {
			granularEgress: true,
			wantLabel:      true,
		},
		"granularEgress on, another zone excluded": {
			granularEgress: true,
			exclude:        []string{"other-zone"},
			wantLabel:      true,
		},
		// granularEgressExclude only relaxes the Zone's Sidecar to ALLOW_ANY. The Zone stays in
		// the mesh and its workloads still want mTLS, so it is still labelled.
		"granularEgress on, this zone excluded": {
			granularEgress: true,
			exclude:        []string{"test-zone"},
			wantLabel:      true,
		},
		"granularEgress off, this zone excluded": {
			granularEgress: false,
			exclude:        []string{"test-zone"},
			wantLabel:      false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g := zoneGenerator{
				zone: v1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: "test-zone"}},
				env: apis.Environment{
					GranularEgress:        tc.granularEgress,
					GranularEgressExclude: tc.exclude,
					PodSecurity:           "baseline",
				},
				egressExclude: base.NewSet(tc.exclude...),
			}

			ns := g.getNamespace(v1alpha1.Namespace{Name: "test-app-ns"})
			value, found := ns.Labels["istio-injection"]

			if found != tc.wantLabel {
				t.Fatalf("istio-injection label present = %v, want %v", found, tc.wantLabel)
			}
			if tc.wantLabel && value != "enabled" {
				t.Fatalf("istio-injection = %q, want %q", value, "enabled")
			}
		})
	}
}

// TestGetAllRole checks the chart default rules.
func TestGetAllRole(t *testing.T) {
	type access struct{ group, resource, verb string }
	allowed := []access{
		{"", "pods", "delete"},
		{"", "pods/log", "get"},
		{"", "pods/exec", "create"},
		{"", "pods/attach", "create"},
		{"", "pods/ephemeralcontainers", "patch"},
		{"", "serviceaccounts/token", "create"},
		{"", "pods/portforward", "create"},
		{"", "pods/eviction", "create"},
		{"", "services", "create"},
		{"", "configmaps", "update"},
		{"", "secrets", "create"},
		{"", "secrets", "delete"},
		{"", "persistentvolumeclaims", "create"},
		{"", "serviceaccounts", "create"},
		{"", "events", "list"},
		{"apps", "deployments", "patch"},
		{"apps", "statefulsets", "create"},
		{"apps", "deployments/scale", "update"},
		{"batch", "jobs", "create"},
		{"batch", "cronjobs", "delete"},
		{"autoscaling", "horizontalpodautoscalers", "create"},
		{"policy", "poddisruptionbudgets", "create"},
		{"networking.k8s.io", "ingresses", "create"},
		{"networking.k8s.io", "networkpolicies", "create"},
		{"networking.k8s.io", "networkpolicies", "delete"},
		{"coordination.k8s.io", "leases", "create"},
		{"coordination.k8s.io", "leases", "update"},
		{"metrics.k8s.io", "pods", "list"},
		{"discovery.k8s.io", "endpointslices", "list"},
		{"events.k8s.io", "events", "list"},
		{"rbac.authorization.k8s.io", "roles", "create"},
		{"rbac.authorization.k8s.io", "rolebindings", "create"},
		{"rbac.authorization.k8s.io", "rolebindings", "delete"},
		{"gateway.networking.k8s.io", "httproutes", "create"},
		{"networking.istio.io", "virtualservices", "create"},
		{"networking.istio.io", "destinationrules", "update"},
		{"networking.istio.io", "serviceentries", "create"},
		{"external-secrets.io", "externalsecrets", "create"},
		{"external-secrets.io", "secretstores", "create"},
		{"external-secrets.io", "pushsecrets", "create"},
		{"generators.external-secrets.io", "passwords", "create"},
		{"generators.external-secrets.io", "ecrauthorizationtokens", "create"},
		{"artifact.entigo.com", "repositories", "create"},
		{"database.entigo.com", "postgresqlinstances", "create"},
		{"mq.entigo.com", "rabbitmqbrokers", "delete"},
		{"networking.entigo.com", "webaccesses", "create"},
		{"queue.entigo.com", "topics", "create"},
		{"storage.entigo.com", "s3buckets", "create"},
		{"workload.entigo.com", "webapps", "update"},
		{"cert-manager.io", "certificates", "create"},
		{"cert-manager.io", "certificaterequests", "delete"},
		{"cert-manager.io", "issuers", "create"},
		{"acme.cert-manager.io", "orders", "list"},
		{"acme.cert-manager.io", "challenges", "get"},
		{"monitoring.coreos.com", "servicemonitors", "create"},
	}
	denied := []access{
		// kubernetes/kubernetes#142024
		{"", "namespaces", "get"},
		{"", "namespaces", "update"},
		{"", "namespaces", "patch"},
		{"", "namespaces", "delete"},
		{"", "resourcequotas", "update"},
		{"", "limitranges", "delete"},
		{"iam.aws.m.upbound.io", "rolepolicyattachments", "create"},
		{"iam.aws.m.upbound.io", "roles", "create"},
		{"s3.aws.m.upbound.io", "buckets", "create"},
		{"iam.aws.upbound.io", "policies", "create"},
		{"apiextensions.crossplane.io", "compositions", "create"},
		{"pkg.crossplane.io", "providers", "create"},
		// bind and escalate would let a user grant more than they hold
		{"rbac.authorization.k8s.io", "roles", "escalate"},
		{"rbac.authorization.k8s.io", "roles", "bind"},
		{"rbac.authorization.k8s.io", "clusterroles", "bind"},
		{"rbac.authorization.k8s.io", "clusterroles", "create"},
		{"rbac.authorization.k8s.io", "clusterrolebindings", "create"},
		{"metrics.k8s.io", "nodes", "list"},
		{"acme.cert-manager.io", "challenges", "delete"},
		{"networking.istio.io", "sidecars", "update"},
		{"security.istio.io", "authorizationpolicies", "create"},
		{"security.istio.io", "peerauthentications", "create"},
		{"kyverno.io", "policies", "create"},
		{"policies.kyverno.io", "policyexceptions", "create"},
		{"argoproj.io", "applications", "create"},
		{"tenancy.entigo.com", "zones", "update"},
	}

	g := zoneGenerator{env: apis.Environment{NamespaceRole: apis.NamespaceRole{Rules: chartDefaultRules(t)}}}
	rules := g.getAllRole("test-app-ns").Rules
	allows := func(a access) bool {
		covered, _ := validation.Covers(rules, []rbacv1.PolicyRule{{
			APIGroups: []string{a.group},
			Resources: []string{a.resource},
			Verbs:     []string{a.verb},
		}})
		return covered
	}
	for _, a := range allowed {
		if !allows(a) {
			t.Errorf("want allowed: %s %s (group %q)", a.verb, a.resource, a.group)
		}
	}
	for _, a := range denied {
		if allows(a) {
			t.Errorf("want denied: %s %s (group %q)", a.verb, a.resource, a.group)
		}
	}
}

func TestGetNamespaceRole(t *testing.T) {
	rules := zoneGenerator{}.getNamespaceRole("test-app-ns").Rules
	allows := func(name, verb string) bool {
		covered, _ := validation.Covers(rules, []rbacv1.PolicyRule{{
			APIGroups:     []string{""},
			Resources:     []string{"namespaces"},
			ResourceNames: []string{name},
			Verbs:         []string{verb},
		}})
		return covered
	}
	for _, verb := range []string{"update", "patch", "delete"} {
		if !allows("test-app-ns", verb) {
			t.Errorf("want allowed: %s namespace test-app-ns", verb)
		}
		if allows("kube-system", verb) {
			t.Errorf("want denied: %s namespace kube-system", verb)
		}
	}
	if allows("test-app-ns", "create") {
		t.Errorf("want denied: create namespace (granted by the maintainer ClusterRole)")
	}
}

func TestGetAllRoleUsesEnvironmentRules(t *testing.T) {
	certificate := []rbacv1.PolicyRule{{
		APIGroups: []string{"cert-manager.io"},
		Resources: []string{"certificates"},
		Verbs:     []string{"create"},
	}}
	configured := []rbacv1.PolicyRule{{
		APIGroups: []string{"cert-manager.io"},
		Resources: []string{"certificates", "issuers"},
		Verbs:     []string{"*"},
	}}

	g := zoneGenerator{env: apis.Environment{NamespaceRole: apis.NamespaceRole{Rules: configured}}}
	if diff := cmp.Diff(configured, g.getAllRole("test-app-ns").Rules); diff != "" {
		t.Errorf("role rules differ from the configured rules (-want +got):\n%s", diff)
	}

	empty := zoneGenerator{}.getAllRole("test-app-ns").Rules
	if covered, _ := validation.Covers(empty, certificate); covered || len(empty) != 0 {
		t.Errorf("without configured rules the role must grant nothing, got %v", empty)
	}
}

func TestGetAllRoleAppendsAdditionalRules(t *testing.T) {
	base := []rbacv1.PolicyRule{{
		APIGroups: []string{""},
		Resources: []string{"pods"},
		Verbs:     []string{"*"},
	}}
	additional := []rbacv1.PolicyRule{{
		APIGroups: []string{"example.entigo.com"},
		Resources: []string{"widgets"},
		Verbs:     []string{"*"},
	}}
	want := []rbacv1.PolicyRule{base[0], additional[0]}

	g := zoneGenerator{env: apis.Environment{NamespaceRole: apis.NamespaceRole{Rules: base, AdditionalRules: additional}}}
	if diff := cmp.Diff(want, g.getAllRole("test-app-ns").Rules); diff != "" {
		t.Errorf("role must be rules followed by additionalRules (-want +got):\n%s", diff)
	}
}

func chartDefaultRules(t *testing.T) []rbacv1.PolicyRule {
	t.Helper()
	raw, err := os.ReadFile("../../../helm/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Zone struct {
			EnvironmentConfig apis.Environment `json:"environmentConfig"`
		} `json:"zone"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	rules := values.Zone.EnvironmentConfig.NamespaceRole.Rules
	if len(rules) == 0 {
		t.Fatal("chart values have no zone.environmentConfig.namespaceRole.rules")
	}
	return rules
}

func TestValidateNamespaceRoleRules(t *testing.T) {
	env := apis.Environment{AWSProvider: "crossplane-aws", VPC: "vpc", SecurityGroup: "node"}
	if err := env.ValidateFor(apis.CloudProviderAWS, apis.Authz{}); err == nil {
		t.Error("missing namespaceRole.rules must be rejected")
	}
	env.NamespaceRole.Rules = []rbacv1.PolicyRule{}
	if err := env.ValidateFor(apis.CloudProviderAWS, apis.Authz{}); err != nil {
		t.Errorf("an empty namespaceRole.rules list must be accepted: %v", err)
	}
}

func TestCrossplaneViewRoleBinding(t *testing.T) {
	g := zoneGenerator{
		zone: v1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: "test-zone"}},
		env:  apis.Environment{NamespaceRole: apis.NamespaceRole{Rules: chartDefaultRules(t)}},
		roleMappings: map[string][]string{
			RoleMaintainer:  {"group-maintainer"},
			RoleContributor: {"group-contributor"},
			RoleObserver:    {"group-observer"},
		},
	}
	objs := map[string]client.Object{}
	if err := g.generateNamespace(objs, "test-app-ns", "", false); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{RoleMaintainer, RoleContributor} {
		obj, ok := objs[GetRBKey("test-zone", "test-app-ns", role+"-crossplane-view")]
		if !ok {
			t.Fatalf("no crossplane-view RoleBinding for %s", role)
		}
		rb := obj.(*rbacv1.RoleBinding)
		if rb.RoleRef.Kind != "ClusterRole" || rb.RoleRef.Name != "crossplane-view" {
			t.Errorf("%s binds %s %s, want ClusterRole crossplane-view", role, rb.RoleRef.Kind, rb.RoleRef.Name)
		}
		if rb.Namespace != "test-app-ns" {
			t.Errorf("%s binding is in %q, must be a namespaced RoleBinding", role, rb.Namespace)
		}
	}
	if _, ok := objs[GetRBKey("test-zone", "test-app-ns", RoleObserver+"-crossplane-view")]; ok {
		t.Error("observer gets a crossplane-view RoleBinding, the read Role already covers it")
	}
}

// TestNodeSelectorPolicies runs a pod through the zone's add-nodeselector mutation and then its
// validate-nodeselector validation, as admission does. Zone "team" with pool "b-default" has the
// pool label "team-b-default", the same as zone "team-b" with pool "default", so only the zone
// label keeps the pod on its own zone's nodes.
func TestNodeSelectorPolicies(t *testing.T) {
	const (
		zoneKey = "tenancy.entigo.com/zone"
		poolKey = "tenancy.entigo.com/zone-pool"
	)
	tests := map[string]struct {
		nsPool       string
		nodeSelector map[string]string
		want         map[string]string
		rejected     bool
	}{
		"no pool, no nodeSelector": {
			want: map[string]string{zoneKey: "team"},
		},
		"no pool, unrelated nodeSelector": {
			nodeSelector: map[string]string{"kubernetes.io/arch": "arm64"},
			want:         map[string]string{"kubernetes.io/arch": "arm64", zoneKey: "team"},
		},
		"no pool, other zone": {
			nodeSelector: map[string]string{zoneKey: "team-b"},
			want:         map[string]string{zoneKey: "team"},
		},
		"no pool, own pool": {
			nodeSelector: map[string]string{poolKey: "team-b-default"},
			want:         map[string]string{zoneKey: "team", poolKey: "team-b-default"},
		},
		"pool, no nodeSelector": {
			nsPool: "b-default",
			want:   map[string]string{zoneKey: "team", poolKey: "team-b-default"},
		},
		"pool, unrelated nodeSelector": {
			nsPool:       "b-default",
			nodeSelector: map[string]string{"kubernetes.io/arch": "arm64"},
			want:         map[string]string{"kubernetes.io/arch": "arm64", zoneKey: "team", poolKey: "team-b-default"},
		},
		"pool, other zone": {
			nsPool:       "b-default",
			nodeSelector: map[string]string{zoneKey: "team-b"},
			want:         map[string]string{zoneKey: "team", poolKey: "team-b-default"},
		},
		"pool, pod's own pool kept": {
			nsPool:       "b-default",
			nodeSelector: map[string]string{poolKey: "team-spot"},
			want:         map[string]string{zoneKey: "team", poolKey: "team-spot"},
		},
		"no pool, other zone's pool": {
			nodeSelector: map[string]string{poolKey: "other-default"},
			want:         map[string]string{zoneKey: "team", poolKey: "other-default"},
			rejected:     true,
		},
		"pool, other zone's pool": {
			nsPool:       "b-default",
			nodeSelector: map[string]string{poolKey: "other-default"},
			want:         map[string]string{zoneKey: "team", poolKey: "other-default"},
			rejected:     true,
		},
		"pool, other zone and its pool": {
			nsPool:       "b-default",
			nodeSelector: map[string]string{zoneKey: "other", poolKey: "other-default"},
			want:         map[string]string{zoneKey: "team", poolKey: "other-default"},
			rejected:     true,
		},
	}

	env, err := cel.NewEnv(
		common.ResolverEnvOption(&mutation.DynamicTypeResolver{}),
		cel.Variable("object", cel.DynType),
	)
	if err != nil {
		t.Fatalf("cel env: %v", err)
	}
	eval := func(t *testing.T, expression string, object map[string]any) ref.Val {
		t.Helper()
		ast, iss := env.Compile(expression)
		if iss.Err() != nil {
			t.Fatalf("compile: %v", iss.Err())
		}
		prg, err := env.Program(ast)
		if err != nil {
			t.Fatalf("program: %v", err)
		}
		out, _, err := prg.Eval(map[string]any{"object": object})
		if err != nil {
			t.Fatalf("eval: %v", err)
		}
		return out
	}
	g := zoneGenerator{zone: v1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{Name: "team"},
		Spec:       v1alpha1.ZoneSpec{Pools: []v1alpha1.Pool{{Name: "b-default"}, {Name: "spot"}}},
	}}
	validation := g.getValidatingPolicy("app").(*policyv1.ValidatingPolicy).Spec.Validations[0].Expression

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mutate := g.getMutatingPolicy("app", tc.nsPool).(*policyv1.MutatingPolicy).Spec.Mutations[0].JSONPatch.Expression
			spec := map[string]any{}
			if tc.nodeSelector != nil {
				nodeSelector := map[string]any{}
				for k, v := range tc.nodeSelector {
					nodeSelector[k] = v
				}
				spec["nodeSelector"] = nodeSelector
			}
			patches, err := eval(t, mutate, map[string]any{"spec": spec}).ConvertToNative(reflect.TypeFor[[]*mutation.JSONPatchVal]())
			if err != nil {
				t.Fatalf("convert patches: %v", err)
			}

			got := map[string]string{}
			for k, v := range tc.nodeSelector {
				got[k] = v
			}
			for _, patch := range patches.([]*mutation.JSONPatchVal) {
				if patch.Op != "add" {
					t.Fatalf("patch op = %q, want add", patch.Op)
				}
				if patch.Path == "/spec/nodeSelector" {
					value, err := patch.Val.ConvertToNative(reflect.TypeFor[map[string]string]())
					if err != nil {
						t.Fatalf("convert nodeSelector: %v", err)
					}
					got = value.(map[string]string)
					continue
				}
				key := strings.TrimPrefix(patch.Path, "/spec/nodeSelector/")
				key = strings.ReplaceAll(strings.ReplaceAll(key, "~1", "/"), "~0", "~")
				got[key] = patch.Val.Value().(string)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("nodeSelector after mutation (-want +got):\n%s", diff)
			}

			nodeSelector := map[string]any{}
			for k, v := range got {
				nodeSelector[k] = v
			}
			admitted := eval(t, validation, map[string]any{"spec": map[string]any{"nodeSelector": nodeSelector}}).Value()
			if admitted != !tc.rejected {
				t.Errorf("admitted = %v, want %v", admitted, !tc.rejected)
			}
		})
	}
}

func TestValidateWithAuthzNeedsTheOrganizationNotTheNamespaceRole(t *testing.T) {
	env := apis.Environment{AWSProvider: "crossplane-aws", VPC: "vpc", SecurityGroup: "node"}
	if err := env.ValidateFor(apis.CloudProviderAWS, apis.Authz{Grants: true, Organization: "jev"}); err != nil {
		t.Errorf("with authz on namespaceRole is not read and must not be required: %v", err)
	}
	if err := env.ValidateFor(apis.CloudProviderAWS, apis.Authz{Grants: true}); err == nil {
		t.Error("authz on without an organization must fail; the AppProjects would lose every role")
	}
}

func TestZoneWithAuthzGetsNoNamespaceRBAC(t *testing.T) {
	g := zoneGenerator{
		zone:     v1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: "test-zone"}},
		settings: apis.Authz{Grants: true, Organization: "jev", Workspace: "jev"},
	}
	objs := map[string]client.Object{}
	if err := g.generateNamespace(objs, "test-app-ns", "", false); err != nil {
		t.Fatal(err)
	}
	g.generateAppsNamespace(objs, "test-apps")
	for key, obj := range objs {
		switch obj.(type) {
		case *rbacv1.Role, *rbacv1.RoleBinding, *rbacv1.ClusterRoleBinding:
			t.Errorf("%s generated while authz is on", key)
		}
	}
}

func TestAppProjectRolesFollowTheAuthzMode(t *testing.T) {
	zone := v1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: "test-zone"}}
	off := zoneGenerator{zone: zone, roleMappings: map[string][]string{}}.appProjectRoles()
	names := make([]string, 0, len(off))
	for _, role := range off {
		names = append(names, role.Name)
	}
	if diff := cmp.Diff([]string{RoleMaintainer, RoleObserver, RoleContributor, RoleCICD}, names); diff != "" {
		t.Errorf("authz off keeps the four roles of main, even without roleMapping (-want +got):\n%s", diff)
	}
	fromGrants := []argocd.ProjectRole{{Name: "zone-readonly"}}
	on := zoneGenerator{zone: zone, settings: apis.Authz{Grants: true, Organization: "jev"}, projectRoles: fromGrants}.appProjectRoles()
	if diff := cmp.Diff(fromGrants, on); diff != "" {
		t.Errorf("authz on takes the roles built from RoleGrants (-want +got):\n%s", diff)
	}
}
