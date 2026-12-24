package llmdomain

import (
	"errors"
	"testing"
)

func TestZoneValidate(t *testing.T) {
	t.Parallel()
	for _, ok := range []Zone{"work", "personal", "team-1", "a_b"} {
		if err := ok.Validate(); err != nil {
			t.Errorf("Zone(%q).Validate() = %v, want nil", ok, err)
		}
	}
	for _, bad := range []Zone{"", "Work", "bad zone", "../x"} {
		if err := bad.Validate(); err == nil {
			t.Errorf("Zone(%q).Validate() = nil, want error", bad)
		}
	}
}

func TestZoneValidateWrapsErrInvalidZone(t *testing.T) {
	t.Parallel()
	if err := Zone("Bad Zone").Validate(); !errors.Is(err, ErrInvalidZone) {
		t.Fatalf("Zone.Validate() error = %v, want ErrInvalidZone", err)
	}
}
