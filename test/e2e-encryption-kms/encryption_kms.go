package e2e_encryption_kms

import (
	"context"
	"testing"
	"time"

	g "github.com/onsi/ginkgo/v2"

	operatorencryption "github.com/openshift/cluster-kube-apiserver-operator/test/library/encryption"
	library "github.com/openshift/library-go/test/library/encryption"
	librarykms "github.com/openshift/library-go/test/library/encryption/kms"
)

var _ = g.Describe("[sig-api-machinery] kube-apiserver operator", func() {
	g.It("TestKMSEncryptionOnOff [OCPFeatureGate:KMSEncryption][Serial][Timeout:150m]", func(ctx context.Context) {
		deferKMSOperatorStabilityCheck()
		testKMSEncryptionOnOff(ctx, g.GinkgoTB())
	})

	g.It("TestKMSEncryptionProvidersMigration [OCPFeatureGate:KMSEncryption][Serial][Timeout:150m]", func(ctx context.Context) {
		deferKMSOperatorStabilityCheck()
		testKMSEncryptionProvidersMigration(ctx, g.GinkgoTB())
	})

})

// kmsOperatorStabilityTimeout covers a deferred kube-apiserver NodeInstaller
// roll (~10m on 3 masters) plus helper grace/stability (OCPBUGS-139148).
const kmsOperatorStabilityTimeout = 15 * time.Minute

// kmsDependentStabilityTimeout only confirms authentication and
// openshift-apiserver are settled after kube-apiserver finishes. By then they
// have usually already completed during the KAS wait; this is grace+stability
// only, not another full rollout budget.
const kmsDependentStabilityTimeout = 5 * time.Minute

// deferKMSOperatorStabilityCheck waits for kube-apiserver NodeInstaller to
// finish first, then briefly confirms authentication and openshift-apiserver.
func deferKMSOperatorStabilityCheck() {
	g.DeferCleanup(func(ctx context.Context) {
		t := g.GinkgoTB()
		operatorencryption.WaitForDependentEncryptionOperatorsStable(ctx, t, kmsOperatorStabilityTimeout, "kube-apiserver")
		operatorencryption.WaitForDependentEncryptionOperatorsStable(ctx, t, kmsDependentStabilityTimeout, "authentication", "openshift-apiserver")
	}, g.NodeTimeout(kmsOperatorStabilityTimeout+kmsDependentStabilityTimeout))
}

// testKMSEncryptionOnOff tests KMS encryption on/off cycle across kube-apiserver,
// oauth-apiserver, and openshift-apiserver operators.
// This test:
// 1. Creates SecretOfLife, TokenOfLife, and RouteOfLife test resources
// 2. Enables KMS encryption and verifies all resources are encrypted
// 3. Disables encryption (Identity) and verifies all resources are NOT encrypted
// 4. Re-enables KMS encryption and verifies all resources are encrypted again
// 5. Disables encryption (Identity) again and verifies all resources are NOT encrypted again
func testKMSEncryptionOnOff(ctx context.Context, t testing.TB) {
	library.TestEncryptionTurnOnAndOff(ctx, t, librarykms.EncryptionTurnOnAndOffScenarios(ctx, t)...)
}

// testKMSEncryptionProvidersMigration tests migration between KMS and AES encryption providers
// across kube-apiserver, oauth-apiserver, and openshift-apiserver operators.
// This test:
// 1. Creates SecretOfLife, TokenOfLife, and RouteOfLife test resources
// 2. Randomly picks one AES encryption provider (AESGCM or AESCBC)
// 3. Shuffles the selected AES provider with KMS to create a randomized migration order
// 4. Applies one cluster-wide APIServer config update per step and waits per operator in parallel
// 5. Verifies each resource is correctly encrypted after each migration
func testKMSEncryptionProvidersMigration(ctx context.Context, t testing.TB) {
	library.TestEncryptionProvidersMigration(ctx, t, librarykms.EncryptionProvidersMigrationScenarios(ctx, t)...)
}
