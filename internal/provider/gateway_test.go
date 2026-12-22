//go:build !nogateway

package provider

import (
	"errors"
	"testing"

	"omp-lite/internal/config"
)

func TestRegisterRefusesVendorFallbackForOtherProviders(t *testing.T) {
	g, err := gateway()
	if err != nil {
		t.Fatal(err)
	}
	m := config.ResolvedModel{Provider: "foo", Model: "m", API: "openai-completions"}
	_, err = register(g, m, "foo-key")
	var perr *Error
	if !errors.As(err, &perr) || perr.Kind != "validation" {
		t.Fatalf("err = %v, want a validation error", err)
	}
	m.Provider = "openai"
	if _, err := register(g, m, "openai-key"); err != nil {
		t.Fatalf("openai without baseUrl: %v", err)
	}
}

func TestRegisterNamesEachKeyApart(t *testing.T) {
	g, err := gateway()
	if err != nil {
		t.Fatal(err)
	}
	m := config.ResolvedModel{Provider: "p", Model: "m", API: "openai-completions", BaseURL: "http://127.0.0.1:9/v1"}
	a, err := register(g, m, "key-a")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := register(g, m, "key-b")
	again, _ := register(g, m, "key-a")
	if a == b || a != again {
		t.Fatalf("names %q %q %q: want one per key, stable", a, b, again)
	}
}
