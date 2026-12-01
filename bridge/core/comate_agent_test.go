package core

import "testing"

func TestResolveComateAgentModelLimits(t *testing.T) {
	raw := []byte(`{
		"source": "builtin-catalog",
		"models": [
			{"model": "gpt-5.6-luna", "contextWindow": 372000, "maxTokens": 32000},
			{"model": "gpt-6.1-sol", "contextWindow": 372000, "maxTokens": 65536},
			{"model": "Opus 5.5", "contextWindow": 1000000, "maxTokens": 32000}
		]
	}`)
	catalog := ParseComateAgentModelLimitsJSON(raw)
	if len(catalog) != 3 {
		t.Fatalf("expected 3 catalog entries, got %d", len(catalog))
	}

	// 1. Exact match (case-insensitive) -> inCatalog=true
	inCat, cw, mt := ResolveComateAgentModelLimits("opus 5.5", catalog)
	if !inCat || cw != 1000000 || mt != 32000 {
		t.Fatalf("expected inCatalog=true 1000000/32000, got %v %d/%d", inCat, cw, mt)
	}

	// 2. Newer model not yet in catalog -> inherits highest same-family limits from live catalog
	inCat, cw, mt = ResolveComateAgentModelLimits("gpt-6.2-sol", catalog)
	if inCat || cw != 372000 || mt != 65536 {
		t.Fatalf("expected inCatalog=false 372000/65536, got %v %d/%d", inCat, cw, mt)
	}

	// 3. When upstream catalog bumps GPT window to 1M, newer GPT models automatically inherit 1M
	upgraded := append(catalog, ComateAgentModelLimit{Model: "gpt-6.2-sol", ContextWindow: 1000000, MaxTokens: 65536})
	inCat, cw, mt = ResolveComateAgentModelLimits("gpt-6.3-sol", upgraded)
	if inCat || cw != 1000000 || mt != 65536 {
		t.Fatalf("expected dynamic 1000000/65536 inheritance, got %v %d/%d", inCat, cw, mt)
	}

	// 4. Empty catalog fallback
	inCat, cw, mt = ResolveComateAgentModelLimits("gpt-6.2-sol", nil)
	if inCat || cw != 372000 || mt != 32000 {
		t.Fatalf("expected fallback 372000/32000, got %v %d/%d", inCat, cw, mt)
	}
}
