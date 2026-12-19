package ordinal

import (
	"fmt"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CreateError distinguishes an informer lagging behind a successful create from
// a name occupied by another definition. Neither case consumes the ordinal.
func CreateError[T metav1.Object](err error, name, definition string, getCached func(string) (T, error), definitionNameOf func(T) string) error {
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	obj, cacheErr := getCached(name)
	switch {
	case apierrors.IsNotFound(cacheErr):
		return nil // Wait for the instance watch.
	case cacheErr != nil:
		return cacheErr
	case definitionNameOf(obj) == definition:
		return nil // The cache caught up during this sync.
	default:
		return fmt.Errorf("name %q is occupied by an instance not associated with definition %q: %w", name, definition, err)
	}
}

// Parse reports whether objName has the exact form "{definitionName}-{N}",
// where definitionName is non-empty and N is a non-negative base-10 int64 in
// canonical decimal form (strconv.FormatInt(n, 10) == N, rejecting leading
// zeros such as "01" or "00", explicit signs such as "+1" or "-0", and empty,
// overflowing, whitespace, or non-numeric suffixes).
// Returns (N, true) on match, or (0, false) otherwise.
func Parse(definitionName, objName string) (int64, bool) {
	if definitionName == "" {
		return 0, false
	}
	prefix := definitionName + "-"
	if !strings.HasPrefix(objName, prefix) {
		return 0, false
	}
	suffix := strings.TrimPrefix(objName, prefix)
	if suffix == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	if strconv.FormatInt(n, 10) != suffix {
		return 0, false
	}
	return n, true
}

// FindLatest returns the candidate whose name parses via Parse(definitionName, ...)
// with the numerically greatest ordinal, together with that ordinal.
// Returns (zero, -1) if no candidate has a matching name.
func FindLatest[T metav1.Object](definitionName string, candidates []T) (T, int64) {
	return FindLatestMatching(definitionName, candidates, nil)
}

// FindLatestMatching returns the candidate satisfying match (all candidates if
// match is nil) whose name parses via Parse(definitionName, ...) with the
// numerically greatest ordinal, together with that ordinal.
// Returns (zero, -1) if no candidate matches.
func FindLatestMatching[T metav1.Object](definitionName string, candidates []T, match func(T) bool) (T, int64) {
	var best T
	var bestOrdinal int64 = -1

	for _, candidate := range candidates {
		if match != nil && !match(candidate) {
			continue
		}
		n, ok := Parse(definitionName, candidate.GetName())
		if !ok {
			continue
		}
		if bestOrdinal < 0 || n > bestOrdinal {
			best = candidate
			bestOrdinal = n
		}
	}
	return best, bestOrdinal
}
