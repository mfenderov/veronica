package envclean

import (
	"slices"
	"testing"
)

func TestWellFormed(t *testing.T) {
	t.Parallel()
	in := []string{"PATH=/bin", "hains/MacSec/libesafenet.dylib", "", "=C:=C:\\x", "EMPTY=", "A=b=c"}
	want := []string{"PATH=/bin", "=C:=C:\\x", "EMPTY=", "A=b=c"}
	if got := WellFormed(in); !slices.Equal(got, want) {
		t.Fatalf("WellFormed(%q) = %q, want %q", in, got, want)
	}
}

func TestWellFormedDoesNotMutateInput(t *testing.T) {
	t.Parallel()
	in := []string{"BROKEN", "HOME=/tmp"}
	_ = WellFormed(in)
	if !slices.Equal(in, []string{"BROKEN", "HOME=/tmp"}) {
		t.Fatalf("input mutated: %q", in)
	}
}
