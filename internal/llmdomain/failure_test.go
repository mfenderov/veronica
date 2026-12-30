package llmdomain

import "testing"

func TestPolicyFor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		class            FailureClass
		retrySame        bool
		sameZoneFallback bool
		cooldown         CooldownKind
		modelScoped      bool
	}{
		{FailureTransient, true, true, "", false},
		{FailureRateLimit, false, true, CooldownKindRateLimit, false},
		{FailureModelUnsupported, false, true, CooldownKindModelUnsupported, true},
		{FailureAuthExpired, true, false, "", false},
		{FailureAuthInvalid, false, false, CooldownKindLapsed, false},
		{FailureRestricted, false, false, CooldownKindRestrictedHold, false},
		{FailureCallerFault, false, false, "", false},
		{FailureStreamTruncated, false, false, "", false},
		{FailureIdleTimeout, false, false, "", false},
		{FailureClientCanceled, false, false, "", false},
	}
	for _, tc := range cases {
		got := PolicyFor(tc.class)
		if got.RetrySame != tc.retrySame || got.SameZoneFallback != tc.sameZoneFallback ||
			got.Cooldown != tc.cooldown || got.ModelScopedCooldown != tc.modelScoped {
			t.Errorf("PolicyFor(%q) = %+v, want retry=%v fallback=%v cooldown=%q model=%v",
				tc.class, got, tc.retrySame, tc.sameZoneFallback, tc.cooldown, tc.modelScoped)
		}
	}
}
