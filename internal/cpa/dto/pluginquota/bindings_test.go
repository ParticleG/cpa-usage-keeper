package pluginquota

import "testing"

func TestParseBindings(t *testing.T) {
	for _, raw := range []string{"", "  "} {
		b, err := ParseBindings(raw)
		if err != nil {
			t.Fatalf("ParseBindings(%q): %v", raw, err)
		}
		if _, ok := b.Lookup("anything"); ok {
			t.Fatalf("unexpected binding for %q", raw)
		}
	}
	b, err := ParseBindings(" OMP-Gateway:omp-gateway-usage, other:other-id ")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := b.Lookup(" Omp-GATEWAY "); !ok || got.ID() != "omp-gateway-usage" {
		t.Fatalf("binding = %q, %v", got.ID(), ok)
	}
	if got, ok := b.Lookup("other"); !ok || got.ID() != "other-id" {
		t.Fatalf("binding = %q, %v", got.ID(), ok)
	}
	var zero Bindings
	if _, ok := zero.Lookup("other"); ok {
		t.Fatal("zero bindings matched")
	}
}

func TestParseBindingsRejectsInvalid(t *testing.T) {
	for _, raw := range []string{
		"provider", ":id", "provider:", "provider:id,", "provider:id,,other:id", "provider:id:extra",
		"../provider:id", "provider:..", "provider:.", "provider:a/b", `provider:a\b`, "provider:a%2fb", "provider:a?b", "provider:a#b", "provider:a b", "provider:id\nother:id",
		"provider:id,PROVIDER:other", "codex:id", "gemini-cli:id", "kimi.ai:id", "kimi.com:id", "opencode-zen-free:id", "zcode:id", "workbuddy:id", "doubaowork:id", "qoder:id", "trae:id", "provider:omc-zcode-oauth", "provider:OMC-QODER-OAUTH", "provider:omc-opencode-zen-free", "omc-zcode-oauth:id",
	} {
		t.Run(raw, func(t *testing.T) {
			b, err := ParseBindings(raw)
			if err == nil {
				t.Fatalf("accepted %q", raw)
			}
			if _, ok := b.Lookup("provider"); ok {
				t.Fatalf("returned partial bindings for %q", raw)
			}
		})
	}
}
