package snapshotjournal

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/openshift/library-go/pkg/manifestclient"
)

const (
	// DefaultNormalizedConditionTime is the fixed timestamp stamped onto
	// status.conditions[*].lastTransitionTime by NormalizeConditionTransitions
	// when no custom timestamp is specified.
	DefaultNormalizedConditionTime = "1970-01-01T00:00:00Z"
)

// DropRequest is a sentinel value returned by a Normalizer to omit a request
// from the normalized journal. It is not treated as an error by Normalize.
var DropRequest = errors.New("drop request")

// Normalizer transforms or filters a single serialized request during
// normalization. Returning DropRequest omits the request from the journal
// and skips any remaining normalizers for that request. Any other non-nil
// error aborts normalization.
type Normalizer func(req *manifestclient.SerializedRequest) error

var (
	coreEventGR = schema.GroupResource{Group: "", Resource: "events"}
	eventV1GR   = schema.GroupResource{Group: "events.k8s.io", Resource: "events"}
)

// DefaultNormalizers returns the standard normalizer pipeline applied when
// Scenario.Normalizers is nil.
func DefaultNormalizers() []Normalizer {
	return []Normalizer{
		DropDryRun,
		DropEvents,
	}
}

// DropDryRun is a Normalizer that omits requests whose serialized options
// specify a non-empty dryRun list.
func DropDryRun(req *manifestclient.SerializedRequest) error {
	if isDryRunRequest(req) {
		return DropRequest
	}
	return nil
}

// DropEvents is a Normalizer that omits writes to core/v1 or events.k8s.io
// events resources.
func DropEvents(req *manifestclient.SerializedRequest) error {
	if isEventRequest(req) {
		return DropRequest
	}
	return nil
}

// NormalizeConditionTransitions returns a Normalizer that replaces
// status.conditions[*].lastTransitionTime on non-patch runtime object bodies
// with normalizedTime (defaulting to DefaultNormalizedConditionTime when empty).
// Use this for controllers that call time.Now() when setting condition timestamps;
// omit it for clock-injected controllers so golden diffs still verify that
// unchanged conditions preserve their existing lastTransitionTime.
func NormalizeConditionTransitions(normalizedTime string) Normalizer {
	if normalizedTime == "" {
		normalizedTime = DefaultNormalizedConditionTime
	}
	return func(req *manifestclient.SerializedRequest) error {
		return normalizeConditionTransitionTimes(req, normalizedTime)
	}
}

type orderedEntry struct {
	hasRequestNumber bool
	requestNumber    int
	originalIndex    int
	req              manifestclient.SerializedRequest
}

// Normalize restores chronological capture order from manifestclient's
// TrackedSerializedRequest.RequestNumber (undoing AllActionsTracker's
// map-iteration scrambling across actions), runs normalizers in order against
// each request (omitting any request for which a normalizer returns
// DropRequest), and groups surviving entries deterministically by
// ControllerInstanceName while preserving each controller's exact CRUD
// operation sequence.
func Normalize(requests []manifestclient.SerializedRequestish, normalizers ...Normalizer) ([]manifestclient.SerializedRequest, error) {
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

		dropped := false
		for _, normalizer := range normalizers {
			if normalizer == nil {
				continue
			}
			err := normalizer(&req)
			if errors.Is(err, DropRequest) {
				dropped = true
				break
			}
			if err != nil {
				return nil, fmt.Errorf("normalizer failed for %s: %w", req.StringID(), err)
			}
		}
		if dropped {
			continue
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

func normalizeConditionTransitionTimes(req *manifestclient.SerializedRequest, normalizedTime string) error {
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
		if existing, exists := condMap["lastTransitionTime"]; exists && existing != normalizedTime {
			condMap["lastTransitionTime"] = normalizedTime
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
