package proxycredentials

import (
	"context"
	"maps"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/operatorclient"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	corelisterv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	clocktesting "k8s.io/utils/clock/testing"
)

func secretListerFrom(secrets ...*corev1.Secret) corelisterv1.SecretLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, secret := range secrets {
		_ = indexer.Add(secret)
	}
	return corelisterv1.NewSecretLister(indexer)
}

func testSyncContext() factory.SyncContext {
	return factory.NewSyncContext("test", events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now())))
}

const (
	managedNamespace = operatorclient.GlobalMachineSpecifiedConfigNamespace
	targetNamespace  = operatorclient.TargetNamespace
)

func managedSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy-credentials", Namespace: managedNamespace, ResourceVersion: "10"},
		Type:       corev1.SecretTypeOpaque,
		Data:       data,
	}
}

func fullManagedData() map[string][]byte {
	return map[string][]byte{
		ManagedHTTPProxyKey:  []byte("http://user:pass@proxy.example.com:3128"),
		ManagedHTTPSProxyKey: []byte("https://user:pass@proxy.example.com:3128"),
		ManagedNoProxyKey:    []byte(".cluster.local"),
	}
}

func TestSyncSecretBackedCreatesLocalCopy(t *testing.T) {
	proxyObj := &configv1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.ProxyStatus{CredentialsSecret: configv1.SecretNameReference{Name: "proxy-credentials"}},
	}
	source := managedSecret(fullManagedData())
	fakeKubeClient := fake.NewSimpleClientset()

	controller := &SyncController{
		name:               "test",
		proxyLister:        proxyListerFrom(proxyObj),
		sourceSecretLister: secretListerFrom(source),
		targetSecretLister: secretListerFrom(),
		kubeClient:         fakeKubeClient,
	}
	if err := controller.Sync(context.Background(), testSyncContext()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	created, err := fakeKubeClient.CoreV1().Secrets(targetNamespace).Get(context.Background(), TargetSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected local copy to be created: %v", err)
	}
	if string(created.Data[ManagedHTTPProxyKey]) != string(fullManagedData()[ManagedHTTPProxyKey]) {
		t.Fatalf("unexpected httpProxy value copied")
	}
	if string(created.Data[ManagedNoProxyKey]) != string(fullManagedData()[ManagedNoProxyKey]) {
		t.Fatalf("unexpected noProxy value copied")
	}
}

func TestSyncSecretBackedUpdatesStaleLocalCopy(t *testing.T) {
	proxyObj := &configv1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.ProxyStatus{CredentialsSecret: configv1.SecretNameReference{Name: "proxy-credentials"}},
	}
	source := managedSecret(fullManagedData())
	stale := managedSecret(map[string][]byte{
		ManagedHTTPProxyKey:  []byte("http://old:old@old.example.com:3128"),
		ManagedHTTPSProxyKey: []byte("https://old:old@old.example.com:3128"),
		ManagedNoProxyKey:    []byte(""),
	})
	stale.Namespace = targetNamespace
	fakeKubeClient := fake.NewSimpleClientset(stale)

	controller := &SyncController{
		name:               "test",
		proxyLister:        proxyListerFrom(proxyObj),
		sourceSecretLister: secretListerFrom(source),
		targetSecretLister: secretListerFrom(stale),
		kubeClient:         fakeKubeClient,
	}
	if err := controller.Sync(context.Background(), testSyncContext()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	updated, err := fakeKubeClient.CoreV1().Secrets(targetNamespace).Get(context.Background(), TargetSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected local copy: %v", err)
	}
	if string(updated.Data[ManagedHTTPProxyKey]) != string(fullManagedData()[ManagedHTTPProxyKey]) {
		t.Fatalf("expected local copy to be refreshed to the managed value")
	}
}

func TestSyncSecretBackedMissingSourceRetainsLastCopy(t *testing.T) {
	proxyObj := &configv1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.ProxyStatus{CredentialsSecret: configv1.SecretNameReference{Name: "proxy-credentials"}},
	}
	localCopy := managedSecret(fullManagedData())
	localCopy.Namespace = targetNamespace
	fakeKubeClient := fake.NewSimpleClientset(localCopy)

	controller := &SyncController{
		name:               "test",
		proxyLister:        proxyListerFrom(proxyObj),
		sourceSecretLister: secretListerFrom(), // source missing
		targetSecretLister: secretListerFrom(localCopy),
		kubeClient:         fakeKubeClient,
	}
	if err := controller.Sync(context.Background(), testSyncContext()); err == nil {
		t.Fatal("expected an error when the managed Secret is missing")
	}
	if _, err := fakeKubeClient.CoreV1().Secrets(targetNamespace).Get(context.Background(), TargetSecretName, metav1.GetOptions{}); err != nil {
		t.Fatalf("expected local copy to be retained, got: %v", err)
	}
}

func TestSyncSecretBackedMissingKeyRetainsLastCopy(t *testing.T) {
	proxyObj := &configv1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.ProxyStatus{CredentialsSecret: configv1.SecretNameReference{Name: "proxy-credentials"}},
	}
	broken := managedSecret(map[string][]byte{ManagedHTTPProxyKey: []byte("http://proxy.example.com:3128")})
	localCopy := managedSecret(fullManagedData())
	localCopy.Namespace = targetNamespace
	fakeKubeClient := fake.NewSimpleClientset(localCopy)

	controller := &SyncController{
		name:               "test",
		proxyLister:        proxyListerFrom(proxyObj),
		sourceSecretLister: secretListerFrom(broken),
		targetSecretLister: secretListerFrom(localCopy),
		kubeClient:         fakeKubeClient,
	}
	if err := controller.Sync(context.Background(), testSyncContext()); err == nil {
		t.Fatal("expected an error when a required key is missing")
	}
	updated, err := fakeKubeClient.CoreV1().Secrets(targetNamespace).Get(context.Background(), TargetSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected local copy to be retained, got: %v", err)
	}
	if string(updated.Data[ManagedHTTPProxyKey]) != string(fullManagedData()[ManagedHTTPProxyKey]) {
		t.Fatalf("expected local copy to keep its previous contents")
	}
}

func TestSyncLegacyCreatesEmptySecretWhenMissing(t *testing.T) {
	proxyObj := &configv1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.ProxyStatus{},
	}
	fakeKubeClient := fake.NewSimpleClientset()

	controller := &SyncController{
		name:               "test",
		proxyLister:        proxyListerFrom(proxyObj),
		sourceSecretLister: secretListerFrom(),
		targetSecretLister: secretListerFrom(),
		kubeClient:         fakeKubeClient,
	}
	if err := controller.Sync(context.Background(), testSyncContext()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	created, err := fakeKubeClient.CoreV1().Secrets(targetNamespace).Get(context.Background(), TargetSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected an empty local Secret to be created in legacy mode: %v", err)
	}
	if len(created.Data) != 0 {
		t.Fatalf("expected an empty local Secret in legacy mode, got keys %v", maps.Keys(created.Data))
	}
}

func TestSyncLegacyEmptiesLocalCopy(t *testing.T) {
	proxyObj := &configv1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.ProxyStatus{},
	}
	localCopy := managedSecret(fullManagedData())
	localCopy.Namespace = targetNamespace
	fakeKubeClient := fake.NewSimpleClientset(localCopy)

	controller := &SyncController{
		name:               "test",
		proxyLister:        proxyListerFrom(proxyObj),
		sourceSecretLister: secretListerFrom(),
		targetSecretLister: secretListerFrom(localCopy),
		kubeClient:         fakeKubeClient,
	}
	if err := controller.Sync(context.Background(), testSyncContext()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	updated, err := fakeKubeClient.CoreV1().Secrets(targetNamespace).Get(context.Background(), TargetSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected local copy to be emptied, got: %v", err)
	}
	if len(updated.Data) != 0 {
		t.Fatalf("expected local copy to be emptied in legacy mode, got keys %v", maps.Keys(updated.Data))
	}
}

func TestSyncSecretBackedEmptyValuesAreValid(t *testing.T) {
	proxyObj := &configv1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.ProxyStatus{CredentialsSecret: configv1.SecretNameReference{Name: "proxy-credentials"}},
	}
	source := managedSecret(map[string][]byte{
		ManagedHTTPProxyKey:  []byte(""),
		ManagedHTTPSProxyKey: []byte(""),
		ManagedNoProxyKey:    []byte(""),
	})
	fakeKubeClient := fake.NewSimpleClientset()

	controller := &SyncController{
		name:               "test",
		proxyLister:        proxyListerFrom(proxyObj),
		sourceSecretLister: secretListerFrom(source),
		targetSecretLister: secretListerFrom(),
		kubeClient:         fakeKubeClient,
	}
	if err := controller.Sync(context.Background(), testSyncContext()); err != nil {
		t.Fatalf("unexpected error for a fully-empty (but complete) snapshot: %v", err)
	}
	created, err := fakeKubeClient.CoreV1().Secrets(targetNamespace).Get(context.Background(), TargetSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected local copy to be created: %v", err)
	}
	for _, key := range []string{ManagedHTTPProxyKey, ManagedHTTPSProxyKey, ManagedNoProxyKey} {
		if value, ok := created.Data[key]; !ok {
			t.Fatalf("expected key %q to be present with an empty value", key)
		} else if len(value) != 0 {
			t.Fatalf("expected key %q to be empty, got %q", key, value)
		}
	}
}
