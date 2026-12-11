package snapshotjournal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"sort"
	"strings"
	"testing"
	"time"

	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/manifestclient"
	"github.com/openshift/library-go/pkg/operator/events"
)

const (
	// DefaultInputDirName is the subdirectory name for must-gather fixtures
	// within a scenario directory.
	DefaultInputDirName = "input-dir"
	// DefaultExpectedOutputDirName is the subdirectory name for golden mutation
	// directories within a scenario directory.
	DefaultExpectedOutputDirName = "expected-output"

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
	// QueueKey optionally overrides factory.SyncContext.QueueKey() for
	// controllers that inspect the enqueued key during Sync.
	QueueKey string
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
	// Name is used as the subtest name in RunScenarios. Defaults to filepath.Base(Dir).
	Name string
	// Dir is the scenario root directory containing input-dir/ and expected-output/.
	Dir string
	// InputFS optionally provides the input snapshot directly (for example, an
	// fstest.MapFS or embed.FS) instead of reading Dir/input-dir from disk.
	InputFS fs.FS
	// ExpectedOutputDir optionally overrides Dir/expected-output. Leave both Dir
	// and ExpectedOutputDir empty to run without golden comparison.
	ExpectedOutputDir string
	// Now pins the fake clock for this scenario. Defaults to DefaultNow.
	Now time.Time
	// EnvVars are applied via t.Setenv before Assemble and Sync run.
	EnvVars map[string]string
	// ExtraAPIGroups merges additional APIGroupDiscovery entries into
	// manifestclient's /apis discovery document (useful for new/prototype CRDs
	// not yet included in library-go's embedded discovery).
	ExtraAPIGroups []apidiscoveryv2.APIGroupDiscovery
	// Controllers optionally restricts execution to the named controllers from
	// Assembly.Controllers. When empty, all assembled controllers are run.
	Controllers []string
	// ControllerTimeout bounds each individual controller Sync call. Defaults to 10s.
	ControllerTimeout time.Duration
	// CacheSyncTimeout bounds waiting for all informers to sync. Defaults to 30s.
	CacheSyncTimeout time.Duration
	// ExpectSyncError prevents Run from failing the test when a controller Sync
	// returns an error, letting the caller assert on RunResult.SyncError().
	ExpectSyncError bool
	// CanonicalizeOptions overrides DefaultCanonicalizeOptions() when non-nil.
	CanonicalizeOptions *CanonicalizeOptions
	// Assemble builds the informers and controllers to exercise against env.
	Assemble func(ctx context.Context, env *Env) (*Assembly, error)
}

// Run executes a single snapshot-and-journal scenario against a frozen snapshot,
// canonicalizes the recorded mutation journal, and verifies (or updates under
// -update) the golden expected-output directory.
func Run(t *testing.T, scenario Scenario) *RunResult {
	t.Helper()

	if scenario.Assemble == nil {
		t.Fatalf("snapshotjournal: Scenario.Assemble must not be nil")
	}

	for k, v := range scenario.EnvVars {
		t.Setenv(k, v)
	}

	inputFS, err := resolveInputFS(scenario)
	if err != nil {
		t.Fatalf("snapshotjournal: %v", err)
	}
	inputFS, err = withExtraAPIGroups(inputFS, scenario.ExtraAPIGroups)
	if err != nil {
		t.Fatalf("snapshotjournal: %v", err)
	}

	now := scenario.Now
	if now.IsZero() {
		now = DefaultNow
	}
	fakeClock := clocktesting.NewFakePassiveClock(now)
	recorder := events.NewInMemoryRecorder("snapshotjournal", fakeClock)
	mutationClient := manifestclient.NewTestingHTTPClient(inputFS)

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

	controllerResults, err := runOnce(runCtx, assembly, env, scenario.Controllers, scenario.CacheSyncTimeout, scenario.ControllerTimeout)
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

	canonOpts := DefaultCanonicalizeOptions()
	if scenario.CanonicalizeOptions != nil {
		canonOpts = *scenario.CanonicalizeOptions
	}
	canonicalReqs, err := Canonicalize(rawTrack, canonOpts)
	if err != nil {
		t.Fatalf("snapshotjournal: failed to canonicalize journal: %v", err)
	}

	result := &RunResult{
		ControllerResults: controllerResults,
		RawRequests:       rawReqs,
		Requests:          canonicalReqs,
		Events:            recorder.Events(),
	}

	if !scenario.ExpectSyncError {
		if syncErr := result.SyncError(); syncErr != nil {
			t.Fatalf("snapshotjournal: controller sync failed: %v", syncErr)
		}
	}

	expectedDir := resolveExpectedOutputDir(scenario)
	if expectedDir != "" {
		verifyOrUpdateGolden(t, expectedDir, canonicalReqs, canonOpts)
	}

	return result
}

// RunScenarios executes each scenario in its own subtest.
func RunScenarios(t *testing.T, scenarios []Scenario) {
	t.Helper()
	for _, sc := range scenarios {
		name := sc.Name
		if name == "" && sc.Dir != "" {
			name = filepath.Base(sc.Dir)
		}
		if name == "" {
			t.Fatalf("snapshotjournal: scenario must specify Name or Dir")
		}
		t.Run(name, func(t *testing.T) {
			Run(t, sc)
		})
	}
}

// DiscoverScenarios scans testdataDir for immediate subdirectories containing
// an input-dir/ directory and constructs a Scenario for each, sorted by name.
func DiscoverScenarios(t *testing.T, testdataDir string, assemble func(ctx context.Context, env *Env) (*Assembly, error)) []Scenario {
	t.Helper()

	entries, err := os.ReadDir(testdataDir)
	if err != nil {
		t.Fatalf("snapshotjournal: failed to read testdata directory %q: %v", testdataDir, err)
	}

	var scenarios []Scenario
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		scDir := filepath.Join(testdataDir, entry.Name())
		inputInfo, err := os.Stat(filepath.Join(scDir, DefaultInputDirName))
		if err != nil || !inputInfo.IsDir() {
			continue
		}
		scenarios = append(scenarios, Scenario{
			Name:     entry.Name(),
			Dir:      scDir,
			Assemble: assemble,
		})
	}

	sort.Slice(scenarios, func(i, j int) bool {
		return scenarios[i].Name < scenarios[j].Name
	})
	if len(scenarios) == 0 {
		t.Fatalf("snapshotjournal: no scenarios with %q found under %q", DefaultInputDirName, testdataDir)
	}
	return scenarios
}

func resolveInputFS(scenario Scenario) (fs.FS, error) {
	if scenario.InputFS != nil {
		return scenario.InputFS, nil
	}
	if scenario.Dir == "" {
		return nil, fmt.Errorf("either Scenario.InputFS or Scenario.Dir must be set")
	}
	inputDir := filepath.Join(scenario.Dir, DefaultInputDirName)
	info, err := os.Stat(inputDir)
	if err != nil {
		return nil, fmt.Errorf("failed to stat input directory %q: %w", inputDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("input path %q is not a directory", inputDir)
	}
	return os.DirFS(inputDir), nil
}

func resolveExpectedOutputDir(scenario Scenario) string {
	if scenario.ExpectedOutputDir != "" {
		return scenario.ExpectedOutputDir
	}
	if scenario.Dir != "" {
		return filepath.Join(scenario.Dir, DefaultExpectedOutputDirName)
	}
	return ""
}

func runOnce(
	ctx context.Context,
	assembly *Assembly,
	env *Env,
	selectedControllers []string,
	cacheSyncTimeout time.Duration,
	controllerTimeout time.Duration,
) ([]ControllerResult, error) {
	if cacheSyncTimeout <= 0 {
		cacheSyncTimeout = defaultCacheSyncTimeout
	}
	if controllerTimeout <= 0 {
		controllerTimeout = defaultControllerTimeout
	}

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

	syncWaitCtx, cancelSyncWait := context.WithTimeout(ctx, cacheSyncTimeout)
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
		err := invokeControllerSync(ctx, ctrl, env.Recorder, controllerTimeout)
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
	timeout time.Duration,
) (syncErr error) {
	ctrlCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	ctrlCtx = manifestclient.WithControllerInstanceNameFromContext(ctrlCtx, ctrl.Name)

	baseSyncCtx := factory.NewSyncContext(ctrl.Name, recorder)
	defer baseSyncCtx.Queue().ShutDown()

	var syncCtx factory.SyncContext = baseSyncCtx
	if ctrl.QueueKey != "" {
		syncCtx = keyedSyncContext{SyncContext: baseSyncCtx, queueKey: ctrl.QueueKey}
	}

	defer func() {
		if r := recover(); r != nil {
			syncErr = fmt.Errorf("panicked: %v\n%s", r, string(debug.Stack()))
		}
	}()

	return ctrl.Sync(ctrlCtx, syncCtx)
}

type keyedSyncContext struct {
	factory.SyncContext
	queueKey string
}

func (k keyedSyncContext) QueueKey() string {
	return k.queueKey
}

func (k keyedSyncContext) Queue() workqueue.RateLimitingInterface {
	return k.SyncContext.Queue()
}

func verifyOrUpdateGolden(
	t *testing.T,
	expectedDir string,
	actual []manifestclient.SerializedRequest,
	canonOpts CanonicalizeOptions,
) {
	t.Helper()

	if UpdateGoldenEnabled() {
		if err := WriteGolden(expectedDir, actual); err != nil {
			t.Fatalf("snapshotjournal: failed to update golden %q: %v", expectedDir, err)
		}
	}

	expectedRaw, err := ReadGolden(expectedDir)
	if err != nil {
		t.Fatalf("snapshotjournal: %v", err)
	}
	expected, err := Canonicalize(expectedRaw, canonOpts)
	if err != nil {
		t.Fatalf("snapshotjournal: failed to canonicalize golden %q: %v", expectedDir, err)
	}

	if diffs := DiffJournals(expected, actual); len(diffs) > 0 {
		t.Fatalf(
			"snapshotjournal: recorded mutations do not match golden %q (%d difference(s)):\n%s",
			expectedDir,
			len(diffs),
			strings.Join(diffs, "\n\n"),
		)
	}
}
