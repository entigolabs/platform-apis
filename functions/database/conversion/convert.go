// Package conversion translates PostgreSQLUser and PostgreSQLDatabase between today's v1alpha1 and
// the design's v1alpha2, for the CRD conversion webhook and for the function, which reads both
// kinds as v1alpha2 and runs today's code for an object whose parent is a PostgreSQLInstance.
//
// v1alpha1 names its parent in instanceRef, always a PostgreSQLInstance; v1alpha2 names it in
// clusterRef, whose kind is PostgreSQLInstance for such a parent. What only v1alpha2 has, a
// PostgreSQLCluster parent, a parent in another namespace and a user's secretName, is kept in the
// annotation fieldsAnnotation on the v1alpha1 form and restored from it, so an object written
// through either version loses none of its fields.
package conversion

import (
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	Group    = "database.entigo.com"
	V1alpha1 = Group + "/v1alpha1"
	V1alpha2 = Group + "/v1alpha2"

	KindUser     = "PostgreSQLUser"
	KindDatabase = "PostgreSQLDatabase"

	// fieldsAnnotation holds, on the v1alpha1 form, the v1alpha2 fields v1alpha1 has no place for.
	fieldsAnnotation = Group + "/v1alpha2-fields"

	parentKindInstance = "PostgreSQLInstance"
)

// v1alpha2Fields is the content of fieldsAnnotation.
type v1alpha2Fields struct {
	ClusterRef map[string]interface{} `json:"clusterRef"`
	SecretName string                 `json:"secretName,omitempty"`
	// ConnectionSecret is the user's status.connectionSecret. A write through v1alpha1 keeps the
	// object's status in its v1alpha1 form, which has no place for it.
	ConnectionSecret string `json:"connectionSecret,omitempty"`
}

// userDefaults are v1alpha1's schema defaults, which v1alpha2 leaves unset with the same meaning.
var userDefaults = map[string]bool{"login": true, "createDb": false, "createRole": false, "inherit": true}

// Convert returns obj in apiVersion to. obj is not changed.
func Convert(obj *unstructured.Unstructured, to string) (*unstructured.Unstructured, error) {
	kind := obj.GetKind()
	if kind != KindUser && kind != KindDatabase {
		return nil, fmt.Errorf("cannot convert kind %s", kind)
	}
	from := obj.GetAPIVersion()
	out := obj.DeepCopy()
	switch {
	case from == to:
		return out, nil
	case from == V1alpha1 && to == V1alpha2:
		return out, toV1alpha2(out)
	case from == V1alpha2 && to == V1alpha1:
		return out, toV1alpha1(out)
	default:
		return nil, fmt.Errorf("cannot convert %s from %s to %s", kind, from, to)
	}
}

func toV1alpha2(u *unstructured.Unstructured) error {
	u.SetAPIVersion(V1alpha2)
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	if spec == nil {
		spec = map[string]interface{}{}
	}
	instance, _, _ := unstructured.NestedString(spec, "instanceRef", "name")
	delete(spec, "instanceRef")

	ref := map[string]interface{}{"name": instance, "kind": parentKindInstance}
	annotations := u.GetAnnotations()
	if raw, ok := annotations[fieldsAnnotation]; ok {
		var kept v1alpha2Fields
		if err := json.Unmarshal([]byte(raw), &kept); err != nil {
			return fmt.Errorf("cannot read annotation %s: %w", fieldsAnnotation, err)
		}
		// A changed instanceRef names a new parent; the kept reference is then stale.
		if name, _ := kept.ClusterRef["name"].(string); name == instance {
			ref = kept.ClusterRef
		}
		if kept.SecretName != "" && u.GetKind() == KindUser {
			spec["secretName"] = kept.SecretName
		}
		if kept.ConnectionSecret != "" {
			if _, found, _ := unstructured.NestedString(u.Object, "status", "connectionSecret"); !found {
				_ = unstructured.SetNestedField(u.Object, kept.ConnectionSecret, "status", "connectionSecret")
			}
		}
		delete(annotations, fieldsAnnotation)
		if len(annotations) == 0 {
			annotations = nil
		}
		u.SetAnnotations(annotations)
	}
	spec["clusterRef"] = ref
	return unstructured.SetNestedMap(u.Object, spec, "spec")
}

func toV1alpha1(u *unstructured.Unstructured) error {
	u.SetAPIVersion(V1alpha1)
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	if spec == nil {
		spec = map[string]interface{}{}
	}
	ref, _, _ := unstructured.NestedMap(spec, "clusterRef")
	delete(spec, "clusterRef")
	name, _ := ref["name"].(string)
	spec["instanceRef"] = map[string]interface{}{"name": name}

	kept := v1alpha2Fields{}
	if kind, _ := ref["kind"].(string); kind != parentKindInstance || ref["namespace"] != nil {
		kept.ClusterRef = ref
	}
	if s, ok := spec["secretName"].(string); ok {
		kept.SecretName = s
		delete(spec, "secretName")
	}

	switch u.GetKind() {
	case KindUser:
		for field, def := range userDefaults {
			if _, ok := spec[field]; !ok {
				spec[field] = def
			}
		}
	case KindDatabase:
		if _, ok := spec["deletionProtection"]; !ok {
			spec["deletionProtection"] = true
		}
	}
	if cs, found, _ := unstructured.NestedString(u.Object, "status", "connectionSecret"); found {
		kept.ConnectionSecret = cs
		unstructured.RemoveNestedField(u.Object, "status", "connectionSecret")
	}

	annotations := u.GetAnnotations()
	delete(annotations, fieldsAnnotation)
	if kept.ClusterRef != nil || kept.SecretName != "" || kept.ConnectionSecret != "" {
		if kept.ClusterRef == nil {
			kept.ClusterRef = ref
		}
		raw, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[fieldsAnnotation] = string(raw)
	}
	if len(annotations) == 0 {
		annotations = nil
	}
	u.SetAnnotations(annotations)
	return unstructured.SetNestedMap(u.Object, spec, "spec")
}
