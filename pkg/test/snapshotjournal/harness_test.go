package snapshotjournal

import (
	"context"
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
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/manifestclient"
)

func TestCanonicalizePreservesPerControllerCRUDOrderAndFilters(t *testing.T) {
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
	got, err := Canonicalize([]manifestclient.SerializedRequestish{
		ctrlAStatus,
		ctrlAUpdate,
		ctrlBReq,
		ctrlACreate2,
		dryRunReq,
		coreEventReq,
		eventsV1Req,
		ctrlACreate1,
	}, DefaultCanonicalizeOptions())
	if err != nil {
		t.Fatalf("Canonicalize failed: %v", err)
	}

	if len(got) != 5 {
		t.Fatalf("expected 5 canonical requests, got %d: %#v", len(got), got)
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

	if !strings.Contains(string(got[3].Body), DefaultCanonicalConditionTime) {
		t.Fatalf("expected lastTransitionTime to be normalized to %s, got:\n%s", DefaultCanonicalConditionTime, string(got[3].Body))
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

func TestGoldenRoundTripPreservesOrderAndDuplicates(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "expected-output")
		if err := WriteGolden(dir, nil); err != nil {
			t.Fatalf("WriteGolden failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, ".gitkeep")); err != nil {
			t.Fatalf("expected .gitkeep in empty golden dir: %v", err)
		}
		loaded, err := ReadGolden(dir)
		if err != nil {
			t.Fatalf("ReadGolden failed: %v", err)
		}
		if len(loaded) != 0 {
			t.Fatalf("expected 0 requests, got %d", len(loaded))
		}
	})

	t.Run("ordered-sequence-with-duplicate", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "expected-output")
		req1 := manifestclient.SerializedRequest{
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
			Body:     []byte("apiVersion: v1\ndata:\n  step: \"1\"\nkind: ConfigMap\nmetadata:\n  name: cm-first\n  namespace: ns\n"),
		}
		req2 := manifestclient.SerializedRequest{
			ActionMetadata: manifestclient.ActionMetadata{
				Action: manifestclient.ActionCreate,
				ResourceMetadata: manifestclient.ResourceMetadata{
					ResourceType: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Namespace:    "ns",
					Name:         "cm-second",
				},
				ControllerInstanceName: "test-ctrl",
			},
			KindType: schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
			Body:     []byte("apiVersion: v1\ndata:\n  step: \"2\"\nkind: ConfigMap\nmetadata:\n  name: cm-second\n  namespace: ns\n"),
		}

		// Intentionally put Update before Create AND repeat req1 to prove both
		// non-alphabetical action order and duplicates round-trip intact.
		expected := []manifestclient.SerializedRequest{req1, req2, req1}
		if err := WriteGolden(dir, expected); err != nil {
			t.Fatalf("WriteGolden failed: %v", err)
		}
		loadedRaw, err := ReadGolden(dir)
		if err != nil {
			t.Fatalf("ReadGolden failed: %v", err)
		}
		loaded, err := Canonicalize(loadedRaw, DefaultCanonicalizeOptions())
		if err != nil {
			t.Fatalf("Canonicalize failed: %v", err)
		}
		if diffs := DiffJournals(expected, loaded); len(diffs) != 0 {
			t.Fatalf("round-trip mismatch: %v", diffs)
		}
	})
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
		Name:    "in-memory-ordered",
		InputFS: inputFS,
		Now:     time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC),
		EnvVars: map[string]string{"SNAPSHOT_JOURNAL_TEST_ENV": "pinned"},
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
							"env":   os.Getenv("SNAPSHOT_JOURNAL_TEST_ENV"),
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
	if !strings.Contains(string(result.Requests[1].Body), "env: pinned") || !strings.Contains(string(result.Requests[1].Body), "now: \"2026-02-03T04:05:06Z\"") {
		t.Fatalf("expected env and pinned clock in body, got:\n%s", string(result.Requests[1].Body))
	}
}

func TestRunWithExtraAPIGroupsAndControllerFilter(t *testing.T) {
	widgetGVR := schema.GroupVersionResource{Group: "example.openshift.io", Version: "v1", Resource: "widgets"}
	inputFS := fstest.MapFS{
		"cluster-scoped-resources/example.openshift.io/widgets/existing.yaml": &fstest.MapFile{
			Data: []byte("apiVersion: example.openshift.io/v1\nkind: Widget\nmetadata:\n  name: existing\n"),
		},
	}

	result := Run(t, Scenario{
		Name:    "extra-discovery-and-filter",
		InputFS: inputFS,
		ExtraAPIGroups: []apidiscoveryv2.APIGroupDiscovery{
			{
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
			},
		},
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
