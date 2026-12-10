package service

import (
	"fmt"
	"maps"
	"strings"

	postgresv1alpha1 "github.com/crossplane-contrib/provider-sql/apis/namespaced/postgresql/v1alpha1"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/apis/v1alpha1"
	"github.com/entigolabs/platform-apis/apis/v1alpha2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type pgDatabaseGenerator struct {
	pgDatabase    v1alpha1.PostgreSQLDatabase
	ownerRole     postgresv1alpha1.Role
	parent        pgParent
	dbDisplayName string
}

// GeneratePgDatabaseObjects composes a database and its extensions. A database whose parent is
// today's PostgreSQLInstance keeps today's behaviour; one on a PostgreSQLCluster also composes its
// own ProviderConfig.
func GeneratePgDatabaseObjects(
	database v1alpha2.PostgreSQLDatabase,
	required map[string][]resource.Required,
	observed map[resource.Name]resource.ObservedComposed,
) (map[string]client.Object, error) {
	pgDatabase := DatabaseV1alpha1(database)
	var parent pgParent
	if database.Spec.ClusterRef.IsInstance() {
		parent = instanceParent(v1alpha1.PostgreSQLInstance{}, database.Spec.ClusterRef.Name)
	} else {
		var err error
		parent, err = clusterParent(database.Spec.ClusterRef, database.Namespace, "database", database.Name, required)
		if err != nil {
			return nil, err
		}
		if err := keepCluster(observed, "postgresql-database", parent); err != nil {
			return nil, err
		}
	}

	var ownerRole postgresv1alpha1.Role
	if err := base.ExtractRequiredResource(required, "OwnerRole", &ownerRole); err != nil {
		return nil, err
	}

	dbDisplayName := pgDatabase.Name
	if pgDatabase.Spec.Name != "" {
		dbDisplayName = pgDatabase.Spec.Name
	}
	g := &pgDatabaseGenerator{
		pgDatabase:    pgDatabase,
		ownerRole:     ownerRole,
		parent:        parent,
		dbDisplayName: dbDisplayName,
	}
	return g.generate()
}

func (g *pgDatabaseGenerator) generate() (map[string]client.Object, error) {
	desired := make(map[string]client.Object)
	roleReady := isRoleReady(g.ownerRole)
	if !roleReady {
		return desired, fmt.Errorf("temporarily waiting for Owner Role %s to become ready", g.ownerRole.Name)
	}

	maps.Copy(desired, g.parent.objects)
	maps.Copy(desired, g.buildGrant())
	maps.Copy(desired, g.buildDatabase())
	maps.Copy(desired, g.buildExtensions())
	maps.Copy(desired, g.buildGrantUsage())
	maps.Copy(desired, g.buildOwnerProtection())
	desired["instance-protection"] = g.parent.protection(g.pgDatabase.Namespace,
		"database-"+g.pgDatabase.Name+"-instance-protection", "Database", g.pgDatabase.Name)
	// The Grant outlives the Database, which uses it (grant-usage). The extensions are not ordered
	// against either, so each keeps the connection too.
	maps.Copy(desired, g.parent.connectionProtection(g.pgDatabase.Namespace, "", "database-"+g.pgDatabase.Name,
		"Grant", g.pgDatabase.Name+"-grant-owner-to-dbadmin"))
	for i, extensionName := range g.pgDatabase.Spec.Extensions {
		convertedName := strings.ReplaceAll(extensionName, "_", "-")
		maps.Copy(desired, g.parent.connectionProtection(g.pgDatabase.Namespace,
			fmt.Sprintf("extension-%s-%d-", convertedName, i), "database-"+g.pgDatabase.Name+"-"+convertedName,
			"Extension", g.pgDatabase.Name+"-"+convertedName))
	}
	return desired, nil
}

func isRoleReady(role postgresv1alpha1.Role) bool {
	for _, condition := range role.Status.Conditions {
		if condition.Type == "Ready" && condition.Status == "True" {
			return true
		}
	}
	return false
}

func (g *pgDatabaseGenerator) buildGrant() map[string]client.Object {
	grantName := g.pgDatabase.Name + "-grant-owner-to-dbadmin"
	dbAdmin := g.parent.adminUser
	owner := g.pgDatabase.Spec.Owner
	grant := &postgresv1alpha1.Grant{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Grant",
			APIVersion: pgSqlApiVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      grantName,
			Namespace: g.pgDatabase.Namespace,
		},
		Spec: postgresv1alpha1.GrantSpec{
			ManagedResourceSpec: xpv2.ManagedResourceSpec{
				ProviderConfigReference: new(g.parent.providerConfig),
			},
			ForProvider: postgresv1alpha1.GrantParameters{
				Role:     &dbAdmin,
				MemberOf: &owner,
			},
		},
	}
	return map[string]client.Object{"grant-owner-to-dbadmin": grant}
}

func (g *pgDatabaseGenerator) buildDatabase() map[string]client.Object {
	owner := g.pgDatabase.Spec.Owner
	var encoding, lcCType, lcCollate, template *string
	if g.pgDatabase.Spec.Encoding != "" {
		encoding = &g.pgDatabase.Spec.Encoding
	}
	if g.pgDatabase.Spec.LCCType != "" {
		lcCType = &g.pgDatabase.Spec.LCCType
	}
	if g.pgDatabase.Spec.LCCollate != "" {
		lcCollate = &g.pgDatabase.Spec.LCCollate
	}
	if g.pgDatabase.Spec.DBTemplate != "" {
		template = &g.pgDatabase.Spec.DBTemplate
	}
	db := &postgresv1alpha1.Database{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Database",
			APIVersion: pgSqlApiVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      g.pgDatabase.Name,
			Namespace: g.pgDatabase.Namespace,
			Annotations: map[string]string{
				"crossplane.io/external-name": g.dbDisplayName,
			},
			Labels: g.parent.labels,
		},
		Spec: postgresv1alpha1.DatabaseSpec{
			ManagedResourceSpec: xpv2.ManagedResourceSpec{
				ProviderConfigReference: new(g.parent.providerConfig),
			},
			ForProvider: postgresv1alpha1.DatabaseParameters{
				Owner:     &owner,
				Encoding:  encoding,
				LCCType:   lcCType,
				LCCollate: lcCollate,
				Template:  template,
			},
		},
	}
	return map[string]client.Object{"postgresql-database": db}
}

func (g *pgDatabaseGenerator) buildExtensions() map[string]client.Object {
	extensions := make(map[string]client.Object)
	dbName := g.dbDisplayName
	for i, extensionName := range g.pgDatabase.Spec.Extensions {
		convertedName := strings.ReplaceAll(extensionName, "_", "-")
		resourceName := fmt.Sprintf("extension-%s-%d", convertedName, i)

		extension := &postgresv1alpha1.Extension{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Extension",
				APIVersion: pgSqlApiVersion,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      g.pgDatabase.Name + "-" + convertedName,
				Namespace: g.pgDatabase.Namespace,
			},
			Spec: postgresv1alpha1.ExtensionSpec{
				ManagedResourceSpec: xpv2.ManagedResourceSpec{
					ProviderConfigReference: new(g.parent.providerConfig),
				},
				ForProvider: postgresv1alpha1.ExtensionParameters{
					Extension: extensionName,
					Database:  &dbName,
				},
			},
		}

		if g.pgDatabase.Spec.ExtensionConfig != nil {
			if cfg, ok := g.pgDatabase.Spec.ExtensionConfig[extensionName]; ok && cfg.Schema != "" {
				schema := cfg.Schema
				extension.Spec.ForProvider.Schema = &schema
			}
		}

		extensions[resourceName] = extension
	}
	return extensions
}

func (g *pgDatabaseGenerator) buildGrantUsage() map[string]client.Object {
	replayDeletion := true
	grantName := g.pgDatabase.Name + "-grant-owner-to-dbadmin"
	usage := &protectionv1beta1.Usage{
		TypeMeta: metav1.TypeMeta{Kind: "Usage", APIVersion: crossplaneProtectionApiVersion},
		ObjectMeta: metav1.ObjectMeta{
			Name:      g.pgDatabase.Name + "-grant-usage",
			Namespace: g.pgDatabase.Namespace,
		},
		Spec: protectionv1beta1.UsageSpec{
			ReplayDeletion: &replayDeletion,
			Of: protectionv1beta1.NamespacedResource{
				Kind:        "Grant",
				APIVersion:  pgSqlApiVersion,
				ResourceRef: &protectionv1beta1.NamespacedResourceRef{Name: grantName},
			},
			By: &protectionv1beta1.Resource{
				Kind:        "Database",
				APIVersion:  pgSqlApiVersion,
				ResourceRef: &protectionv1beta1.ResourceRef{Name: g.pgDatabase.Name},
			},
		},
	}
	return map[string]client.Object{"grant-usage": usage}
}

func (g *pgDatabaseGenerator) buildOwnerProtection() map[string]client.Object {
	replayDeletion := true
	usage := &protectionv1beta1.Usage{
		TypeMeta: metav1.TypeMeta{Kind: "Usage", APIVersion: crossplaneProtectionApiVersion},
		ObjectMeta: metav1.ObjectMeta{
			Name:      g.pgDatabase.Name + "-owner-protection",
			Namespace: g.pgDatabase.Namespace,
		},
		Spec: protectionv1beta1.UsageSpec{
			ReplayDeletion: &replayDeletion,
			Of: protectionv1beta1.NamespacedResource{
				Kind:        "PostgreSQLUser",
				APIVersion:  g.ownerAPIVersion(),
				ResourceRef: &protectionv1beta1.NamespacedResourceRef{Name: g.ownerRole.Name},
			},
			By: &protectionv1beta1.Resource{
				Kind:        "Database",
				APIVersion:  pgSqlApiVersion,
				ResourceRef: &protectionv1beta1.ResourceRef{Name: g.pgDatabase.Name},
			},
		},
	}
	return map[string]client.Object{"owner-protection": usage}
}

// ownerAPIVersion names the owner's PostgreSQLUser in v1alpha2 on a cluster. Crossplane writes its
// in-use label through the version a Usage names, and a database on today's instance keeps today's
// Usage.
func (g *pgDatabaseGenerator) ownerAPIVersion() string {
	if g.parent.labels[ClusterLabel] != "" {
		return clusterAPIVersion
	}
	return "database.entigo.com/v1alpha1"
}
