package llmdomain

import (
	"context"
	"errors"
	"testing"
)

func TestParseTarget(t *testing.T) {
	t.Parallel()
	prov, model, err := ParseTarget("hf/Smart")
	if err != nil || prov != "hf" || model != "Smart" {
		t.Fatalf("ParseTarget = %q %q %v; want hf Smart nil", prov, model, err)
	}
	if prov, model, err := ParseTarget("hf/anthropic/claude-sonnet-5-5"); err != nil || prov != "hf" || model != "anthropic/claude-sonnet-5-5" {
		t.Fatalf("ParseTarget slashy model = %q %q %v", prov, model, err)
	}
	for _, bad := range []string{"", "hf", "/Smart", "hf/"} {
		if _, _, err := ParseTarget(bad); !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("ParseTarget(%q) err = %v, want ErrInvalidTarget", bad, err)
		}
	}
}

type fakeProvider struct{}

func (fakeProvider) ID() string      { return "p" }
func (fakeProvider) Dialect() string { return "anthropiccompat" }
func (fakeProvider) Zone() Zone      { return "work" }
func (fakeProvider) Messages(context.Context, AttemptRequest) (*UpstreamResponse, error) {
	return &UpstreamResponse{StatusCode: 200}, nil
}
func (fakeProvider) ListModels(context.Context) ([]ModelInfo, error)     { return nil, nil }
func (fakeProvider) CountTokens(context.Context, []byte) ([]byte, error) { return nil, nil }

func TestFakeProviderSatisfiesInterfaces(t *testing.T) {
	t.Parallel()
	var p Provider = fakeProvider{}
	if _, ok := p.(ModelsLister); !ok {
		t.Fatal("fakeProvider should satisfy ModelsLister")
	}
	if _, ok := p.(CountTokensHandler); !ok {
		t.Fatal("fakeProvider should satisfy CountTokensHandler")
	}
}
