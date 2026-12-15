package proxycredentials

import (
	"context"
	"fmt"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configinformers "github.com/openshift/client-go/config/informers/externalversions"
	configlistersv1 "github.com/openshift/client-go/config/listers/config/v1"

	"k8s.io/client-go/kubernetes"
	corelisterv1 "k8s.io/client-go/listers/core/v1"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/operatorclient"
)

// SyncController maintains the always-present, fixed-name "proxy-credentials"
// Secret in the target namespace.
//
// Static pods cannot reference Secret keys, so the Secret is registered as a
// (required) revision resource: the revision controller snapshots it into
// "proxy-credentials-<rev>" and the installer copies it onto each node for the
// entrypoint to read. For that to be a required resource, the Secret must
// exist at all times:
//
//   - Secret-backed mode (Proxy.status.credentialsSecret set): a copy of the
//     managed snapshot published by the cluster-network-operator. All three
//     keys must be present, possibly with empty values. If the source is
//     unavailable or malformed, the last synced copy is retained and an
//     error is returned; an empty replacement is never published.
//   - Legacy mode (reference unset): an empty Secret. The entrypoint
//     selected by the pod manifest ignores the snapshot in this mode.
//
// Because the fixed-name Secret is always present, no cleanup of the local
// copy is performed when switching back to legacy mode; it is simply emptied.
type SyncController struct {
	name string

	proxyLister        configlistersv1.ProxyLister
	sourceSecretLister corelisterv1.SecretLister
	targetSecretLister corelisterv1.SecretLister

	kubeClient kubernetes.Interface

	syncContext factory.SyncContext
	runFn       func(ctx context.Context, workers int)
}

// NewSyncController creates a new SyncController. kubeInformersForNamespaces
// must cover openshift-config-managed and the target namespace.
func NewSyncController(
	configInformers configinformers.SharedInformerFactory,
	kubeInformersForNamespaces v1helpers.KubeInformersForNamespaces,
	kubeClient kubernetes.Interface,
	eventRecorder events.Recorder,
) *SyncController {
	for _, namespace := range []string{operatorclient.GlobalMachineSpecifiedConfigNamespace, operatorclient.TargetNamespace} {
		if !kubeInformersForNamespaces.Namespaces().Has(namespace) {
			// NewKubeInformersForNamespaces is variadic over namespaces, so
			// this indicates a programming error, not a runtime condition.
			panic(fmt.Sprintf("kube informers do not cover namespace %q", namespace))
		}
	}

	c := &SyncController{
		name:               "kube-apiserver-proxy-credentials-sync",
		proxyLister:        configInformers.Config().V1().Proxies().Lister(),
		sourceSecretLister: kubeInformersForNamespaces.InformersFor(operatorclient.GlobalMachineSpecifiedConfigNamespace).Core().V1().Secrets().Lister(),
		targetSecretLister: kubeInformersForNamespaces.InformersFor(operatorclient.TargetNamespace).Core().V1().Secrets().Lister(),
		kubeClient:         kubeClient,
	}
	c.syncContext = factory.NewSyncContext(c.name, eventRecorder.WithComponentSuffix("proxy-credentials-sync-controller"))

	sourceInformer := kubeInformersForNamespaces.InformersFor(operatorclient.GlobalMachineSpecifiedConfigNamespace).Core().V1().Secrets().Informer()
	targetInformer := kubeInformersForNamespaces.InformersFor(operatorclient.TargetNamespace).Core().V1().Secrets().Informer()
	proxyInformer := configInformers.Config().V1().Proxies().Informer()

	f := factory.New().
		WithSync(c.Sync).
		WithSyncContext(c.syncContext).
		WithInformers(proxyInformer, sourceInformer, targetInformer).
		ResyncEvery(time.Minute).
		ToController(
			c.name,
			eventRecorder.WithComponentSuffix("proxy-credentials-sync-controller"),
		)
	c.runFn = f.Run

	return c
}

// Name returns the controller name.
func (c *SyncController) Name() string { return c.name }

// Run starts the controller.
func (c *SyncController) Run(ctx context.Context, workers int) { c.runFn(ctx, workers) }

// Sync synchronizes the local proxy-credentials Secret with the configuration
// selected by Proxy.status.
func (c *SyncController) Sync(ctx context.Context, syncCtx factory.SyncContext) error {
	proxyObj, err := c.proxyLister.Get("cluster")
	if err != nil {
		return err
	}

	_, sourceName, ok := SourceSecretLocation(proxyObj)
	if !ok {
		return c.syncLegacy(ctx, syncCtx)
	}
	return c.syncSecretBacked(ctx, syncCtx, sourceName)
}

func (c *SyncController) targetSecret() (*corev1.Secret, error) {
	existing, err := c.targetSecretLister.Secrets(operatorclient.TargetNamespace).Get(TargetSecretName)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return existing, err
}

func (c *SyncController) syncSecretBacked(ctx context.Context, syncCtx factory.SyncContext, sourceName string) error {
	source, err := c.sourceSecretLister.Secrets(operatorclient.GlobalMachineSpecifiedConfigNamespace).Get(sourceName)
	if apierrors.IsNotFound(err) {
		// Retain the last synced copy; static pods that selected Secret-backed
		// mode keep working until a replacement can be synced. Never publish
		// an empty (legacy-looking) replacement in Secret-backed mode.
		return fmt.Errorf("managed proxy credentials Secret %q in namespace %q not found; keeping last synced copy", sourceName, operatorclient.GlobalMachineSpecifiedConfigNamespace)
	}
	if err != nil {
		return err
	}

	data := map[string][]byte{}
	for _, key := range []string{ManagedHTTPProxyKey, ManagedHTTPSProxyKey, ManagedNoProxyKey} {
		value, ok := source.Data[key]
		if !ok {
			return fmt.Errorf("managed proxy credentials Secret %q in namespace %q is missing required key %q; keeping last synced copy", sourceName, operatorclient.GlobalMachineSpecifiedConfigNamespace, key)
		}
		data[key] = value
	}

	existing, err := c.targetSecret()
	if err != nil {
		return err
	}
	return c.applyTarget(ctx, syncCtx, existing, data, "ProxyCredentialsSynced", fmt.Sprintf("Synced managed proxy credentials Secret %q/%s to %q/%s", operatorclient.GlobalMachineSpecifiedConfigNamespace, sourceName, operatorclient.TargetNamespace, TargetSecretName))
}

func (c *SyncController) syncLegacy(ctx context.Context, syncCtx factory.SyncContext) error {
	data := map[string][]byte{}

	existing, err := c.targetSecret()
	if err != nil {
		return err
	}
	if existing == nil {
		return c.applyTarget(ctx, syncCtx, nil, data, "ProxyCredentialsInitialized", fmt.Sprintf("Created empty local proxy credentials Secret %q/%s (legacy proxy mode)", operatorclient.TargetNamespace, TargetSecretName))
	}

	return c.applyTarget(ctx, syncCtx, existing, data, "ProxyCredentialsCleared", fmt.Sprintf("Proxy.status no longer selects a managed proxy credentials Secret; emptied local Secret %q/%s (legacy proxy mode)", operatorclient.TargetNamespace, TargetSecretName))
}

func (c *SyncController) applyTarget(ctx context.Context, syncCtx factory.SyncContext, existing *corev1.Secret, data map[string][]byte, event, message string) error {
	if equalSecretData(existing, data) {
		return nil
	}

	if existing == nil {
		secret := emptyTargetSecret()
		secret.Data = data
		if _, err := c.kubeClient.CoreV1().Secrets(operatorclient.TargetNamespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			return err
		}
		syncCtx.Recorder().Eventf(event, "%s", message)
		return nil
	}

	updated := existing.DeepCopy()
	updated.Type = corev1.SecretTypeOpaque
	updated.Data = data
	updated.StringData = nil
	if _, err := c.kubeClient.CoreV1().Secrets(operatorclient.TargetNamespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return err
	}
	syncCtx.Recorder().Eventf(event, "%s", message)
	return nil
}

func emptyTargetSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      TargetSecretName,
			Namespace: operatorclient.TargetNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "openshift-kube-apiserver",
				"openshift.io/component":    "proxy-credentials",
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{},
	}
}

func equalSecretData(secret *corev1.Secret, data map[string][]byte) bool {
	if secret == nil {
		return false
	}
	if secret.Type != corev1.SecretTypeOpaque {
		return false
	}
	// Both sides are either exactly the three managed keys (Secret-backed
	// mode) or empty (legacy mode); stray keys must trigger a rewrite.
	return reflect.DeepEqual(secret.Data, data)
}
