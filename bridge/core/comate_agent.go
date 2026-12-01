package core

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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

// ParseOpenAIModelsJSON parses an OpenAI-compatible `/v1/models` JSON response.
func ParseOpenAIModelsJSON(raw []byte) []ModelOption {
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]ModelOption, 0, len(payload.Data))
	for _, m := range payload.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ModelOption{Name: id})
	}
	return out
}

// MergeModelOptions merges primary (e.g. offline catalog with descriptions) and
// extra (e.g. live OneAPI `/v1/models`) lists, deduplicating case-insensitively
// and sorting alphabetically so newly released gateway models appear alongside
// built-in catalog models.
func MergeModelOptions(primary, extra []ModelOption) []ModelOption {
	if len(extra) == 0 {
		return primary
	}
	byKey := make(map[string]ModelOption, len(primary)+len(extra))
	for _, m := range primary {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			continue
		}
		byKey[strings.ToLower(name)] = ModelOption{Name: name, Desc: strings.TrimSpace(m.Desc), Alias: strings.TrimSpace(m.Alias)}
	}
	for _, m := range extra {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, exists := byKey[key]; !exists {
			byKey[key] = ModelOption{Name: name, Desc: strings.TrimSpace(m.Desc), Alias: strings.TrimSpace(m.Alias)}
		}
	}
	out := make([]ModelOption, 0, len(byKey))
	for _, m := range byKey {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func readOneAPIDefaultBaseURLFromCLI() string {
	_, scriptPath, ok := ResolveLocalComateAgent()
	if !ok || scriptPath == "" {
		return ""
	}
	defaultsPath := filepath.Join(filepath.Dir(scriptPath), "generated", "oneapi-defaults.js")
	raw, err := os.ReadFile(defaultsPath)
	if err != nil {
		return ""
	}
	text := string(raw)
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start < 0 || end <= start {
		return ""
	}
	var payload struct {
		BaseURL string `json:"baseUrl"`
		Origin  string `json:"origin"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &payload); err != nil {
		return ""
	}
	if u := strings.TrimSpace(payload.BaseURL); u != "" {
		return u
	}
	return strings.TrimSpace(payload.Origin)
}

func readLocalComateOneAPIToken(username string) (token string, baseURL string) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", ""
	}
	dir := filepath.Join(home, ".comate", "oneapi-token")
	var target string
	if u := strings.TrimSpace(username); u != "" {
		cand := filepath.Join(dir, u)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			target = cand
		}
	}
	if target == "" {
		if u := DetectComateUsername(); u != "" {
			cand := filepath.Join(dir, u)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				target = cand
			}
		}
	}
	if target == "" {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return "", ""
		}
		var bestMod time.Time
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if info, err := e.Info(); err == nil && (target == "" || info.ModTime().After(bestMod)) {
				target = filepath.Join(dir, e.Name())
				bestMod = info.ModTime()
			}
		}
	}
	if target == "" {
		return "", ""
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return "", ""
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "", ""
	}
	var payload struct {
		OneAPIToken   string `json:"oneapiToken"`
		OneAPIBaseURL string `json:"oneapiBaseUrl"`
		Token         string `json:"token"`
		APIKey        string `json:"apiKey"`
		BaseURL       string `json:"baseUrl"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err == nil {
		tok := strings.TrimSpace(payload.OneAPIToken)
		if tok == "" {
			tok = strings.TrimSpace(payload.Token)
		}
		if tok == "" {
			tok = strings.TrimSpace(payload.APIKey)
		}
		base := strings.TrimSpace(payload.OneAPIBaseURL)
		if base == "" {
			base = strings.TrimSpace(payload.BaseURL)
		}
		return tok, base
	}
	return text, ""
}

// FetchComateOneAPIModels queries the live OpenAI-compatible `/v1/models`
// endpoint using the local `~/.comate/oneapi-token/<user>` credentials so
// newly released gateway models (not yet in comate-agent's offline catalog)
// are discoverable in `/model` and the Web UI dropdown.
func FetchComateOneAPIModels(ctx context.Context, username string) []ModelOption {
	tok, base := readLocalComateOneAPIToken(username)
	if tok == "" {
		return nil
	}
	if base == "" {
		base = strings.TrimSpace(os.Getenv("ONEAPI_BASE_URL"))
	}
	if base == "" {
		base = readOneAPIDefaultBaseURLFromCLI()
	}
	if base == "" {
		return nil
	}
	base = strings.TrimRight(base, "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(qctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var buf strings.Builder
	tmp := make([]byte, 4096)
	for buf.Len() < 1<<20 {
		n, rerr := resp.Body.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if rerr != nil {
			break
		}
	}
	return ParseOpenAIModelsJSON([]byte(buf.String()))
}
