package service

import (
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestGoogleTargetNetworkPolicies(t *testing.T) {
	obj := func(o map[string]any) resource.Required {
		return resource.Required{Resource: &unstructured.Unstructured{Object: o}}
	}
	required := googleRequired()
	_ = unstructured.SetNestedField(required[base.EnvironmentKey][0].Resource.Object,
		[]any{"130.211.0.0/22", "35.191.0.0/16", "10.0.128.0/23"}, "data", "loadBalancerCidrs")
	gateway := func(name, class string) resource.Required {
		return obj(map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway",
			"metadata": map[string]any{"name": name, "namespace": "google-gateway"},
			"spec":     map[string]any{"gatewayClassName": class},
		})
	}
	required[GatewayKey] = []resource.Required{
		gateway("external", "gke-l7-global-external-managed"), gateway("internal", "gke-l7-rilb"), gateway("mesh", "istio"),
	}
	required["app"+ServiceKey] = []resource.Required{obj(map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": "web", "namespace": "app"},
		"spec": map[string]any{
			"selector": map[string]any{"app": "web"},
			"ports":    []any{map[string]any{"port": int64(80), "targetPort": int64(8080)}},
		},
	})}
	backend := map[string]any{"service": map[string]any{"name": "web", "port": map[string]any{"number": int64(80)}}}
	ingress := func(name string, annotations map[string]any, spec map[string]any) resource.Required {
		if spec["defaultBackend"] == nil {
			spec["rules"] = []any{map[string]any{"http": map[string]any{"paths": []any{map[string]any{
				"path": "/", "pathType": "Prefix", "backend": backend,
			}}}}}
		}
		return obj(map[string]any{
			"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
			"metadata": map[string]any{"name": name, "namespace": "app", "annotations": annotations},
			"spec":     spec,
		})
	}
	required["app"+IngressKey] = []resource.Required{
		ingress("web-gce", map[string]any{googleIngressClassAnnotation: "gce-internal"}, map[string]any{"ingressClassName": "ignored"}),
		ingress("web-classless", nil, map[string]any{}),
		ingress("web-empty-class", map[string]any{googleIngressClassAnnotation: ""}, map[string]any{}),
		ingress("web-default", map[string]any{googleIngressClassAnnotation: "gce"}, map[string]any{"defaultBackend": backend}),
		ingress("web-nginx", map[string]any{googleIngressClassAnnotation: "nginx"}, map[string]any{}),
		ingress("web-other", nil, map[string]any{"ingressClassName": "other"}),
	}
	route := func(name, gateway string) resource.Required {
		return obj(map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
			"metadata": map[string]any{"name": name, "namespace": "app"},
			"spec": map[string]any{
				"parentRefs": []any{map[string]any{"name": gateway, "namespace": "google-gateway"}},
				"rules": []any{map[string]any{"backendRefs": []any{map[string]any{
					"name": "web", "port": int64(80),
				}}}},
			},
		})
	}
	required["app"+HTTPRouteKey] = []resource.Required{
		route("web-external", "external"), route("web-internal", "internal"), route("web-mesh", "mesh"),
	}
	zone := googleZone()
	zone.Spec.Namespaces = []v1alpha1.Namespace{{Name: "app"}}

	netpols := func(required map[string][]resource.Required) map[string]*networkingv1.NetworkPolicy {
		objs, err := GenerateZoneObjects(zone, required, nil, logging.NewNopLogger(), apis.CloudProviderGoogle, apis.Authz{})
		if err != nil {
			t.Fatalf("GenerateZoneObjects: %v", err)
		}
		policies := map[string]*networkingv1.NetworkPolicy{}
		for key, obj := range objs {
			if strings.HasPrefix(key, "netpol-app-") {
				policies[key] = obj.(*networkingv1.NetworkPolicy)
			}
		}
		return policies
	}
	port, protocol := intstr.FromInt32(8080), corev1.ProtocolTCP
	want := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{
			From: []networkingv1.NetworkPolicyPeer{
				{IPBlock: &networkingv1.IPBlock{CIDR: "130.211.0.0/22"}},
				{IPBlock: &networkingv1.IPBlock{CIDR: "35.191.0.0/16"}},
				{IPBlock: &networkingv1.IPBlock{CIDR: "10.0.128.0/23"}},
			},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}},
		}},
	}
	got := netpols(required)
	sources := []string{"web-external", "web-internal", "web-gce", "web-classless", "web-empty-class", "web-default"}
	if len(got) != len(sources) {
		t.Errorf("got target network policies %v, want those of %v", keys(got), sources)
	}
	for _, source := range sources {
		np, ok := got[GetTargetNetworkPolicyKey("app", source, "web", port)]
		if !ok {
			t.Errorf("%s: network policy not generated", source)
			continue
		}
		if diff := cmp.Diff(want, np.Spec); diff != "" {
			t.Errorf("%s: spec mismatch (-want +got):\n%s", source, diff)
		}
	}

	unstructured.RemoveNestedField(required[base.EnvironmentKey][0].Resource.Object, "data", "loadBalancerCidrs")
	if got := netpols(required); len(got) != 0 {
		t.Errorf("got target network policies %v without load balancer ranges", keys(got))
	}
}
