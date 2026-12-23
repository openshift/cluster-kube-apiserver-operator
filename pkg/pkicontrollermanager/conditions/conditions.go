package conditions

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	applymetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
)

const (
	// SecretValid reports whether the backing Secret referenced by a
	// SigningCertificateDefinition or LeafCertificateDefinition exists and
	// contains structurally valid certificate data in tls.crt.
	SecretValid = "SecretValid"

	// ConfigMapValid reports whether the backing ConfigMap referenced by a
	// CABundleDefinition exists and contains structurally valid, API-representable
	// certificate data in ca-bundle.crt.
	ConfigMapValid = "ConfigMapValid"

	// IssuerVerified reports whether a SigningCertificate or LeafCertificate's
	// cryptographic issuer has been verified. Once True, it is preserved across
	// subsequent backing Secret rotations.
	IssuerVerified = "IssuerVerified"

	// IssuerResolved reports whether a SigningCertificate or LeafCertificate's
	// verified issuer conforms to the issuer declared on its definition.
	IssuerResolved = "IssuerResolved"

	// CertificatesResolved reports whether complete source attribution succeeded
	// for all certificates in a CABundle.
	CertificatesResolved = "CertificatesResolved"
)

const (
	ReasonValid                              = "Valid"
	ReasonEmpty                              = "Empty"
	ReasonResolved                           = "Resolved"
	ReasonVerified                           = "Verified"
	ReasonSelfSigned                         = "SelfSigned"
	ReasonSigningCertificateFound            = "SigningCertificateFound"
	ReasonSigningCertificateNotFound         = "SigningCertificateNotFound"
	ReasonDefinitionNotFound                 = "DefinitionNotFound"
	ReasonSecretNotFound                     = "SecretNotFound"
	ReasonConfigMapNotFound                  = "ConfigMapNotFound"
	ReasonMissingCertificateData             = "MissingCertificateData"
	ReasonInvalidCertificateData             = "InvalidCertificateData"
	ReasonTooManyCertificates                = "TooManyCertificates"
	ReasonCertificateRotated                 = "CertificateRotated"
	ReasonIssuerUnspecified                  = "IssuerUnspecified"
	ReasonIssuerDefinitionNotFound           = "IssuerDefinitionNotFound"
	ReasonIssuerSecretNotFound               = "IssuerSecretNotFound"
	ReasonIssuerSecretMissingCertificateData = "IssuerSecretMissingCertificateData"
	ReasonIssuerSecretInvalidCertificateData = "IssuerSecretInvalidCertificateData"
	ReasonSignerDefinitionNotFound           = "SignerDefinitionNotFound"
	ReasonSignerSecretNotFound               = "SignerSecretNotFound"
	ReasonSignerSecretMissingCertificateData = "SignerSecretMissingCertificateData"
	ReasonSignerSecretInvalidCertificateData = "SignerSecretInvalidCertificateData"
	ReasonSignatureVerificationFailed        = "SignatureVerificationFailed"
	ReasonIssuerNotVerified                  = "IssuerNotVerified"
	ReasonIssuerMismatch                     = "IssuerMismatch"
	ReasonInvalidSourceConfigMap             = "InvalidSourceConfigMap"
	ReasonTooManySourceReferences            = "TooManySourceReferences"
	ReasonUnresolvedCertificates             = "UnresolvedCertificates"
)

// Find returns a pointer to the condition with the given type, or nil if absent.
func Find(existing []metav1.Condition, condType string) *metav1.Condition {
	for i := range existing {
		if existing[i].Type == condType {
			return &existing[i]
		}
	}
	return nil
}

// HasWithReason reports whether existing contains a condition matching condType,
// status, and reason.
func HasWithReason(existing []metav1.Condition, condType string, status metav1.ConditionStatus, reason string) bool {
	c := Find(existing, condType)
	return c != nil && c.Status == status && c.Reason == reason
}

// ApplyConfiguration builds a ConditionApplyConfiguration for desired,
// preserving LastTransitionTime when an existing condition of the same type
// already has the same Status and a non-zero LastTransitionTime.
func ApplyConfiguration(
	existing []metav1.Condition,
	desired metav1.Condition,
	now time.Time,
) *applymetav1.ConditionApplyConfiguration {
	transitionTime := metav1.NewTime(now.UTC().Truncate(time.Second))
	if prev := Find(existing, desired.Type); prev != nil && prev.Status == desired.Status && !prev.LastTransitionTime.IsZero() {
		transitionTime = metav1.NewTime(prev.LastTransitionTime.Time.UTC().Truncate(time.Second))
	}

	return applymetav1.Condition().
		WithType(desired.Type).
		WithStatus(desired.Status).
		WithLastTransitionTime(transitionTime).
		WithReason(desired.Reason).
		WithMessage(desired.Message)
}
