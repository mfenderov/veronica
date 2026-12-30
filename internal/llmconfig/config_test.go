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

func TestDecodeOpenCodeGoDefaults(t *testing.T) {
	t.Parallel()
	if DefaultOpenCodeGoBaseURL != "https://opencode.ai/inference/go/anthropic" {
		t.Fatalf("DefaultOpenCodeGoBaseURL = %q", DefaultOpenCodeGoBaseURL)
	}
	cfg, err := Decode([]byte(`
zones:
  work: {}
providers:
  oc:
    dialect: opencodego
    zone: work
    credential:
      secret: api_key
`))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	provider := cfg.Providers["oc"]
	if provider.BaseURL != DefaultOpenCodeGoBaseURL {
		t.Fatalf("base_url = %q, want %q", provider.BaseURL, DefaultOpenCodeGoBaseURL)
	}
	if provider.FetchMetadata {
		t.Fatal("fetch_metadata = true, want default false")
	}
}

func TestDecodeOpenCodeGoCredentialCommand(t *testing.T) {
	t.Parallel()
	const allow = "allowed_credential_commands: [\"/usr/local/bin/oc\"]\n"
	tests := []struct {
		name     string
		allow    string
		cred     string
		wantErr  string
		forbid   string
		wantArgs []string
	}{
		{
			name:     "allowlisted command",
			allow:    allow,
			cred:     "      command: [\"/usr/local/bin/oc\", \"--credential\"]\n",
			wantArgs: []string{"/usr/local/bin/oc", "--credential"},
		},
		{
			name:    "command not in allowlist",
			allow:   allow,
			cred:    "      command: [\"/usr/bin/other\"]\n",
			wantErr: "allowlist",
			forbid:  "/usr/bin/other",
		},
		{
			name:    "empty allowlist",
			allow:   "allowed_credential_commands: []\n",
			cred:    "      command: [\"/usr/local/bin/oc\"]\n",
			wantErr: "allowlist",
			forbid:  "/usr/local/bin/oc",
		},
		{
			name:    "missing allowlist",
			cred:    "      command: [\"/usr/local/bin/oc\"]\n",
			wantErr: "allowlist",
			forbid:  "/usr/local/bin/oc",
		},
		{
			name:    "secret and command",
			allow:   allow,
			cred:    "      secret: api_key\n      command: [\"/usr/local/bin/oc\"]\n",
			wantErr: "exactly one",
		},
		{
			name:    "neither secret nor command",
			cred:    "      secret: \"\"\n",
			wantErr: "exactly one",
		},
		{
			name:    "empty argv0",
			allow:   allow,
			cred:    "      command: [\"\"]\n",
			wantErr: "command[0]",
		},
		{
			name:    "carriage return in arg",
			allow:   allow,
			cred:    "      command: [\"/usr/local/bin/oc\", \"bad\\rarg\"]\n",
			wantErr: "NUL, CR, or LF",
			forbid:  "bad",
		},
		{
			name:    "line feed in arg",
			allow:   allow,
			cred:    "      command: [\"/usr/local/bin/oc\", \"bad\\narg\"]\n",
			wantErr: "NUL, CR, or LF",
			forbid:  "bad",
		},
		{
			name:    "nul in arg",
			allow:   allow,
			cred:    "      command: [\"/usr/local/bin/oc\", \"bad\\0arg\"]\n",
			wantErr: "NUL, CR, or LF",
			forbid:  "bad",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := tt.allow + "zones:\n  work: {}\nproviders:\n  oc:\n    dialect: opencodego\n    zone: work\n    credential:\n" + tt.cred
			cfg, err := Decode([]byte(data))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want error containing %q", err, tt.wantErr)
				}
				if tt.forbid != "" && strings.Contains(err.Error(), tt.forbid) {
					t.Fatalf("err = %v, must not echo command args", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			got := cfg.Providers["oc"].Credential
			if !slices.Equal(got.Command, tt.wantArgs) || got.Secret != "" {
				t.Fatalf("credential = %+v, want command %v", got, tt.wantArgs)
			}
		})
	}
}

func TestDecodeOpenCodeGoRejectsOAuth(t *testing.T) {
	t.Parallel()
	_, err := Decode([]byte(`
zones:
  work: {}
providers:
  oc:
    dialect: opencodego
    zone: work
    credential:
      secret: api_key
    oauth:
      client_id: x
`))
	if err == nil || !strings.Contains(err.Error(), "oauth") {
		t.Fatalf("err = %v, want oauth rejection", err)
	}
}

func TestDecodeOpenCodeGoRejectsInvalidBaseURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		baseURL string
	}{
		{"non-loopback http", "http://example.com"},
		{"userinfo", "https://user:secret@opencode.ai/inference/go/anthropic"},
		{"query", "https://opencode.ai/inference/go/anthropic?token=secret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := "zones:\n  work: {}\nproviders:\n  oc:\n    dialect: opencodego\n    zone: work\n    base_url: " + tt.baseURL + "\n    credential:\n      secret: api_key\n"
			_, err := Decode([]byte(data))
			if err == nil {
				t.Fatal("expected base_url error")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("err = %v leaked base_url credentials", err)
			}
		})
	}
}

func TestDecodeOpenCodeGoFetchMetadataGate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		baseURL       string
		fetchMetadata bool
		wantErr       string
	}{
		{"default with fetch_metadata", "", true, ""},
		{"trailing slash default with fetch_metadata", "    base_url: https://opencode.ai/inference/go/anthropic/\n", true, ""},
		{"custom with fetch_metadata", "    base_url: https://example.com\n", true, "fetch_metadata"},
		{"custom without fetch_metadata", "    base_url: https://example.com\n", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fetchLine := "    fetch_metadata: false\n"
			if tt.fetchMetadata {
				fetchLine = "    fetch_metadata: true\n"
			}
			data := "zones:\n  work: {}\nproviders:\n  oc:\n    dialect: opencodego\n    zone: work\n" +
				tt.baseURL + fetchLine + "    credential:\n      secret: api_key\n"
			cfg, err := Decode([]byte(data))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want error containing %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "example.com") {
					t.Fatalf("err = %v must not echo base_url", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if cfg.Providers["oc"].FetchMetadata != tt.fetchMetadata {
				t.Fatalf("fetch_metadata = %v, want %v", cfg.Providers["oc"].FetchMetadata, tt.fetchMetadata)
			}
		})
	}
}

func TestDecodeGitHubCopilot(t *testing.T) {
	t.Parallel()
	if DefaultGitHubBaseURL != "https://github.com" {
		t.Fatalf("DefaultGitHubBaseURL = %q", DefaultGitHubBaseURL)
	}
	const base = `
zones:
  work: {}
providers:
  copilot:
    dialect: githubcopilot
    zone: work
`
	const secret = "    credential:\n      secret: api_key\n"
	tests := []struct {
		name     string
		prefix   string
		provider string
		wantErr  string
		forbid   string
		check    func(*testing.T, ProviderConfig)
	}{
		{
			name:     "default base_url",
			provider: secret,
			check: func(t *testing.T, p ProviderConfig) {
				if p.BaseURL != DefaultGitHubBaseURL || p.OAuth != nil || p.FetchMetadata {
					t.Fatalf("provider = %+v", p)
				}
			},
		},
		{
			name:     "ghe host",
			provider: "    base_url: https://acme.ghe.com\n" + secret,
			check: func(t *testing.T, p ProviderConfig) {
				if p.BaseURL != "https://acme.ghe.com" {
					t.Fatalf("base_url = %q", p.BaseURL)
				}
			},
		},
		{
			name:     "root path with trailing slash",
			provider: "    base_url: https://github.com/\n" + secret,
		},
		{
			name:     "ghe root path with trailing slash",
			provider: "    base_url: https://acme.ghe.com/\n" + secret,
		},
		{
			name:     "explicit 443 port",
			provider: "    base_url: https://github.com:443\n" + secret,
		},
		{
			name:     "oauth client id",
			provider: secret + "    oauth:\n      client_id: \"x\"\n",
			check: func(t *testing.T, p ProviderConfig) {
				if p.OAuth == nil || p.OAuth.ClientID != "x" {
					t.Fatalf("oauth = %+v", p.OAuth)
				}
			},
		},
		{
			name:     "http scheme",
			provider: "    base_url: http://github.com\n" + secret,
			wantErr:  "https",
		},
		{
			name:     "nested ghe label",
			provider: "    base_url: https://sub.acme.ghe.com\n" + secret,
			wantErr:  "host",
			forbid:   "sub.acme.ghe.com",
		},
		{
			name:     "non-443 port",
			provider: "    base_url: https://github.com:8443\n" + secret,
			wantErr:  "port",
		},
		{
			name:     "userinfo",
			provider: "    base_url: https://user:pass@github.com\n" + secret,
			wantErr:  "credentials",
			forbid:   "pass",
		},
		{
			name:     "query",
			provider: "    base_url: https://github.com/?token=secretquery\n" + secret,
			wantErr:  "query or fragment",
			forbid:   "secretquery",
		},
		{
			name:     "fragment",
			provider: "    base_url: https://github.com/#secretfrag\n" + secret,
			wantErr:  "query or fragment",
			forbid:   "secretfrag",
		},
		{
			name:     "lookalike host",
			provider: "    base_url: https://evilgithubcopilot.com\n" + secret,
			wantErr:  "host",
		},
		{
			name:     "github non-root path",
			provider: "    base_url: https://github.com/org/repo\n" + secret,
			wantErr:  "must not include a path",
			forbid:   "org/repo",
		},
		{
			name:     "ghe non-root path",
			provider: "    base_url: https://acme.ghe.com/foo\n" + secret,
			wantErr:  "must not include a path",
			forbid:   "foo",
		},
		{
			name:     "escaped path",
			provider: "    base_url: https://github.com/%2Ffoo\n" + secret,
			wantErr:  "must not include a path",
			forbid:   "foo",
		},
		{
			name:     "non-empty command",
			prefix:   "allowed_credential_commands: [\"/usr/local/bin/oc\"]\n",
			provider: "    credential:\n      secret: api_key\n      command: [\"/usr/local/bin/oc\"]\n",
			wantErr:  "credential.command",
		},
		{
			name:     "empty secret",
			provider: "    credential:\n      secret: \"\"\n",
			wantErr:  "credential.secret",
		},
		{
			name:     "empty oauth client id",
			provider: secret + "    oauth:\n      client_id: \"\"\n",
			wantErr:  "oauth.client_id",
		},
		{
			name:     "fetch metadata true",
			provider: secret + "    fetch_metadata: true\n",
			wantErr:  "fetch_metadata",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Decode([]byte(tt.prefix + base + tt.provider))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want error containing %q", err, tt.wantErr)
				}
				if tt.forbid != "" && strings.Contains(err.Error(), tt.forbid) {
					t.Fatalf("err = %v must not echo base_url", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if tt.check != nil {
				tt.check(t, cfg.Providers["copilot"])
			}
		})
	}
}

func TestDecodeAnthropicCompatRejectsSlice3Options(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		data string
		want string
	}{
		{
			name: "oauth",
			data: minimalYAML + "    oauth:\n      client_id: x\n",
			want: "oauth",
		},
		{
			name: "fetch_metadata",
			data: minimalYAML + "    fetch_metadata: true\n",
			want: "fetch_metadata",
		},
		{
			name: "credential command",
			data: strings.Replace(minimalYAML, "      secret: api_key\n", "      secret: api_key\n      command: [\"/bin/true\"]\n", 1),
			want: "credential.command",
		},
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

func TestDecodeRejectsUnknownDialectListsSupported(t *testing.T) {
	t.Parallel()
	_, err := Decode([]byte(strings.Replace(minimalYAML, "anthropiccompat", "bogus", 1)))
	if err == nil {
		t.Fatal("expected unknown dialect error")
	}
	for _, dialect := range []string{DialectAnthropicCompat, DialectOpenCodeGo, DialectGitHubCopilot} {
		if !strings.Contains(err.Error(), dialect) {
			t.Fatalf("err = %v, want supported dialect %q", err, dialect)
		}
	}
}

func TestDecodeRejectsUnknownKeysInSlice3Config(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		data string
	}{
		{
			name: "provider",
			data: `
zones:
  work: {}
providers:
  oc:
    dialect: opencodego
    zone: work
    bogus_provider_key: true
    credential:
      secret: api_key
`,
		},
		{
			name: "credential",
			data: `
zones:
  work: {}
providers:
  oc:
    dialect: opencodego
    zone: work
    credential:
      secret: api_key
      bogus_credential_key: true
`,
		},
		{
			name: "oauth",
			data: `
zones:
  work: {}
providers:
  copilot:
    dialect: githubcopilot
    zone: work
    credential:
      secret: api_key
    oauth:
      client_id: x
      bogus_oauth_key: true
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Decode([]byte(tt.data)); err == nil {
				t.Fatal("expected unknown key error")
			}
		})
	}
}
