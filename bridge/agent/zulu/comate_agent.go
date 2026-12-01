package zulu

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

type comateAgentUsage struct {
	known       bool
	input       int
	output      int
	cacheRead   int
	cacheWrite  int
	thinkingBuf strings.Builder
	lastErr     string
}

func (s *zuluSession) buildComateAgentArgs() []string {
	args := make([]string, 0, len(s.extraArgs)+16)
	args = append(args, s.extraArgs...)
	args = append(args, "-p", "--mode", "json", "-w", s.workDir)
	if s.username != "" {
		args = append(args, "--username", s.username)
	}
	if cid := s.CurrentSessionID(); cid != "" {
		sessPath := cid
		if !filepath.IsAbs(sessPath) {
			sessPath = filepath.Join(s.workDir, ".comate", "bothouse-sessions", cid+".jsonl")
		}
		args = append(args, "--session", sessPath)
	}
	if m := s.currentModel(); m != "" {
		args = append(args, "--model", m)
	}
	if s.thinking != "" {
		args = append(args, "--thinking", s.thinking)
	} else if s.effort != "" {
		args = append(args, "--thinking", s.effort)
	}
	if s.appendPrompt != "" {
		args = append(args, "--append-system-prompt", s.appendPrompt)
	}
	mode := s.currentMode()
	switch mode {
	case "plan", "goal", "spec", "ask":
		args = append(args, "--agent-mode", mode)
	}
	if mode == "default" {
		args = append(args, "--permission-mode", "approval-required")
	} else {
		args = append(args, "--permission-mode", "full-access")
	}
	return args
}

func (s *zuluSession) runRemoteComateAgent(prompt string) {
	args := make([]string, 0, 16)
	args = append(args, "-p", "--mode", "json", "-w", s.workDir)
	if s.username != "" {
		args = append(args, "--username", s.username)
	}
	if cid := s.CurrentSessionID(); cid != "" {
		sessPath := cid
		if !strings.HasPrefix(sessPath, "/") && !strings.HasPrefix(sessPath, "~/") {
			sessPath = strings.TrimRight(s.workDir, "/") + "/.comate/bothouse-sessions/" + cid + ".jsonl"
		}
		args = append(args, "--session", sessPath)
	}
	if m := s.currentModel(); m != "" {
		args = append(args, "--model", m)
	}
	if s.thinking != "" {
		args = append(args, "--thinking", s.thinking)
	} else if s.effort != "" {
		args = append(args, "--thinking", s.effort)
	}
	if s.appendPrompt != "" {
		args = append(args, "--append-system-prompt", s.appendPrompt)
	}
	mode := s.currentMode()
	switch mode {
	case "plan", "goal", "spec", "ask":
		args = append(args, "--agent-mode", mode)
	}
	if mode == "default" {
		args = append(args, "--permission-mode", "approval-required")
	} else {
		args = append(args, "--permission-mode", "full-access")
	}

	script := core.BuildRemoteComateAgentTurnScript(args, s.username, s.extraEnv, prompt)
	var streamedBytes int
	var completedEmitted bool
	var lastText strings.Builder
	var usage comateAgentUsage

	err := core.StreamRemoteScript(s.ctx, core.SSHExecConfig{
		RemoteHost: s.remoteHost,
		RelayHost:  s.relayHost,
		SSHArgs:    s.sshArgs,
	}, script, func(raw string) {
		line := strings.TrimSpace(raw)
		if line == "" {
			return
		}
		if s.handleComateAgentLine(line, &streamedBytes, &lastText, &usage) {
			completedEmitted = true
		}
	})
	if !completedEmitted {
		if err != nil {
			s.emitError(fmt.Errorf("comate-agent remote (%s): %w", s.remoteHost, err))
			return
		}
		ev := core.Event{
			Type:                 core.EventResult,
			Content:              lastText.String(),
			StreamedContentBytes: streamedBytes,
			SessionID:            s.CurrentSessionID(),
			Done:                 true,
		}
		if usage.known {
			ev.InputTokens = usage.input
			ev.OutputTokens = usage.output
		}
		s.emit(ev)
	}
}

func (s *zuluSession) runComateAgentTurn(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) {
	if len(images) > 0 {
		s.runComateAgentRPCTurn(prompt, messageID, images, files)
		return
	}
	var filePaths []string
	if len(files) > 0 {
		filePaths = core.SaveFilesToDisk(s.workDir, messageID, files)
	}
	if len(filePaths) > 0 {
		var sb strings.Builder
		sb.WriteString(prompt)
		for _, p := range filePaths {
			sb.WriteString("\n[Attached file: " + p + "]")
		}
		prompt = sb.String()
	}

	args := s.buildComateAgentArgs()
	cmd := exec.CommandContext(s.ctx, s.cmd, args...)
	cmd.Dir = s.workDir
	cmd.Stdin = strings.NewReader(prompt)

	// Only supply fallback context window / max tokens when the model is absent
	// from comate-agent's own catalog so upstream catalog updates are never masked.
	extra := append([]string(nil), s.extraEnv...)
	inCatalog, ctxWin, maxTok := core.ResolveComateAgentModelLimits(s.currentModel(), core.CachedLocalComateAgentCatalog(s.cmd))
	if !inCatalog {
		if !hasEnvKey(extra, "ONEAPI_CONTEXT_WINDOW") {
			extra = append(extra, fmt.Sprintf("ONEAPI_CONTEXT_WINDOW=%d", ctxWin))
		}
		if !hasEnvKey(extra, "ONEAPI_MAX_TOKENS") {
			extra = append(extra, fmt.Sprintf("ONEAPI_MAX_TOKENS=%d", maxTok))
		}
	}
	cmd.Env = core.MergeEnv(cmd.Environ(), extra)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.emitError(fmt.Errorf("comate-agent: stdout pipe: %w", err))
		return
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		s.emitError(fmt.Errorf("comate-agent: start %s: %w", s.cmd, err))
		return
	}

	var streamedBytes int
	var fullText strings.Builder
	var lastUsage comateAgentUsage
	var completedEmitted bool

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		done := s.handleComateAgentLine(scanner.Text(), &streamedBytes, &fullText, &lastUsage)
		if done {
			completedEmitted = true
		}
	}

	waitErr := cmd.Wait()
	if !completedEmitted {
		if waitErr != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				s.emitError(fmt.Errorf("comate-agent: %w: %s", waitErr, msg))
			} else {
				s.emitError(fmt.Errorf("comate-agent: %w", waitErr))
			}
			return
		}
		s.emit(core.Event{
			Type:                     core.EventResult,
			Content:                  fullText.String(),
			StreamedContentBytes:     streamedBytes,
			SessionID:                s.CurrentSessionID(),
			UsageKnown:               lastUsage.known,
			InputTokens:              lastUsage.input,
			OutputTokens:             lastUsage.output,
			CacheReadInputTokens:     lastUsage.cacheRead,
			CacheCreationInputTokens: lastUsage.cacheWrite,
			Done:                     true,
		})
	}
}

type comateAgentLine struct {
	Type                  string          `json:"type"`
	ID                    string          `json:"id"`
	ToolCallID            string          `json:"toolCallId"`
	ToolName              string          `json:"toolName"`
	Args                  map[string]any  `json:"args"`
	Result                json.RawMessage `json:"result"`
	IsError               bool            `json:"isError"`
	FinalText             string          `json:"finalText"`
	AssistantMessageEvent *struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	} `json:"assistantMessageEvent"`
	Message *struct {
		StopReason   string `json:"stopReason"`
		ErrorMessage string `json:"errorMessage"`
		Usage        *struct {
			Input      int `json:"input"`
			Output     int `json:"output"`
			CacheRead  int `json:"cacheRead"`
			CacheWrite int `json:"cacheWrite"`
		} `json:"usage"`
	} `json:"message"`
	Error string `json:"error"`
}

func (s *zuluSession) flushComateThinking(lastUsage *comateAgentUsage) {
	if lastUsage == nil || lastUsage.thinkingBuf.Len() == 0 {
		return
	}
	text := strings.TrimSpace(lastUsage.thinkingBuf.String())
	lastUsage.thinkingBuf.Reset()
	if text != "" {
		s.emit(core.Event{
			Type:    core.EventThinking,
			Content: text,
		})
	}
}

func summarizeComateToolInput(toolName string, args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k].(string); ok {
				if t := strings.TrimSpace(v); t != "" {
					return t
				}
			}
		}
		return ""
	}
	truncate := func(s string, maxRunes int) string {
		s = strings.Join(strings.Fields(s), " ")
		r := []rune(s)
		if len(r) > maxRunes {
			return string(r[:maxRunes]) + "…"
		}
		return s
	}

	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "bash", "run_command", "shell":
		cmd := str("command", "cmd")
		desc := str("description")
		if cmd != "" && desc != "" {
			return truncate(desc+" (`"+cmd+"`)", 160)
		}
		if cmd != "" {
			return truncate("`"+cmd+"`", 160)
		}
		return truncate(desc, 160)
	case "read", "write", "edit", "multiedit", "view_file":
		p := str("file_path", "path", "filePath", "target_file")
		if p != "" {
			return truncate(p, 160)
		}
	case "grep", "glob", "search":
		pat := str("pattern", "query")
		p := str("path", "dir", "directory")
		if pat != "" && p != "" {
			return truncate(pat+" in "+p, 160)
		}
		if pat != "" {
			return truncate(pat, 160)
		}
		if p != "" {
			return truncate(p, 160)
		}
	case "webfetch", "websearch":
		if v := str("url", "query"); v != "" {
			return truncate(v, 160)
		}
	case "task", "agent", "delegate_subagent":
		if v := str("description", "prompt", "task"); v != "" {
			return truncate(v, 160)
		}
	}

	if v := str("description", "command", "file_path", "path", "pattern", "query", "url"); v != "" {
		return truncate(v, 160)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return ""
	}
	return truncate(string(raw), 160)
}

func (s *zuluSession) handleComateAgentLine(line string, streamedBytes *int, fullText *strings.Builder, lastUsage *comateAgentUsage) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var ev comateAgentLine
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return false
	}

	switch ev.Type {
	case "session":
		if ev.ID != "" && s.CurrentSessionID() == "" {
			s.sessionID.Store(ev.ID)
		}
	case "message_update":
		if ev.AssistantMessageEvent != nil && ev.AssistantMessageEvent.Delta != "" {
			switch ev.AssistantMessageEvent.Type {
			case "thinking_delta", "reasoning_delta":
				if lastUsage != nil {
					lastUsage.thinkingBuf.WriteString(ev.AssistantMessageEvent.Delta)
				}
			case "text_delta":
				s.flushComateThinking(lastUsage)
				if lastUsage != nil {
					lastUsage.lastErr = ""
				}
				*streamedBytes += len(ev.AssistantMessageEvent.Delta)
				fullText.WriteString(ev.AssistantMessageEvent.Delta)
				s.emit(core.Event{
					Type:    core.EventText,
					Content: ev.AssistantMessageEvent.Delta,
				})
			}
		}
	case "tool_execution_start":
		s.flushComateThinking(lastUsage)
		if ev.ToolName != "" {
			if isSubAgentTool(ev.ToolName) {
				s.startSubTask(ev.ToolCallID, ev.ToolName, ev.Args)
			}
			s.emit(core.Event{
				Type:         core.EventToolUse,
				ToolName:     ev.ToolName,
				ToolInput:    summarizeComateToolInput(ev.ToolName, ev.Args),
				ToolInputRaw: ev.Args,
			})
		}
	case "tool_execution_end":
		if ev.ToolName != "" && isSubAgentTool(ev.ToolName) {
			s.finishSubTask(ev.ToolCallID, ev.IsError, extractComateToolResultSummary(ev.Result))
		}
	case "turn_end":
		s.flushComateThinking(lastUsage)
		if ev.Message != nil && lastUsage != nil {
			if ev.Message.Usage != nil {
				u := ev.Message.Usage
				lastUsage.known = true
				lastUsage.input = u.Input
				lastUsage.output = u.Output
				lastUsage.cacheRead = u.CacheRead
				lastUsage.cacheWrite = u.CacheWrite
			}
			if ev.Message.StopReason == "error" && strings.TrimSpace(ev.Message.ErrorMessage) != "" {
				lastUsage.lastErr = strings.TrimSpace(ev.Message.ErrorMessage)
			} else if ev.Message.StopReason != "" && ev.Message.StopReason != "error" {
				lastUsage.lastErr = ""
			}
		}
	case "agent_end":
		s.flushComateThinking(lastUsage)
		s.finishAllRunningSubTasks(core.SubTaskCompleted)
		if ev.Error != "" {
			s.emitError(fmt.Errorf("comate-agent: %s", ev.Error))
			return true
		}
		content := fullText.String()
		if content == "" && ev.FinalText != "" {
			content = ev.FinalText
		}
		if strings.TrimSpace(content) == "" && lastUsage != nil && lastUsage.lastErr != "" {
			s.emitError(fmt.Errorf("comate-agent: %s", lastUsage.lastErr))
			return true
		}
		if *streamedBytes > len(content) {
			*streamedBytes = len(content)
		}
		s.emit(core.Event{
			Type:                     core.EventResult,
			Content:                  content,
			StreamedContentBytes:     *streamedBytes,
			SessionID:                s.CurrentSessionID(),
			UsageKnown:               lastUsage.known,
			InputTokens:              lastUsage.input,
			OutputTokens:             lastUsage.output,
			CacheReadInputTokens:     lastUsage.cacheRead,
			CacheCreationInputTokens: lastUsage.cacheWrite,
			Done:                     true,
		})
		return true
	}
	return false
}

func (s *zuluSession) buildComateAgentRPCArgs() []string {
	args := make([]string, 0, len(s.extraArgs)+18)
	args = append(args, s.extraArgs...)
	args = append(args, "--mode", "rpc", "--rpc-extensions", "daemon-v1", "-w", s.workDir)
	if s.username != "" {
		args = append(args, "--username", s.username)
	}
	if cid := s.CurrentSessionID(); cid != "" {
		sessPath := cid
		if !filepath.IsAbs(sessPath) {
			sessPath = filepath.Join(s.workDir, ".comate", "bothouse-sessions", cid+".jsonl")
		}
		args = append(args, "--session", sessPath)
	}
	if m := s.currentModel(); m != "" {
		args = append(args, "--model", m)
	}
	if s.thinking != "" {
		args = append(args, "--thinking", s.thinking)
	} else if s.effort != "" {
		args = append(args, "--thinking", s.effort)
	}
	if s.appendPrompt != "" {
		args = append(args, "--append-system-prompt", s.appendPrompt)
	}
	mode := s.currentMode()
	switch mode {
	case "plan", "goal", "spec", "ask":
		args = append(args, "--agent-mode", mode)
	}
	if mode == "default" {
		args = append(args, "--permission-mode", "approval-required")
	} else {
		args = append(args, "--permission-mode", "full-access")
	}
	return args
}

func normalizeImageMIME(img core.ImageAttachment) string {
	mime := strings.ToLower(strings.TrimSpace(img.MimeType))
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mime
	case "image/jpg":
		return "image/jpeg"
	}
	if len(img.Data) > 0 {
		detected := http.DetectContentType(img.Data)
		switch detected {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
			return detected
		}
	}
	return "image/png"
}

func (s *zuluSession) runComateAgentRPCTurn(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) {
	if len(files) > 0 {
		filePaths := core.SaveFilesToDisk(s.workDir, messageID, files)
		if len(filePaths) > 0 {
			var sb strings.Builder
			sb.WriteString(prompt)
			for _, p := range filePaths {
				sb.WriteString("\n[Attached file: " + p + "]")
			}
			prompt = sb.String()
		}
	}
	if strings.TrimSpace(prompt) == "" {
		prompt = "请查看并分析这张图片。"
	}

	args := s.buildComateAgentRPCArgs()
	cmd := exec.CommandContext(s.ctx, s.cmd, args...)
	cmd.Dir = s.workDir

	extra := append([]string(nil), s.extraEnv...)
	inCatalog, ctxWin, maxTok := core.ResolveComateAgentModelLimits(s.currentModel(), core.CachedLocalComateAgentCatalog(s.cmd))
	if !inCatalog {
		if !hasEnvKey(extra, "ONEAPI_CONTEXT_WINDOW") {
			extra = append(extra, fmt.Sprintf("ONEAPI_CONTEXT_WINDOW=%d", ctxWin))
		}
		if !hasEnvKey(extra, "ONEAPI_MAX_TOKENS") {
			extra = append(extra, fmt.Sprintf("ONEAPI_MAX_TOKENS=%d", maxTok))
		}
	}
	if !hasEnvKey(extra, "ONEAPI_IMAGE_TOKEN_UPPER_BOUND") {
		extra = append(extra, "ONEAPI_IMAGE_TOKEN_UPPER_BOUND=4096")
	}
	if m := s.currentModel(); m != "" && !hasEnvKey(extra, "COMATE_AGENT_MODEL_CAPABILITIES") {
		if capJSON, err := json.Marshal(map[string]any{
			"models": []map[string]any{{
				"model":         m,
				"contextWindow": ctxWin,
				"maxTokens":     maxTok,
				"imageInput":    true,
			}},
		}); err == nil {
			extra = append(extra, "COMATE_AGENT_MODEL_CAPABILITIES="+string(capJSON))
		}
	}
	cmd.Env = core.MergeEnv(cmd.Environ(), extra)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.emitError(fmt.Errorf("comate-agent rpc: stdin pipe: %w", err))
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.emitError(fmt.Errorf("comate-agent rpc: stdout pipe: %w", err))
		return
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		s.emitError(fmt.Errorf("comate-agent rpc: start %s: %w", s.cmd, err))
		return
	}

	rpcImages := make([]map[string]string, 0, len(images))
	for _, img := range images {
		if len(img.Data) == 0 {
			continue
		}
		rpcImages = append(rpcImages, map[string]string{
			"type":     "image",
			"data":     base64.StdEncoding.EncodeToString(img.Data),
			"mimeType": normalizeImageMIME(img),
		})
	}

	initPayload := map[string]any{
		"id":              "init-1",
		"type":            "daemon_initialize",
		"expectedSession": false,
	}
	if m := s.currentModel(); m != "" {
		initPayload["model"] = m
	}
	promptPayload := map[string]any{
		"id":          "turn-1",
		"type":        "daemon_prompt",
		"executionId": "exec-1",
		"message":     prompt,
		"images":      rpcImages,
	}
	switch s.currentMode() {
	case "plan", "goal", "spec":
		promptPayload["mode"] = s.currentMode()
	}
	initBytes, _ := json.Marshal(initPayload)
	promptBytes, _ := json.Marshal(promptPayload)
	_, _ = stdin.Write(append(initBytes, '\n'))
	_, _ = stdin.Write(append(promptBytes, '\n'))

	var streamedBytes int
	var fullText strings.Builder
	var lastUsage comateAgentUsage
	var completedEmitted bool

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		done := s.handleComateAgentRPCLine(scanner.Text(), &streamedBytes, &fullText, &lastUsage)
		if done {
			completedEmitted = true
			break
		}
	}
	_ = stdin.Close()
	waitErr := cmd.Wait()
	if !completedEmitted {
		if waitErr != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				s.emitError(fmt.Errorf("comate-agent rpc: %w: %s", waitErr, msg))
			} else {
				s.emitError(fmt.Errorf("comate-agent rpc: %w", waitErr))
			}
			return
		}
		s.emit(core.Event{
			Type:                     core.EventResult,
			Content:                  fullText.String(),
			StreamedContentBytes:     streamedBytes,
			SessionID:                s.CurrentSessionID(),
			UsageKnown:               lastUsage.known,
			InputTokens:              lastUsage.input,
			OutputTokens:             lastUsage.output,
			CacheReadInputTokens:     lastUsage.cacheRead,
			CacheCreationInputTokens: lastUsage.cacheWrite,
			Done:                     true,
		})
	}
}

type comateAgentRPCLine struct {
	Type      string          `json:"type"`
	Success   *bool           `json:"success"`
	Error     string          `json:"error"`
	FinalText string          `json:"finalText"`
	Event     json.RawMessage `json:"event"`
}

func (s *zuluSession) handleComateAgentRPCLine(line string, streamedBytes *int, fullText *strings.Builder, lastUsage *comateAgentUsage) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var ev comateAgentRPCLine
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return false
	}
	switch ev.Type {
	case "response":
		if ev.Success != nil && !*ev.Success {
			msg := ev.Error
			if msg == "" {
				msg = "rpc command failed"
			}
			s.emitError(fmt.Errorf("comate-agent: %s", msg))
			return true
		}
	case "daemon_event":
		if len(ev.Event) > 0 {
			var meta struct {
				Type      string `json:"type"`
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(ev.Event, &meta) == nil && meta.Type == "run_started" && meta.SessionID != "" && s.CurrentSessionID() == "" {
				s.sessionID.Store(meta.SessionID)
			}
			// Reuse the standard JSONL event parser for message_update, tool_execution_start, turn_end.
			// Do not terminate on inner agent_end; wait for outer execution_finished.
			inner := string(ev.Event)
			if !strings.Contains(inner, `"type":"agent_end"`) {
				s.handleComateAgentLine(inner, streamedBytes, fullText, lastUsage)
			}
		}
	case "execution_finished":
		content := fullText.String()
		if content == "" && ev.FinalText != "" {
			content = ev.FinalText
		}
		if *streamedBytes > len(content) {
			*streamedBytes = len(content)
		}
		s.emit(core.Event{
			Type:                     core.EventResult,
			Content:                  content,
			StreamedContentBytes:     *streamedBytes,
			SessionID:                s.CurrentSessionID(),
			UsageKnown:               lastUsage.known,
			InputTokens:              lastUsage.input,
			OutputTokens:             lastUsage.output,
			CacheReadInputTokens:     lastUsage.cacheRead,
			CacheCreationInputTokens: lastUsage.cacheWrite,
			Done:                     true,
		})
		return true
	}
	return false
}
