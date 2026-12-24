package httpkit

import "testing"

func TestSanitizeHeaderValue(t *testing.T) {
	t.Parallel()
	if got := SanitizeHeaderValue("Bearer a\r\nX-Injected: b\n"); got != "Bearer aX-Injected: b" {
		t.Fatalf("SanitizeHeaderValue = %q", got)
	}
}

func TestSanitizeHeaderValueCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "Bearer token", "Bearer token"},
		{"empty", "", ""},
		{"cr only", "a\rb", "ab"},
		{"lf only", "a\nb", "ab"},
		{"tabs preserved", "a\tb", "a\tb"},
	}
	for _, tc := range cases {
		if got := SanitizeHeaderValue(tc.in); got != tc.want {
			t.Errorf("%s: SanitizeHeaderValue(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}
