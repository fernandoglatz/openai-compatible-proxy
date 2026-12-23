// Package modelmatch resolves the model name a client asked for to one of the model ids
// LM Studio knows. Clients are configured by hand, and the names people copy (a
// Hugging Face repo, a display name, an Ollama "name:latest") rarely equal LM Studio's
// key. LM Studio only loads a model on demand for an exact id and otherwise answers
// "No models loaded", which points away from the real cause.
//
// Matching never guesses: each tier must single out exactly one model, otherwise the
// name is left alone and LM Studio reports its own error.
package modelmatch

import (
	"regexp"
	"strings"

	"fernandoglatz/openai-compatible-proxy/internal/core/entity"
)

// Resolve returns the LM Studio id for requested and whether a unique match was
// found. Tiers, strictest first:
//
//  1. the id itself;
//  2. a case-insensitive match on the id or the display name;
//  3. the same after normalize (publisher, tag, format and quantization dropped);
//  4. the requested tokens being a prefix of one model's tokens ("qwen3.8-27b").
func Resolve(requested string, models []entity.Model) (string, bool) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return "", false
	}

	for _, model := range models {
		if model.Name == requested {
			return model.Name, true
		}
	}

	if id, ok := unique(models, func(alias string) bool {
		return strings.EqualFold(alias, requested)
	}); ok {
		return id, true
	}

	normalized := normalize(requested)
	if normalized == "" {
		return "", false
	}

	if id, ok := unique(models, func(alias string) bool {
		return normalize(alias) == normalized
	}); ok {
		return id, true
	}

	requestedTokens := strings.Split(normalized, "-")
	return unique(models, func(alias string) bool {
		return hasTokenPrefix(strings.Split(normalize(alias), "-"), requestedTokens)
	})
}

// unique returns the id of the only model with an alias satisfying match.
func unique(models []entity.Model, match func(alias string) bool) (string, bool) {
	found := ""
	for _, model := range models {
		for _, alias := range aliases(model) {
			if alias == "" || !match(alias) {
				continue
			}
			if found != "" && found != model.Name {
				return "", false
			}
			found = model.Name
			break
		}
	}
	return found, found != ""
}

// aliases lists the names a client may plausibly use for model. A "publisher/id"
// spelling needs no alias of its own: normalize drops the publisher.
func aliases(model entity.Model) []string {
	return []string{model.Name, model.DisplayName}
}

// hasTokenPrefix reports whether prefix is a strict, whole-token prefix of tokens.
func hasTokenPrefix(tokens []string, prefix []string) bool {
	if len(prefix) >= len(tokens) {
		return false
	}
	for i, token := range prefix {
		if tokens[i] != token {
			return false
		}
	}
	return true
}

// quantRe matches a GGUF quantization label (q4_k_m, q8_0, iq4_xs...) standing on its
// own between separators, including the ".q4_k_m" a file name carries.
var quantRe = regexp.MustCompile(`(^|[^a-z0-9])i?q\d+(?:_(?:k|s|m|l|xs|xxs|nl|0|1))*($|[^a-z0-9])`)

var extensionRe = regexp.MustCompile(`\.(gguf|safetensors|bin)$`)

var separatorRe = regexp.MustCompile(`[-_\s]+`)

var bitsRe = regexp.MustCompile(`^\d+bit$`)

// formatTokens are packaging words that say how a model is stored, not which model it is.
var formatTokens = map[string]bool{
	"gguf": true, "mlx": true, "gptq": true, "awq": true, "exl2": true,
	"nvfp4": true, "mxfp4": true, "fp4": true, "fp8": true, "fp16": true, "fp32": true,
	"bf16": true, "f16": true, "f32": true, "int4": true, "int8": true,
}

// normalize reduces a model name to the tokens that identify the model: lowercase,
// last path segment only (no publisher or repo), no Ollama tag, no file extension,
// no quantization or format words, joined by "-".
func normalize(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))

	// An Ollama tag follows the last colon, unless that colon sits inside a path.
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}

	if slash := strings.LastIndex(strings.TrimRight(name, "/"), "/"); slash >= 0 {
		name = strings.TrimRight(name, "/")[slash+1:]
	}

	name = extensionRe.ReplaceAllString(name, "")
	for {
		stripped := quantRe.ReplaceAllString(name, "${1}${2}")
		if stripped == name {
			break
		}
		name = stripped
	}

	tokens := make([]string, 0, 8)
	for _, token := range separatorRe.Split(name, -1) {
		token = strings.Trim(token, ".")
		if token == "" || formatTokens[token] || bitsRe.MatchString(token) {
			continue
		}
		tokens = append(tokens, token)
	}

	return strings.Join(tokens, "-")
}
