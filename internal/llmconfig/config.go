// Package llmconfig loads and validates strict llm.yaml configuration for the
// Veronica LLM gateway.
package llmconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"gopkg.in/yaml.v3"
)

// DefaultAddr is the default loopback listen address for the LLM gateway.
const DefaultAddr = "127.0.0.1:9092"

// DefaultMaxBodyBytes is the default request body limit (32 MiB).
const DefaultMaxBodyBytes int64 = 32 << 20

// Supported provider dialect names.
const (
	// DialectAnthropicCompat selects Anthropic-compatible pass-through providers.
	DialectAnthropicCompat = "anthropiccompat"
	// DialectOpenCodeGo selects OpenCode Go providers.
	DialectOpenCodeGo = "opencodego"
	// DialectGitHubCopilot selects GitHub Copilot providers.
	DialectGitHubCopilot = "githubcopilot"
)

// Default provider base URLs.
const (
	// DefaultOpenCodeGoBaseURL is the default OpenCode Go API base URL.
	DefaultOpenCodeGoBaseURL = "https://opencode.ai/inference/go/anthropic"
	// DefaultGitHubBaseURL is the default GitHub API base URL.
	DefaultGitHubBaseURL = "https://github.com"
)

// Config is the root llm.yaml configuration.
type Config struct {
	DefaultZone               string                            `yaml:"default_zone,omitempty"`
	Server                    ServerConfig                      `yaml:"server,omitempty"`
	AllowedCredentialCommands []string                          `yaml:"allowed_credential_commands,omitempty"`
	Zones                     map[string]ZoneConfig             `yaml:"zones"`
	Providers                 map[string]ProviderConfig         `yaml:"providers"`
	Aliases                   map[string]map[string]AliasConfig `yaml:"aliases,omitempty"`
}

// ServerConfig holds listener and request-size settings.
type ServerConfig struct {
	Addr             string `yaml:"addr,omitempty"`
	MaxBodyBytes     int64  `yaml:"max_body_bytes,omitempty"`
	GatewayTokenFile string `yaml:"gateway_token_file,omitempty"`
}

// ZoneConfig marks a configured trust zone.
type ZoneConfig struct{}

// ProviderConfig describes one upstream provider bound to one zone.
type ProviderConfig struct {
	Dialect       string           `yaml:"dialect"`
	Zone          string           `yaml:"zone"`
	BaseURL       string           `yaml:"base_url,omitempty"`
	Credential    CredentialConfig `yaml:"credential,omitempty"`
	OAuth         *OAuthConfig     `yaml:"oauth,omitempty"`
	FetchMetadata bool             `yaml:"fetch_metadata,omitempty"`
}

// CredentialConfig references a stored secret key or an allowlisted command.
type CredentialConfig struct {
	Secret  string   `yaml:"secret,omitempty"`
	Command []string `yaml:"command,omitempty"`
}

// OAuthConfig holds optional OAuth client settings for a provider.
type OAuthConfig struct {
	ClientID string `yaml:"client_id"`
}

// AliasConfig maps a zone-local model alias to a provider target and fallbacks.
type AliasConfig struct {
	Target    string   `yaml:"target"`
	Fallbacks []string `yaml:"fallbacks,omitempty"`
}

// Decode parses and validates strict llm.yaml configuration bytes.
func Decode(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode llm.yaml: %w", err)
	}
	if err := rejectTrailingDocument(dec); err != nil {
		return nil, err
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid llm.yaml: %w", err)
	}
	return &cfg, nil
}

func rejectTrailingDocument(dec *yaml.Decoder) error {
	var extra any
	err := dec.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("decode llm.yaml: unexpected trailing YAML document")
	}
	return fmt.Errorf("decode llm.yaml: %w", err)
}

// Load reads and decodes llm.yaml from path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("llm.yaml not found at %s: %w", path, err)
	}
	if err != nil {
		return nil, fmt.Errorf("read llm.yaml at %s: %w", path, err)
	}
	cfg, err := Decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Server.Addr == "" {
		c.Server.Addr = DefaultAddr
	}
	if c.Server.MaxBodyBytes == 0 {
		c.Server.MaxBodyBytes = DefaultMaxBodyBytes
	}
	for id, provider := range c.Providers {
		provider.applyDefaultBaseURL()
		c.Providers[id] = provider
	}
}

func (p *ProviderConfig) applyDefaultBaseURL() {
	if p.BaseURL != "" {
		return
	}
	switch p.Dialect {
	case DialectOpenCodeGo:
		p.BaseURL = DefaultOpenCodeGoBaseURL
	case DialectGitHubCopilot:
		p.BaseURL = DefaultGitHubBaseURL
	}
}

// Validate checks all configuration rules and cross-zone alias invariants.
func (c *Config) Validate() error {
	if c.Server.MaxBodyBytes < 0 {
		return fmt.Errorf("server.max_body_bytes must not be negative: %d", c.Server.MaxBodyBytes)
	}
	if err := c.validateZones(); err != nil {
		return err
	}
	if err := c.validateDefaultZone(); err != nil {
		return err
	}
	if err := c.validateProviders(); err != nil {
		return err
	}
	return c.validateAliases()
}

// ZoneList returns the configured zones sorted by string value.
func (c *Config) ZoneList() []llmdomain.Zone {
	zones := make([]llmdomain.Zone, 0, len(c.Zones))
	for name := range c.Zones {
		zones = append(zones, llmdomain.Zone(name))
	}
	slices.Sort(zones)
	return zones
}

func (c *Config) validateZones() error {
	if len(c.Zones) == 0 {
		return errors.New("at least one zone is required")
	}
	for _, name := range sortedKeys(c.Zones) {
		if err := llmdomain.Zone(name).Validate(); err != nil {
			return fmt.Errorf("zone %q: %w", name, err)
		}
	}
	return nil
}

func (c *Config) validateDefaultZone() error {
	if c.DefaultZone == "" {
		return nil
	}
	if _, ok := c.Zones[c.DefaultZone]; !ok {
		return fmt.Errorf("default_zone %q is not defined", c.DefaultZone)
	}
	return nil
}

func (c *Config) validateProviders() error {
	if len(c.Providers) == 0 {
		return errors.New("at least one provider is required")
	}
	for _, id := range sortedKeys(c.Providers) {
		if err := c.validateProvider(id, c.Providers[id]); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateProvider(id string, p ProviderConfig) error {
	if id == "" || strings.Contains(id, "/") {
		return fmt.Errorf("provider ID %q must be non-empty and must not contain '/'", id)
	}
	validate, err := c.dialectValidator(p.Dialect)
	if err != nil {
		return fmt.Errorf("provider %q: %w", id, err)
	}
	if _, ok := c.Zones[p.Zone]; !ok {
		return fmt.Errorf("provider %q: zone %q is not defined", id, p.Zone)
	}
	if err := validate(p); err != nil {
		return fmt.Errorf("provider %q: %w", id, err)
	}
	return nil
}

func (c *Config) dialectValidator(dialect string) (func(ProviderConfig) error, error) {
	switch dialect {
	case DialectAnthropicCompat:
		return validateAnthropicCompat, nil
	case DialectOpenCodeGo:
		return c.validateOpenCodeGo, nil
	case DialectGitHubCopilot:
		return validateGitHubCopilot, nil
	default:
		return nil, fmt.Errorf("unsupported dialect %q (supported dialects: %s)",
			dialect, strings.Join(supportedDialectNames(), ", "))
	}
}

func supportedDialectNames() []string {
	return []string{DialectAnthropicCompat, DialectOpenCodeGo, DialectGitHubCopilot}
}

func validateAnthropicCompat(p ProviderConfig) error {
	if err := validateBaseURL(p.BaseURL); err != nil {
		return err
	}
	if err := validateSecretCredential(p.Credential, DialectAnthropicCompat); err != nil {
		return err
	}
	if err := rejectOAuth(p, DialectAnthropicCompat); err != nil {
		return err
	}
	return rejectFetchMetadata(p, DialectAnthropicCompat)
}

func (c *Config) validateOpenCodeGo(p ProviderConfig) error {
	if err := validateBaseURL(p.BaseURL); err != nil {
		return err
	}
	if err := c.validateOpenCodeGoCredential(p.Credential); err != nil {
		return err
	}
	if err := rejectOAuth(p, DialectOpenCodeGo); err != nil {
		return err
	}
	if p.FetchMetadata && !isDefaultOpenCodeGoURL(p.BaseURL) {
		return errors.New("fetch_metadata requires the default OpenCode Go base_url")
	}
	return nil
}

func validateGitHubCopilot(p ProviderConfig) error {
	if err := validateGitHubBaseURL(p.BaseURL); err != nil {
		return err
	}
	if err := validateSecretCredential(p.Credential, DialectGitHubCopilot); err != nil {
		return err
	}
	if p.OAuth != nil && p.OAuth.ClientID == "" {
		return errors.New("oauth.client_id must not be empty")
	}
	return rejectFetchMetadata(p, DialectGitHubCopilot)
}

func validateSecretCredential(cred CredentialConfig, dialect string) error {
	if cred.Secret == "" {
		return errors.New("credential.secret must not be empty")
	}
	if len(cred.Command) > 0 {
		return fmt.Errorf("credential.command is not supported for dialect %s", dialect)
	}
	return nil
}

func (c *Config) validateOpenCodeGoCredential(cred CredentialConfig) error {
	hasSecret := cred.Secret != ""
	hasCommand := len(cred.Command) > 0
	if hasSecret == hasCommand {
		return errors.New("credential must set exactly one of credential.secret or credential.command")
	}
	if hasSecret {
		return nil
	}
	return c.validateCredentialCommand(cred.Command)
}

func (c *Config) validateCredentialCommand(command []string) error {
	if command[0] == "" {
		return errors.New("credential.command[0] must not be empty")
	}
	if hasCommandControlChars(command) {
		return errors.New("credential.command arguments must not contain NUL, CR, or LF")
	}
	if !slices.Contains(c.AllowedCredentialCommands, command[0]) {
		return errors.New("credential.command[0] is not in the allowed_credential_commands allowlist")
	}
	return nil
}

func hasCommandControlChars(command []string) bool {
	for _, arg := range command {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return true
		}
	}
	return false
}

func rejectOAuth(p ProviderConfig, dialect string) error {
	if p.OAuth != nil {
		return fmt.Errorf("oauth is not supported for dialect %s", dialect)
	}
	return nil
}

func rejectFetchMetadata(p ProviderConfig, dialect string) error {
	if p.FetchMetadata {
		return fmt.Errorf("fetch_metadata is not supported for dialect %s", dialect)
	}
	return nil
}

func isDefaultOpenCodeGoURL(raw string) bool {
	return normalizeBaseURL(raw) == normalizeBaseURL(DefaultOpenCodeGoBaseURL)
}

func normalizeBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
}

func validateBaseURL(raw string) error {
	u, err := parseBaseURL(raw)
	if err != nil {
		return err
	}
	return validateBaseURLParts(strings.ToLower(u.Scheme), u.Hostname())
}

func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("base_url is not a valid absolute URL")
	}
	if u.User != nil {
		return nil, errors.New("base_url must not include credentials")
	}
	if hasQueryOrFragment(u, raw) {
		return nil, errors.New("base_url must not include a query or fragment")
	}
	return u, nil
}

func validateGitHubBaseURL(raw string) error {
	u, err := parseBaseURL(raw)
	if err != nil {
		return err
	}
	if err := validateGitHubBaseURLParts(u); err != nil {
		return err
	}
	return rejectNonRootPath(u)
}

func validateGitHubBaseURLParts(u *url.URL) error {
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("base_url scheme must be https")
	}
	if port := u.Port(); port != "" && port != "443" {
		return errors.New("base_url port must be empty or 443")
	}
	if !isGitHubBaseHost(u.Hostname()) {
		return errors.New("base_url host must be github.com or a single-label .ghe.com host")
	}
	return nil
}

func rejectNonRootPath(u *url.URL) error {
	if (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return errors.New("base_url must not include a path")
	}
	return nil
}

func isGitHubBaseHost(host string) bool {
	host = strings.ToLower(host)
	if host == "github.com" {
		return true
	}
	label, ok := strings.CutSuffix(host, ".ghe.com")
	return ok && isSingleHostLabel(label)
}

func isSingleHostLabel(label string) bool {
	if label == "" {
		return false
	}
	for _, r := range label {
		if !isHostLabelRune(r) {
			return false
		}
	}
	return true
}

func isHostLabelRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
}

func hasQueryOrFragment(u *url.URL, raw string) bool {
	return u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#")
}

func validateBaseURLParts(scheme, host string) error {
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("base_url scheme %q is not supported (supported: https, or http for loopback hosts)", scheme)
	}
	if host == "" {
		return errors.New("base_url must include a host")
	}
	if scheme == "http" && !isLoopbackHost(host) {
		return fmt.Errorf("base_url scheme %q requires https except for loopback hosts", scheme)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	return host == "127.0.0.1" || host == "::1"
}

func (c *Config) validateAliases() error {
	for _, zone := range sortedKeys(c.Aliases) {
		if _, ok := c.Zones[zone]; !ok {
			return fmt.Errorf("aliases reference undefined zone %q", zone)
		}
		if err := c.validateZoneAliases(zone, c.Aliases[zone]); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateZoneAliases(zone string, aliases map[string]AliasConfig) error {
	for _, name := range sortedKeys(aliases) {
		if err := c.validateAlias(zone, name, aliases[name]); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateAlias(zone, name string, alias AliasConfig) error {
	if name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("alias in zone %q: name %q must be non-empty and must not contain '/'", zone, name)
	}
	if err := c.validateAliasTarget(zone, name, "target", alias.Target); err != nil {
		return err
	}
	for _, fallback := range alias.Fallbacks {
		if err := c.validateAliasTarget(zone, name, "fallback", fallback); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateAliasTarget(zone, alias, role, ref string) error {
	providerID, _, err := llmdomain.ParseTarget(ref)
	if err != nil {
		return fmt.Errorf("alias %q in zone %q %s: %w", alias, zone, role, err)
	}
	provider, ok := c.Providers[providerID]
	if !ok {
		return fmt.Errorf("alias %q in zone %q %s references unknown provider %q", alias, zone, role, providerID)
	}
	if provider.Zone != zone {
		return fmt.Errorf(
			"alias %q in zone %q %s references provider %q in zone %q: cross-zone routing is not allowed",
			alias, zone, role, providerID, provider.Zone,
		)
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
