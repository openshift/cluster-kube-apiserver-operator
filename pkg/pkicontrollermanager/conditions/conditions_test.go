package conditions

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestApplyConfigurationTransitionTime(t *testing.T) {
	earlier := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 1, 2, 12, 30, 45, 987654321, time.FixedZone("EST", -5*3600))
	wantNow := metav1.NewTime(now.UTC().Truncate(time.Second))

	t.Run("new condition stamps truncated UTC now and omits observedGeneration", func(t *testing.T) {
		got := ApplyConfiguration(nil, metav1.Condition{
			Type:    SecretValid,
			Status:  metav1.ConditionTrue,
			Reason:  ReasonValid,
			Message: "ok",
		}, now)
		if got.LastTransitionTime == nil || !got.LastTransitionTime.Equal(&wantNow) {
			t.Fatalf("got LastTransitionTime %v, want %v", got.LastTransitionTime, wantNow)
		}
		if got.ObservedGeneration != nil {
			t.Fatalf("expected nil ObservedGeneration, got %d", *got.ObservedGeneration)
		}
	})

	t.Run("same status preserves existing transition time", func(t *testing.T) {
		existing := []metav1.Condition{{
			Type:               SecretValid,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonSecretNotFound,
			Message:            "old",
			LastTransitionTime: metav1.NewTime(earlier),
		}}
		got := ApplyConfiguration(existing, metav1.Condition{
			Type:    SecretValid,
			Status:  metav1.ConditionFalse,
			Reason:  ReasonInvalidCertificateData,
			Message: "new",
		}, now)
		wantEarlier := metav1.NewTime(earlier)
		if got.LastTransitionTime == nil || !got.LastTransitionTime.Equal(&wantEarlier) {
			t.Fatalf("got LastTransitionTime %v, want preserved %v", got.LastTransitionTime, wantEarlier)
		}
	})

	t.Run("status change updates transition time", func(t *testing.T) {
		existing := []metav1.Condition{{
			Type:               SecretValid,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonSecretNotFound,
			LastTransitionTime: metav1.NewTime(earlier),
		}}
		got := ApplyConfiguration(existing, metav1.Condition{
			Type:    SecretValid,
			Status:  metav1.ConditionTrue,
			Reason:  ReasonValid,
			Message: "ok",
		}, now)
		if got.LastTransitionTime == nil || !got.LastTransitionTime.Equal(&wantNow) {
			t.Fatalf("got LastTransitionTime %v, want %v", got.LastTransitionTime, wantNow)
		}
	})

	t.Run("same status with zero existing transition time stamps now", func(t *testing.T) {
		existing := []metav1.Condition{{
			Type:   SecretValid,
			Status: metav1.ConditionTrue,
			Reason: ReasonValid,
		}}
		got := ApplyConfiguration(existing, metav1.Condition{
			Type:    SecretValid,
			Status:  metav1.ConditionTrue,
			Reason:  ReasonValid,
			Message: "ok",
		}, now)
		if got.LastTransitionTime == nil || !got.LastTransitionTime.Equal(&wantNow) {
			t.Fatalf("got LastTransitionTime %v, want %v", got.LastTransitionTime, wantNow)
		}
	})
}

func TestHasWithReason(t *testing.T) {
	existing := []metav1.Condition{
		{Type: IssuerVerified, Status: metav1.ConditionTrue, Reason: ReasonSelfSigned},
	}
	if !HasWithReason(existing, IssuerVerified, metav1.ConditionTrue, ReasonSelfSigned) {
		t.Fatalf("expected match for IssuerVerified=True (SelfSigned)")
	}
	if HasWithReason(existing, IssuerVerified, metav1.ConditionTrue, ReasonVerified) {
		t.Fatalf("unexpected match for different reason")
	}
	if HasWithReason(existing, IssuerVerified, metav1.ConditionFalse, ReasonSelfSigned) {
		t.Fatalf("unexpected match for different status")
	}
	if HasWithReason(existing, IssuerResolved, metav1.ConditionTrue, ReasonSelfSigned) {
		t.Fatalf("unexpected match for absent type")
	}
}
