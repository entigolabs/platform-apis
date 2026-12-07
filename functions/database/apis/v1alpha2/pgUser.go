package v1alpha2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ParentKindPostgreSQLInstance is the clusterRef kind of an object whose parent is still today's
// PostgreSQLInstance; such an object keeps today's behaviour.
const ParentKindPostgreSQLInstance = "PostgreSQLInstance"

// PostgreSQLUser is one application's login on a PostgreSQL cluster. Its schema is the composite
// resource definition in compositions/postgresql; these types mirror it for the function.
// +kubebuilder:object:root=true
type PostgreSQLUser struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PostgreSQLUserSpec   `json:"spec"`
	Status            PostgreSQLUserStatus `json:"status,omitempty"`
}

// PostgreSQLUserSpec is the role and its permissions.
type PostgreSQLUserSpec struct {
	Name       string               `json:"name,omitempty"`
	ClusterRef ClusterRef           `json:"clusterRef"`
	SecretName string               `json:"secretName,omitempty"`
	Login      *bool                `json:"login,omitempty"`
	CreateDb   *bool                `json:"createDb,omitempty"`
	CreateRole *bool                `json:"createRole,omitempty"`
	Inherit    *bool                `json:"inherit,omitempty"`
	Grant      *PostgreSQLUserGrant `json:"grant,omitempty"`
}

// PostgreSQLUserGrant lists the roles granted to the role.
type PostgreSQLUserGrant struct {
	Roles []string `json:"roles,omitempty"`
}

// PostgreSQLUserStatus reports the user's connection Secret.
type PostgreSQLUserStatus struct {
	Conditions       []metav1.Condition `json:"conditions,omitempty"`
	ConnectionSecret string             `json:"connectionSecret,omitempty"`
}

// ClusterRef names the parent of an object that lives inside a PostgreSQL cluster.
type ClusterRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	Kind      string `json:"kind,omitempty"`
}

// IsInstance reports whether the parent is still today's PostgreSQLInstance.
func (r ClusterRef) IsInstance() bool {
	return r.Kind == ParentKindPostgreSQLInstance
}

// NamespaceOr returns the parent's namespace, which defaults to the object's own.
func (r ClusterRef) NamespaceOr(own string) string {
	if r.Namespace != "" {
		return r.Namespace
	}
	return own
}
