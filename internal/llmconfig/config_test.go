package llmconfig

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const minimalYAML = `
zones:
  work: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://ai-model-router-api.example.internal
    credential:
      secret: api_key
`

func replaceOnce(old, newText string) func(string) string {
	return func(s string) string { return strings.Replace(s, old, newText, 1) }
}

func TestDecodeMinimalValidAndDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Decode([]byte(minimalYAML))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if cfg.Server.Addr != DefaultAddr || cfg.Server.MaxBodyBytes != DefaultMaxBodyBytes {
		t.Fatalf("defaults = %+v", cfg.Server)
	}
	if got := cfg.ZoneList(); len(got) != 1 || got[0] != "work" {
		t.Fatalf("ZoneList = %v", got)
	}
}

func TestDecodeRejectsUnknownKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(string) string
	}{
		{"top-level", func(s string) string { return s + "\nunknown_key: true\n" }},
		{"server", func(s string) string { return "server:\n  bogus: 1\n" + s }},
		{"zone", replaceOnce("work: {}", "work: {extra: 1}")},
		{"credential", replaceOnce("secret: api_key", "secret: api_key\ntimout: 5")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Decode([]byte(tt.mutate(minimalYAML))); err == nil {
				t.Fatal("expected unknown key error")
			}
		})
	}
}

func TestDecodeRejectsUnknownDialect(t *testing.T) {
	t.Parallel()
	_, err := Decode([]byte(strings.Replace(minimalYAML, "anthropiccompat", "bogus", 1)))
	if err == nil || !strings.Contains(err.Error(), "anthropiccompat") {
		t.Fatalf("err = %v, want supported-dialect mention", err)
	}
}

func TestDecodeRejectsCrossZoneAliasAndFallback(t *testing.T) {
	t.Parallel()
	base := `
zones:
  work: {}
  personal: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://ai-model-router-api.example.internal
    credential:
      secret: api_key
  other:
    dialect: anthropiccompat
    zone: personal
    base_url: https://other.example
    credential:
      secret: api_key
aliases:
  work:
    smart:
      target: other/model-x
`
	_, err := Decode([]byte(base))
	if err == nil || !strings.Contains(err.Error(), "cross-zone") {
		t.Fatalf("cross-zone alias err = %v", err)
	}
	fallback := strings.Replace(base, "target: other/model-x", "target: hf/Smart\n      fallbacks: [other/model-x]", 1)
	if _, err := Decode([]byte(fallback)); err == nil || !strings.Contains(err.Error(), "cross-zone") {
		t.Fatalf("cross-zone fallback err = %v", err)
	}
}

func TestDecodeRejectsNonLoopbackHTTPBaseURL(t *testing.T) {
	t.Parallel()
	_, err := Decode([]byte(strings.Replace(minimalYAML, "https://ai-model-router-api.example.internal", "http://example.com", 1)))
	if err == nil {
		t.Fatal("expected error for non-loopback http base_url")
	}
}

func TestDecodeBaseURLValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		baseURL string
		wantErr string
	}{
		{"https", "https://example.com", ""},
		{"https uppercase host port path", "https://EXAMPLE.COM:8443/v1/messages", ""},
		{"https uppercase scheme", "HTTPS://example.com", ""},
		{"query", "https://example.com/v1/messages?x=1", "must not include a query or fragment"},
		{"fragment", "https://example.com/v1/messages#frag", "must not include a query or fragment"},
		{"empty query", "https://example.com?", "must not include a query or fragment"},
		{"empty fragment", "https://example.com#", "must not include a query or fragment"},
		{"http localhost", "http://localhost:8080", ""},
		{"http localhost uppercase", "http://LOCALHOST:8080", ""},
		{"http ipv4 loopback", "http://127.0.0.1:8080", ""},
		{"http ipv6 loopback", "http://[::1]:8080", ""},
		{"http non-loopback", "http://example.com", "loopback"},
		{"http localhost lookalike", "http://evil.localhost", "loopback"},
		{"unsupported scheme", "ftp://example.com", "https"},
		{"relative URL", "/v1/messages", "https"},
		{"empty URL", "", "https"},
		{"empty host", "https://", "host"},
		{"userinfo", "https://user:pass@example.com", "credentials"},
		{"malformed URL", "https://exa mple.com", "not a valid absolute URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := strings.Replace(minimalYAML, "https://ai-model-router-api.example.internal", tt.baseURL, 1)
			_, err := Decode([]byte(data))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Decode: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestDecodeBaseURLValidationDoesNotEchoCredentials(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		baseURL string
	}{
		{"userinfo", "https://user:supersecret@example.com"},
		{"malformed userinfo", "https://user:supersecret@exa mple.com"},
		{"query", "https://example.com/?token=supersecret"},
		{"fragment", "https://example.com/#supersecret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := strings.Replace(minimalYAML, "https://ai-model-router-api.example.internal", tt.baseURL, 1)
			_, err := Decode([]byte(data))
			if err == nil {
				t.Fatal("expected base_url error")
			}
			for _, secret := range []string{"supersecret", "user"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error %q leaked %q from base_url", err.Error(), secret)
				}
			}
		})
	}
}

func TestDecodeRejectsInvalidConfig(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(string) string
		want   string
	}{
		{"no zones", replaceOnce("zones:\n  work: {}", "zones: {}"), "at least one zone"},
		{"invalid zone name", replaceOnce("work: {}", "Work: {}"), "invalid zone"},
		{"default zone undefined", replaceOnce("zones:", "default_zone: personal\nzones:"), "default_zone"},
		{
			"no providers",
			replaceOnce(
				"providers:\n  hf:\n    dialect: anthropiccompat\n    zone: work\n    base_url: https://ai-model-router-api.example.internal\n    credential:\n      secret: api_key\n",
				"providers: {}\n",
			),
			"at least one provider",
		},
		{"provider id contains slash", replaceOnce("\n  hf:\n", "\n  bad/id:\n"), "provider ID"},
		{"provider id empty", replaceOnce("\n  hf:\n", "\n  \"\":\n"), "provider ID"},
		{"provider zone undefined", replaceOnce("    zone: work\n", "    zone: personal\n"), "not defined"},
		{"provider zone empty", replaceOnce("    zone: work\n", ""), "not defined"},
		{"missing dialect", replaceOnce("    dialect: anthropiccompat\n", ""), "anthropiccompat"},
		{"missing secret", replaceOnce("      secret: api_key\n", ""), "credential.secret"},
		{"empty secret", replaceOnce("secret: api_key", "secret: \"\""), "credential.secret"},
		{"negative max body bytes", replaceOnce("zones:", "server:\n  max_body_bytes: -1\nzones:"), "max_body_bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Decode([]byte(tt.mutate(minimalYAML)))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestDecodePreservesExplicitServerConfig(t *testing.T) {
	t.Parallel()
	data := strings.Replace(
		minimalYAML,
		"zones:",
		"server:\n  addr: 127.0.0.1:19092\n  max_body_bytes: 1024\n  gateway_token_file: /tmp/gateway-token\nzones:",
		1,
	)
	cfg, err := Decode([]byte(data))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if cfg.Server.Addr != "127.0.0.1:19092" || cfg.Server.MaxBodyBytes != 1024 || cfg.Server.GatewayTokenFile != "/tmp/gateway-token" {
		t.Fatalf("server = %+v", cfg.Server)
	}
}

func TestDecodeZoneListSortedAndValidAlias(t *testing.T) {
	t.Parallel()
	cfg, err := Decode([]byte(`
default_zone: work
zones:
  work: {}
  personal: {}
  alpha: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://example.com
    credential:
      secret: api_key
aliases:
  work:
    smart:
      target: hf/Smart
      fallbacks: [hf/Fast]
`))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	wantZones := []llmdomain.Zone{"alpha", "personal", "work"}
	if got := cfg.ZoneList(); !slices.Equal(got, wantZones) {
		t.Fatalf("ZoneList = %v, want %v", got, wantZones)
	}
	alias := cfg.Aliases["work"]["smart"]
	if alias.Target != "hf/Smart" || !slices.Equal(alias.Fallbacks, []string{"hf/Fast"}) {
		t.Fatalf("alias = %+v", alias)
	}
}

func TestDecodeRejectsInvalidAliases(t *testing.T) {
	t.Parallel()
	base := `
zones:
  work: {}
  personal: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://ai-model-router-api.example.internal
    credential:
      secret: api_key
  other:
    dialect: anthropiccompat
    zone: personal
    base_url: https://other.example
    credential:
      secret: api_key
`
	tests := []struct {
		name    string
		aliases string
		want    string
	}{
		{"undefined zone", "aliases:\n  missing:\n    smart:\n      target: hf/Smart\n", "undefined zone"},
		{"empty name", "aliases:\n  work:\n    \"\":\n      target: hf/Smart\n", "non-empty"},
		{"name with slash", "aliases:\n  work:\n    smart/x:\n      target: hf/Smart\n", "must not contain"},
		{"invalid target", "aliases:\n  work:\n    smart:\n      target: hf\n", "invalid provider/model target"},
		{
			"invalid fallback",
			"aliases:\n  work:\n    smart:\n      target: hf/Smart\n      fallbacks: [bad]\n",
			"invalid provider/model target",
		},
		{
			"unknown target provider",
			"aliases:\n  work:\n    smart:\n      target: nope/Smart\n",
			"unknown provider",
		},
		{
			"unknown fallback provider",
			"aliases:\n  work:\n    smart:\n      target: hf/Smart\n      fallbacks: [nope/Fast]\n",
			"unknown provider",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Decode([]byte(base + tt.aliases))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestDecodeRejectsTrailingContent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		data string
		want string
	}{
		{"second document", minimalYAML + "\n---\nzones:\n  work: {}\nproviders: {}\n", "trailing"},
		{"malformed trailing document", minimalYAML + "\n---\n- [unclosed\n", "decode llm.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Decode([]byte(tt.data))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestDecodeRejectsEmptyData(t *testing.T) {
	t.Parallel()
	if _, err := Decode(nil); err == nil {
		t.Fatal("empty config should error")
	}
}

func TestLoadMissingAndCorrupt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := Load(filepath.Join(dir, "llm.yaml")); err == nil || !strings.Contains(err.Error(), "llm.yaml not found at") {
		t.Fatalf("missing err = %v", err)
	}
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte(":\n\tnot yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil {
		t.Fatal("corrupt yaml should error")
	}
}

func TestLoadValidFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "llm.yaml")
	if err := os.WriteFile(path, []byte(minimalYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Addr != DefaultAddr || cfg.Server.MaxBodyBytes != DefaultMaxBodyBytes {
		t.Fatalf("defaults = %+v", cfg.Server)
	}
}

func TestLoadReadError(t *testing.T) {
	t.Parallel()
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "read llm.yaml") {
		t.Fatalf("err = %v", err)
	}
}
