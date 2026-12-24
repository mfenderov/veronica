package llmdomain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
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
func (fakeProvider) CredentialDigest(context.Context) (string, error) {
	return DigestToken([]byte("token")), nil
}
func (fakeProvider) RefreshToken(context.Context) error { return nil }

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

func TestFakeProviderOptionalInterfaces(t *testing.T) {
	t.Parallel()
	var p Provider = fakeProvider{}
	if _, ok := p.(CredentialDigester); !ok {
		t.Fatal("fakeProvider should satisfy CredentialDigester")
	}
	if _, ok := p.(TokenRefresher); !ok {
		t.Fatal("fakeProvider should satisfy TokenRefresher")
	}
}

func TestDigestToken(t *testing.T) {
	t.Parallel()
	credential := []byte("abc")
	sum := sha256.Sum256(credential)
	want := hex.EncodeToString(sum[:16])
	got := DigestToken(credential)
	if got != want {
		t.Errorf("DigestToken(%q) = %q, want %q", credential, got, want)
	}
	if len(got) != 32 {
		t.Errorf("len(DigestToken(%q)) = %d, want 32", credential, len(got))
	}
	if DigestToken([]byte("one")) == DigestToken([]byte("two")) {
		t.Error("DigestToken produced the same digest for different inputs")
	}
	raw := "secret-credential-value"
	if digest := DigestToken([]byte(raw)); strings.Contains(digest, raw) {
		t.Errorf("DigestToken leaked raw credential in %q", digest)
	}
}
