package githubcopilot

import (
	"strings"
	"testing"
)

func TestEndpointValidation(t *testing.T) {
	t.Parallel()

	valid := []struct {
		name       string
		raw        string
		githubHost string
		want       string
	}{
		{
			name:       "default copilot host",
			raw:        "https://api.githubcopilot.com",
			githubHost: "github.com",
			want:       "https://api.githubcopilot.com",
		},
		{
			name:       "copilot subdomain",
			raw:        "https://api.individual.githubcopilot.com",
			githubHost: "github.com",
			want:       "https://api.individual.githubcopilot.com",
		},
		{
			name:       "trailing slash trimmed",
			raw:        "https://api.githubcopilot.com/",
			githubHost: "github.com",
			want:       "https://api.githubcopilot.com",
		},
		{
			name:       "path trailing slash trimmed",
			raw:        "https://api.githubcopilot.com/v1/",
			githubHost: "github.com",
			want:       "https://api.githubcopilot.com/v1",
		},
		{
			name:       "explicit 443 port allowed",
			raw:        "https://api.githubcopilot.com:443",
			githubHost: "github.com",
			want:       "https://api.githubcopilot.com",
		},
		{
			name:       "ghe endpoint",
			raw:        "https://copilot-api.acme.ghe.com",
			githubHost: "acme.ghe.com",
			want:       "https://copilot-api.acme.ghe.com",
		},
		{
			name:       "ghe endpoint path",
			raw:        "https://copilot-api.acme.ghe.com/api/",
			githubHost: "acme.ghe.com",
			want:       "https://copilot-api.acme.ghe.com/api",
		},
	}

	for _, tc := range valid {
		t.Run("valid "+tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := validateEndpointAPI(tc.raw, tc.githubHost)
			if err != nil {
				t.Fatalf("validateEndpointAPI(%q, %q) error = %v, want nil", tc.raw, tc.githubHost, err)
			}
			if got != tc.want {
				t.Errorf("validateEndpointAPI(%q, %q) = %q, want %q", tc.raw, tc.githubHost, got, tc.want)
			}
		})
	}

	invalid := []struct {
		name       string
		raw        string
		githubHost string
	}{
		{name: "userinfo", raw: "https://user:pass@api.githubcopilot.com", githubHost: "github.com"},
		{name: "ip literal", raw: "https://127.0.0.1", githubHost: "github.com"},
		{name: "ipv6 literal", raw: "https://[::1]", githubHost: "github.com"},
		{name: "http scheme", raw: "http://api.githubcopilot.com", githubHost: "github.com"},
		{name: "non 443 port", raw: "https://api.githubcopilot.com:8443", githubHost: "github.com"},
		{name: "evil suffix", raw: "https://evilgithubcopilot.com", githubHost: "github.com"},
		{name: "bare githubcopilot", raw: "https://githubcopilot.com", githubHost: "github.com"},
		{name: "wrong ghe tenant", raw: "https://copilot-api.other.ghe.com", githubHost: "acme.ghe.com"},
		{name: "ghe wrong host prefix", raw: "https://api.acme.ghe.com", githubHost: "acme.ghe.com"},
		{name: "ghe endpoint with github host", raw: "https://copilot-api.acme.ghe.com", githubHost: "github.com"},
		{name: "githubcopilot endpoint with ghe host", raw: "https://api.githubcopilot.com", githubHost: "acme.ghe.com"},
		{name: "query", raw: "https://api.githubcopilot.com?x=1", githubHost: "github.com"},
		{name: "empty query", raw: "https://api.githubcopilot.com?", githubHost: "github.com"},
		{name: "fragment", raw: "https://api.githubcopilot.com#frag", githubHost: "github.com"},
		{name: "empty", raw: "", githubHost: "github.com"},
		{name: "missing host", raw: "https:///v1", githubHost: "github.com"},
		{name: "invalid config host", raw: "https://copilot-api.acme.ghe.com", githubHost: "evil.com"},
		{name: "trailing dot host", raw: "https://api.githubcopilot.com.", githubHost: "github.com"},
		{name: "suffix trick", raw: "https://api.githubcopilot.com.evil.com", githubHost: "github.com"},
		{name: "leading dot host", raw: "https://.githubcopilot.com", githubHost: "github.com"},
		{name: "empty label host", raw: "https://api..githubcopilot.com", githubHost: "github.com"},
		{name: "unparseable", raw: "://bad", githubHost: "github.com"},
	}

	for _, tc := range invalid {
		t.Run("invalid "+tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := validateEndpointAPI(tc.raw, tc.githubHost)
			if err == nil {
				t.Fatalf("validateEndpointAPI(%q, %q) = %q, nil; want error", tc.raw, tc.githubHost, got)
			}
			if got != "" {
				t.Errorf("validateEndpointAPI error result = %q, want empty", got)
			}
			if tc.raw != "" && strings.Contains(err.Error(), tc.raw) {
				t.Errorf("error %q echoed raw URL %q", err.Error(), tc.raw)
			}
			if strings.Contains(err.Error(), "pass") {
				t.Errorf("error %q echoed credentials", err.Error())
			}
			if !strings.HasPrefix(err.Error(), "githubcopilot: ") {
				t.Errorf("error %q lacks package prefix", err.Error())
			}
		})
	}
}
