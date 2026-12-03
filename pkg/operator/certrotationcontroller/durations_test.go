package certrotationcontroller

import (
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	features "github.com/openshift/api/features"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
)

func TestRotationDurations(t *testing.T) {
	testCases := []struct {
		name     string
		gate     featuregates.FeatureGate
		expected Durations
	}{
		{
			name: "nil feature gate uses defaults",
			gate: nil,
			expected: Durations{
				Month:          12 * time.Hour,
				DevMonth:       720 * time.Hour,
				DevYear:        8760 * time.Hour,
				DevTenMonth:    7008 * time.Hour,
				Forever:        87600 * time.Hour,
				ForeverRefresh: 70080 * time.Hour,
			},
		},
		{
			name: "short cert rotation disabled uses defaults",
			gate: featuregates.NewFeatureGate(nil, []configv1.FeatureGateName{features.FeatureShortCertRotation}),
			expected: Durations{
				Month:          12 * time.Hour,
				DevMonth:       720 * time.Hour,
				DevYear:        8760 * time.Hour,
				DevTenMonth:    7008 * time.Hour,
				Forever:        87600 * time.Hour,
				ForeverRefresh: 70080 * time.Hour,
			},
		},
		{
			name: "short cert rotation enabled",
			gate: featuregates.NewFeatureGate([]configv1.FeatureGateName{features.FeatureShortCertRotation}, nil),
			expected: Durations{
				Month:          2 * time.Hour,
				DevMonth:       2 * time.Hour,
				DevYear:        3 * time.Hour,
				DevTenMonth:    150 * time.Minute,
				Forever:        87600 * time.Hour,
				ForeverRefresh: 70080 * time.Hour,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := RotationDurations(tc.gate)
			if actual != tc.expected {
				t.Errorf("expected %+v, got %+v", tc.expected, actual)
			}
		})
	}
}
