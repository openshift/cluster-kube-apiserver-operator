package snapshotjournal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/manifestclient"
	"github.com/openshift/library-go/pkg/operator/events"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestNormalizePreservesPerControllerCRUDOrderAndFilters(t *testing.T) {
	dryRunReq := manifestclient.TrackedSerializedRequest{
		RequestNumber: 1,
		SerializedRequest: manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionCreate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "dry-run-cm",
				},
				ControllerInstanceName: "ctrl-a",
			},
			Options: []byte("dryRun:\n- All\n"),
			Body:    []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: dry-run-cm\n  namespace: ns\n"),
		},
	}
	coreEventReq := manifestclient.TrackedSerializedRequest{
		RequestNumber: 2,
		SerializedRequest: manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionCreate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "events"},
					Namespace:    "ns",
					Name:         "evt-1",
				},
				ControllerInstanceName: "ctrl-a",
			},
			Body: []byte("apiVersion: v1\nkind: Event\n"),
		},
	}
	eventsV1Req := manifestclient.TrackedSerializedRequest{
		RequestNumber: 3,
		SerializedRequest: manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionCreate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Group: "events.k8s.io", Version: "v1", Resource: "events"},
					Namespace:    "ns",
					Name:         "evt-2",
				},
				ControllerInstanceName: "ctrl-a",
			},
			Body: []byte("apiVersion: events.k8s.io/v1\nkind: Event\n"),
		},
	}

	// ctrl-b runs before ctrl-a in wall-clock RequestNumber order, and ctrl-a
	// performs Create (#5) -> Update (#6) -> Create (#7) -> ApplyStatus (#8).
	ctrlBReq := manifestclient.TrackedSerializedRequest{
		RequestNumber: 4,
		SerializedRequest: manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionUpdate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "cm-b",
				},
				ControllerInstanceName: "ctrl-b",
			},
			Body: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-b\n  namespace: ns\n"),
		},
	}
	ctrlACreate1 := manifestclient.TrackedSerializedRequest{
		RequestNumber: 5,
		SerializedRequest: manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionCreate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "cm-1",
				},
				ControllerInstanceName: "ctrl-a",
			},
			Body: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-1\n  namespace: ns\n"),
		},
	}
	ctrlAUpdate := manifestclient.TrackedSerializedRequest{
		RequestNumber: 6,
		SerializedRequest: manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionUpdate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "cm-2",
				},
				ControllerInstanceName: "ctrl-a",
			},
			Body: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-2\n  namespace: ns\n"),
		},
	}
	ctrlACreate2 := manifestclient.TrackedSerializedRequest{
		RequestNumber: 7,
		SerializedRequest: manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionCreate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "cm-1",
				},
				ControllerInstanceName: "ctrl-a",
			},
			Body: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-1\n  namespace: ns\n"),
		},
	}
	ctrlAStatus := manifestclient.TrackedSerializedRequest{
		RequestNumber: 8,
		SerializedRequest: manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionApplyStatus,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Group: "operator.openshift.io", Version: "v1", Resource: "kubeapiservers"},
					Name:         "cluster",
				},
				FieldManager:           "test-mgr",
				ControllerInstanceName: "ctrl-a",
			},
			Body: []byte("apiVersion: operator.openshift.io/v1\nkind: KubeAPIServer\nmetadata:\n  name: cluster\nstatus:\n  conditions:\n  - lastTransitionTime: \"2026-05-06T12:34:56Z\"\n    status: \"True\"\n    type: Available\n"),
		},
	}

	// Simulate AllActionsTracker.AllRequests() scrambling order across actions.
	input := []manifestclient.SerializedRequestish{
		ctrlAStatus,
		ctrlAUpdate,
		ctrlBReq,
		ctrlACreate2,
		dryRunReq,
		coreEventReq,
		eventsV1Req,
		ctrlACreate1,
	}
	got, err := Normalize(input, DefaultNormalizers()...)
	if err != nil {
		t.Fatalf("Normalize failed: %v", err)
	}

	if len(got) != 5 {
		t.Fatalf("expected 5 normalized requests, got %d: %#v", len(got), got)
	}

	// ctrl-a is grouped before ctrl-b, and ctrl-a's exact CRUD order
	// (Create cm-1 -> Update cm-2 -> Create cm-1 -> ApplyStatus cluster) is preserved.
	wantSequence := []struct {
		ctrl   string
		action manifestclient.Action
		name   string
	}{
		{"ctrl-a", manifestclient.ActionCreate, "cm-1"},
		{"ctrl-a", manifestclient.ActionUpdate, "cm-2"},
		{"ctrl-a", manifestclient.ActionCreate, "cm-1"},
		{"ctrl-a", manifestclient.ActionApplyStatus, "cluster"},
		{"ctrl-b", manifestclient.ActionUpdate, "cm-b"},
	}
	for i, want := range wantSequence {
		if got[i].ControllerInstanceName != want.ctrl || got[i].Action != want.action || got[i].Name != want.name {
			t.Fatalf("index %d: expected (%s, %s, %s), got (%s, %s, %s)",
				i, want.ctrl, want.action, want.name,
				got[i].ControllerInstanceName, got[i].Action, got[i].Name)
		}
	}

	// DefaultNormalizers leaves lastTransitionTime intact so clock-injected
	// controllers verify timestamp preservation.
	if !strings.Contains(string(got[3].Body), "2026-05-06T12:34:56Z") {
		t.Fatalf("expected DefaultNormalizers to preserve lastTransitionTime, got:\n%s", string(got[3].Body))
	}

	// Opting into NormalizeConditionTransitions stamps the normalized timestamp.
	withNormalizedTime, err := Normalize(input, append(DefaultNormalizers(), NormalizeConditionTransitions(""))...)
	if err != nil {
		t.Fatalf("Normalize with NormalizeConditionTransitions failed: %v", err)
	}
	if !strings.Contains(string(withNormalizedTime[3].Body), DefaultNormalizedConditionTime) {
		t.Fatalf("expected lastTransitionTime to be normalized to %s, got:\n%s", DefaultNormalizedConditionTime, string(withNormalizedTime[3].Body))
	}
}

func TestNormalizePipelineAndDropRequest(t *testing.T) {
	reqKeep := manifestclient.SerializedRequest{
		ActionMetadata: manifestclient.ActionMetadata{
			Action: manifestclient.ActionCreate,
			ResourceMetadata: manifestclient.ResourceMetadata{
				ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				Namespace:    "ns",
				Name:         "keep",
			},
			ControllerInstanceName: "ctrl",
		},
		Body: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: keep\n"),
	}
	reqDrop := reqKeep.DeepCopy().(manifestclient.SerializedRequest)
	reqDrop.Name = "drop-me"

	var secondCalls []string
	dropByName := func(req *manifestclient.SerializedRequest) error {
		if req.Name == "drop-me" {
			return fmt.Errorf("skipping noisy object: %w", DropRequest)
		}
		return nil
	}
	recordSurviving := func(req *manifestclient.SerializedRequest) error {
		secondCalls = append(secondCalls, req.Name)
		return nil
	}

	got, err := Normalize(
		[]manifestclient.SerializedRequestish{reqKeep, reqDrop},
		dropByName,
		recordSurviving,
	)
	if err != nil {
		t.Fatalf("Normalize failed: %v", err)
	}
	if len(got) != 1 || got[0].Name != "keep" {
		t.Fatalf("expected only 'keep' to survive, got: %#v", got)
	}
	if len(secondCalls) != 1 || secondCalls[0] != "keep" {
		t.Fatalf("expected second normalizer to be skipped for dropped request, got calls: %v", secondCalls)
	}

	boom := errors.New("boom")
	_, err = Normalize(
		[]manifestclient.SerializedRequestish{reqKeep},
		func(*manifestclient.SerializedRequest) error { return boom },
	)
	if !errors.Is(err, boom) {
		t.Fatalf("expected non-DropRequest error to abort Normalize, got: %v", err)
	}
}

func TestDiffJournalsEnforcesCRUDOrderAndReportsDiagnostics(t *testing.T) {
	reqA := manifestclient.SerializedRequest{
		ActionMetadata: manifestclient.ActionMetadata{
			Action: manifestclient.ActionCreate,
			ResourceMetadata: manifestclient.ResourceMetadata{
				ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				Namespace:    "ns",
				Name:         "cm-a",
			},
			ControllerInstanceName: "ctrl-a",
		},
		Body: []byte("apiVersion: v1\nkind: ConfigMap\ndata:\n  k: v1\n"),
	}
	reqB := manifestclient.SerializedRequest{
		ActionMetadata: manifestclient.ActionMetadata{
			Action: manifestclient.ActionUpdate,
			ResourceMetadata: manifestclient.ResourceMetadata{
				ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				Namespace:    "ns",
				Name:         "cm-b",
			},
			ControllerInstanceName: "ctrl-a",
		},
		Body: []byte("apiVersion: v1\nkind: ConfigMap\ndata:\n  k: v2\n"),
	}
	reqAModified := reqA.DeepCopy().(manifestclient.SerializedRequest)
	reqAModified.Body = []byte("apiVersion: v1\nkind: ConfigMap\ndata:\n  k: v2\n")

	if diffs := DiffJournals(
		[]manifestclient.SerializedRequest{reqA, reqB},
		[]manifestclient.SerializedRequest{reqA, reqB},
	); len(diffs) != 0 {
		t.Fatalf("expected no diffs for identical ordered journals, got: %v", diffs)
	}

	// Reversed CRUD order within the same controller MUST fail and call out the reorder.
	diffs := DiffJournals(
		[]manifestclient.SerializedRequest{reqA, reqB},
		[]manifestclient.SerializedRequest{reqB, reqA},
	)
	if len(diffs) == 0 || !strings.Contains(diffs[0], "CRUD operation order changed") {
		t.Fatalf("expected CRUD operation order diff, got: %v", diffs)
	}

	// Extra duplicate mutation must be flagged.
	diffs = DiffJournals([]manifestclient.SerializedRequest{reqA}, []manifestclient.SerializedRequest{reqA, reqA})
	if len(diffs) != 1 || !strings.Contains(diffs[0], "unexpected mutation") {
		t.Fatalf("expected 1 unexpected mutation diff, got: %v", diffs)
	}

	// Same ActionMetadata at the same step with different body produces a localized body diff.
	diffs = DiffJournals([]manifestclient.SerializedRequest{reqA}, []manifestclient.SerializedRequest{reqAModified})
	if len(diffs) != 1 || !strings.Contains(diffs[0], "body diff") {
		t.Fatalf("expected localized body diff, got: %v", diffs)
	}
}

func TestScenarioArchiveRoundTripPreservesOrderOptionsAndComments(t *testing.T) {
	inputBody := []byte("# input comment must survive -update\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: src\n  namespace: ns\ndata:\n  k: v\n")
	baseScenario := Scenario{
		Name:        "roundtrip",
		Description: "tests archive round-trip",
		Snapshot: fstest.MapFS{
			"namespaces/ns/core/configmaps/src.yaml": &fstest.MapFile{Data: inputBody},
		},
		Journal: []manifestclient.SerializedRequest{},
	}

	t.Run("empty-mutations", func(t *testing.T) {
		filePath := filepath.Join(t.TempDir(), "empty.mime")
		if err := WriteScenario(filePath, baseScenario); err != nil {
			t.Fatalf("WriteScenario failed: %v", err)
		}
		rawBytes, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("ReadFile failed: %v", err)
		}
		if strings.Contains(string(rawBytes), "\r") {
			t.Fatalf("expected pure LF line endings in archive, found CR")
		}

		loaded, err := ReadScenario(filePath)
		if err != nil {
			t.Fatalf("ReadScenario failed: %v", err)
		}
		if loaded.Journal == nil || len(loaded.Journal) != 0 {
			t.Fatalf("expected non-nil empty Journal slice, got %#v", loaded.Journal)
		}
		if loaded.Name != "roundtrip" || loaded.Description != "tests archive round-trip" {
			t.Fatalf("Scenario metadata mismatch: got name=%q desc=%q", loaded.Name, loaded.Description)
		}
		gotInput, err := fs.ReadFile(loaded.Snapshot, "namespaces/ns/core/configmaps/src.yaml")
		if err != nil || string(gotInput) != string(inputBody) {
			t.Fatalf("Snapshot mismatch: got %q (err=%v), want %q", string(gotInput), err, string(inputBody))
		}

		if err := WriteScenario(filePath, loaded); err != nil {
			t.Fatalf("second WriteScenario failed: %v", err)
		}
		rewritten, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("ReadFile after rewrite failed: %v", err)
		}
		if string(rewritten) != string(rawBytes) {
			t.Fatalf("expected WriteScenario round-trip to be byte-for-byte idempotent")
		}
	})

	t.Run("all-actions-options-order-and-duplicates", func(t *testing.T) {
		filePath := filepath.Join(t.TempDir(), "full.mime")
		reqUpdate := manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionUpdate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "cm-first",
				},
				ControllerInstanceName: "test-ctrl",
			},
			KindType: schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
			Options:  []byte("fieldManager: upd-mgr\nfieldValidation: Strict\n"),
			Body:     []byte("apiVersion: v1\ndata:\n  step: \"1\"\nkind: ConfigMap\nmetadata:\n  name: cm-first\n  namespace: ns\n"),
		}
		reqCreateGenName := manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionCreate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					GenerateName: "cm-gen-",
				},
				ControllerInstanceName: "test-ctrl",
			},
			KindType: schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
			Options:  []byte("fieldManager: create-mgr\n"),
			Body:     []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  generateName: cm-gen-\n  namespace: ns\n"),
		}
		reqApplyStatus := manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionApplyStatus,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Group: "operator.openshift.io", Version: "v1", Resource: "kubeapiservers"},
					Name:         "cluster",
				},
				FieldManager:           "ssa-mgr",
				ControllerInstanceName: "test-ctrl",
			},
			KindType: schema.GroupVersionKind{Group: "operator.openshift.io", Version: "v1", Kind: "KubeAPIServer"},
			Options:  []byte("fieldManager: ssa-mgr\nforce: true\n"),
			Body:     []byte("apiVersion: operator.openshift.io/v1\nkind: KubeAPIServer\nmetadata:\n  name: cluster\nstatus:\n  observedGeneration: 3\n"),
		}
		reqJSONPatch := manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionPatch,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "cm-first",
				},
				PatchType:              string(types.JSONPatchType),
				FieldManager:           "patch-mgr",
				ControllerInstanceName: "test-ctrl",
			},
			Options: []byte("fieldManager: patch-mgr\n"),
			Body:    []byte("- op: replace\n  path: /data/step\n  value: \"2\"\n"),
		}
		reqPatchStatus := manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionPatchStatus,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Group: "operator.openshift.io", Version: "v1", Resource: "kubeapiservers"},
					Name:         "cluster",
				},
				PatchType:              string(types.MergePatchType),
				ControllerInstanceName: "test-ctrl",
			},
			Body: []byte(`{"status":{"observedGeneration":4}}`),
		}
		reqUpdateStatus := manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionUpdateStatus,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Group: "operator.openshift.io", Version: "v1", Resource: "kubeapiservers"},
					Name:         "cluster",
				},
				ControllerInstanceName: "test-ctrl",
			},
			KindType: schema.GroupVersionKind{Group: "operator.openshift.io", Version: "v1", Kind: "KubeAPIServer"},
			Body:     []byte("apiVersion: operator.openshift.io/v1\nkind: KubeAPIServer\nmetadata:\n  name: cluster\nstatus:\n  observedGeneration: 5\n"),
		}
		reqDelete := manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionDelete,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "cm-first",
				},
				ControllerInstanceName: "test-ctrl",
			},
			KindType: schema.GroupVersionKind{Group: "meta.k8s.io", Version: "v1", Kind: "DeleteOptions"},
			Options:  []byte("gracePeriodSeconds: 30\npropagationPolicy: Background\n"),
			Body:     []byte("apiVersion: meta.k8s.io/v1\ngracePeriodSeconds: 30\nkind: DeleteOptions\npropagationPolicy: Background\n"),
		}

		// Put Update before Create and repeat reqUpdate to verify non-alphabetical
		// order, duplicates, options query encoding, and all action variants.
		expected := []manifestclient.SerializedRequest{
			reqUpdate,
			reqCreateGenName,
			reqApplyStatus,
			reqJSONPatch,
			reqPatchStatus,
			reqUpdateStatus,
			reqDelete,
			reqUpdate,
		}
		sc := baseScenario
		sc.Journal = expected
		if err := WriteScenario(filePath, sc); err != nil {
			t.Fatalf("WriteScenario failed: %v", err)
		}
		loaded, err := ReadScenario(filePath)
		if err != nil {
			t.Fatalf("ReadScenario failed: %v", err)
		}
		if diffs := DiffJournals(expected, loaded.Journal); len(diffs) != 0 {
			t.Fatalf("round-trip mismatch:\n%s", strings.Join(diffs, "\n\n"))
		}
	})

	t.Run("content-location-mismatch-rejected", func(t *testing.T) {
		var bad bytes.Buffer
		if err := MarshalScenario(&bad, Scenario{
			Snapshot: fstest.MapFS{
				"namespaces/ns/core/configmaps/expected-name.yaml": &fstest.MapFile{
					Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: wrong-name\n  namespace: ns\n"),
				},
			},
		}); err != nil {
			t.Fatalf("MarshalScenario failed: %v", err)
		}
		if _, err := DecodeScenario(&bad); err == nil || !strings.Contains(err.Error(), "does not match Content-Location name") {
			t.Fatalf("expected Content-Location name mismatch error, got: %v", err)
		}
	})
}

func TestDiscoverAndRunMimeArchiveScenario(t *testing.T) {
	testdataDir := t.TempDir()
	archivePath := filepath.Join(testdataDir, "copy-cm-from-spec.mime")

	sc := Scenario{
		Name:            "copy-cm-from-spec",
		Description:     "copies src to dst with pinned clock and controller filter",
		Now:             time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC),
		Controllers:     []string{"CopyController"},
		ExpectSyncError: "expected sync error",
		Snapshot: fstest.MapFS{
			"namespaces/test-ns/core/configmaps/src.yaml": &fstest.MapFile{
				Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: src\n  namespace: test-ns\ndata:\n  hello: world\n"),
			},
		},
		Journal: []manifestclient.SerializedRequest{
			{
				ActionMetadata: manifestclient.ActionMetadata{
					Action: manifestclient.ActionCreate,
					ResourceMetadata: manifestclient.ResourceMetadata{
						ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
						Namespace:    "test-ns",
						Name:         "dst",
					},
					ControllerInstanceName: "CopyController",
				},
				KindType: schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
				Body:     []byte("apiVersion: v1\ndata:\n  hello: world\n  now: \"2026-03-04T05:06:07Z\"\nkind: ConfigMap\nmetadata:\n  name: dst\n  namespace: test-ns\n"),
			},
		},
	}
	if err := WriteScenario(archivePath, sc); err != nil {
		t.Fatalf("WriteScenario failed: %v", err)
	}

	assemble := func(_ context.Context, env *Env) (*Assembly, error) {
		kubeClient, err := env.KubeClient()
		if err != nil {
			return nil, err
		}
		informerFactory := informers.NewSharedInformerFactoryWithOptions(
			kubeClient, 0, informers.WithNamespace("test-ns"),
		)
		cmLister := informerFactory.Core().V1().ConfigMaps().Lister()
		cmInformer := informerFactory.Core().V1().ConfigMaps().Informer()

		ctrl := factory.New().
			WithInformers(cmInformer).
			WithControllerInstanceName("CopyController").
			WithSync(func(ctx context.Context, _ factory.SyncContext) error {
				src, err := cmLister.ConfigMaps("test-ns").Get("src")
				if err != nil {
					return err
				}
				if _, err := kubeClient.CoreV1().ConfigMaps("test-ns").Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns", Name: "dst"},
					Data: map[string]string{
						"hello": src.Data["hello"],
						"now":   env.Clock.Now().UTC().Format(time.RFC3339),
					},
				}, metav1.CreateOptions{}); err != nil {
					return err
				}
				return errors.New("expected sync error")
			}).
			ToController("CopyController", env.Recorder)

		skippedCtrl := factory.New().
			WithControllerInstanceName("SkippedController").
			WithSync(func(_ context.Context, _ factory.SyncContext) error {
				t.Errorf("SkippedController should not have run")
				return nil
			}).
			ToController("SkippedController", env.Recorder)

		return &Assembly{
			Informers:   []InformerFactory{AdaptSharedInformerFactory(informerFactory)},
			Controllers: AdaptControllers(ctrl, skippedCtrl),
		}, nil
	}

	seen := 0
	RunDir(t, testdataDir, func(t *testing.T, sc *Scenario) {
		seen++
		if sc.Name != "copy-cm-from-spec" {
			t.Fatalf("unexpected scenario name %q", sc.Name)
		}
		if sc.Description == "" {
			t.Fatalf("expected Description to be populated from scenario.yaml")
		}
		if len(sc.Journal) != 1 || sc.Journal[0].Action != manifestclient.ActionCreate || sc.Journal[0].Name != "dst" {
			t.Fatalf("expected Scenario.Journal to hold 1 Create dst mutation, got: %#v", sc.Journal)
		}
		sc.Assemble = assemble
	})
	if seen != 1 {
		t.Fatalf("expected RunDir to run 1 scenario, ran %d", seen)
	}
}

func TestRunInMemorySnapshotAndJournalPreservesWireOrder(t *testing.T) {
	inputFS := fstest.MapFS{
		"namespaces/test-ns/core/configmaps/src.yaml": &fstest.MapFile{
			Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: src
  namespace: test-ns
data:
  hello: world
`),
		},
		"namespaces/test-ns/core/configmaps/existing.yaml": &fstest.MapFile{
			Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: existing
  namespace: test-ns
data:
  old: value
`),
		},
	}

	result := Run(t, Scenario{
		Name:     "in-memory-ordered",
		Snapshot: inputFS,
		Now:      time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC),
		Assemble: func(_ context.Context, env *Env) (*Assembly, error) {
			kubeClient, err := env.KubeClient()
			if err != nil {
				return nil, err
			}
			informerFactory := informers.NewSharedInformerFactoryWithOptions(
				kubeClient, 0, informers.WithNamespace("test-ns"),
			)
			cmLister := informerFactory.Core().V1().ConfigMaps().Lister()
			cmInformer := informerFactory.Core().V1().ConfigMaps().Informer()

			ctrl := factory.New().
				WithInformers(cmInformer).
				WithControllerInstanceName("SmokeController").
				WithSync(func(ctx context.Context, _ factory.SyncContext) error {
					src, err := cmLister.ConfigMaps("test-ns").Get("src")
					if err != nil {
						return err
					}
					// Perform Update first, then Create, to verify wire order is
					// preserved even across different actions.
					if _, err := kubeClient.CoreV1().ConfigMaps("test-ns").Update(ctx, &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: "test-ns",
							Name:      "existing",
						},
						Data: map[string]string{"updated": "first"},
					}, metav1.UpdateOptions{}); err != nil {
						return err
					}
					_, err = kubeClient.CoreV1().ConfigMaps("test-ns").Create(ctx, &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: "test-ns",
							Name:      "dst",
						},
						Data: map[string]string{
							"hello": src.Data["hello"],
							"now":   env.Clock.Now().UTC().Format(time.RFC3339),
						},
					}, metav1.CreateOptions{})
					return err
				}).
				ToController("SmokeController", env.Recorder)

			return &Assembly{
				Informers:   []InformerFactory{AdaptSharedInformerFactory(informerFactory)},
				Controllers: AdaptControllers(ctrl),
			}, nil
		},
	})

	if len(result.Requests) != 2 {
		t.Fatalf("expected 2 recorded mutations, got %d", len(result.Requests))
	}
	if result.Requests[0].Action != manifestclient.ActionUpdate || result.Requests[0].Name != "existing" {
		t.Fatalf("expected first mutation to be Update existing, got %+v", result.Requests[0].ActionMetadata)
	}
	if result.Requests[1].Action != manifestclient.ActionCreate || result.Requests[1].Name != "dst" {
		t.Fatalf("expected second mutation to be Create dst, got %+v", result.Requests[1].ActionMetadata)
	}
	if !strings.Contains(string(result.Requests[1].Body), "now: \"2026-02-03T04:05:06Z\"") {
		t.Fatalf("expected pinned clock in body, got:\n%s", string(result.Requests[1].Body))
	}
}

func TestRunWithDiscoveryAndControllerFilter(t *testing.T) {
	widgetGVR := schema.GroupVersionResource{Group: "example.openshift.io", Version: "v1", Resource: "widgets"}
	inputFS := fstest.MapFS{
		"cluster-scoped-resources/example.openshift.io/widgets/existing.yaml": &fstest.MapFile{
			Data: []byte("apiVersion: example.openshift.io/v1\nkind: Widget\nmetadata:\n  name: existing\n"),
		},
	}

	apisDiscovery, err := MarshalAPIGroupDiscovery(apidiscoveryv2.APIGroupDiscovery{
		ObjectMeta: metav1.ObjectMeta{Name: "example.openshift.io"},
		Versions: []apidiscoveryv2.APIVersionDiscovery{
			{
				Version: "v1",
				Resources: []apidiscoveryv2.APIResourceDiscovery{
					{
						Resource: "widgets",
						ResponseKind: &metav1.GroupVersionKind{
							Group:   "example.openshift.io",
							Version: "v1",
							Kind:    "Widget",
						},
						Scope: apidiscoveryv2.ScopeCluster,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("MarshalAPIGroupDiscovery failed: %v", err)
	}

	result := Run(t, Scenario{
		Name:        "discovery-and-filter",
		Snapshot:    inputFS,
		Discovery:   Discovery{APIs: apisDiscovery},
		Controllers: []string{"WidgetController"},
		Assemble: func(_ context.Context, env *Env) (*Assembly, error) {
			dynClient, err := env.DynamicClient()
			if err != nil {
				return nil, err
			}
			dynInformers := dynamicinformer.NewDynamicSharedInformerFactory(dynClient, 0)
			widgetInformer := dynInformers.ForResource(widgetGVR)

			widgetCtrl := factory.New().
				WithInformers(widgetInformer.Informer()).
				WithControllerInstanceName("WidgetController").
				WithSync(func(ctx context.Context, _ factory.SyncContext) error {
					if _, err := widgetInformer.Lister().Get("existing"); err != nil {
						return err
					}
					_, err := dynClient.Resource(widgetGVR).Apply(ctx, "created", &unstructured.Unstructured{
						Object: map[string]any{
							"apiVersion": "example.openshift.io/v1",
							"kind":       "Widget",
							"metadata":   map[string]any{"name": "created"},
						},
					}, metav1.ApplyOptions{FieldManager: "widget-ctrl", Force: true})
					return err
				}).
				ToController("WidgetController", env.Recorder)

			skippedCtrl := factory.New().
				WithControllerInstanceName("SkippedController").
				WithSync(func(_ context.Context, _ factory.SyncContext) error {
					t.Errorf("SkippedController should not have run")
					return nil
				}).
				ToController("SkippedController", env.Recorder)

			return &Assembly{
				Informers:   []InformerFactory{AdaptDynamicInformerFactory(dynInformers)},
				Controllers: AdaptControllers(widgetCtrl, skippedCtrl),
			}, nil
		},
	})

	if len(result.Requests) != 1 || result.Requests[0].Action != manifestclient.ActionApply || result.Requests[0].Name != "created" {
		t.Fatalf("expected 1 Apply mutation for Widget/created, got: %#v", result.Requests)
	}
}

func TestAdaptKeyedController(t *testing.T) {
	recorder := events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(DefaultNow))
	var seenKeys []string
	ctrl := factory.New().
		WithControllerInstanceName("KeyedController").
		WithSync(func(_ context.Context, syncCtx factory.SyncContext) error {
			seenKeys = append(seenKeys, syncCtx.QueueKey())
			if syncCtx.QueueKey() == "bad" {
				return errors.New("boom")
			}
			return nil
		}).
		ToController("KeyedController", recorder)

	// Multiple keys with an error on one still runs all keys and joins errors.
	ns := AdaptKeyedController(ctrl, func() ([]string, error) {
		return []string{"a", "bad", "b"}, nil
	})
	if ns.Name != "KeyedController" {
		t.Fatalf("unexpected Name %q", ns.Name)
	}
	syncCtx := factory.NewSyncContext("KeyedController", recorder)
	defer syncCtx.Queue().ShutDown()
	err := ns.Sync(context.Background(), syncCtx)
	if err == nil || !strings.Contains(err.Error(), `key "bad": boom`) {
		t.Fatalf("expected joined error for key bad, got: %v", err)
	}
	if strings.Join(seenKeys, ",") != "a,bad,b" {
		t.Fatalf("unexpected seen keys: %v", seenKeys)
	}

	// Empty key slice is a no-op.
	seenKeys = nil
	emptyNS := AdaptKeyedController(ctrl, func() ([]string, error) { return nil, nil })
	if err := emptyNS.Sync(context.Background(), syncCtx); err != nil {
		t.Fatalf("unexpected error on empty keys: %v", err)
	}
	if len(seenKeys) != 0 {
		t.Fatalf("expected no Sync calls on empty keys, got: %v", seenKeys)
	}
}
