package opencodego

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	metadataPrimaryURL   = "https://models.opencode.ai/api.json"
	metadataFallbackURL  = "https://models.dev/api.json"
	metadataTimeout      = 5 * time.Second
	maxMetadataBodyBytes = 4 << 20
)

func (p *Provider) applyMetadata(ctx context.Context, models []llmdomain.ModelInfo) {
	names := p.fetchModelNames(ctx)
	for i := range models {
		if models[i].DisplayName != "" {
			continue
		}
		if name := names[models[i].ID]; name != "" {
			models[i].DisplayName = name
		}
	}
}

func (p *Provider) fetchModelNames(ctx context.Context) map[string]string {
	for _, rawURL := range []string{metadataPrimaryURL, metadataFallbackURL} {
		if names := p.fetchModelNamesFrom(ctx, rawURL); names != nil {
			return names
		}
	}
	return nil
}

func (p *Provider) fetchModelNamesFrom(ctx context.Context, rawURL string) map[string]string {
	attemptCtx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", p.userAgent())
	resp, err := p.metadataClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := readLimitedBody(resp.Body, maxMetadataBodyBytes, resp.StatusCode)
	if err != nil {
		return nil
	}
	names, err := parseMetadataNames(body)
	if err != nil {
		return nil
	}
	return names
}

func parseMetadataNames(body []byte) (map[string]string, error) {
	var providers map[string]json.RawMessage
	if err := json.Unmarshal(body, &providers); err != nil {
		return nil, fmt.Errorf("opencodego: decode metadata catalog: %w", err)
	}
	if providers == nil {
		return nil, errors.New("opencodego: decode metadata catalog: empty document")
	}
	names := make(map[string]string)
	for _, providerID := range metadataProviderOrder(providers) {
		mergeProviderNames(names, providers[providerID])
	}
	return names, nil
}

func metadataProviderOrder(providers map[string]json.RawMessage) []string {
	order := make([]string, 0, len(providers))
	for providerID := range providers {
		if providerID != "opencode" && providerID != "opencode-go" {
			order = append(order, providerID)
		}
	}
	slices.Sort(order)
	for _, providerID := range []string{"opencode", "opencode-go"} {
		if _, ok := providers[providerID]; ok {
			order = append(order, providerID)
		}
	}
	return order
}

func mergeProviderNames(dst map[string]string, raw json.RawMessage) {
	var provider struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(raw, &provider); err != nil {
		return
	}
	for modelID, modelRaw := range provider.Models {
		if name := parseModelName(modelRaw); name != "" {
			dst[modelID] = name
		}
	}
}

func parseModelName(raw json.RawMessage) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ""
	}
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil {
		return ""
	}
	return sanitizeDisplayName(name)
}

func sanitizeDisplayName(raw string) string {
	return strings.TrimSpace(stripControlChars(raw))
}
