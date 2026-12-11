package snapshotjournal

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/openshift/library-go/pkg/manifestclient"
)

const (
	// DefaultCanonicalConditionTime is the fixed timestamp stamped onto
	// status.conditions[*].lastTransitionTime during canonicalization.
	DefaultCanonicalConditionTime = "1970-01-01T00:00:00Z"
)

var (
	coreEventGR = schema.GroupResource{Group: "", Resource: "events"}
	eventV1GR   = schema.GroupResource{Group: "events.k8s.io", Resource: "events"}
)

// CanonicalizeOptions controls how recorded mutation journals are filtered and
// normalized prior to golden comparison.
type CanonicalizeOptions struct {
	// DropDryRun discards requests whose serialized options specify a non-empty dryRun list.
	DropDryRun bool
	// DropEvents discards writes to core/v1 or events.k8s.io events.
	DropEvents bool
	// NormalizeConditionTransitions replaces status.conditions[*].lastTransitionTime
	// with CanonicalConditionTime on runtime object bodies.
	NormalizeConditionTransitions bool
	// CanonicalConditionTime is the replacement timestamp used when
	// NormalizeConditionTransitions is true. Defaults to DefaultCanonicalConditionTime.
	CanonicalConditionTime string
	// ExtraNormalizers runs optional controller- or operator-specific normalizers
	// after built-in normalization.
	ExtraNormalizers []func(*manifestclient.SerializedRequest) error
}

// DefaultCanonicalizeOptions returns the standard canonicalization policy.
func DefaultCanonicalizeOptions() CanonicalizeOptions {
	return CanonicalizeOptions{
		DropDryRun:                    true,
		DropEvents:                    true,
		NormalizeConditionTransitions: true,
		CanonicalConditionTime:        DefaultCanonicalConditionTime,
	}
}

type orderedEntry struct {
	hasRequestNumber bool
	requestNumber    int
	originalIndex    int
	req              manifestclient.SerializedRequest
}

// Canonicalize restores chronological capture order from manifestclient's
// TrackedSerializedRequest.RequestNumber (undoing AllActionsTracker's
// map-iteration scrambling across actions), drops non-contract noise,
// normalizes volatile timestamps, and groups entries canonically by
// ControllerInstanceName while preserving each controller's exact CRUD
// operation sequence.
func Canonicalize(requests []manifestclient.SerializedRequestish, opts CanonicalizeOptions) ([]manifestclient.SerializedRequest, error) {
	canonicalTime := opts.CanonicalConditionTime
	if canonicalTime == "" {
		canonicalTime = DefaultCanonicalConditionTime
	}

	entries := make([]orderedEntry, 0, len(requests))
	for i, raw := range requests {
		if raw == nil {
			continue
		}
		entry := orderedEntry{
			originalIndex: i,
			req:           raw.GetSerializedRequest().DeepCopy().(manifestclient.SerializedRequest),
		}
		switch typed := raw.(type) {
		case manifestclient.TrackedSerializedRequest:
			entry.hasRequestNumber = true
			entry.requestNumber = typed.RequestNumber
		case *manifestclient.TrackedSerializedRequest:
			if typed != nil {
				entry.hasRequestNumber = true
				entry.requestNumber = typed.RequestNumber
			}
		}
		entries = append(entries, entry)
	}

	// Restore exact wire sequence whenever requests come from manifestclient's
	// tracker (whose AllRequests() iterates a map keyed by Action).
	slices.SortStableFunc(entries, func(a, b orderedEntry) int {
		if a.hasRequestNumber && b.hasRequestNumber {
			return cmp.Compare(a.requestNumber, b.requestNumber)
		}
		return cmp.Compare(a.originalIndex, b.originalIndex)
	})

	out := make([]manifestclient.SerializedRequest, 0, len(entries))
	for _, entry := range entries {
		req := entry.req

		if opts.DropDryRun && isDryRunRequest(&req) {
			continue
		}
		if opts.DropEvents && isEventRequest(&req) {
			continue
		}
		if opts.NormalizeConditionTransitions {
			if err := normalizeConditionTransitionTimes(&req, canonicalTime); err != nil {
				return nil, fmt.Errorf("failed to normalize condition timestamps for %s: %w", req.StringID(), err)
			}
		}
		for _, normalizer := range opts.ExtraNormalizers {
			if normalizer == nil {
				continue
			}
			if err := normalizer(&req); err != nil {
				return nil, fmt.Errorf("extra normalizer failed for %s: %w", req.StringID(), err)
			}
		}

		out = append(out, req)
	}

	// Group by controller instance name while strictly preserving chronological
	// CRUD order within each controller.
	slices.SortStableFunc(out, func(a, b manifestclient.SerializedRequest) int {
		return strings.Compare(a.ControllerInstanceName, b.ControllerInstanceName)
	})

	return out, nil
}

func isDryRunRequest(req *manifestclient.SerializedRequest) bool {
	if len(req.Options) == 0 {
		return false
	}
	var opts struct {
		DryRun []string `json:"dryRun"`
	}
	if err := yaml.Unmarshal(req.Options, &opts); err != nil {
		return false
	}
	return len(opts.DryRun) > 0
}

func isEventRequest(req *manifestclient.SerializedRequest) bool {
	gr := req.ResourceType.GroupResource()
	return gr == coreEventGR || gr == eventV1GR
}

func normalizeConditionTransitionTimes(req *manifestclient.SerializedRequest, canonicalTime string) error {
	if len(req.Body) == 0 {
		return nil
	}
	if req.Action == manifestclient.ActionPatch || req.Action == manifestclient.ActionPatchStatus {
		return nil
	}

	var obj map[string]any
	if err := yaml.Unmarshal(req.Body, &obj); err != nil {
		// Not a YAML object map; leave untouched.
		return nil
	}
	statusRaw, ok := obj["status"]
	if !ok {
		return nil
	}
	statusMap, ok := statusRaw.(map[string]any)
	if !ok {
		return nil
	}
	conditionsRaw, ok := statusMap["conditions"]
	if !ok {
		return nil
	}
	conditions, ok := conditionsRaw.([]any)
	if !ok {
		return nil
	}

	modified := false
	for _, entry := range conditions {
		condMap, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if existing, exists := condMap["lastTransitionTime"]; exists && existing != canonicalTime {
			condMap["lastTransitionTime"] = canonicalTime
			modified = true
		}
	}
	if !modified {
		return nil
	}

	marshaled, err := yaml.Marshal(obj)
	if err != nil {
		return err
	}
	req.Body = marshaled
	return nil
}
