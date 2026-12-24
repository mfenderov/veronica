package osutil

import "testing"

func TestBrowserCommand(t *testing.T) {
	t.Parallel()
	cases := []struct {
		goos    string
		wantBin string
	}{
		{"darwin", "open"},
		{"windows", "rundll32"},
		{"linux", "xdg-open"},
	}
	for _, tc := range cases {
		bin, args := BrowserCommand(tc.goos, "https://example.com")
		if bin != tc.wantBin || len(args) == 0 {
			t.Errorf("BrowserCommand(%s) = %q %v, want %q + args", tc.goos, bin, args, tc.wantBin)
		}
	}
}

func TestOpenBrowserRejectsDashURL(t *testing.T) {
	t.Parallel()
	if err := OpenBrowser(t.Context(), "--gpu-launcher=evil"); err == nil {
		t.Fatal("expected error for dash-prefixed URL")
	}
}
