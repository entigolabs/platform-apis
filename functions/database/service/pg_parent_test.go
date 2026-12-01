package service

import (
	"errors"
	"strings"
	"testing"

	postgresv1alpha1 "github.com/crossplane-contrib/provider-sql/apis/namespaced/postgresql/v1alpha1"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/crossplane/function-sdk-go/resource/composed"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis/v1alpha2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func req(obj map[string]interface{}) []resource.Required {
	return []resource.Required{{Resource: &unstructured.Unstructured{Object: obj}}}
}

func readyCluster(namespace string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "database.entigo.com/v1alpha2", "kind": "PostgreSQLCluster",
		"metadata": map[string]interface{}{"name": "orders-db", "namespace": namespace},
		"status": map[string]interface{}{
			"connectionSecret": "orders-db-dbadmin",
			"conditions":       []interface{}{map[string]interface{}{"type": "Ready", "status": "True", "reason": "Available", "lastTransitionTime": "2026-11-30T00:00:00Z", "message": ""}},
		},
	}
}

// adminSecret holds base64 values, as the API server returns them.
func adminSecret(namespace string, password bool) map[string]interface{} {
	data := map[string]interface{}{"endpoint": "MTAuMC4wLjU=", "port": "NTQzMg==", "username": "b3duZXI="}
	if password {
		data["password"] = "cw=="
	}
	return map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "orders-db-dbadmin", "namespace": namespace},
		"data":     data,
	}
}

func namespaceObj(name, zone string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]interface{}{"name": name, "labels": map[string]interface{}{ZoneLabel: zone}},
	}
}

func clusterRequired(clusterNS string) map[string][]resource.Required {
	return map[string][]resource.Required{
		KeyCluster:     req(readyCluster(clusterNS)),
		KeyAdminSecret: req(adminSecret(clusterNS, true)),
	}
}

func user(ref v1alpha2.ClusterRef) v1alpha2.PostgreSQLUser {
	return v1alpha2.PostgreSQLUser{
		ObjectMeta: metav1.ObjectMeta{Name: "orders-app", Namespace: "shop"},
		Spec:       v1alpha2.PostgreSQLUserSpec{ClusterRef: ref},
	}
}

func usageOf(t *testing.T, obj client.Object) map[string]interface{} {
	t.Helper()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	of, _, _ := unstructured.NestedMap(u, "spec", "of")
	return of
}

// usageOfBy returns a Usage's of and by as kind/name.
func usageOfBy(t *testing.T, obj client.Object) (string, string) {
	t.Helper()
	if obj == nil {
		t.Fatal("no Usage")
	}
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	ref := func(side string) string {
		kind, _, _ := unstructured.NestedString(u, "spec", side, "kind")
		name, _, _ := unstructured.NestedString(u, "spec", side, "resourceRef", "name")
		return kind + "/" + name
	}
	return ref("of"), ref("by")
}

// A user on today's PostgreSQLInstance composes what it composed before v1alpha2: the instance's
// ProviderConfig, today's Secret name and a Usage of the instance.
func TestUserOnInstanceKeepsTodaysResources(t *testing.T) {
	required := map[string][]resource.Required{"PostgreSQLInstance": req(map[string]interface{}{
		"apiVersion": "database.entigo.com/v1alpha1", "kind": "PostgreSQLInstance",
		"metadata": map[string]interface{}{"name": "orders-db", "namespace": "shop"},
		"status":   map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True", "reason": "Available", "lastTransitionTime": "2026-11-30T00:00:00Z", "message": ""}}},
	})}
	out, err := GeneratePgUserObjects(user(v1alpha2.ClusterRef{Name: "orders-db", Kind: "PostgreSQLInstance"}), required, nil)
	if err != nil {
		t.Fatal(err)
	}
	role := out["role"].(*postgresv1alpha1.Role)
	if role.Spec.ProviderConfigReference.Name != "orders-db-providerconfig" || role.Spec.WriteConnectionSecretToReference.Name != "orders-db-orders-app" {
		t.Errorf("role = %+v", role.Spec.ManagedResourceSpec)
	}
	if _, ok := out["providerconfig-protection"]; ok {
		t.Error("no Usage of the instance's own ProviderConfig")
	}
	if _, ok := out["providerconfig"]; ok {
		t.Error("a user on an instance composes no ProviderConfig")
	}
	if of := usageOf(t, out["instance-protection"]); of["kind"] != "PostgreSQLInstance" {
		t.Errorf("usage of = %v", of)
	}
	if *role.Spec.ForProvider.Privileges.Login != true || *role.Spec.ForProvider.Privileges.Inherit != true {
		t.Error("unset login and inherit take v1alpha1's defaults")
	}
}

// A user on a cluster in its own namespace reads the cluster's admin Secret directly.
func TestUserOnClusterInOwnNamespace(t *testing.T) {
	u := user(v1alpha2.ClusterRef{Name: "orders-db"})
	u.Spec.SecretName = "orders-app-login"
	out, err := GeneratePgUserObjects(u, clusterRequired("shop"), nil)
	if err != nil {
		t.Fatal(err)
	}
	pc := out["providerconfig"].(*postgresv1alpha1.ProviderConfig)
	if pc.Spec.Credentials.ConnectionSecretRef.Name != "orders-db-dbadmin" {
		t.Errorf("ProviderConfig reads %s", pc.Spec.Credentials.ConnectionSecretRef.Name)
	}
	if _, ok := out["admin-secret"]; ok {
		t.Error("no copy of the admin Secret within one namespace")
	}
	if _, ok := out["admin-secret-protection"]; ok {
		t.Error("no Usage of the cluster's own admin Secret")
	}
	role := out["role"].(*postgresv1alpha1.Role)
	if role.Spec.ProviderConfigReference.Name != pc.Name || role.Spec.WriteConnectionSecretToReference.Name != "orders-app-login" {
		t.Errorf("role = %+v", role.Spec.ManagedResourceSpec)
	}
	if role.Labels[ClusterLabel] != "shop.orders-db" {
		t.Errorf("role labels = %v", role.Labels)
	}
	// provider-sql needs the ProviderConfig to drop the role, so it outlives the Role.
	if of, by := usageOfBy(t, out["providerconfig-protection"]); of != "ProviderConfig/"+pc.Name || by != "Role/orders-app" {
		t.Errorf("ProviderConfig usage = %s by %s", of, by)
	}
	if of := usageOf(t, out["instance-protection"]); of["kind"] != "PostgreSQLCluster" || of["resourceRef"].(map[string]interface{})["namespace"] != nil {
		t.Errorf("usage of = %v", of)
	}
}

// A user on a cluster in another namespace of its Zone reads a copy of the admin Secret in its own
// namespace, and its Usage names the cluster's namespace.
func TestUserOnClusterInAnotherNamespace(t *testing.T) {
	required := clusterRequired("data")
	required[KeyNamespace] = req(namespaceObj("shop", "zone-a"))
	required[KeyClusterNS] = req(namespaceObj("data", "zone-a"))
	out, err := GeneratePgUserObjects(user(v1alpha2.ClusterRef{Name: "orders-db", Namespace: "data"}), required, nil)
	if err != nil {
		t.Fatal(err)
	}
	pc := out["providerconfig"].(*postgresv1alpha1.ProviderConfig)
	copySecret, ok := out["admin-secret"]
	if !ok || copySecret.GetNamespace() != "shop" || pc.Spec.Credentials.ConnectionSecretRef.Name != copySecret.GetName() {
		t.Fatalf("ProviderConfig reads %s, copy %v", pc.Spec.Credentials.ConnectionSecretRef.Name, copySecret)
	}
	if of := usageOf(t, out["instance-protection"]); of["resourceRef"].(map[string]interface{})["namespace"] != "data" {
		t.Errorf("usage of = %v", of)
	}
	// provider-sql needs the copy to drop the role, so the copy outlives the Role.
	if of, by := usageOfBy(t, out["admin-secret-protection"]); of != "Secret/"+copySecret.GetName() || by != "Role/orders-app" {
		t.Errorf("admin Secret usage = %s by %s", of, by)
	}
}

func TestUserRefusals(t *testing.T) {
	otherZone := clusterRequired("data")
	otherZone[KeyNamespace] = req(namespaceObj("shop", "zone-a"))
	otherZone[KeyClusterNS] = req(namespaceObj("data", "zone-b"))

	notReady := clusterRequired("shop")
	notReady[KeyCluster] = req(map[string]interface{}{
		"apiVersion": "database.entigo.com/v1alpha2", "kind": "PostgreSQLCluster",
		"metadata": map[string]interface{}{"name": "orders-db", "namespace": "shop"},
	})

	noPassword := clusterRequired("shop")
	noPassword[KeyAdminSecret] = req(adminSecret("shop", false))

	foreignSecret := clusterRequired("shop")
	foreignSecret[KeyUserSecret] = req(map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "orders-db-orders-app", "namespace": "shop"},
	})

	otherCluster := map[resource.Name]resource.ObservedComposed{"role": {Resource: &composed.Unstructured{Unstructured: unstructured.Unstructured{
		Object: map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]interface{}{ClusterLabel: "shop.old-db"}}},
	}}}}

	cases := map[string]struct {
		ref         v1alpha2.ClusterRef
		required    map[string][]resource.Required
		observed    map[resource.Name]resource.ObservedComposed
		notAccepted bool
		message     string
	}{
		"cluster in another Zone":       {v1alpha2.ClusterRef{Name: "orders-db", Namespace: "data"}, otherZone, nil, true, "not in this namespace's Zone"},
		"cluster not ready":             {v1alpha2.ClusterRef{Name: "orders-db"}, notReady, nil, false, "to become ready"},
		"observed cluster, no password": {v1alpha2.ClusterRef{Name: "orders-db"}, noPassword, nil, false, "waiting for a password"},
		"Secret owned elsewhere":        {v1alpha2.ClusterRef{Name: "orders-db"}, foreignSecret, nil, true, "set another secretName"},
		"moved to another cluster":      {v1alpha2.ClusterRef{Name: "orders-db"}, clusterRequired("shop"), otherCluster, true, "cannot move"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := GeneratePgUserObjects(user(tc.ref), tc.required, tc.observed)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("err = %v, want %q", err, tc.message)
			}
			var na *base.NotAcceptedError
			if errors.As(err, &na) != tc.notAccepted {
				t.Errorf("NotAccepted = %v, want %v", !tc.notAccepted, tc.notAccepted)
			}
		})
	}
}

// A Secret the user's own Role wrote is the user's.
func TestUserKeepsItsOwnSecret(t *testing.T) {
	required := clusterRequired("shop")
	required[KeyUserSecret] = req(map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "orders-db-orders-app", "namespace": "shop",
			"ownerReferences": []interface{}{map[string]interface{}{"apiVersion": pgSqlApiVersion, "kind": "Role", "name": "orders-app", "uid": "role-uid", "controller": true}}},
	})
	observed := map[resource.Name]resource.ObservedComposed{"role": {Resource: &composed.Unstructured{Unstructured: unstructured.Unstructured{
		Object: map[string]interface{}{"metadata": map[string]interface{}{"uid": "role-uid", "labels": map[string]interface{}{ClusterLabel: "shop.orders-db"}}},
	}}}}
	if _, err := GeneratePgUserObjects(user(v1alpha2.ClusterRef{Name: "orders-db"}), required, observed); err != nil {
		t.Fatal(err)
	}
}

// A database on a cluster grants its owner to the cluster's admin role, named in the admin Secret.
func TestDatabaseOnCluster(t *testing.T) {
	required := clusterRequired("shop")
	required["OwnerRole"] = req(map[string]interface{}{
		"apiVersion": pgSqlApiVersion, "kind": "Role",
		"metadata": map[string]interface{}{"name": "orders-app", "namespace": "shop"},
		"status":   map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True", "reason": "Available", "lastTransitionTime": "2026-11-30T00:00:00Z"}}},
	})
	d := v1alpha2.PostgreSQLDatabase{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "shop"},
		Spec: v1alpha2.PostgreSQLDatabaseSpec{ClusterRef: v1alpha2.ClusterRef{Name: "orders-db"}, Owner: "orders_app",
			Extensions: []string{"uuid-ossp"}},
	}
	out, err := GeneratePgDatabaseObjects(d, required, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The Grant outlives the Database, and the extension is not ordered against either, so the
	// ProviderConfig waits for both.
	if of, by := usageOfBy(t, out["providerconfig-protection"]); of != "ProviderConfig/database-orders" || by != "Grant/orders-grant-owner-to-dbadmin" {
		t.Errorf("ProviderConfig usage = %s by %s", of, by)
	}
	if of, by := usageOfBy(t, out["extension-uuid-ossp-0-providerconfig-protection"]); of != "ProviderConfig/database-orders" || by != "Extension/orders-uuid-ossp" {
		t.Errorf("ProviderConfig usage for the extension = %s by %s", of, by)
	}
	grant := out["grant-owner-to-dbadmin"].(*postgresv1alpha1.Grant)
	if *grant.Spec.ForProvider.Role != "owner" {
		t.Errorf("owner granted to %s", *grant.Spec.ForProvider.Role)
	}
	db := out["postgresql-database"].(*postgresv1alpha1.Database)
	pc := out["providerconfig"].(*postgresv1alpha1.ProviderConfig)
	if db.Spec.ProviderConfigReference.Name != pc.Name || db.Labels[ClusterLabel] != "shop.orders-db" {
		t.Errorf("database = %+v %v", db.Spec.ProviderConfigReference, db.Labels)
	}
	if of := usageOf(t, out["instance-protection"]); of["kind"] != "PostgreSQLCluster" {
		t.Errorf("usage of = %v", of)
	}
	// Crossplane writes its in-use label through the version the Usage names; v1alpha1 has no place
	// for the owner's status.connectionSecret.
	if of := usageOf(t, out["owner-protection"]); of["apiVersion"] != "database.entigo.com/v1alpha2" {
		t.Errorf("owner usage of = %v", of)
	}
}
