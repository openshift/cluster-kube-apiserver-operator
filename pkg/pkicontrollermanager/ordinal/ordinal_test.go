package ordinal

import (
	"math"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParse(t *testing.T) {
	cases := []struct {
		name      string
		defName   string
		objName   string
		wantOrd   int64
		wantMatch bool
	}{
		{name: "zero ordinal", defName: "ns-signer", objName: "ns-signer-0", wantOrd: 0, wantMatch: true},
		{name: "multi-digit ordinal", defName: "ns-signer", objName: "ns-signer-10", wantOrd: 10, wantMatch: true},
		{name: "max int64 ordinal", defName: "ns-signer", objName: "ns-signer-9223372036854775807", wantOrd: math.MaxInt64, wantMatch: true},
		{name: "int64 overflow rejected", defName: "ns-signer", objName: "ns-signer-9223372036854775808", wantMatch: false},
		{name: "empty definitionName rejected", defName: "", objName: "-0", wantMatch: false},
		{name: "exact definitionName without suffix rejected", defName: "ns-signer", objName: "ns-signer", wantMatch: false},
		{name: "prefix collision rejected", defName: "ns-signer", objName: "ns-signer-extra-0", wantMatch: false},
		{name: "leading zero rejected", defName: "ns-signer", objName: "ns-signer-01", wantMatch: false},
		{name: "double zero rejected", defName: "ns-signer", objName: "ns-signer-00", wantMatch: false},
		{name: "negative zero rejected", defName: "ns-signer", objName: "ns-signer--0", wantMatch: false},
		{name: "positive zero rejected", defName: "ns-signer", objName: "ns-signer-+0", wantMatch: false},
		{name: "plus sign rejected", defName: "ns-signer", objName: "ns-signer-+1", wantMatch: false},
		{name: "negative rejected", defName: "ns-signer", objName: "ns-signer--1", wantMatch: false},
		{name: "empty suffix rejected", defName: "ns-signer", objName: "ns-signer-", wantMatch: false},
		{name: "no dash rejected", defName: "ns-signer", objName: "ns-signer0", wantMatch: false},
		{name: "non-numeric suffix rejected", defName: "ns-signer", objName: "ns-signer-abc", wantMatch: false},
		{name: "trailing non-digit rejected", defName: "ns-signer", objName: "ns-signer-1a", wantMatch: false},
		{name: "leading whitespace rejected", defName: "ns-signer", objName: "ns-signer- 1", wantMatch: false},
		{name: "trailing whitespace rejected", defName: "ns-signer", objName: "ns-signer-1 ", wantMatch: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotOrd, gotMatch := Parse(tc.defName, tc.objName)
			if gotMatch != tc.wantMatch || gotOrd != tc.wantOrd {
				t.Fatalf("Parse(%q, %q) = (%d, %v), want (%d, %v)",
					tc.defName, tc.objName, gotOrd, gotMatch, tc.wantOrd, tc.wantMatch)
			}
		})
	}
}

func TestFindLatest(t *testing.T) {
	t.Run("numeric order beats lexicographic order", func(t *testing.T) {
		candidates := []*metav1.ObjectMeta{
			{Name: "def-a-0"},
			{Name: "def-a-10"},
			{Name: "def-a-2"},
			{Name: "def-a-other-99"},
			{Name: "def-b-100"},
		}

		latest, latestOrd := FindLatest("def-a", candidates)
		if latest == nil || latest.Name != "def-a-10" || latestOrd != 10 {
			t.Fatalf("expected (def-a-10, 10), got (%v, %d)", latest, latestOrd)
		}

		if none, ord := FindLatest("def-missing", candidates); none != nil || ord != -1 {
			t.Fatalf("expected (nil, -1) for missing definition, got (%v, %d)", none, ord)
		}
	})

	t.Run("sole zero ordinal distinguished from none found", func(t *testing.T) {
		candidates := []*metav1.ObjectMeta{
			{Name: "def-a-0"},
		}
		latest, latestOrd := FindLatest("def-a", candidates)
		if latest == nil || latest.Name != "def-a-0" || latestOrd != 0 {
			t.Fatalf("expected (def-a-0, 0), got (%v, %d)", latest, latestOrd)
		}
	})

	t.Run("nil and empty candidates", func(t *testing.T) {
		if none, ord := FindLatest[*metav1.ObjectMeta]("def-a", nil); none != nil || ord != -1 {
			t.Fatalf("expected (nil, -1) for nil slice, got (%v, %d)", none, ord)
		}
		if none, ord := FindLatest("def-a", []*metav1.ObjectMeta{}); none != nil || ord != -1 {
			t.Fatalf("expected (nil, -1) for empty slice, got (%v, %d)", none, ord)
		}
	})

	t.Run("all candidates invalid", func(t *testing.T) {
		candidates := []*metav1.ObjectMeta{
			{Name: "def-a-01"},
			{Name: "def-a-custom"},
			{Name: "unrelated"},
		}
		if none, ord := FindLatest("def-a", candidates); none != nil || ord != -1 {
			t.Fatalf("expected (nil, -1) when all candidates invalid, got (%v, %d)", none, ord)
		}
	})

	t.Run("empty definitionName returns none", func(t *testing.T) {
		candidates := []*metav1.ObjectMeta{
			{Name: "-0"},
		}
		if none, ord := FindLatest("", candidates); none != nil || ord != -1 {
			t.Fatalf("expected (nil, -1) for empty definitionName, got (%v, %d)", none, ord)
		}
	})
}

func TestFindLatestMatching(t *testing.T) {
	candidates := []*metav1.ObjectMeta{
		{Name: "def-a-0", Annotations: map[string]string{"tag": "a"}},
		{Name: "def-a-2", Annotations: map[string]string{"tag": "a"}},
		{Name: "def-a-10", Annotations: map[string]string{"tag": "b"}},
		{Name: "def-a-09", Annotations: map[string]string{"tag": "a"}},
	}

	got, ord := FindLatestMatching("def-a", candidates, func(m *metav1.ObjectMeta) bool {
		return m.Annotations["tag"] == "a"
	})
	if got == nil || got.Name != "def-a-2" || ord != 2 {
		t.Fatalf("expected (def-a-2, 2), got (%v, %d)", got, ord)
	}

	zeroMatch, zeroOrd := FindLatestMatching("def-a", candidates[:1], func(m *metav1.ObjectMeta) bool {
		return m.Annotations["tag"] == "a"
	})
	if zeroMatch == nil || zeroMatch.Name != "def-a-0" || zeroOrd != 0 {
		t.Fatalf("expected (def-a-0, 0), got (%v, %d)", zeroMatch, zeroOrd)
	}

	none, noneOrd := FindLatestMatching("def-a", candidates, func(m *metav1.ObjectMeta) bool {
		return m.Annotations["tag"] == "missing"
	})
	if none != nil || noneOrd != -1 {
		t.Fatalf("expected (nil, -1) when predicate matches nothing, got (%v, %d)", none, noneOrd)
	}
}
