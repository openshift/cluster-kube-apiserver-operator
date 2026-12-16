package snapshotjournal

import (
	"bytes"
	"flag"
	"fmt"
	"sort"
	"strings"

	"github.com/google/go-cmp/cmp"

	"github.com/openshift/library-go/pkg/manifestclient"
)

var updateGolden = flag.Bool("update", false, "update snapshot-and-journal scenario archives (.mime)")

// UpdateGoldenEnabled reports whether golden regeneration was requested via -update.
func UpdateGoldenEnabled() bool {
	return *updateGolden
}

// DiffJournals compares two normalized mutation journals per controller,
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
