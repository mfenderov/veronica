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

const supportedDialect = "anthropiccompat"

// Config is the root llm.yaml configuration.
type Config struct {
	DefaultZone string                            `yaml:"default_zone,omitempty"`
	Server      ServerConfig                      `yaml:"server,omitempty"`
	Zones       map[string]ZoneConfig             `yaml:"zones"`
	Providers   map[string]ProviderConfig         `yaml:"providers"`
	Aliases     map[string]map[string]AliasConfig `yaml:"aliases,omitempty"`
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
	Dialect    string           `yaml:"dialect"`
	Zone       string           `yaml:"zone"`
	BaseURL    string           `yaml:"base_url"`
	Credential CredentialConfig `yaml:"credential"`
}

// CredentialConfig references the stored secret key for a provider.
type CredentialConfig struct {
	Secret string `yaml:"secret"`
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
	if p.Dialect != supportedDialect {
		return fmt.Errorf("provider %q: unsupported dialect %q (supported dialect: %s)", id, p.Dialect, supportedDialect)
	}
	if _, ok := c.Zones[p.Zone]; !ok {
		return fmt.Errorf("provider %q: zone %q is not defined", id, p.Zone)
	}
	if err := validateBaseURL(p.BaseURL); err != nil {
		return fmt.Errorf("provider %q: %w", id, err)
	}
	if p.Credential.Secret == "" {
		return fmt.Errorf("provider %q: credential.secret must not be empty", id)
	}
	return nil
}

func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("base_url is not a valid absolute URL")
	}
	if u.User != nil {
		return errors.New("base_url must not include credentials")
	}
	if hasQueryOrFragment(u, raw) {
		return errors.New("base_url must not include a query or fragment")
	}
	return validateBaseURLParts(strings.ToLower(u.Scheme), u.Hostname())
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
