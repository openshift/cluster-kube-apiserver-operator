package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=leafcertificatedefinitions,scope=Cluster
// +kubebuilder:subresource:status
// +openshift:api-approved.openshift.io=https://github.com/openshift/api/pull/3233
// +openshift:file-pattern=cvoRunLevel=0000_10,operatorName=pki-operator,operatorOrdering=01
// +openshift:enable:FeatureGate=ClusterWideCertRotation
// +openshift:compatibility-gen:level=1

// LeafCertificateDefinition defines a leaf certificate, the secret for it to be written to,
// and the SigningCertificateDefinition that is expected to issue (sign) it.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
type LeafCertificateDefinition struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object's metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the required desired configuration of the certificate authority bundle definition.
	// +required
	Spec LeafCertificateDefinitionSpec `json:"spec,omitzero"`

	// status is the observed state of the certificate authority bundle definition.
	// It is optional and, when omitted, no state has been observed yet.
	// +optional
	Status LeafCertificateDefinitionStatus `json:"status,omitzero"`
}

// LeafCertificateDefinitionSpec defines the desired state of a certificate authority bundle definition.
type LeafCertificateDefinitionSpec struct {
	// signingCertificateDefinition references the canonical SigningCertificateDefinition that
	// issues the desired leaf certificate.
	// This field is required.
	// +required
	SigningCertificateDefinition SigningCertificateDefinitionReference `json:"signingCertificateDefinition,omitzero"`

	// secret identifies the canonical backing Secret holding this leaf
	// certificate in the same namespace.
	// This field is required.
	// +required
	Secret SecretReference `json:"secret,omitzero"`
}

// LeafCertificateDefinitionStatus defines the observed state of a certificate authority bundle definition.
type LeafCertificateDefinitionStatus struct {
	// nextLeafCertificateOrdinal is the ordinal to use for the next certificate authority bundle.
	// It is optional and defaults to zero when omitted.
	// +optional
	NextLeafCertificateOrdinal int64 `json:"nextLeafCertificateOrdinal,omitempty"`

	// conditions describe the current state of the certificate authority bundle definition.
	// It is optional and, when omitted, no conditions have been reported.
	// Each condition type may appear at most once.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// LeafCertificateDefinitionList is a collection of certificate authority bundle definitions.
//
// Compatibility level 1: Stable within a major release for a minimum of 12 months or 3 minor releases (whichever is longer).
// +openshift:compatibility-gen:level=1
type LeafCertificateDefinitionList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard list's metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// items contains the certificate authority bundle definitions in the list.
	// +required
	Items []LeafCertificateDefinition `json:"items"`
}
