package snapshotjournal

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/openshift/library-go/pkg/manifestclient"
)

const (
	unnamedControllerDir = "_unnamed"
	metadataFileName     = "metadata.yaml"
	bodyFileName         = "body.yaml"
	optionsFileName      = "options.yaml"
)

var updateGolden = flag.Bool("update", false, "update snapshot-and-journal golden expected-output directories")

// UpdateGoldenEnabled reports whether golden regeneration was requested via -update.
func UpdateGoldenEnabled() bool {
	return *updateGolden
}

// WriteGolden replaces dir with the ordered per-controller golden layout for
// requests:
//
//	<dir>/<controllerInstanceName>/<0001>-<Action>-<group>-<resource>-[<namespace>-]<name>/
//	  metadata.yaml
//	  body.yaml
//	  options.yaml (only when non-empty)
//
// When requests is empty, dir is created with a .gitkeep marker so empty
// expectations remain tracked in git and distinguishable from missing directories.
func WriteGolden(dir string, requests []manifestclient.SerializedRequest) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("failed to remove existing golden directory %q: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create golden directory %q: %w", dir, err)
	}

	if len(requests) == 0 {
		keepPath := filepath.Join(dir, ".gitkeep")
		if err := os.WriteFile(keepPath, nil, 0644); err != nil {
			return fmt.Errorf("failed to write empty golden marker %q: %w", keepPath, err)
		}
		return nil
	}

	controllerNames, byController := groupByController(requests)
	for _, ctrlName := range controllerNames {
		ctrlDirName := controllerDirName(ctrlName)
		steps := byController[ctrlName]
		for i, req := range steps {
			stepDir := filepath.Join(dir, ctrlDirName, stepDirName(i+1, req))
			if err := os.MkdirAll(stepDir, 0755); err != nil {
				return fmt.Errorf("failed to create golden step directory %q: %w", stepDir, err)
			}

			metadataBytes, err := yaml.Marshal(req.GetLookupMetadata())
			if err != nil {
				return fmt.Errorf("failed to marshal metadata for %s: %w", req.StringID(), err)
			}
			if err := os.WriteFile(filepath.Join(stepDir, metadataFileName), metadataBytes, 0644); err != nil {
				return fmt.Errorf("failed to write %s: %w", filepath.Join(stepDir, metadataFileName), err)
			}
			if err := os.WriteFile(filepath.Join(stepDir, bodyFileName), req.Body, 0644); err != nil {
				return fmt.Errorf("failed to write %s: %w", filepath.Join(stepDir, bodyFileName), err)
			}
			if len(req.Options) > 0 {
				if err := os.WriteFile(filepath.Join(stepDir, optionsFileName), req.Options, 0644); err != nil {
					return fmt.Errorf("failed to write %s: %w", filepath.Join(stepDir, optionsFileName), err)
				}
			}
		}
	}

	return nil
}

// ReadGolden loads expected mutations in exact per-controller sequence order
// from a golden directory written by WriteGolden.
func ReadGolden(dir string) ([]manifestclient.SerializedRequestish, error) {
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("expected-output directory %q does not exist (run go test with -update to generate)", dir)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to stat expected-output directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("expected-output path %q is not a directory", dir)
	}

	ctrlEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to read golden directory %q: %w", dir, err)
	}

	var requests []manifestclient.SerializedRequestish
	for _, ctrlEntry := range ctrlEntries {
		if !ctrlEntry.IsDir() {
			continue
		}
		ctrlDir := filepath.Join(dir, ctrlEntry.Name())
		stepEntries, err := os.ReadDir(ctrlDir)
		if err != nil {
			return nil, fmt.Errorf("failed to read controller golden directory %q: %w", ctrlDir, err)
		}
		for _, stepEntry := range stepEntries {
			if !stepEntry.IsDir() {
				continue
			}
			stepDir := filepath.Join(ctrlDir, stepEntry.Name())
			req, err := readStepDir(stepDir)
			if err != nil {
				return nil, fmt.Errorf("failed to read golden step %q: %w", stepDir, err)
			}
			requests = append(requests, *req)
		}
	}

	return requests, nil
}

func readStepDir(stepDir string) (*manifestclient.SerializedRequest, error) {
	metadataBytes, err := os.ReadFile(filepath.Join(stepDir, metadataFileName))
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", metadataFileName, err)
	}
	var metadata manifestclient.ActionMetadata
	if err := yaml.Unmarshal(metadataBytes, &metadata); err != nil {
		return nil, fmt.Errorf("failed to unmarshal %s: %w", metadataFileName, err)
	}

	bodyBytes, err := os.ReadFile(filepath.Join(stepDir, bodyFileName))
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", bodyFileName, err)
	}

	var optionsBytes []byte
	optionsData, err := os.ReadFile(filepath.Join(stepDir, optionsFileName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// options.yaml is optional
	case err != nil:
		return nil, fmt.Errorf("failed to read %s: %w", optionsFileName, err)
	default:
		optionsBytes = optionsData
	}

	kindType := schema.GroupVersionKind{}
	actionHasRuntimeObjectBody := metadata.Action != manifestclient.ActionPatch && metadata.Action != manifestclient.ActionPatchStatus
	if actionHasRuntimeObjectBody && len(bodyBytes) > 0 {
		jsonBytes, err := yaml.YAMLToJSON(bodyBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to convert %s to JSON: %w", bodyFileName, err)
		}
		retObj, _, err := unstructured.UnstructuredJSONScheme.Decode(jsonBytes, nil, &unstructured.Unstructured{})
		if err != nil {
			return nil, fmt.Errorf("failed to decode %s: %w", bodyFileName, err)
		}
		kindType = retObj.(*unstructured.Unstructured).GroupVersionKind()
	}

	return &manifestclient.SerializedRequest{
		ActionMetadata: metadata,
		KindType:       kindType,
		Options:        optionsBytes,
		Body:           bodyBytes,
	}, nil
}

// DiffJournals compares two canonicalized mutation journals per controller,
// strictly enforcing CRUD operation order within each controller. An empty
// slice means the journals match exactly.
func DiffJournals(expected, actual []manifestclient.SerializedRequest) []string {
	expCtrlNames, expByCtrl := groupByController(expected)
	actCtrlNames, actByCtrl := groupByController(actual)

	allCtrlSet := make(map[string]struct{}, len(expCtrlNames)+len(actCtrlNames))
	for _, n := range expCtrlNames {
		allCtrlSet[n] = struct{}{}
	}
	for _, n := range actCtrlNames {
		allCtrlSet[n] = struct{}{}
	}
	allCtrls := make([]string, 0, len(allCtrlSet))
	for n := range allCtrlSet {
		allCtrls = append(allCtrls, n)
	}
	sort.Strings(allCtrls)

	var diffs []string
	for _, ctrl := range allCtrls {
		expSteps := expByCtrl[ctrl]
		actSteps := actByCtrl[ctrl]
		diffs = append(diffs, diffControllerSequence(ctrl, expSteps, actSteps)...)
	}
	return diffs
}

func diffControllerSequence(ctrl string, expected, actual []manifestclient.SerializedRequest) []string {
	if len(expected) == len(actual) {
		allEqual := true
		for i := range expected {
			if !expected[i].Equals(&actual[i]) {
				allEqual = false
				break
			}
		}
		if allEqual {
			return nil
		}
	}

	if len(expected) == 0 {
		var diffs []string
		for i, act := range actual {
			diffs = append(diffs, fmt.Sprintf("controller %q step %d: unexpected mutation: %s", ctrl, i+1, formatRequestSummary(act)))
		}
		return diffs
	}
	if len(actual) == 0 {
		var diffs []string
		for i, exp := range expected {
			diffs = append(diffs, fmt.Sprintf("controller %q step %d: missing expected mutation: %s", ctrl, i+1, formatRequestSummary(exp)))
		}
		return diffs
	}

	var diffs []string
	if isSameMultiset(expected, actual) {
		diffs = append(diffs, fmt.Sprintf(
			"controller %q: CRUD operation order changed (same %d mutation(s) in different sequence)",
			ctrl, len(expected),
		))
	}

	commonLen := min(len(expected), len(actual))
	for i := 0; i < commonLen; i++ {
		if expected[i].Equals(&actual[i]) {
			continue
		}
		if expected[i].ActionMetadata == actual[i].ActionMetadata {
			diffs = append(diffs, formatStepPairedDiff(ctrl, i+1, expected[i], actual[i])...)
			continue
		}
		diffs = append(diffs, fmt.Sprintf(
			"controller %q step %d: mismatch:\n  expected: %s\n  actual:   %s",
			ctrl, i+1, formatRequestSummary(expected[i]), formatRequestSummary(actual[i]),
		))
	}

	for i := commonLen; i < len(expected); i++ {
		diffs = append(diffs, fmt.Sprintf("controller %q step %d: missing expected mutation: %s", ctrl, i+1, formatRequestSummary(expected[i])))
	}
	for i := commonLen; i < len(actual); i++ {
		diffs = append(diffs, fmt.Sprintf("controller %q step %d: unexpected mutation: %s", ctrl, i+1, formatRequestSummary(actual[i])))
	}

	return diffs
}

func isSameMultiset(a, b []manifestclient.SerializedRequest) bool {
	if len(a) != len(b) {
		return false
	}
	matched := make([]bool, len(b))
	for i := range a {
		found := false
		for j := range b {
			if matched[j] {
				continue
			}
			if a[i].Equals(&b[j]) {
				matched[j] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func formatStepPairedDiff(ctrl string, step int, exp, act manifestclient.SerializedRequest) []string {
	header := fmt.Sprintf(
		"controller %q step %d (%s, fieldManager=%q)",
		ctrl, step, exp.StringID(), exp.FieldManager,
	)
	var diffs []string
	if exp.KindType != act.KindType {
		diffs = append(diffs, fmt.Sprintf("%s: kind mismatch: expected %s, got %s", header, exp.KindType, act.KindType))
	}
	if !bytes.Equal(exp.Options, act.Options) {
		diffs = append(diffs, fmt.Sprintf("%s: options diff (-expected +actual):\n%s", header, cmp.Diff(string(exp.Options), string(act.Options))))
	}
	if !bytes.Equal(exp.Body, act.Body) {
		diffs = append(diffs, fmt.Sprintf("%s: body diff (-expected +actual):\n%s", header, cmp.Diff(string(exp.Body), string(act.Body))))
	}
	if len(diffs) == 0 {
		diffs = append(diffs, fmt.Sprintf("%s: requests differ unexpectedly", header))
	}
	return diffs
}

func formatRequestSummary(req manifestclient.SerializedRequest) string {
	var parts []string
	parts = append(parts, req.StringID())
	if req.ControllerInstanceName != "" {
		parts = append(parts, fmt.Sprintf("controller=%q", req.ControllerInstanceName))
	}
	if req.FieldManager != "" {
		parts = append(parts, fmt.Sprintf("fieldManager=%q", req.FieldManager))
	}
	if req.PatchType != "" {
		parts = append(parts, fmt.Sprintf("patchType=%q", req.PatchType))
	}
	return strings.Join(parts, " ")
}

func groupByController(requests []manifestclient.SerializedRequest) ([]string, map[string][]manifestclient.SerializedRequest) {
	byCtrl := make(map[string][]manifestclient.SerializedRequest)
	var names []string
	for _, req := range requests {
		ctrl := req.ControllerInstanceName
		if _, exists := byCtrl[ctrl]; !exists {
			names = append(names, ctrl)
		}
		byCtrl[ctrl] = append(byCtrl[ctrl], req)
	}
	sort.Strings(names)
	return names, byCtrl
}

func controllerDirName(controllerInstanceName string) string {
	if controllerInstanceName == "" {
		return unnamedControllerDir
	}
	return sanitizePathComponent(controllerInstanceName)
}

func stepDirName(stepNum int, req manifestclient.SerializedRequest) string {
	group := req.ResourceType.Group
	if group == "" {
		group = "core"
	}
	objName := req.Name + req.GenerateName
	if objName == "" {
		objName = "unnamed"
	}

	parts := []string{
		fmt.Sprintf("%04d", stepNum),
		string(req.Action),
		group,
		req.ResourceType.Resource,
	}
	if req.Namespace != "" {
		parts = append(parts, req.Namespace)
	}
	parts = append(parts, objName)

	return sanitizePathComponent(strings.Join(parts, "-"))
}

func sanitizePathComponent(in string) string {
	s := manifestclient.MakeFilenameGoModSafe(in)
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, string(os.PathSeparator), "-")
	return s
}
