package conversion

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func obj(apiVersion, kind string, annotations map[string]interface{}, spec map[string]interface{}) *unstructured.Unstructured {
	meta := map[string]interface{}{"name": "orders-app", "namespace": "shop"}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion, "kind": kind, "metadata": meta, "spec": spec,
	}}
}

func mustConvert(t *testing.T, u *unstructured.Unstructured, to string) *unstructured.Unstructured {
	t.Helper()
	out, err := Convert(u, to)
	if err != nil {
		t.Fatalf("Convert to %s: %v", to, err)
	}
	return out
}

// A v1alpha1 object names a PostgreSQLInstance, which v1alpha2 writes as clusterRef kind.
func TestV1alpha1ToV1alpha2(t *testing.T) {
	in := obj(V1alpha1, KindUser, nil, map[string]interface{}{
		"instanceRef": map[string]interface{}{"name": "orders-db"},
		"login":       true, "createDb": false, "createRole": false, "inherit": true,
		"crossplane": map[string]interface{}{"compositionRef": map[string]interface{}{"name": "c"}},
	})
	want := obj(V1alpha2, KindUser, nil, map[string]interface{}{
		"clusterRef": map[string]interface{}{"name": "orders-db", "kind": "PostgreSQLInstance"},
		"login":      true, "createDb": false, "createRole": false, "inherit": true,
		"crossplane": map[string]interface{}{"compositionRef": map[string]interface{}{"name": "c"}},
	})
	if diff := cmp.Diff(want.Object, mustConvert(t, in, V1alpha2).Object); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// Every v1alpha2 field survives a round trip through v1alpha1, including those v1alpha1 has no
// place for.
func TestRoundTripThroughV1alpha1(t *testing.T) {
	cases := map[string]*unstructured.Unstructured{
		"cluster parent in another namespace, with secretName": obj(V1alpha2, KindUser,
			map[string]interface{}{"team": "shop"}, map[string]interface{}{
				"clusterRef": map[string]interface{}{"name": "orders-db", "namespace": "data"},
				"secretName": "orders-app-login",
				"login":      true, "createDb": false, "createRole": false, "inherit": true,
			}),
		"instance parent": obj(V1alpha2, KindUser, nil, map[string]interface{}{
			"clusterRef": map[string]interface{}{"name": "orders-db", "kind": "PostgreSQLInstance"},
			"login":      false, "createDb": true, "createRole": false, "inherit": true,
		}),
		"user with connection Secret status": func() *unstructured.Unstructured {
			u := obj(V1alpha2, KindUser, nil, map[string]interface{}{
				"clusterRef": map[string]interface{}{"name": "orders-db"},
				"login":      true, "createDb": false, "createRole": false, "inherit": true,
			})
			u.Object["status"] = map[string]interface{}{"connectionSecret": "orders-db-orders-app"}
			return u
		}(),
		"database on a cluster": obj(V1alpha2, KindDatabase, nil, map[string]interface{}{
			"clusterRef":         map[string]interface{}{"name": "orders-db"},
			"owner":              "orders_app",
			"deletionProtection": false,
		}),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			back := mustConvert(t, mustConvert(t, in, V1alpha1), V1alpha2)
			if diff := cmp.Diff(in.Object, back.Object); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

// The v1alpha1 form of a cluster's object names it in instanceRef and keeps the rest in the
// annotation, and holds v1alpha1's defaults for what v1alpha2 leaves unset.
func TestV1alpha2ToV1alpha1(t *testing.T) {
	in := obj(V1alpha2, KindUser, nil, map[string]interface{}{
		"clusterRef": map[string]interface{}{"name": "orders-db"},
		"secretName": "login",
	})
	got := mustConvert(t, in, V1alpha1)
	spec, _, _ := unstructured.NestedMap(got.Object, "spec")
	want := map[string]interface{}{
		"instanceRef": map[string]interface{}{"name": "orders-db"},
		"login":       true, "createDb": false, "createRole": false, "inherit": true,
	}
	if diff := cmp.Diff(want, spec); diff != "" {
		t.Errorf("spec (-want +got):\n%s", diff)
	}
	var kept v1alpha2Fields
	if err := json.Unmarshal([]byte(got.GetAnnotations()[fieldsAnnotation]), &kept); err != nil {
		t.Fatal(err)
	}
	if kept.SecretName != "login" || kept.ClusterRef["name"] != "orders-db" || kept.ClusterRef["kind"] != nil {
		t.Errorf("annotation = %+v", kept)
	}
}

// A v1alpha1 edit that changes instanceRef names a new PostgreSQLInstance; the kept reference to
// the old parent is not restored over it.
func TestChangedInstanceRefDropsKeptReference(t *testing.T) {
	in := obj(V1alpha2, KindUser, nil, map[string]interface{}{
		"clusterRef": map[string]interface{}{"name": "orders-db"},
	})
	v1 := mustConvert(t, in, V1alpha1)
	_ = unstructured.SetNestedField(v1.Object, "other-db", "spec", "instanceRef", "name")
	got, _, _ := unstructured.NestedMap(mustConvert(t, v1, V1alpha2).Object, "spec", "clusterRef")
	want := map[string]interface{}{"name": "other-db", "kind": "PostgreSQLInstance"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

func TestReviewRefusesOtherKinds(t *testing.T) {
	raw, _ := json.Marshal(map[string]interface{}{"apiVersion": V1alpha1, "kind": "PostgreSQLInstance"})
	resp := Review(&apiextensionsv1.ConversionRequest{
		UID: "u", DesiredAPIVersion: V1alpha2, Objects: []runtime.RawExtension{{Raw: raw}},
	})
	if resp.Result.Status != metav1.StatusFailure || resp.UID != "u" || resp.ConvertedObjects != nil {
		t.Errorf("response = %+v", resp)
	}
}

func TestGeneratedCertificateServesItsService(t *testing.T) {
	data, err := generate("platform-apis-conversion", "platform-apis")
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(data, "platform-apis-conversion.platform-apis.svc"); err != nil {
		t.Error(err)
	}
}

func verify(data map[string][]byte, host string) error {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data[keyCA]) {
		return errors.New("no CA")
	}
	block, _ := pem.Decode(data[keyCert])
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	if _, err := tls.X509KeyPair(data[keyCert], data[keyKey]); err != nil {
		return err
	}
	_, err = cert.Verify(x509.VerifyOptions{DNSName: host, Roots: pool})
	return err
}
