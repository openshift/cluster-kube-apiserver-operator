package informers

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestSingleObjectKubeInformersCoalescesAndScopesByFieldSelector(t *testing.T) {
	kubeClient := fake.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "signer"},
			Data:       map[string][]byte{"tls.crt": []byte("cert-a")},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "unrelated"},
			Data:       map[string][]byte{"tls.crt": []byte("cert-unrelated")},
		},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "signer"},
			Data:       map[string]string{"ca-bundle.crt": "bundle-a"},
		},
	)

	var (
		mu                  sync.Mutex
		secretListSelectors []string
		addedSecrets        []string
		addedConfigMaps     []string
	)
	kubeClient.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		listAction := action.(k8stesting.ListAction)
		mu.Lock()
		secretListSelectors = append(secretListSelectors, listAction.GetListRestrictions().Fields.String())
		mu.Unlock()
		// Filter manually since client-go fake clientset does not evaluate field selectors.
		if listAction.GetListRestrictions().Fields.String() == "metadata.name=signer" {
			return true, &corev1.SecretList{
				ListMeta: metav1.ListMeta{ResourceVersion: "100"},
				Items: []corev1.Secret{
					{
						ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "signer"},
						Data:       map[string][]byte{"tls.crt": []byte("cert-a")},
					},
				},
			}, nil
		}
		return false, nil, nil
	})

	informers := NewSingleObjectKubeInformers(kubeClient, 0)

	// Attach event handlers via composite SecretsInformer/ConfigMapsInformer
	// before and after single-object informers are requested to verify
	// order-independent handler forwarding.
	secretReg, err := informers.SecretsInformer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if s, ok := obj.(*corev1.Secret); ok {
				mu.Lock()
				addedSecrets = append(addedSecrets, s.Namespace+"/"+s.Name)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("SecretsInformer().AddEventHandler failed: %v", err)
	}

	// Requesting the same Secret twice must coalesce to the same underlying informer and cache.
	s1 := informers.SecretInformer("ns-a", "signer")
	s2 := informers.SecretInformer("ns-a", "signer")
	if s1.Informer().GetIndexer() != s2.Informer().GetIndexer() {
		t.Fatalf("expected SecretInformer to coalesce duplicate requests for ns-a/signer")
	}

	// Requesting a ConfigMap with the same (namespace, name) shares the underlying factory.
	f1 := informers.InformersFor("ns-a", "signer")
	cm := informers.ConfigMapInformer("ns-a", "signer")
	if f1.Core().V1().ConfigMaps().Informer().GetIndexer() != cm.Informer().GetIndexer() {
		t.Fatalf("expected ConfigMapInformer to share factory for ns-a/signer")
	}

	cmReg, err := informers.ConfigMapsInformer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if c, ok := obj.(*corev1.ConfigMap); ok {
				mu.Lock()
				addedConfigMaps = append(addedConfigMaps, c.Namespace+"/"+c.Name)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("ConfigMapsInformer().AddEventHandler failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	informers.Start(ctx)
	informers.WaitForCacheSync(ctx)

	if !informers.HasSynced() || !informers.SecretsInformer().HasSynced() || !informers.ConfigMapsInformer().HasSynced() {
		t.Fatalf("expected HasSynced to be true after WaitForCacheSync")
	}

	if !cache.WaitForCacheSync(ctx.Done(), secretReg.HasSynced, cmReg.HasSynced) {
		t.Fatalf("expected composite event handler registrations to sync")
	}
	mu.Lock()
	gotSecrets := append([]string(nil), addedSecrets...)
	gotCMs := append([]string(nil), addedConfigMaps...)
	gotSelectors := append([]string(nil), secretListSelectors...)
	mu.Unlock()
	if len(gotSecrets) != 1 || gotSecrets[0] != "ns-a/signer" {
		t.Fatalf("expected Secret handler to observe [ns-a/signer], got %v", gotSecrets)
	}
	if len(gotCMs) != 1 || gotCMs[0] != "ns-a/signer" {
		t.Fatalf("expected ConfigMap handler to observe [ns-a/signer], got %v", gotCMs)
	}

	if len(gotSelectors) != 1 || gotSelectors[0] != "metadata.name=signer" {
		t.Fatalf("expected a single field-selected secret list [metadata.name=signer], got %v", gotSelectors)
	}

	// Combined SecretLister reads the coalesced cache.
	gotSecret, err := informers.SecretLister().Secrets("ns-a").Get("signer")
	if err != nil {
		t.Fatalf("SecretLister().Get(signer) failed: %v", err)
	}
	if string(gotSecret.Data["tls.crt"]) != "cert-a" {
		t.Fatalf("got tls.crt=%q, want cert-a", string(gotSecret.Data["tls.crt"]))
	}

	// Unwatched Secret must return NotFound from cache without issuing a live GET.
	if _, err := informers.SecretLister().Secrets("ns-a").Get("unrelated"); !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound for unwatched secret, got: %v", err)
	}
	for _, action := range kubeClient.Actions() {
		if action.GetVerb() == "get" {
			t.Fatalf("unexpected live GET action: %#v", action)
		}
	}

	// Combined ConfigMapLister reads the coalesced cache and returns NotFound for unwatched objects.
	gotCM, err := informers.ConfigMapLister().ConfigMaps("ns-a").Get("signer")
	if err != nil {
		t.Fatalf("ConfigMapLister().Get(signer) failed: %v", err)
	}
	if gotCM.Data["ca-bundle.crt"] != "bundle-a" {
		t.Fatalf("got ca-bundle.crt=%q, want bundle-a", gotCM.Data["ca-bundle.crt"])
	}
	if _, err := informers.ConfigMapLister().ConfigMaps("ns-a").Get("missing"); !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound for unwatched configmap, got: %v", err)
	}
}
