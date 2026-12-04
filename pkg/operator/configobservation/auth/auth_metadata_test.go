package auth

import (
	"fmt"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	configlistersv1 "github.com/openshift/client-go/config/listers/config/v1"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/configobservation"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
	"github.com/openshift/library-go/pkg/operator/events"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/diff"
	corelistersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"
)

var (
	unprunedBaseAuthMetadataConfig = map[string]any{
		"apiServerArguments": map[string]any{
			"authentication-token-webhook-config-file": webhookTokenAuthenticatorFile,
			"authentication-token-webhook-version":     webhookTokenAuthenticatorVersion,
		},
		"authConfig": map[string]any{
			"oauthMetadataFile": "/etc/kubernetes/static-pod-resources/configmaps/oauth-metadata/oauthMetadata",
		},
	}

	prunedBaseAuthMetadataConfig = map[string]any{
		"authConfig": map[string]any{
			"oauthMetadataFile": "/etc/kubernetes/static-pod-resources/configmaps/oauth-metadata/oauthMetadata",
		},
	}
)

func TestObserveAuthMetadata(t *testing.T) {
	for _, tt := range []struct {
		name string

		authIndexer cache.Indexer
		cmIndexer   cache.Indexer

		existingConfig     map[string]any
		authConfigMap      *corev1.ConfigMap
		authSpec           *configv1.AuthenticationSpec
		statusMetadataName string
		syncerError        error

		expectedConfig map[string]any
		expectedSynced map[string]string
		expectErrors   bool

		gates featuregates.FeatureGateAccess
	}{
		{
			name:           "auth resource not found",
			authSpec:       nil,
			expectedConfig: map[string]any{},
			expectedSynced: nil,
			expectErrors:   false,
			gates:          featureGatesWithoutWebhook,
		},
		{
			name:           "auth resource lister error",
			authSpec:       nil,
			existingConfig: unprunedBaseAuthMetadataConfig,
			authIndexer:    &everFailingIndexer{},
			expectedConfig: prunedBaseAuthMetadataConfig,
			expectedSynced: nil,
			expectErrors:   true,
			gates:          featureGatesWithoutWebhook,
		},
		{
			name:           "syncer error",
			existingConfig: unprunedBaseAuthMetadataConfig,
			syncerError:    fmt.Errorf("configmap not found"),
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeIntegratedOAuth,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "non-existing-configmap",
			expectedConfig:     prunedBaseAuthMetadataConfig,
			expectedSynced:     nil,
			expectErrors:       true,
			gates:              featureGatesWithoutWebhook,
		},
		{
			name:           "empty auth metadata without existing",
			existingConfig: nil,
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeIntegratedOAuth,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name:           "empty auth metadata with existing",
			existingConfig: unprunedBaseAuthMetadataConfig,
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeIntegratedOAuth,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from spec",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeIntegratedOAuth,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     prunedBaseAuthMetadataConfig,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "configmap/metadata-from-spec.openshift-config",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from spec with auth type empty",
			authSpec: &configv1.AuthenticationSpec{
				Type: "",
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     prunedBaseAuthMetadataConfig,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "configmap/metadata-from-spec.openshift-config",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from spec with auth type None",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeNone,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     prunedBaseAuthMetadataConfig,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "configmap/metadata-from-spec.openshift-config",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "empty auth metadata with auth type None",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeNone,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from spec with auth type OIDC but auth-config missing",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced:     map[string]string{},
			expectErrors:       false,
			gates:              featureGatesWithoutWebhook,
		},
		{
			name: "metadata from spec with auth type OIDC",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			authConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "auth-config",
					Namespace: "openshift-kube-apiserver",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from status",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeIntegratedOAuth,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     prunedBaseAuthMetadataConfig,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "configmap/metadata-from-status.openshift-config-managed",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from status with auth type empty",
			authSpec: &configv1.AuthenticationSpec{
				Type: "",
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     prunedBaseAuthMetadataConfig,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "configmap/metadata-from-status.openshift-config-managed",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from status with auth type None",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeNone,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from status with auth type OIDC but auth-config missing",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced:     map[string]string{},
			expectErrors:       false,
			gates:              featureGatesWithoutWebhook,
		},
		{
			name: "metadata from status with auth type OIDC",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			authConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "auth-config",
					Namespace: "openshift-kube-apiserver",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithoutWebhook,
		},
		{
			name: "metadata from spec with auth type OIDC but auth-config missing and feature gate ExternalOIDCAsWebhook enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithWebhook,
		},
		{
			name: "metadata from status with auth type OIDC but auth-config missing with feature gate ExternalOIDCAsWebhook enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithWebhook,
		},
		{
			name: "metadata from status with auth type OIDC and feature gate ExternalOIDCAsWebhook enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			authConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "auth-config",
					Namespace: "openshift-kube-apiserver",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithWebhook,
		},
		{
			name: "metadata from spec with auth type OIDC and feature gate ExternalOIDCAsWebhook enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			authConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "auth-config",
					Namespace: "openshift-kube-apiserver",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithWebhook,
		},
		{
			name: "metadata from spec with auth type OIDC but auth-config missing and feature gate ExternalOIDCExternalClaimsSourcing enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithExternalClaimsSourcing,
		},
		{
			name: "metadata from status with auth type OIDC but auth-config missing with feature gate ExternalOIDCExternalClaimsSourcing enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithExternalClaimsSourcing,
		},
		{
			name: "metadata from status with auth type OIDC and feature gate ExternalOIDCExternalClaimsSourcing enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			authConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "auth-config",
					Namespace: "openshift-kube-apiserver",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithExternalClaimsSourcing,
		},
		{
			name: "metadata from spec with auth type OIDC and feature gate ExternalOIDCExternalClaimsSourcing enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			authConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "auth-config",
					Namespace: "openshift-kube-apiserver",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithExternalClaimsSourcing,
		},
		{
			name: "metadata from spec with auth type OIDC but auth-config missing and feature gate ExternalOIDCAsWebhook and ExternalOIDCExternalClaimsSourcing enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithWebhookAndExternalClaimsSourcing,
		},
		{
			name: "metadata from status with auth type OIDC but auth-config missing with feature gate ExternalOIDCAsWebhook and ExternalOIDCExternalClaimsSourcing enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithWebhookAndExternalClaimsSourcing,
		},
		{
			name: "metadata from status with auth type OIDC and feature gate ExternalOIDCAsWebhook and ExternalOIDCExternalClaimsSourcing enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "",
				},
			},
			authConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "auth-config",
					Namespace: "openshift-kube-apiserver",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithWebhookAndExternalClaimsSourcing,
		},
		{
			name: "metadata from spec with auth type OIDC and feature gate ExternalOIDCAsWebhook and ExternalOIDCExternalClaimsSourcing enabled",
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
				OAuthMetadata: configv1.ConfigMapNameReference{
					Name: "metadata-from-spec",
				},
			},
			authConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "auth-config",
					Namespace: "openshift-kube-apiserver",
				},
			},
			statusMetadataName: "metadata-from-status",
			expectedConfig:     nil,
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
			expectErrors: false,
			gates:        featureGatesWithWebhookAndExternalClaimsSourcing,
		},
		{
			name:           "claims sourcing alone removes metadata without waiting for auth-config",
			gates:          featureGatesWithExternalClaimsSourcing,
			existingConfig: unprunedBaseAuthMetadataConfig,
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
			},
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
		},
		{
			name:           "both webhook architecture gates remove metadata without waiting for auth-config",
			gates:          featureGatesWithWebhookAndExternalClaimsSourcing,
			existingConfig: unprunedBaseAuthMetadataConfig,
			authSpec: &configv1.AuthenticationSpec{
				Type: configv1.AuthenticationTypeOIDC,
			},
			expectedSynced: map[string]string{
				"configmap/oauth-metadata.openshift-kube-apiserver": "DELETE",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synced := map[string]string{}
			eventRecorder := events.NewInMemoryRecorder("authmetadatatest", clock.RealClock{})

			if tt.authIndexer == nil {
				tt.authIndexer = cache.NewIndexer(func(obj any) (string, error) {
					return "cluster", nil
				}, cache.Indexers{})
			}

			if tt.authSpec != nil {
				tt.authIndexer.Add(&configv1.Authentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: "cluster",
					},
					Spec: *tt.authSpec,
					Status: configv1.AuthenticationStatus{
						IntegratedOAuthMetadata: configv1.ConfigMapNameReference{
							Name: tt.statusMetadataName,
						},
					},
				})
			}

			if tt.cmIndexer == nil {
				tt.cmIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			}

			if tt.authConfigMap != nil {
				tt.cmIndexer.Add(tt.authConfigMap)
			}

			listers := configobservation.Listers{
				AuthConfigLister: configlistersv1.NewAuthenticationLister(tt.authIndexer),
				ConfigmapLister_: corelistersv1.NewConfigMapLister(tt.cmIndexer),
				ResourceSync:     &mockResourceSyncer{t: t, synced: synced, error: tt.syncerError},
			}

			actualConfig, errs := NewObserveAuthMetadata(tt.gates)(listers, eventRecorder, tt.existingConfig)

			if tt.expectErrors != (len(errs) > 0) {
				t.Errorf("expected errors: %v; got %v", tt.expectErrors, errs)
			}

			if !equality.Semantic.DeepEqual(tt.expectedConfig, actualConfig) {
				t.Errorf("unexpected config diff: %s", diff.Diff(tt.expectedConfig, actualConfig))
			}

			if !equality.Semantic.DeepEqual(tt.expectedSynced, synced) {
				t.Errorf("expected resources not synced: %s", diff.Diff(tt.expectedSynced, synced))
			}
		})
	}
}
