package conversion

import (
	"context"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func composition(name, apiVersion string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(compositionGVK)
	u.SetName(name)
	_ = unstructured.SetNestedField(u.Object, apiVersion, "spec", "compositeTypeRef", "apiVersion")
	return u
}

// A Composition that still composes v1alpha1 is deleted for its package to create again; one
// already on v1alpha2 stays.
func TestReplaceCompositions(t *testing.T) {
	kube := fake.NewClientBuilder().WithObjects(
		composition(XRDs[0], V1alpha1),
		composition(XRDs[1], V1alpha2),
	).Build()
	(&Server{Log: logging.NewNopLogger(), Kube: kube}).replaceCompositions(context.Background())

	for name, wantGone := range map[string]bool{XRDs[0]: true, XRDs[1]: false} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(compositionGVK)
		err := kube.Get(context.Background(), types.NamespacedName{Name: name}, u)
		if gone := client.IgnoreNotFound(err) == nil && err != nil; gone != wantGone {
			t.Errorf("%s gone = %v, want %v", name, gone, wantGone)
		}
	}
}
