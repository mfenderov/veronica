package llmengine

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const pathMessages = "/v1/messages"

// Target identifies one provider model within a zone.
type Target struct {
	ProviderID string
	Model      string
}

// Alias maps a zone-local model name to a target and same-zone fallbacks.
type Alias struct {
	Target    Target
	Fallbacks []Target
}

func (e *Engine) resolveZone(r *http.Request) (llmdomain.Zone, *apiError) {
	raw := r.PathValue("zone")
	if raw == "" {
		if e.defaultZone == "" {
			return "", &apiError{
				status:  http.StatusBadRequest,
				kind:    errorTypeInvalidRequest,
				message: "zone required: use /z/<zone>/v1/... or set default_zone",
			}
		}
		return e.defaultZone, nil
	}
	zone := llmdomain.Zone(raw)
	if _, ok := e.zones[zone]; !ok {
		return "", &apiError{
			status:  http.StatusNotFound,
			kind:    errorTypeNotFound,
			message: "unknown zone",
		}
	}
	return zone, nil
}

func (e *Engine) readBody(w http.ResponseWriter, r *http.Request) ([]byte, *apiError) {
	limited := http.MaxBytesReader(w, r.Body, e.maxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, &apiError{
				status:  http.StatusRequestEntityTooLarge,
				kind:    errorTypeInvalidRequest,
				message: "request body too large",
			}
		}
		return nil, &apiError{
			status:  http.StatusBadRequest,
			kind:    errorTypeInvalidRequest,
			message: "invalid request body",
		}
	}
	return body, nil
}

type parsedMessagesBody struct {
	fields map[string]json.RawMessage
	model  string
}

func parseMessagesBody(body []byte) (*parsedMessagesBody, *apiError) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, modelError()
	}
	raw, ok := fields["model"]
	if !ok {
		return nil, modelError()
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil || model == "" {
		return nil, modelError()
	}
	return &parsedMessagesBody{fields: fields, model: model}, nil
}

func modelError() *apiError {
	return &apiError{
		status:  http.StatusBadRequest,
		kind:    errorTypeInvalidRequest,
		message: "request body must contain a model string",
	}
}

func rewriteModel(fields map[string]json.RawMessage, model string) ([]byte, error) {
	encodedModel, _ := json.Marshal(model)
	fields["model"] = encodedModel
	return json.Marshal(fields)
}

func requestID(r *http.Request) string {
	if id := r.Header.Get("X-Request-Id"); id != "" {
		return id
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	return "req_" + hex.EncodeToString(nonce[:])
}

func (e *Engine) lookupAlias(zone llmdomain.Zone, model string) (Target, bool) {
	zoneAliases, ok := e.aliases[zone]
	if !ok {
		return Target{}, false
	}
	alias, ok := zoneAliases[model]
	if !ok {
		return Target{}, false
	}
	return alias.Target, true
}

func (e *Engine) resolveTarget(zone llmdomain.Zone, model string) (llmdomain.Provider, Target, *apiError) {
	target, ok := e.lookupAlias(zone, model)
	if !ok {
		providerID, modelID, err := llmdomain.ParseTarget(model)
		if err != nil {
			return nil, Target{}, &apiError{
				status:  http.StatusBadRequest,
				kind:    errorTypeInvalidRequest,
				message: "invalid model target",
			}
		}
		target = Target{ProviderID: providerID, Model: modelID}
	}
	provider, ok := e.providers[target.ProviderID]
	if !ok {
		return nil, Target{}, &apiError{
			status:  http.StatusNotFound,
			kind:    errorTypeNotFound,
			message: "unknown provider",
		}
	}
	if provider.Zone() != zone {
		return nil, Target{}, &apiError{
			status:  http.StatusForbidden,
			kind:    errorTypePermission,
			message: "provider is not in this zone",
		}
	}
	return provider, target, nil
}

func buildZoneSet(zones []llmdomain.Zone) (map[llmdomain.Zone]struct{}, error) {
	set := make(map[llmdomain.Zone]struct{}, len(zones))
	for _, zone := range zones {
		if err := zone.Validate(); err != nil {
			return nil, fmt.Errorf("llmengine: %w", err)
		}
		set[zone] = struct{}{}
	}
	return set, nil
}

func buildProviderMap(providers []llmdomain.Provider, zones map[llmdomain.Zone]struct{}) (map[string]llmdomain.Provider, map[string]int, error) {
	byID := make(map[string]llmdomain.Provider, len(providers))
	counts := make(map[string]int, len(zones))
	for zone := range zones {
		counts[string(zone)] = 0
	}
	for _, provider := range providers {
		if provider == nil {
			return nil, nil, errors.New("llmengine: provider must not be nil")
		}
		id := provider.ID()
		if id == "" {
			return nil, nil, errors.New("llmengine: provider ID must not be empty")
		}
		if _, duplicate := byID[id]; duplicate {
			return nil, nil, fmt.Errorf("llmengine: duplicate provider ID %q", id)
		}
		if _, ok := zones[provider.Zone()]; !ok {
			return nil, nil, fmt.Errorf("llmengine: provider %q zone %q is not configured", id, provider.Zone())
		}
		byID[id] = provider
		counts[string(provider.Zone())]++
	}
	return byID, counts, nil
}

func validateAliases(aliases map[llmdomain.Zone]map[string]Alias, zones map[llmdomain.Zone]struct{}, providers map[string]llmdomain.Provider) error {
	for _, zone := range slices.Sorted(maps.Keys(aliases)) {
		if _, ok := zones[zone]; !ok {
			return fmt.Errorf("llmengine: alias zone %q is not configured", zone)
		}
		zoneAliases := aliases[zone]
		for _, name := range slices.Sorted(maps.Keys(zoneAliases)) {
			alias := zoneAliases[name]
			if err := validateAliasTarget(zone, name, "target", alias.Target, providers); err != nil {
				return err
			}
			for _, fallback := range alias.Fallbacks {
				if err := validateAliasTarget(zone, name, "fallback", fallback, providers); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateAliasTarget(zone llmdomain.Zone, aliasName, role string, target Target, providers map[string]llmdomain.Provider) error {
	provider, ok := providers[target.ProviderID]
	if !ok {
		return fmt.Errorf("llmengine: alias %q in zone %q %s references unknown provider %q", aliasName, zone, role, target.ProviderID)
	}
	if provider.Zone() != zone {
		return fmt.Errorf("llmengine: alias %q in zone %q %s references provider %q in zone %q: cross-zone routing is not allowed",
			aliasName, zone, role, target.ProviderID, provider.Zone())
	}
	return nil
}
