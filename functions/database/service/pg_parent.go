package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	postgresv1alpha1 "github.com/crossplane-contrib/provider-sql/apis/namespaced/postgresql/v1alpha1"
	xpvcommon "github.com/crossplane/crossplane-runtime/v2/apis/common"
	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	xpv1beta1 "github.com/crossplane/crossplane/apis/apiextensions/v1beta1"
	fnv1 "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	"github.com/entigolabs/platform-apis/apis/v1alpha2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// ClusterLabel names, on a composed provider-sql Role or Database, the PostgreSQLCluster it lives
	// in, as <namespace>.<name>. It keeps a user or database on the cluster it was created on.
	ClusterLabel = "database.entigo.com/cluster"
	// ZoneLabel is the namespace label that groups namespaces into one Zone.
	ZoneLabel = "tenancy.entigo.com/zone"

	// Required resource keys of an object whose parent is a PostgreSQLCluster.
	KeyCluster        = "PostgreSQLCluster"
	KeyAdminSecret    = "ClusterAdminSecret"
	KeyNamespace      = "Namespace"
	KeyClusterNS      = "ClusterNamespace"
	KeyUserSecret     = "UserSecret"
	clusterAPIVersion = "database.entigo.com/v1alpha2"
)

// pgParent is what a user or database needs from the PostgreSQL server it lives in: today's
// PostgreSQLInstance or a PostgreSQLCluster.
type pgParent struct {
	// name is the parent's name, which joins the default connection Secret name.
	name           string
	providerConfig xpvcommon.ProviderConfigReference
	// adminUser is the server's admin role, granted each database's owner.
	adminUser string
	// restored reports a server restored from a backup, whose roles keep their old passwords.
	restored bool
	// labels go on the Role and Database the object composes.
	labels map[string]string
	// objects are composed alongside the object's own: a cluster's ProviderConfig.
	objects map[string]client.Object
	// protection blocks deleting the parent while the object's resource byKind/byName exists.
	protection func(namespace, usageName, byKind, byName string) client.Object
	// adminSecretCopy is the copy of a cluster's admin Secret in the object's namespace, if any.
	adminSecretCopy string
}

// connectionProtection keeps the ProviderConfig and the copy of the admin Secret the object
// composes until its resource byKind/byName is gone: Crossplane deletes an object's resources
// together, and provider-sql needs both to drop that resource in PostgreSQL. provider-sql's own
// in-use check does not hold its ProviderConfig until then. It returns nothing for what the parent
// composes itself. keyPrefix and namePrefix tell apart the Usages for several resources.
func (p pgParent) connectionProtection(namespace, keyPrefix, namePrefix, byKind, byName string) map[string]client.Object {
	out := map[string]client.Object{}
	if pc, ok := p.objects["providerconfig"]; ok {
		out[keyPrefix+"providerconfig-protection"] = usageByResource(namespace, namePrefix+"-providerconfig-protection",
			pgSqlApiVersion, "ProviderConfig", pc.GetName(), byKind, byName)
	}
	if p.adminSecretCopy != "" {
		out[keyPrefix+"admin-secret-protection"] = usageByResource(namespace, namePrefix+"-admin-secret-protection",
			"v1", "Secret", p.adminSecretCopy, byKind, byName)
	}
	return out
}

// usageByResource blocks deleting ofKind/ofName while the provider-sql resource byKind/byName exists.
func usageByResource(namespace, usageName, ofAPIVersion, ofKind, ofName, byKind, byName string) client.Object {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": crossplaneProtectionApiVersion,
		"kind":       "Usage",
		"metadata":   map[string]interface{}{"name": usageName, "namespace": namespace},
		"spec": map[string]interface{}{
			"replayDeletion": true,
			"of": map[string]interface{}{
				"apiVersion": ofAPIVersion, "kind": ofKind,
				"resourceRef": map[string]interface{}{"name": ofName},
			},
			"by": map[string]interface{}{
				"apiVersion": pgSqlApiVersion, "kind": byKind,
				"resourceRef": map[string]interface{}{"name": byName},
			},
		},
	}}
}

// instanceParent is a PostgreSQLInstance, which composes the ProviderConfig itself.
func instanceParent(instance v1alpha1.PostgreSQLInstance, name string) pgParent {
	return pgParent{
		name:           name,
		providerConfig: xpvcommon.ProviderConfigReference{Kind: "ProviderConfig", Name: name + "-providerconfig"},
		adminUser:      "dbadmin",
		restored:       instance.Spec.SnapshotIdentifier != "",
		protection: func(namespace, usageName, byKind, byName string) client.Object {
			return &xpv1beta1.Usage{
				TypeMeta:   metav1.TypeMeta{Kind: "Usage", APIVersion: crossplaneProtectionApiVersion},
				ObjectMeta: metav1.ObjectMeta{Name: usageName, Namespace: namespace},
				Spec: xpv1beta1.UsageSpec{
					ReplayDeletion: new(true),
					Of: xpv1beta1.Resource{
						Kind:        "PostgreSQLInstance",
						APIVersion:  "database.entigo.com/v1alpha1",
						ResourceRef: &xpv1beta1.ResourceRef{Name: name},
					},
					By: &xpv1beta1.Resource{
						Kind:        byKind,
						APIVersion:  pgSqlApiVersion,
						ResourceRef: &xpv1beta1.ResourceRef{Name: byName},
					},
				},
			}
		},
	}
}

// ClusterRequired returns what an object whose parent is a PostgreSQLCluster reads: the cluster,
// its admin Secret once the cluster names it, and both namespaces when they differ, for the Zone
// check.
func ClusterRequired(ref v1alpha2.ClusterRef, namespace string, required map[string][]resource.Required) map[string]*fnv1.ResourceSelector {
	clusterNS := ref.NamespaceOr(namespace)
	out := map[string]*fnv1.ResourceSelector{
		KeyCluster: selector(clusterAPIVersion, "PostgreSQLCluster", ref.Name, &clusterNS),
	}
	var cluster v1alpha2.PostgreSQLCluster
	if base.ExtractRequiredResource(required, KeyCluster, &cluster) == nil && cluster.Status.ConnectionSecret != "" {
		out[KeyAdminSecret] = selector("v1", "Secret", cluster.Status.ConnectionSecret, &clusterNS)
	}
	if clusterNS != namespace {
		out[KeyNamespace] = selector("v1", "Namespace", namespace, nil)
		out[KeyClusterNS] = selector("v1", "Namespace", clusterNS, nil)
	}
	return out
}

// clusterParent is a PostgreSQLCluster. The object composes its own ProviderConfig, from the
// cluster's admin Secret; for a cluster in another namespace, from a copy of that Secret, since a
// namespaced ProviderConfig reads only its own namespace.
func clusterParent(ref v1alpha2.ClusterRef, namespace, prefix, objName string, required map[string][]resource.Required) (pgParent, error) {
	clusterNS := ref.NamespaceOr(namespace)
	if clusterNS != namespace {
		if err := sameZone(namespace, clusterNS, required); err != nil {
			return pgParent{}, err
		}
	}
	var cluster v1alpha2.PostgreSQLCluster
	if err := base.ExtractRequiredResource(required, KeyCluster, &cluster); err != nil {
		return pgParent{}, fmt.Errorf("temporarily waiting for PostgreSQLCluster %s/%s: %w", clusterNS, ref.Name, err)
	}
	if !conditionTrue(cluster.Status.Conditions, "Ready") {
		return pgParent{}, fmt.Errorf("temporarily waiting for PostgreSQLCluster %s/%s to become ready", clusterNS, ref.Name)
	}
	var admin corev1.Secret
	if err := base.ExtractRequiredResource(required, KeyAdminSecret, &admin); err != nil {
		return pgParent{}, fmt.Errorf("temporarily waiting for the admin Secret of PostgreSQLCluster %s/%s", clusterNS, ref.Name)
	}
	if len(admin.Data["password"]) == 0 {
		// An observed cluster's Secret has no password until its owner writes one.
		return pgParent{}, fmt.Errorf("temporarily waiting for a password in Secret %s/%s of PostgreSQLCluster %s", clusterNS, admin.Name, ref.Name)
	}
	if len(admin.Data["endpoint"]) == 0 || len(admin.Data["username"]) == 0 {
		return pgParent{}, fmt.Errorf("temporarily waiting for the address in Secret %s/%s of PostgreSQLCluster %s", clusterNS, admin.Name, ref.Name)
	}

	pcName := base.GenerateEligibleKubernetesName(prefix+"-"+objName, 63)
	secretRef := admin.Name
	secretCopy := ""
	objects := map[string]client.Object{}
	if clusterNS != namespace {
		secretRef = base.GenerateEligibleKubernetesName(pcName+"-admin", 253)
		data := map[string][]byte{}
		for _, k := range []string{"endpoint", "port", "username", "password"} {
			data[k] = admin.Data[k]
		}
		secretCopy = secretRef
		objects["admin-secret"] = &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{Name: secretRef, Namespace: namespace},
			Data:       data,
		}
	}
	objects["providerconfig"] = &postgresv1alpha1.ProviderConfig{
		TypeMeta:   metav1.TypeMeta{Kind: "ProviderConfig", APIVersion: pgSqlApiVersion},
		ObjectMeta: metav1.ObjectMeta{Name: pcName, Namespace: namespace},
		Spec: postgresv1alpha1.ProviderConfigSpec{
			Credentials: postgresv1alpha1.ProviderCredentials{
				Source:              "PostgreSQLConnectionSecret",
				ConnectionSecretRef: xpv1.LocalSecretReference{Name: secretRef},
			},
			SSLMode: new("require"),
		},
	}
	of := map[string]interface{}{"name": ref.Name}
	if clusterNS != namespace {
		of["namespace"] = clusterNS
	}
	return pgParent{
		name:            ref.Name,
		providerConfig:  xpvcommon.ProviderConfigReference{Kind: "ProviderConfig", Name: pcName},
		adminUser:       string(admin.Data["username"]),
		restored:        cluster.Spec.Restore != nil,
		labels:          map[string]string{ClusterLabel: ClusterLabelValue(clusterNS, ref.Name)},
		objects:         objects,
		adminSecretCopy: secretCopy,
		protection: func(namespace, usageName, byKind, byName string) client.Object {
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": crossplaneProtectionApiVersion,
				"kind":       "Usage",
				"metadata":   map[string]interface{}{"name": usageName, "namespace": namespace},
				"spec": map[string]interface{}{
					"replayDeletion": true,
					"of": map[string]interface{}{
						"apiVersion": clusterAPIVersion, "kind": "PostgreSQLCluster", "resourceRef": of,
					},
					"by": map[string]interface{}{
						"apiVersion": pgSqlApiVersion, "kind": byKind,
						"resourceRef": map[string]interface{}{"name": byName},
					},
				},
			}}
		},
	}, nil
}

// sameZone refuses a parent in a namespace of another Zone (principle 11).
func sameZone(namespace, clusterNS string, required map[string][]resource.Required) error {
	var own, other corev1.Namespace
	if err := base.ExtractRequiredResource(required, KeyNamespace, &own); err != nil {
		return fmt.Errorf("temporarily waiting for namespace %s: %w", namespace, err)
	}
	if err := base.ExtractRequiredResource(required, KeyClusterNS, &other); err != nil {
		return base.NotAccepted(fmt.Errorf("namespace %s of the PostgreSQLCluster does not exist", clusterNS))
	}
	zone := own.Labels[ZoneLabel]
	if zone == "" || other.Labels[ZoneLabel] != zone {
		return base.NotAccepted(fmt.Errorf("the PostgreSQLCluster is in namespace %s, which is not in this namespace's Zone", clusterNS))
	}
	return nil
}

// keepCluster refuses to move an object to another cluster than the one its observed resource
// lives in. Admission holds clusterRef immutable only for requests in v1alpha2, and only while
// the object is edited, not when a referenced object is replaced.
func keepCluster(observed map[resource.Name]resource.ObservedComposed, key string, parent pgParent) error {
	o, ok := observed[resource.Name(key)]
	if !ok {
		return nil
	}
	had := o.Resource.GetLabels()[ClusterLabel]
	want := parent.labels[ClusterLabel]
	if had != "" && had != want {
		return base.NotAccepted(fmt.Errorf("the object lives in the PostgreSQLCluster labelled %s and cannot move to another", had))
	}
	return nil
}

func conditionTrue(conditions []metav1.Condition, t string) bool {
	for _, c := range conditions {
		if c.Type == t && c.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

// ClusterLabelValue is the ClusterLabel value of a cluster: <namespace>.<name>, which no other
// cluster shares since a namespace has no dots, or its hash where that exceeds a label's length.
func ClusterLabelValue(namespace, name string) string {
	v := namespace + "." + name
	if len(v) <= 63 {
		return v
	}
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])[:63]
}

func selector(apiVersion, kind, name string, namespace *string) *fnv1.ResourceSelector {
	return &fnv1.ResourceSelector{
		ApiVersion: apiVersion,
		Kind:       kind,
		Match:      &fnv1.ResourceSelector_MatchName{MatchName: name},
		Namespace:  namespace,
	}
}

func boolOr(b *bool, def bool) bool {
	if b == nil {
		return def
	}
	return *b
}

// UserV1alpha1 reads a v1alpha2 user as today's type, which the generator shares between parents.
// v1alpha2 leaves unset what v1alpha1 defaults, with the same meaning.
func UserV1alpha1(u v1alpha2.PostgreSQLUser) v1alpha1.PostgreSQLUser {
	out := v1alpha1.PostgreSQLUser{
		TypeMeta:   u.TypeMeta,
		ObjectMeta: u.ObjectMeta,
		Spec: v1alpha1.PostgreSQLUserSpec{
			Name:        u.Spec.Name,
			InstanceRef: v1alpha1.PostgreSQLUserInstanceRef{Name: u.Spec.ClusterRef.Name},
			Login:       boolOr(u.Spec.Login, true),
			CreateDb:    boolOr(u.Spec.CreateDb, false),
			CreateRole:  boolOr(u.Spec.CreateRole, false),
			Inherit:     boolOr(u.Spec.Inherit, true),
		},
	}
	if u.Spec.Grant != nil {
		out.Spec.Grant = &v1alpha1.PostgreSQLUserGrant{Roles: u.Spec.Grant.Roles}
	}
	return out
}

// DatabaseV1alpha1 reads a v1alpha2 database as today's type.
func DatabaseV1alpha1(d v1alpha2.PostgreSQLDatabase) v1alpha1.PostgreSQLDatabase {
	out := v1alpha1.PostgreSQLDatabase{
		TypeMeta:   d.TypeMeta,
		ObjectMeta: d.ObjectMeta,
		Spec: v1alpha1.PostgreSQLDatabaseSpec{
			Name:               d.Spec.Name,
			Owner:              d.Spec.Owner,
			InstanceRef:        v1alpha1.PostgreSQLDatabaseInstanceRef{Name: d.Spec.ClusterRef.Name},
			Encoding:           d.Spec.Encoding,
			LCCType:            d.Spec.LCCType,
			LCCollate:          d.Spec.LCCollate,
			DBTemplate:         d.Spec.DBTemplate,
			Extensions:         d.Spec.Extensions,
			DeletionProtection: boolOr(d.Spec.DeletionProtection, true),
		},
	}
	if d.Spec.ExtensionConfig != nil {
		out.Spec.ExtensionConfig = map[string]v1alpha1.PostgreSQLExtensionConfig{}
		for k, v := range d.Spec.ExtensionConfig {
			out.Spec.ExtensionConfig[k] = v1alpha1.PostgreSQLExtensionConfig{Schema: v.Schema}
		}
	}
	return out
}
