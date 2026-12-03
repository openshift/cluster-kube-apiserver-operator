package certrotationcontroller

import (
	"time"

	features "github.com/openshift/api/features"

	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
)

// Durations are the certificate lifetimes and renewal ages shared by the
// legacy cert rotation controller and the certlifecycle controllers.
type Durations struct {
	// Month is the lifetime of routinely rotated certificates. For the
	// development cycle it is sped up 60 times.
	Month time.Duration
	// DevMonth, DevYear and DevTenMonth are for certificates that must not be
	// affected by development cycle rotation.
	DevMonth    time.Duration
	DevYear     time.Duration
	DevTenMonth time.Duration
	// Forever and ForeverRefresh are for certificates that effectively never
	// expire.
	Forever        time.Duration
	ForeverRefresh time.Duration
}

// RotationDurations returns the durations for the given feature gates. The
// FeatureShortCertRotation gate shortens them for testing. featureGates may
// be nil.
func RotationDurations(featureGates featuregates.FeatureGate) Durations {
	rotationDay := 24 * time.Hour
	// for the development cycle, make the rotation 60 times faster (every twelve hours or so).
	// This must be reverted before we ship
	rotationDay = rotationDay / 60

	// Some certificates should not be affected by development cycle rotation
	devRotationExceptionDay := 24 * time.Hour

	d := Durations{
		Month:          30 * rotationDay,
		DevMonth:       30 * devRotationExceptionDay,
		DevYear:        365 * devRotationExceptionDay,
		DevTenMonth:    292 * devRotationExceptionDay,
		Forever:        10 * 365 * 24 * time.Hour,
		ForeverRefresh: 8 * 365 * 24 * time.Hour,
	}

	// Set custom rotation duration when FeatureShortCertRotation is enabled
	if featureGates != nil && featureGates.Enabled(features.FeatureShortCertRotation) {
		d.Month = 2 * time.Hour
		d.DevMonth = d.Month
		d.DevYear = 3 * time.Hour
		d.DevTenMonth = 150 * time.Minute
	}
	return d
}
