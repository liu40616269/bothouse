package core

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const idevComateAgentCLIPath = "/Applications/iDev.app/Contents/Resources/app/extensions/baiducomate.comate/dist/agent-daemon/comate-agent/dist/comate-agent-cli.js"

// ResolveLocalComateAgent locates the new iDev bundled `comate-agent` CLI (which
// replaced `dist/zulu-cli/bin/zulu` in newer iDev releases). Returns either a
// standalone `comate-agent` binary (scriptPath=="") or `(nodePath, scriptPath, true)`.
func ResolveLocalComateAgent() (execPath string, scriptPath string, ok bool) {
	if bin, err := ResolveCLI("comate-agent"); err == nil && bin != "" {
		return bin, "", true
	}
	candidates := []string{idevComateAgentCLIPath}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, "Applications", "iDev.app", "Contents", "Resources", "app", "extensions", "baiducomate.comate", "dist", "agent-daemon", "comate-agent", "dist", "comate-agent-cli.js"),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			nodeBin, err := ResolveCLI("node")
			if err != nil {
				continue
			}
			return nodeBin, p, true
		}
	}
	return "", "", false
}

// ParseComateAgentModelsJSON parses `comate-agent --list-models --mode json` output.
func ParseComateAgentModelsJSON(raw []byte) []ModelOption {
	text := strings.TrimSpace(string(raw))
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start < 0 || end <= start {
		return nil
	}
	var payload struct {
		Models []struct {
			Model       string `json:"model"`
			DisplayName string `json:"displayName"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &payload); err != nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]ModelOption, 0, len(payload.Models))
	for _, m := range payload.Models {
		name := strings.TrimSpace(m.Model)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		desc := strings.TrimSpace(m.DisplayName)
		if desc == name {
			desc = ""
		}
		out = append(out, ModelOption{Name: name, Desc: desc})
	}
	return out
}

// ComateAgentModelLimit holds the context window and output token limits
// reported by `comate-agent --list-models --mode json`.
type ComateAgentModelLimit struct {
	Model         string
	ContextWindow int
	MaxTokens     int
}

// ParseComateAgentModelLimitsJSON parses model limits from `comate-agent --list-models --mode json`.
func ParseComateAgentModelLimitsJSON(raw []byte) []ComateAgentModelLimit {
	text := strings.TrimSpace(string(raw))
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start < 0 || end <= start {
		return nil
	}
	var payload struct {
		Models []struct {
			Model         string `json:"model"`
			ContextWindow int    `json:"contextWindow"`
			MaxTokens     int    `json:"maxTokens"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &payload); err != nil {
		return nil
	}
	out := make([]ComateAgentModelLimit, 0, len(payload.Models))
	for _, m := range payload.Models {
		name := strings.TrimSpace(m.Model)
		if name == "" {
			continue
		}
		out = append(out, ComateAgentModelLimit{
			Model:         name,
			ContextWindow: m.ContextWindow,
			MaxTokens:     m.MaxTokens,
		})
	}
	return out
}

func comateAgentModelFamily(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "gpt-"):
		return "gpt"
	case strings.Contains(m, "claude") || strings.Contains(m, "opus") || strings.Contains(m, "sonnet") || strings.Contains(m, "haiku"):
		return "claude"
	case strings.Contains(m, "gemini"):
		return "gemini"
	case strings.Contains(m, "deepseek"):
		return "deepseek"
	case strings.Contains(m, "glm"):
		return "glm"
	case strings.Contains(m, "grok"):
		return "grok"
	case strings.Contains(m, "kimi"):
		return "kimi"
	case strings.Contains(m, "ernie"):
		return "ernie"
	default:
		return ""
	}
}

// ResolveComateAgentModelLimits resolves context window and output limits for
// `model` against `comate-agent`'s live catalog.
//
// When `inCatalog` is true, the model is already declared in `comate-agent`'s
// built-in catalog, so callers should avoid injecting `ONEAPI_CONTEXT_WINDOW`
// / `ONEAPI_MAX_TOKENS` and let `comate-agent` track upstream updates natively.
// When `inCatalog` is false (e.g. a newly released model not yet in the offline
// snapshot), it dynamically inherits the highest limits from the same model
// family in the catalog before falling back to DefaultOneAPIContextWindow.
func ResolveComateAgentModelLimits(model string, catalog []ComateAgentModelLimit) (inCatalog bool, ctxWin int, maxTok int) {
	target := strings.ToLower(strings.TrimSpace(model))
	for _, m := range catalog {
		if strings.ToLower(strings.TrimSpace(m.Model)) == target {
			cw := m.ContextWindow
			if cw <= 0 {
				cw = DefaultOneAPIContextWindow(model)
			}
			mt := m.MaxTokens
			if mt <= 0 {
				mt = 32000
			}
			return true, cw, mt
		}
	}
	fam := comateAgentModelFamily(model)
	if fam != "" {
		for _, m := range catalog {
			if comateAgentModelFamily(m.Model) != fam {
				continue
			}
			if m.ContextWindow > ctxWin {
				ctxWin = m.ContextWindow
			}
			if m.MaxTokens > maxTok {
				maxTok = m.MaxTokens
			}
		}
	}
	if ctxWin <= 0 {
		ctxWin = DefaultOneAPIContextWindow(model)
	}
	if maxTok <= 0 {
		maxTok = 32000
	}
	return false, ctxWin, maxTok
}

type cachedCatalogEntry struct {
	limits  []ComateAgentModelLimit
	fetched time.Time
}

var (
	localCatalogMu    sync.Mutex
	localCatalogCache = map[string]cachedCatalogEntry{}
)

// CachedLocalComateAgentCatalog queries `cmd --list-models --mode json` with a
// 10-minute in-memory TTL so local turns do not re-spawn node on every message
// while still picking up iDev/comate-agent upgrades automatically.
func CachedLocalComateAgentCatalog(cmdPath string) []ComateAgentModelLimit {
	cmdPath = strings.TrimSpace(cmdPath)
	if cmdPath == "" {
		return nil
	}
	localCatalogMu.Lock()
	if ent, ok := localCatalogCache[cmdPath]; ok && time.Since(ent.fetched) < 10*time.Minute {
		localCatalogMu.Unlock()
		return ent.limits
	}
	localCatalogMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if strings.HasSuffix(strings.ToLower(cmdPath), ".js") {
		nodeBin, err := ResolveCLI("node")
		if err != nil {
			return nil
		}
		cmd = exec.CommandContext(ctx, nodeBin, cmdPath, "--list-models", "--mode", "json")
	} else {
		cmd = exec.CommandContext(ctx, cmdPath, "--list-models", "--mode", "json")
	}
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	limits := ParseComateAgentModelLimitsJSON(out)
	localCatalogMu.Lock()
	localCatalogCache[cmdPath] = cachedCatalogEntry{limits: limits, fetched: time.Now()}
	localCatalogMu.Unlock()
	return limits
}
