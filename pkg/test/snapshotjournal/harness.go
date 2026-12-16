package snapshotjournal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/manifestclient"
	"github.com/openshift/library-go/pkg/operator/events"
)

const (
	defaultControllerTimeout = 10 * time.Second
	defaultCacheSyncTimeout  = 30 * time.Second
)

// DefaultNow is the pinned clock timestamp used when Scenario.Now is zero.
var DefaultNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// InformerFactory is the minimal lifecycle interface needed by the harness to
// start informers and wait for their initial list against the frozen snapshot.
type InformerFactory interface {
	Start(ctx context.Context)
	WaitForCacheSync(ctx context.Context)
}

// SharedInformerFactory matches standard generated client-go and openshift/client-go
// SharedInformerFactory implementations.
type SharedInformerFactory interface {
	Start(stopCh <-chan struct{})
	WaitForCacheSync(stopCh <-chan struct{}) map[reflect.Type]bool
}

// NamespacedInformerFactory matches library-go's v1helpers.KubeInformersForNamespaces.
type NamespacedInformerFactory interface {
	Start(stopCh <-chan struct{})
	WaitForCacheSync(stopCh <-chan struct{}) map[string]map[reflect.Type]bool
}

// DynamicInformerFactory matches client-go's dynamicinformer.DynamicSharedInformerFactory.
type DynamicInformerFactory interface {
	Start(stopCh <-chan struct{})
	WaitForCacheSync(stopCh <-chan struct{}) map[schema.GroupVersionResource]bool
}

// AdaptSharedInformerFactory wraps a standard SharedInformerFactory as an InformerFactory.
func AdaptSharedInformerFactory(f SharedInformerFactory) InformerFactory {
	return sharedInformerFactoryAdapter{delegate: f}
}

// AdaptNamespacedInformerFactory wraps a v1helpers.KubeInformersForNamespaces as an InformerFactory.
func AdaptNamespacedInformerFactory(f NamespacedInformerFactory) InformerFactory {
	return namespacedInformerFactoryAdapter{delegate: f}
}

// AdaptDynamicInformerFactory wraps a DynamicSharedInformerFactory as an InformerFactory.
func AdaptDynamicInformerFactory(f dynamicinformer.DynamicSharedInformerFactory) InformerFactory {
	return dynamicInformerFactoryAdapter{delegate: f}
}

type sharedInformerFactoryAdapter struct {
	delegate SharedInformerFactory
}

func (a sharedInformerFactoryAdapter) Start(ctx context.Context) {
	a.delegate.Start(ctx.Done())
}

func (a sharedInformerFactoryAdapter) WaitForCacheSync(ctx context.Context) {
	a.delegate.WaitForCacheSync(ctx.Done())
}

type namespacedInformerFactoryAdapter struct {
	delegate NamespacedInformerFactory
}

func (a namespacedInformerFactoryAdapter) Start(ctx context.Context) {
	a.delegate.Start(ctx.Done())
}

func (a namespacedInformerFactoryAdapter) WaitForCacheSync(ctx context.Context) {
	a.delegate.WaitForCacheSync(ctx.Done())
}

type dynamicInformerFactoryAdapter struct {
	delegate DynamicInformerFactory
}

func (a dynamicInformerFactoryAdapter) Start(ctx context.Context) {
	a.delegate.Start(ctx.Done())
}

func (a dynamicInformerFactoryAdapter) WaitForCacheSync(ctx context.Context) {
	a.delegate.WaitForCacheSync(ctx.Done())
}

// NamedSync describes a single controller iteration to execute under a specific
// controller instance name.
type NamedSync struct {
	// Name is tagged into the request context via manifestclient so recorded
	// mutations carry controllerInstanceName.
	Name string
	// Sync executes one control-loop iteration.
	Sync func(ctx context.Context, syncCtx factory.SyncContext) error
}

type controllerWithInstanceName interface {
	ControllerInstanceName() string
}

// ControllerName extracts the canonical name for a factory.Controller,
// preferring ControllerInstanceName() when implemented and non-empty.
func ControllerName(c factory.Controller) string {
	if named, ok := c.(controllerWithInstanceName); ok {
		if instanceName := named.ControllerInstanceName(); instanceName != "" {
			return instanceName
		}
	}
	return c.Name()
}

// AdaptController converts a library-go factory.Controller into a NamedSync.
func AdaptController(c factory.Controller) NamedSync {
	return NamedSync{
		Name: ControllerName(c),
		Sync: c.Sync,
	}
}

// AdaptKeyedController converts a keyed library-go factory.Controller into a
// NamedSync whose Sync closure invokes c.Sync once per key returned by keys
// (passing each key via SyncContext.QueueKey()). keys is evaluated during Sync,
// after all informers have synced. An empty key slice is a no-op.
func AdaptKeyedController(c factory.Controller, keys func() ([]string, error)) NamedSync {
	return NamedSync{
		Name: ControllerName(c),
		Sync: func(ctx context.Context, syncCtx factory.SyncContext) error {
			ks, err := keys()
			if err != nil {
				return err
			}
			var errs []error
			for _, k := range ks {
				if err := c.Sync(ctx, keyedSyncContext{SyncContext: syncCtx, key: k}); err != nil {
					errs = append(errs, fmt.Errorf("key %q: %w", k, err))
				}
			}
			return errors.Join(errs...)
		},
	}
}

type keyedSyncContext struct {
	factory.SyncContext
	key string
}

func (c keyedSyncContext) QueueKey() string {
	return c.key
}

// AdaptControllers converts a slice of library-go factory.Controllers into NamedSyncs.
func AdaptControllers(controllers ...factory.Controller) []NamedSync {
	out := make([]NamedSync, 0, len(controllers))
	for _, c := range controllers {
		out = append(out, AdaptController(c))
	}
	return out
}

// Env exposes the deterministic, substituted API world for a single scenario run.
type Env struct {
	// Clock is the pinned fake passive clock for the run.
	Clock clock.PassiveClock
	// Recorder is an in-memory event recorder that never writes Event objects
	// to the API server.
	Recorder events.InMemoryRecorder
	// MutationClient is the underlying manifestclient tracking HTTP client.
	MutationClient manifestclient.MutationTrackingClient
}

// HTTPClient returns the manifestclient-backed http.Client for this run.
func (e *Env) HTTPClient() *http.Client {
	return e.MutationClient.GetHTTPClient()
}

// RESTConfig returns a fresh manifestclient.RecommendedRESTConfig().
func (e *Env) RESTConfig() *rest.Config {
	return manifestclient.RecommendedRESTConfig()
}

// KubeClient constructs a typed Kubernetes Clientset backed by the frozen snapshot.
func (e *Env) KubeClient() (*kubernetes.Clientset, error) {
	return manifestclient.RecommendedKubernetesWithClient(e.HTTPClient())
}

// DynamicClient constructs a dynamic Kubernetes client backed by the frozen snapshot.
func (e *Env) DynamicClient() (dynamic.Interface, error) {
	return dynamic.NewForConfigAndClient(e.RESTConfig(), e.HTTPClient())
}

// Assembly is the set of informers and controllers constructed by a
// controller-specific test for one scenario run.
type Assembly struct {
	Informers   []InformerFactory
	Controllers []NamedSync
}

// ControllerResult captures the outcome of running one controller's Sync.
type ControllerResult struct {
	Name  string
	Error error
}

// RunResult contains the full output of a single snapshot-and-journal iteration.
type RunResult struct {
	ControllerResults []ControllerResult
	RawRequests       []manifestclient.SerializedRequest
	Requests          []manifestclient.SerializedRequest
	Events            []*corev1.Event
}

// SyncError returns a joined error across all controllers that failed during Sync,
// or nil if every controller succeeded.
func (r *RunResult) SyncError() error {
	var errs []error
	for _, cr := range r.ControllerResults {
		if cr.Error != nil {
			errs = append(errs, fmt.Errorf("controller %q: %w", cr.Name, cr.Error))
		}
	}
	return errors.Join(errs...)
}

// Scenario defines one snapshot-and-journal test case.
type Scenario struct {
	// Name is used as the subtest name in RunScenarios and in diagnostics.
	Name string
	// Description documents what the scenario exercises and expects.
	Description string
	// Snapshot provides the frozen read-side cluster state for manifestclient
	// (for example, os.DirFS, fstest.MapFS, embed.FS, or loaded from a .mime
	// archive).
	Snapshot fs.FS
	// Journal holds the expected mutation requests for this scenario in exact
	// per-controller order. When non-nil, Run normalizes Journal and asserts it
	// matches the recorded mutations. Pass a non-nil empty slice to explicitly
	// assert zero mutations; leave nil to skip journal comparison.
	Journal []manifestclient.SerializedRequest
	// Now pins the fake clock for this scenario. Defaults to DefaultNow.
	Now time.Time
	// Discovery optionally replaces manifestclient's aggregated-discovery-api.yaml
	// (/api) and/or aggregated-discovery-apis.yaml (/apis) documents for this
	// scenario. Providing minimal discovery documents (pre-marshaled once via
	// MarshalAPIGroupDiscovery) avoids re-parsing library-go's full embedded
	// discovery on every scenario and supports new/prototype CRDs.
	Discovery Discovery
	// Controllers optionally restricts execution to the named controllers from
	// Assembly.Controllers. When empty, all assembled controllers are run.
	Controllers []string
	// ExpectSyncError, when non-empty, requires controller sync to return an
	// error containing this substring (failing if sync succeeds or the error
	// does not match).
	ExpectSyncError string
	// Normalizers overrides DefaultNormalizers() when non-nil. Pass a non-nil
	// empty slice ([]Normalizer{}) to disable all normalization, or append to
	// DefaultNormalizers() to extend the defaults.
	Normalizers []Normalizer
	// Assemble builds the informers and controllers to exercise against env.
	Assemble func(ctx context.Context, env *Env) (*Assembly, error)
}

// Run executes a single snapshot-and-journal scenario purely in memory against
// Snapshot, normalizes the recorded mutation journal, checks ExpectSyncError,
// and (when Journal != nil) diffs Journal against the recorded mutations.
func Run(t *testing.T, scenario Scenario) *RunResult {
	t.Helper()

	if scenario.Assemble == nil {
		t.Fatalf("snapshotjournal: Scenario.Assemble must not be nil")
	}
	if scenario.Snapshot == nil {
		t.Fatalf("snapshotjournal: Scenario.Snapshot must not be nil")
	}

	snapshotFS := withDiscovery(scenario.Snapshot, scenario.Discovery)

	now := scenario.Now
	if now.IsZero() {
		now = DefaultNow
	}
	fakeClock := clocktesting.NewFakePassiveClock(now)
	recorder := events.NewInMemoryRecorder("snapshotjournal", fakeClock)
	mutationClient := manifestclient.NewTestingHTTPClient(snapshotFS)

	env := &Env{
		Clock:          fakeClock,
		Recorder:       recorder,
		MutationClient: mutationClient,
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	assembly, err := scenario.Assemble(runCtx, env)
	if err != nil {
		t.Fatalf("snapshotjournal: Assemble failed: %v", err)
	}
	if assembly == nil {
		t.Fatalf("snapshotjournal: Assemble returned nil Assembly")
	}

	controllerResults, err := runOnce(runCtx, assembly, env, scenario.Controllers)
	// Stop all informers immediately after the single iteration completes.
	cancelRun()
	if err != nil {
		t.Fatalf("snapshotjournal: %v", err)
	}

	rawTrack := mutationClient.GetMutations().AllRequests()
	rawReqs := make([]manifestclient.SerializedRequest, 0, len(rawTrack))
	for _, req := range rawTrack {
		rawReqs = append(rawReqs, req.GetSerializedRequest().DeepCopy().(manifestclient.SerializedRequest))
	}

	normalizers := scenario.Normalizers
	if normalizers == nil {
		normalizers = DefaultNormalizers()
	}
	normalizedReqs, err := Normalize(rawTrack, normalizers...)
	if err != nil {
		t.Fatalf("snapshotjournal: failed to normalize journal: %v", err)
	}

	result := &RunResult{
		ControllerResults: controllerResults,
		RawRequests:       rawReqs,
		Requests:          normalizedReqs,
		Events:            recorder.Events(),
	}

	syncErr := result.SyncError()
	if scenario.ExpectSyncError == "" {
		if syncErr != nil {
			t.Fatalf("snapshotjournal: controller sync failed: %v", syncErr)
		}
	} else {
		if syncErr == nil {
			t.Fatalf("snapshotjournal: expected sync error containing %q, got nil", scenario.ExpectSyncError)
		}
		if !strings.Contains(syncErr.Error(), scenario.ExpectSyncError) {
			t.Fatalf("snapshotjournal: expected sync error containing %q, got: %v", scenario.ExpectSyncError, syncErr)
		}
	}

	if scenario.Journal != nil {
		verifyJournal(t, scenario.Name, scenario.Journal, normalizedReqs, normalizers)
	}

	return result
}

// RunScenarios executes each scenario in its own subtest.
func RunScenarios(t *testing.T, scenarios []Scenario) {
	t.Helper()
	for _, sc := range scenarios {
		if sc.Name == "" {
			t.Fatalf("snapshotjournal: scenario must specify Name")
		}
		t.Run(sc.Name, func(t *testing.T) {
			Run(t, sc)
		})
	}
}

func runOnce(
	ctx context.Context,
	assembly *Assembly,
	env *Env,
	selectedControllers []string,
) ([]ControllerResult, error) {
	// Validate controller list before starting informers.
	seenNames := make(map[string]struct{}, len(assembly.Controllers))
	for _, ctrl := range assembly.Controllers {
		if ctrl.Name == "" {
			return nil, fmt.Errorf("controller has empty Name")
		}
		if ctrl.Sync == nil {
			return nil, fmt.Errorf("controller %q has nil Sync function", ctrl.Name)
		}
		if _, dup := seenNames[ctrl.Name]; dup {
			return nil, fmt.Errorf("duplicate controller name %q", ctrl.Name)
		}
		seenNames[ctrl.Name] = struct{}{}
	}

	var selectedSet map[string]struct{}
	if len(selectedControllers) > 0 {
		selectedSet = make(map[string]struct{}, len(selectedControllers))
		for _, name := range selectedControllers {
			if _, ok := seenNames[name]; !ok {
				return nil, fmt.Errorf("requested controller %q is not in Assembly.Controllers", name)
			}
			selectedSet[name] = struct{}{}
		}
	}

	for _, informer := range assembly.Informers {
		if informer != nil {
			informer.Start(ctx)
		}
	}

	syncWaitCtx, cancelSyncWait := context.WithTimeout(ctx, defaultCacheSyncTimeout)
	defer cancelSyncWait()
	for _, informer := range assembly.Informers {
		if informer != nil {
			informer.WaitForCacheSync(syncWaitCtx)
		}
	}
	if syncWaitCtx.Err() != nil {
		return nil, fmt.Errorf("timed out waiting for informer caches to sync: %w", syncWaitCtx.Err())
	}

	results := make([]ControllerResult, 0, len(assembly.Controllers))
	for _, ctrl := range assembly.Controllers {
		if selectedSet != nil {
			if _, ok := selectedSet[ctrl.Name]; !ok {
				continue
			}
		}
		err := invokeControllerSync(ctx, ctrl, env.Recorder)
		results = append(results, ControllerResult{
			Name:  ctrl.Name,
			Error: err,
		})
	}
	return results, nil
}

func invokeControllerSync(
	parentCtx context.Context,
	ctrl NamedSync,
	recorder events.Recorder,
) (syncErr error) {
	ctrlCtx, cancel := context.WithTimeout(parentCtx, defaultControllerTimeout)
	defer cancel()
	ctrlCtx = manifestclient.WithControllerInstanceNameFromContext(ctrlCtx, ctrl.Name)

	syncCtx := factory.NewSyncContext(ctrl.Name, recorder)
	defer syncCtx.Queue().ShutDown()

	defer func() {
		if r := recover(); r != nil {
			syncErr = fmt.Errorf("panicked: %v\n%s", r, string(debug.Stack()))
		}
	}()

	return ctrl.Sync(ctrlCtx, syncCtx)
}

func verifyJournal(
	t *testing.T,
	label string,
	expectedRaw []manifestclient.SerializedRequest,
	actual []manifestclient.SerializedRequest,
	normalizers []Normalizer,
) {
	t.Helper()

	requestish := make([]manifestclient.SerializedRequestish, len(expectedRaw))
	for i := range expectedRaw {
		requestish[i] = expectedRaw[i]
	}

	expected, err := Normalize(requestish, normalizers...)
	if err != nil {
		t.Fatalf("snapshotjournal: failed to normalize expected journal for %q: %v", label, err)
	}

	if diffs := DiffJournals(expected, actual); len(diffs) > 0 {
		t.Fatalf(
			"snapshotjournal: recorded mutations do not match expected for %q (%d difference(s)):\n%s",
			label,
			len(diffs),
			strings.Join(diffs, "\n\n"),
		)
	}
}
