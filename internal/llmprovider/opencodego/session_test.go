package opencodego

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

var derivedSessionPattern = regexp.MustCompile(`^work:[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestSessionPrecedenceAndEscaping(t *testing.T) {
	t.Parallel()

	bodyWithMetadata := []byte(`{"metadata":{"user_id":"{\"session_id\":\"claude:sess\"}","session_id":"meta-sess"},"messages":[{"role":"user","content":"hello"}]}`)

	t.Run("header wins over metadata", func(t *testing.T) {
		t.Parallel()

		header := http.Header{}
		header.Set("x-opencode-session", "  hdr\r\n\x01\x7fsess  ")
		got := resolveSession(header, bodyWithMetadata, "work", "oc")
		if got != "work:hdrsess" {
			t.Fatalf("resolveSession() = %q, want %q", got, "work:hdrsess")
		}
	})

	t.Run("claude metadata user id session wins over session id", func(t *testing.T) {
		t.Parallel()

		got := resolveSession(http.Header{}, bodyWithMetadata, "work", "oc")
		if got != `work:claude\:sess` {
			t.Fatalf("resolveSession() = %q, want %q", got, `work:claude\:sess`)
		}
	})

	t.Run("claude metadata session id fallback", func(t *testing.T) {
		t.Parallel()

		body := []byte(`{"metadata":{"user_id":"not-json","session_id":"meta:sess"},"messages":[{"role":"user","content":"hello"}]}`)
		got := resolveSession(http.Header{}, body, "work", "oc")
		if got != `work:meta\:sess` {
			t.Fatalf("resolveSession() = %q, want %q", got, `work:meta\:sess`)
		}
	})

	t.Run("blank header falls through to metadata", func(t *testing.T) {
		t.Parallel()

		header := http.Header{}
		header.Set("x-opencode-session", " \r\n\t\x00\x7f ")
		got := resolveSession(header, bodyWithMetadata, "work", "oc")
		if got != `work:claude\:sess` {
			t.Fatalf("resolveSession() = %q, want %q", got, `work:claude\:sess`)
		}
	})

	t.Run("namespace escapes prefix truncates and strips controls", func(t *testing.T) {
		t.Parallel()

		header := http.Header{}
		header.Set("x-opencode-session", `a:b\c`)
		if got := resolveSession(header, nil, "work", "oc"); got != `work:a\:b\\c` {
			t.Fatalf("resolveSession() = %q, want %q", got, `work:a\:b\\c`)
		}

		header.Set("x-opencode-session", "sess")
		if got := resolveSession(header, nil, llmdomain.Zone("a:b"), "oc"); got != `a\:b:sess` {
			t.Fatalf("resolveSession() escaped zone = %q, want %q", got, `a\:b:sess`)
		}

		header.Set("x-opencode-session", strings.Repeat("a", 200))
		long := resolveSession(header, nil, "work", "oc")
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(long) {
			t.Fatalf("resolveSession() long session = %q, want 64-char hex hash", long)
		}
		header.Set("x-opencode-session", strings.Repeat("a", 200)+"b")
		if longB := resolveSession(header, nil, "work", "oc"); longB == long {
			t.Fatal("resolveSession() hashed distinct long sessions to the same value")
		}
		header.Set("x-opencode-session", strings.Repeat("a", 200))
		if otherZone := resolveSession(header, nil, "personal", "oc"); otherZone == long {
			t.Fatal("resolveSession() long session lost zone isolation")
		}

		header.Set("x-opencode-session", "ab\x00cd\x1fef\x7fgh\r\nij")
		if got := resolveSession(header, nil, "work", "oc"); got != "work:abcdefghij" {
			t.Fatalf("resolveSession() controls = %q, want %q", got, "work:abcdefghij")
		}
	})

	t.Run("derived deterministic valid uuid and varies by inputs", func(t *testing.T) {
		t.Parallel()

		bodyA := []byte(`{"model":"m","system":"sys-a","messages":[{"role":"user","content":"hello"}]}`)
		a1 := resolveSession(nil, bodyA, "work", "oc")
		a2 := resolveSession(http.Header{}, bodyA, "work", "oc")
		if a1 != a2 {
			t.Fatalf("derived session not deterministic: %q != %q", a1, a2)
		}
		if !derivedSessionPattern.MatchString(a1) {
			t.Fatalf("derived session = %q, want work:<uuid v5 shaped>", a1)
		}

		bodyB := []byte(`{"model":"m","system":"sys-a","messages":[{"role":"user","content":"different"}]}`)
		if b := resolveSession(nil, bodyB, "work", "oc"); b == a1 {
			t.Fatalf("derived session did not change with first user message: %q", b)
		}

		bodyC := []byte(`{"model":"m","system":"sys-b","messages":[{"role":"user","content":"hello"}]}`)
		if c := resolveSession(nil, bodyC, "work", "oc"); c == a1 {
			t.Fatalf("derived session did not change with system: %q", c)
		}

		if d := resolveSession(nil, bodyA, "personal", "oc"); d == a1 || !strings.HasPrefix(d, "personal:") {
			t.Fatalf("derived session with different zone = %q, want personal:* distinct from %q", d, a1)
		}
		if e := resolveSession(nil, bodyA, "work", "oc2"); e == a1 {
			t.Fatalf("derived session did not change with provider: %q", e)
		}

		arrayBody := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
		scalarBody := []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
		if resolveSession(nil, arrayBody, "work", "oc") != resolveSession(nil, scalarBody, "work", "oc") {
			t.Fatal("derived session differs between scalar and single text block content")
		}
	})
}

func TestClaudeSessionIDs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "user id nested session id",
			body: `{"metadata":{"user_id":"{\"session_id\":\"nested-id\"}","session_id":"meta-id"},"messages":[{"role":"user","content":"hi"}]}`,
			want: `work:nested-id`,
		},
		{
			name: "user id non-string falls back to session id",
			body: `{"metadata":{"user_id":{"session_id":"object-id"},"session_id":"meta:id"},"messages":[{"role":"user","content":"hi"}]}`,
			want: `work:meta\:id`,
		},
		{
			name: "user id nested empty session id falls back",
			body: `{"metadata":{"user_id":"{\"session_id\":\"\"}","session_id":"meta-id"},"messages":[{"role":"user","content":"hi"}]}`,
			want: `work:meta-id`,
		},
		{
			name: "user id nested controls sanitized",
			body: `{"metadata":{"user_id":"{\"session_id\":\"  nested\\r\\n\\u0001id  \"}"},"messages":[{"role":"user","content":"hi"}]}`,
			want: `work:nestedid`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := resolveSession(http.Header{}, []byte(tc.body), "work", "oc"); got != tc.want {
				t.Fatalf("resolveSession() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSessionTextExtraction(t *testing.T) {
	t.Parallel()

	firstMessageCases := []struct {
		name string
		body string
		want string
	}{
		{name: "invalid json", body: "not-json", want: ""},
		{name: "no messages", body: `{"model":"m"}`, want: ""},
		{name: "no user message", body: `{"messages":[{"role":"assistant","content":"hi"}]}`, want: ""},
		{name: "assistant then user", body: `{"messages":[{"role":"assistant","content":"skip"},{"role":"user","content":"first user"},{"role":"user","content":"second user"}]}`, want: "first user"},
		{name: "array text blocks joined", body: `{"messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"image","text":"ignore"},{"type":"text","text":"b"}]}]}`, want: "a\nb"},
		{name: "array non text only", body: `{"messages":[{"role":"user","content":[{"type":"image","text":"ignore"}]}]}`, want: ""},
		{name: "content object", body: `{"messages":[{"role":"user","content":{"text":"x"}}]}`, want: ""},
		{name: "content missing", body: `{"messages":[{"role":"user"}]}`, want: ""},
	}
	for _, tc := range firstMessageCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := firstUserMessageText([]byte(tc.body)); got != tc.want {
				t.Fatalf("firstUserMessageText() = %q, want %q", got, tc.want)
			}
		})
	}

	systemCases := []struct {
		name string
		body string
		want string
	}{
		{name: "missing", body: `{"messages":[]}`, want: ""},
		{name: "string", body: `{"system":"be nice"}`, want: `"be nice"`},
		{name: "array", body: `{"system":[{"type":"text","text":"be nice"}]}`, want: `[{"type":"text","text":"be nice"}]`},
		{name: "invalid json", body: "not-json", want: ""},
	}
	for _, tc := range systemCases {
		t.Run("system "+tc.name, func(t *testing.T) {
			t.Parallel()
			if got := systemRaw([]byte(tc.body)); got != tc.want {
				t.Fatalf("systemRaw() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeSessionValue(t *testing.T) {
	t.Parallel()

	if got := sanitizeSessionValue(" \r\n hello \x00world \x7f "); got != "hello world" {
		t.Fatalf("sanitizeSessionValue() = %q, want %q", got, "hello world")
	}
	if got := sanitizeSessionValue("  clean  "); got != "clean" {
		t.Fatalf("sanitizeSessionValue() = %q, want %q", got, "clean")
	}
	if got := headerSession(nil); got != "" {
		t.Fatalf("headerSession(nil) = %q, want empty", got)
	}
}
