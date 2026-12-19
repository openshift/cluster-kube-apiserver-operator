package informers

import (
	"context"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	kubeinformers "k8s.io/client-go/informers"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/openshift/library-go/pkg/controller/factory"
)

// SingleObjectKubeInformers lazily creates and coalesces field-selected
// SharedInformerFactory instances scoped to individual (namespace, name) pairs.
// Controllers that request the same Secret or ConfigMap share a single
// underlying informer, watch, and cache.
type SingleObjectKubeInformers interface {
	Start(ctx context.Context)
	WaitForCacheSync(ctx context.Context)
	HasSynced() bool
	InformersFor(namespace, name string) kubeinformers.SharedInformerFactory
	SecretInformer(namespace, name string) corev1informers.SecretInformer
	ConfigMapInformer(namespace, name string) corev1informers.ConfigMapInformer
	SecretsInformer() factory.Informer
	ConfigMapsInformer() factory.Informer
	SecretLister() corev1listers.SecretLister
	ConfigMapLister() corev1listers.ConfigMapLister
}

type handlerSubscription struct {
	handler cache.ResourceEventHandler
	reg     *compositeRegistration
}

type singleObjectKubeInformers struct {
	client       kubernetes.Interface
	resyncPeriod time.Duration

	mu                 sync.RWMutex
	factories          map[types.NamespacedName]kubeinformers.SharedInformerFactory
	secretInformers    map[types.NamespacedName]corev1informers.SecretInformer
	configMapInformers map[types.NamespacedName]corev1informers.ConfigMapInformer
	secretHandlers     []*handlerSubscription
	configMapHandlers  []*handlerSubscription
}

// NewSingleObjectKubeInformers constructs a coalescing factory for single-object
// field-selected Kubernetes informers.
func NewSingleObjectKubeInformers(client kubernetes.Interface, resyncPeriod time.Duration) SingleObjectKubeInformers {
	return &singleObjectKubeInformers{
		client:             client,
		resyncPeriod:       resyncPeriod,
		factories:          make(map[types.NamespacedName]kubeinformers.SharedInformerFactory),
		secretInformers:    make(map[types.NamespacedName]corev1informers.SecretInformer),
		configMapInformers: make(map[types.NamespacedName]corev1informers.ConfigMapInformer),
	}
}

func (s *singleObjectKubeInformers) InformersFor(namespace, name string) kubeinformers.SharedInformerFactory {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.informersForLocked(key)
}

func (s *singleObjectKubeInformers) informersForLocked(key types.NamespacedName) kubeinformers.SharedInformerFactory {
	if f, ok := s.factories[key]; ok {
		return f
	}
	selector := fields.OneTermEqualSelector("metadata.name", key.Name).String()
	f := kubeinformers.NewSharedInformerFactoryWithOptions(
		s.client,
		s.resyncPeriod,
		kubeinformers.WithNamespace(key.Namespace),
		kubeinformers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.FieldSelector = selector
		}),
	)
	s.factories[key] = f
	return f
}

func (s *singleObjectKubeInformers) SecretInformer(namespace, name string) corev1informers.SecretInformer {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	s.mu.Lock()
	defer s.mu.Unlock()
	if inf, ok := s.secretInformers[key]; ok {
		return inf
	}
	inf := s.informersForLocked(key).Core().V1().Secrets()
	sharedInf := inf.Informer()
	for _, sub := range s.secretHandlers {
		if reg, err := sharedInf.AddEventHandler(sub.handler); err == nil && reg != nil {
			sub.reg.add(reg)
		}
	}
	s.secretInformers[key] = inf
	return inf
}

func (s *singleObjectKubeInformers) ConfigMapInformer(namespace, name string) corev1informers.ConfigMapInformer {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	s.mu.Lock()
	defer s.mu.Unlock()
	if inf, ok := s.configMapInformers[key]; ok {
		return inf
	}
	inf := s.informersForLocked(key).Core().V1().ConfigMaps()
	sharedInf := inf.Informer()
	for _, sub := range s.configMapHandlers {
		if reg, err := sharedInf.AddEventHandler(sub.handler); err == nil && reg != nil {
			sub.reg.add(reg)
		}
	}
	s.configMapInformers[key] = inf
	return inf
}

func (s *singleObjectKubeInformers) SecretsInformer() factory.Informer {
	return compositeSecretInformer{parent: s}
}

func (s *singleObjectKubeInformers) ConfigMapsInformer() factory.Informer {
	return compositeConfigMapInformer{parent: s}
}

func (s *singleObjectKubeInformers) Start(ctx context.Context) {
	s.mu.RLock()
	factories := make([]kubeinformers.SharedInformerFactory, 0, len(s.factories))
	for _, f := range s.factories {
		factories = append(factories, f)
	}
	s.mu.RUnlock()

	stopCh := ctx.Done()
	for _, f := range factories {
		f.Start(stopCh)
	}
}

func (s *singleObjectKubeInformers) WaitForCacheSync(ctx context.Context) {
	s.mu.RLock()
	factories := make([]kubeinformers.SharedInformerFactory, 0, len(s.factories))
	for _, f := range s.factories {
		factories = append(factories, f)
	}
	s.mu.RUnlock()

	stopCh := ctx.Done()
	for _, f := range factories {
		f.WaitForCacheSync(stopCh)
	}
}

func (s *singleObjectKubeInformers) HasSynced() bool {
	return s.secretsHasSynced() && s.configMapsHasSynced()
}

func (s *singleObjectKubeInformers) secretsHasSynced() bool {
	s.mu.RLock()
	checks := make([]cache.InformerSynced, 0, len(s.secretInformers))
	for _, inf := range s.secretInformers {
		checks = append(checks, inf.Informer().HasSynced)
	}
	s.mu.RUnlock()

	for _, check := range checks {
		if !check() {
			return false
		}
	}
	return true
}

func (s *singleObjectKubeInformers) configMapsHasSynced() bool {
	s.mu.RLock()
	checks := make([]cache.InformerSynced, 0, len(s.configMapInformers))
	for _, inf := range s.configMapInformers {
		checks = append(checks, inf.Informer().HasSynced)
	}
	s.mu.RUnlock()

	for _, check := range checks {
		if !check() {
			return false
		}
	}
	return true
}

func (s *singleObjectKubeInformers) SecretLister() corev1listers.SecretLister {
	return combinedSecretLister{parent: s}
}

func (s *singleObjectKubeInformers) ConfigMapLister() corev1listers.ConfigMapLister {
	return combinedConfigMapLister{parent: s}
}

type compositeSecretInformer struct {
	parent *singleObjectKubeInformers
}

func (c compositeSecretInformer) HasSynced() bool {
	return c.parent.secretsHasSynced()
}

func (c compositeSecretInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	c.parent.mu.Lock()
	defer c.parent.mu.Unlock()

	reg := &compositeRegistration{name: "SingleObjectSecretsInformer"}
	c.parent.secretHandlers = append(c.parent.secretHandlers, &handlerSubscription{
		handler: handler,
		reg:     reg,
	})
	for _, inf := range c.parent.secretInformers {
		childReg, err := inf.Informer().AddEventHandler(handler)
		if err != nil {
			return nil, err
		}
		if childReg != nil {
			reg.add(childReg)
		}
	}
	return reg, nil
}

type compositeConfigMapInformer struct {
	parent *singleObjectKubeInformers
}

func (c compositeConfigMapInformer) HasSynced() bool {
	return c.parent.configMapsHasSynced()
}

func (c compositeConfigMapInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	c.parent.mu.Lock()
	defer c.parent.mu.Unlock()

	reg := &compositeRegistration{name: "SingleObjectConfigMapsInformer"}
	c.parent.configMapHandlers = append(c.parent.configMapHandlers, &handlerSubscription{
		handler: handler,
		reg:     reg,
	})
	for _, inf := range c.parent.configMapInformers {
		childReg, err := inf.Informer().AddEventHandler(handler)
		if err != nil {
			return nil, err
		}
		if childReg != nil {
			reg.add(childReg)
		}
	}
	return reg, nil
}

type compositeRegistration struct {
	name string

	mu   sync.RWMutex
	regs []cache.ResourceEventHandlerRegistration
}

func (r *compositeRegistration) add(reg cache.ResourceEventHandlerRegistration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.regs = append(r.regs, reg)
}

func (r *compositeRegistration) HasSynced() bool {
	r.mu.RLock()
	regs := append([]cache.ResourceEventHandlerRegistration(nil), r.regs...)
	r.mu.RUnlock()

	for _, reg := range regs {
		if !reg.HasSynced() {
			return false
		}
	}
	return true
}

func (r *compositeRegistration) HasSyncedChecker() cache.DoneChecker {
	r.mu.RLock()
	regs := append([]cache.ResourceEventHandlerRegistration(nil), r.regs...)
	r.mu.RUnlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, reg := range regs {
			<-reg.HasSyncedChecker().Done()
		}
	}()
	return compositeDoneChecker{name: r.name, done: done}
}

type compositeDoneChecker struct {
	name string
	done <-chan struct{}
}

func (c compositeDoneChecker) Name() string {
	return c.name
}

func (c compositeDoneChecker) Done() <-chan struct{} {
	return c.done
}

type combinedSecretLister struct {
	parent *singleObjectKubeInformers
}

func (l combinedSecretLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	l.parent.mu.RLock()
	infs := make([]corev1informers.SecretInformer, 0, len(l.parent.secretInformers))
	for _, inf := range l.parent.secretInformers {
		infs = append(infs, inf)
	}
	l.parent.mu.RUnlock()

	var out []*corev1.Secret
	for _, inf := range infs {
		items, err := inf.Lister().List(selector)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func (l combinedSecretLister) Secrets(namespace string) corev1listers.SecretNamespaceLister {
	return combinedSecretNamespaceLister{parent: l.parent, namespace: namespace}
}

type combinedSecretNamespaceLister struct {
	parent    *singleObjectKubeInformers
	namespace string
}

func (l combinedSecretNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	l.parent.mu.RLock()
	var infs []corev1informers.SecretInformer
	for key, inf := range l.parent.secretInformers {
		if key.Namespace == l.namespace {
			infs = append(infs, inf)
		}
	}
	l.parent.mu.RUnlock()

	var out []*corev1.Secret
	for _, inf := range infs {
		items, err := inf.Lister().Secrets(l.namespace).List(selector)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func (l combinedSecretNamespaceLister) Get(name string) (*corev1.Secret, error) {
	key := types.NamespacedName{Namespace: l.namespace, Name: name}
	l.parent.mu.RLock()
	inf, ok := l.parent.secretInformers[key]
	l.parent.mu.RUnlock()
	if !ok {
		return nil, apierrors.NewNotFound(corev1.Resource("secrets"), name)
	}
	return inf.Lister().Secrets(l.namespace).Get(name)
}

type combinedConfigMapLister struct {
	parent *singleObjectKubeInformers
}

func (l combinedConfigMapLister) List(selector labels.Selector) ([]*corev1.ConfigMap, error) {
	l.parent.mu.RLock()
	infs := make([]corev1informers.ConfigMapInformer, 0, len(l.parent.configMapInformers))
	for _, inf := range l.parent.configMapInformers {
		infs = append(infs, inf)
	}
	l.parent.mu.RUnlock()

	var out []*corev1.ConfigMap
	for _, inf := range infs {
		items, err := inf.Lister().List(selector)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func (l combinedConfigMapLister) ConfigMaps(namespace string) corev1listers.ConfigMapNamespaceLister {
	return combinedConfigMapNamespaceLister{parent: l.parent, namespace: namespace}
}

type combinedConfigMapNamespaceLister struct {
	parent    *singleObjectKubeInformers
	namespace string
}

func (l combinedConfigMapNamespaceLister) List(selector labels.Selector) ([]*corev1.ConfigMap, error) {
	l.parent.mu.RLock()
	var infs []corev1informers.ConfigMapInformer
	for key, inf := range l.parent.configMapInformers {
		if key.Namespace == l.namespace {
			infs = append(infs, inf)
		}
	}
	l.parent.mu.RUnlock()

	var out []*corev1.ConfigMap
	for _, inf := range infs {
		items, err := inf.Lister().ConfigMaps(l.namespace).List(selector)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func (l combinedConfigMapNamespaceLister) Get(name string) (*corev1.ConfigMap, error) {
	key := types.NamespacedName{Namespace: l.namespace, Name: name}
	l.parent.mu.RLock()
	inf, ok := l.parent.configMapInformers[key]
	l.parent.mu.RUnlock()
	if !ok {
		return nil, apierrors.NewNotFound(corev1.Resource("configmaps"), name)
	}
	return inf.Lister().ConfigMaps(l.namespace).Get(name)
}
