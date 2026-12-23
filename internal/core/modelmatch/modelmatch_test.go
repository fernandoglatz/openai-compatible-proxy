package modelmatch

import (
	"testing"

	"fernandoglatz/openai-compatible-proxy/internal/core/entity"
)

// catalog mirrors what the LM Studio v1 sync stores, including the case that
// motivated this package: an HF-style repo name for a model whose key is shorter.
var catalog = []entity.Model{
	{
		Name:        "qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1",
		Publisher:   "llmfan46",
		DisplayName: "Qwen3.8 27B Ultra Uncensored Heretic NVFP4",
		Type:        "llm",
	},
	{
		Name:        "nomic-ai/nomic-embed-text-v1.5-gguf/nomic-embed-text-v1.5.q4_k_m.gguf",
		Publisher:   "nomic-ai",
		DisplayName: "Nomic Embed Text v1.5",
		Type:        "embedding",
	},
	{
		Name:        "nomic-ai/nomic-embed-text-v1.5-gguf/nomic-embed-text-v1.5.q4_k_m (1).gguf",
		Publisher:   "nomic-ai",
		DisplayName: "Nomic Embed Text v1.5 (1)",
		Type:        "embedding",
	},
	{
		Name:        "google/gemma-3-12b",
		Publisher:   "google",
		DisplayName: "Gemma 3 12B",
		Type:        "llm",
	},
	{
		Name:        "google/gemma-3-27b",
		Publisher:   "google",
		DisplayName: "Gemma 3 27B",
		Type:        "llm",
	},
}

func TestResolve(t *testing.T) {
	tests := []struct {
		name      string
		requested string
		want      string
	}{
		{"exact id is kept", "google/gemma-3-12b", "google/gemma-3-12b"},
		{"exact id with slashes and spaces is kept", "nomic-ai/nomic-embed-text-v1.5-gguf/nomic-embed-text-v1.5.q4_k_m (1).gguf", "nomic-ai/nomic-embed-text-v1.5-gguf/nomic-embed-text-v1.5.q4_k_m (1).gguf"},
		{"case differs", "Google/Gemma-3-27B", "google/gemma-3-27b"},
		{"display name", "Gemma 3 12B", "google/gemma-3-12b"},
		{"publisher-qualified key", "llmfan46/qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1", "qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1"},
		{"HF repo name with format and quant suffixes", "Qwen3.8-27B-Uncensored-Heretic-Native-MTP-Preserved-v1-NVFP4-GGUF", "qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1"},
		{"ollama latest tag", "google/gemma-3-12b:latest", "google/gemma-3-12b"},
		{"publisher dropped", "gemma-3-27b", "google/gemma-3-27b"},
		{"quant token in the request", "gemma-3-27b-Q4_K_M", "google/gemma-3-27b"},
		{"unique token prefix", "qwen3.8-27b", "qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1"},
		{"embedding by repo path without file", "nomic-ai/nomic-embed-text-v1.5-GGUF", "nomic-ai/nomic-embed-text-v1.5-gguf/nomic-embed-text-v1.5.q4_k_m.gguf"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := Resolve(test.requested, catalog)
			if !ok {
				t.Fatalf("Resolve(%q) found no match, want %q", test.requested, test.want)
			}
			if got != test.want {
				t.Errorf("Resolve(%q) = %q, want %q", test.requested, got, test.want)
			}
		})
	}
}

// Guessing between several models would silently run the wrong one; an ambiguous or
// unknown name must be left for LM Studio to reject with its own error.
func TestResolveRefusesToGuess(t *testing.T) {
	tests := []struct {
		name      string
		requested string
	}{
		{"prefix shared by two models", "gemma-3"},
		{"prefix shared by two models, other spelling", "Gemma"},
		{"unknown model", "llama-3.1-8b"},
		{"empty", ""},
		{"only format tokens", "gguf"},
		{"longer than any model but not a superset", "gemma-3-12b-instruct"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got, ok := Resolve(test.requested, catalog); ok {
				t.Errorf("Resolve(%q) = %q, want no match", test.requested, got)
			}
		})
	}
}

func TestResolveWithEmptyCatalog(t *testing.T) {
	if got, ok := Resolve("anything", nil); ok {
		t.Errorf("Resolve with no models = %q, want no match", got)
	}
}

// A stricter tier must win over a looser one: an exact case-insensitive hit on one
// model beats a prefix hit on another.
func TestResolvePrefersStricterTier(t *testing.T) {
	models := []entity.Model{
		{Name: "phi-4", Type: "llm"},
		{Name: "phi-4-reasoning", Type: "llm"},
	}

	got, ok := Resolve("PHI-4", models)
	if !ok || got != "phi-4" {
		t.Errorf("Resolve(PHI-4) = %q, %v; want phi-4", got, ok)
	}
}

func TestNormalize(t *testing.T) {
	tests := map[string]string{
		"Qwen3.8-27B-Uncensored-Heretic-Native-MTP-Preserved-v1-NVFP4-GGUF":     "qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1",
		"google/gemma-3-12b:latest":                                             "gemma-3-12b",
		"nomic-ai/nomic-embed-text-v1.5-gguf/nomic-embed-text-v1.5.q4_k_m.gguf": "nomic-embed-text-v1.5",
		"Gemma 3 12B":                "gemma-3-12b",
		"Llama_3.1_8B_Instruct_BF16": "llama-3.1-8b-instruct",
		"mistral-7b-iq4_xs":          "mistral-7b",
		"model-4bit-mlx":             "model",
	}
	for in, want := range tests {
		if got := normalize(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
}
