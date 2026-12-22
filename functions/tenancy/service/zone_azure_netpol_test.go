package service

import (
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/entigolabs/platform-apis/apis"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// A Zone backend behind an AGC is opened to the subnet the AGC is associated with: the subnet of an
// ApplicationLoadBalancer the Gateway or Ingress names, or every AGC subnet no ApplicationLoadBalancer
// uses when it names its AGC by Azure ID.
func TestAzureTargetNetworkPolicies(t *testing.T) {
	obj := func(o map[string]any) resource.Required {
		return resource.Required{Resource: &unstructured.Unstructured{Object: o}}
	}
	subnet := func(name, subnetType string, prefixes ...any) resource.Required {
		return obj(map[string]any{
			"apiVersion": "network.azure.m.upbound.io/v1beta1", "kind": "Subnet",
			"metadata": map[string]any{
				"name": name, "namespace": "crossplane-azure", "labels": map[string]any{subnetTypeLabel: subnetType},
			},
			"status": map[string]any{"atProvider": map[string]any{"id": azureSubnetID(name), "addressPrefixes": prefixes}},
		})
	}
	required := azureRequired()
	required[SubnetsKey] = append(required[SubnetsKey],
		subnet("public-agc-0", "public-agc", "10.0.160.0/24"),
		subnet("private-agc-0", "private-agc", "10.0.161.0/24"),
		subnet("control-agc-0", "control-agc", "10.0.162.0/24"),
	)
	required[ApplicationLoadBalancerKey] = []resource.Required{obj(map[string]any{
		"apiVersion": "alb.networking.azure.io/v1", "kind": "ApplicationLoadBalancer",
		"metadata": map[string]any{"name": "azure-gateway", "namespace": "azure-gateway"},
		// Azure IDs are case-insensitive, and may come back in another case than the observer's
		"spec": map[string]any{"associations": []any{strings.ToUpper(azureSubnetID("public-agc-0"))}},
	})}
	gateway := func(name string, annotations map[string]any) resource.Required {
		return obj(map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway",
			"metadata": map[string]any{"name": name, "namespace": "azure-gateway", "annotations": annotations},
		})
	}
	required[GatewayKey] = []resource.Required{
		gateway("external", map[string]any{azureALBNameAnnotation: "azure-gateway", azureALBNamespaceAnnotation: "azure-gateway"}),
		gateway("internal", map[string]any{azureALBIDAnnotation: "/subscriptions/0/resourceGroups/rg/providers/Microsoft.ServiceNetworking/trafficControllers/agc"}),
		gateway("other", nil),
	}
	required[IngressClassKey] = []resource.Required{
		obj(map[string]any{
			"apiVersion": "networking.k8s.io/v1", "kind": "IngressClass",
			"metadata": map[string]any{"name": "azure-alb-external"},
			"spec":     map[string]any{"controller": azureALBController},
		}),
		obj(map[string]any{
			"apiVersion": "networking.k8s.io/v1", "kind": "IngressClass",
			"metadata": map[string]any{"name": "other"},
			"spec":     map[string]any{"controller": "example.com/other"},
		}),
	}
	required["app"+ServiceKey] = []resource.Required{obj(map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": "web", "namespace": "app"},
		"spec": map[string]any{
			"selector": map[string]any{"app": "web"},
			"ports":    []any{map[string]any{"port": int64(80), "targetPort": int64(8080)}},
		},
	})}
	ingress := func(name, class string) resource.Required {
		return obj(map[string]any{
			"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
			"metadata": map[string]any{"name": name, "namespace": "app", "annotations": map[string]any{
				azureALBNameAnnotation: "azure-gateway", azureALBNamespaceAnnotation: "azure-gateway",
			}},
			"spec": map[string]any{
				"ingressClassName": class,
				"rules": []any{map[string]any{"http": map[string]any{"paths": []any{map[string]any{
					"path": "/", "pathType": "Prefix",
					"backend": map[string]any{"service": map[string]any{
						"name": "web", "port": map[string]any{"number": int64(80)},
					}},
				}}}}},
			},
		})
	}
	required["app"+IngressKey] = []resource.Required{ingress("web", "azure-alb-external"), ingress("web-other", "other")}
	route := func(name, gateway string) resource.Required {
		return obj(map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
			"metadata": map[string]any{"name": name, "namespace": "app"},
			"spec": map[string]any{
				"parentRefs": []any{map[string]any{"name": gateway, "namespace": "azure-gateway"}},
				"rules": []any{map[string]any{"backendRefs": []any{map[string]any{
					"name": "web", "port": int64(80),
				}}}},
			},
		})
	}
	required["app"+HTTPRouteKey] = []resource.Required{
		route("web-external", "external"), route("web-internal", "internal"), route("web-other", "other"),
	}
	zone := azureZone()
	zone.Spec.Namespaces = []v1alpha1.Namespace{{Name: "app"}}

	objs, err := GenerateZoneObjects(zone, required, nil, logging.NewNopLogger(), apis.CloudProviderAzure, apis.Authz{})
	if err != nil {
		t.Fatalf("GenerateZoneObjects: %v", err)
	}
	var netpols []string
	for key := range objs {
		if strings.HasPrefix(key, "netpol-app-") {
			netpols = append(netpols, key)
		}
	}
	if len(netpols) != 3 {
		t.Errorf("got target network policies %v, want 3", netpols)
	}
	ipBlock := func(cidr string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}
	}
	port := intstr.FromInt32(8080)
	tests := map[string][]networkingv1.NetworkPolicyPeer{
		"web":          {ipBlock("10.0.160.0/24")},
		"web-external": {ipBlock("10.0.160.0/24")},
		"web-internal": {ipBlock("10.0.161.0/24"), ipBlock("10.0.162.0/24")},
	}
	for source, peers := range tests {
		t.Run(source, func(t *testing.T) {
			np, ok := objs[GetTargetNetworkPolicyKey("app", source, "web", port)].(*networkingv1.NetworkPolicy)
			if !ok {
				t.Fatalf("network policy not generated, got keys %v", keys(objs))
			}
			protocol := corev1.ProtocolTCP
			want := networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					From:  peers,
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}},
				}},
			}
			if diff := cmp.Diff(want, np.Spec); diff != "" {
				t.Errorf("spec mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
