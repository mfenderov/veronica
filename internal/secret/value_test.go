package secret

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestValueRedactsAllFormats(t *testing.T) {
	t.Parallel()
	v := NewValue([]byte("sk-super-secret"))
	cases := map[string]string{
		"fmt":  fmt.Sprintf("%v %s %#v", v, v, v),
		"log":  v.LogValue().String(),
		"text": mustText(t, v),
		"json": mustJSON(t, v),
	}
	for name, out := range cases {
		if !strings.Contains(out, "[REDACTED]") || strings.Contains(out, "sk-super-secret") {
			t.Errorf("%s = %q, want [REDACTED] without secret", name, out)
		}
	}
}

func mustText(t *testing.T, v Value) string {
	t.Helper()
	b, err := v.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustJSON(t *testing.T, v Value) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestValueBytesReturnsCopyAndClearZeroes(t *testing.T) {
	t.Parallel()
	v := NewValue([]byte("abc"))
	got := v.Bytes()
	got[0] = 'z'
	if string(v.Bytes()) != "abc" {
		t.Fatal("Bytes() exposed internal buffer")
	}
	v.Clear()
	if len(v.Bytes()) != 0 {
		t.Fatal("Clear() did not zero value")
	}
}

var _ slog.LogValuer = Value{}

func TestNewValueCopiesInputAndClearZeroesBuffer(t *testing.T) {
	t.Parallel()
	input := []byte("sk-input-secret")
	v := NewValue(input)
	input[0] = 'X'
	if got := string(v.Bytes()); got != "sk-input-secret" {
		t.Fatalf("NewValue aliased caller buffer: %q", got)
	}
	buf := v.b
	v.Clear()
	if v.b != nil {
		t.Fatal("Clear() did not release buffer")
	}
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("buffer[%d] = %d after Clear, want 0", i, b)
		}
	}
}

func TestValueJSONInStructIsRedacted(t *testing.T) {
	t.Parallel()
	payload := struct {
		Secret Value `json:"secret"`
	}{Secret: NewValue([]byte("sk-struct-secret"))}
	got, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "sk-struct-secret") || !strings.Contains(string(got), "[REDACTED]") {
		t.Fatalf("struct JSON = %s, want redacted", got)
	}
}
