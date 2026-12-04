package v1alpha2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PostgreSQLDatabase is one database on a PostgreSQL cluster. Its schema is the composite
// resource definition in compositions/postgresql; these types mirror it for the function.
// +kubebuilder:object:root=true
type PostgreSQLDatabase struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PostgreSQLDatabaseSpec   `json:"spec"`
	Status            PostgreSQLDatabaseStatus `json:"status,omitempty"`
}

// PostgreSQLDatabaseSpec is the database and the extensions created in it.
type PostgreSQLDatabaseSpec struct {
	Name               string                               `json:"name,omitempty"`
	ClusterRef         ClusterRef                           `json:"clusterRef"`
	Owner              string                               `json:"owner"`
	Encoding           string                               `json:"encoding,omitempty"`
	LCCType            string                               `json:"lcCType,omitempty"`
	LCCollate          string                               `json:"lcCollate,omitempty"`
	DBTemplate         string                               `json:"dbTemplate,omitempty"`
	Extensions         []string                             `json:"extensions,omitempty"`
	ExtensionConfig    map[string]PostgreSQLExtensionConfig `json:"extensionConfig,omitempty"`
	DeletionProtection *bool                                `json:"deletionProtection,omitempty"`
}

// PostgreSQLExtensionConfig is where an extension's objects are created.
type PostgreSQLExtensionConfig struct {
	Schema string `json:"schema,omitempty"`
}

// PostgreSQLDatabaseStatus reports the database's conditions.
type PostgreSQLDatabaseStatus struct {
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
