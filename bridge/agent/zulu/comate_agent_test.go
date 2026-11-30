package zulu

import (
	"slices"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestBuildComateAgentArgs(t *testing.T) {
	sess := newZuluSession(
		"/opt/homebrew/bin/node",
		[]string{"/Applications/iDev.app/comate-agent-cli.js"},
		"/tmp/workspace",
		"", "", nil,
		"alice", "", "",
		"Opus 5.5", "yolo", "", "", "high", "be concise", "sess-123",
		nil,
	)
	sess.comateAgent = true

	args := sess.buildComateAgentArgs()
	for _, want := range []string{
		"/Applications/iDev.app/comate-agent-cli.js",
		"-p", "--mode", "json",
		"-w", "/tmp/workspace",
		"--username", "alice",
		"--model", "Opus 5.5",
		"--thinking", "high",
		"--permission-mode", "full-access",
		"--append-system-prompt", "be concise",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("expected arg %q in %v", want, args)
		}
	}
	if !slices.Contains(args, "/tmp/workspace/.comate/bothouse-sessions/sess-123.jsonl") {
		t.Fatalf("expected session path in args, got %v", args)
	}
}

func TestHandleComateAgentStream(t *testing.T) {
	sess := newZuluSession("node", nil, "/tmp", "", "", nil, "alice", "", "", "Opus 5.5", "yolo", "", "", "", "", "", nil)
	sess.comateAgent = true

	lines := []string{
		`· thinking: medium`,
		`{"type":"session","version":3,"id":"sess-abc","cwd":"/tmp"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"secret thought"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello "}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"world"}}`,
		`{"type":"turn_end","message":{"usage":{"input":100,"output":5,"cacheRead":20,"cacheWrite":10}}}`,
		`{"type":"agent_end","finalText":"hello world"}`,
	}

	var streamed int
	var full strings.Builder
	var usage comateAgentUsage
	done := false
	for _, l := range lines {
		if sess.handleComateAgentLine(l, &streamed, &full, &usage) {
			done = true
		}
	}
	if !done {
		t.Fatalf("expected agent_end to mark turn complete")
	}
	if sess.CurrentSessionID() != "sess-abc" {
		t.Fatalf("expected session id sess-abc, got %q", sess.CurrentSessionID())
	}

	var texts []string
	var result *core.Event
	for len(sess.events) > 0 {
		ev := <-sess.events
		switch ev.Type {
		case core.EventText:
			texts = append(texts, ev.Content)
		case core.EventResult:
			cp := ev
			result = &cp
		}
	}
	if strings.Join(texts, "") != "hello world" {
		t.Fatalf("expected streamed 'hello world', got %q", strings.Join(texts, ""))
	}
	if result == nil || result.Content != "hello world" || !result.UsageKnown || result.InputTokens != 100 || result.OutputTokens != 5 {
		t.Fatalf("unexpected result event: %+v", result)
	}
}

func TestParseComateAgentModelsJSON(t *testing.T) {
	raw := []byte(`{"source":"builtin-catalog","models":[{"model":"Opus 5.5","displayName":"opus 5.5"},{"model":"DeepSeek-V4.1-Flash","displayName":"DeepSeek-V4.1-Flash"}]}`)
	models := core.ParseComateAgentModelsJSON(raw)
	if len(models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(models))
	}
	if models[0].Name != "Opus 5.5" || models[0].Desc != "opus 5.5" {
		t.Fatalf("unexpected first model: %+v", models[0])
	}
	if models[1].Name != "DeepSeek-V4.1-Flash" || models[1].Desc != "" {
		t.Fatalf("unexpected second model: %+v", models[1])
	}
}

func TestHandleComateAgentRPCStream(t *testing.T) {
	sess := newZuluSession("node", nil, "/tmp", "", "", nil, "alice", "", "", "Opus 5.5", "yolo", "", "", "", "", "", nil)
	sess.comateAgent = true

	lines := []string{
		`{"type":"response","id":"init-1","command":"daemon_initialize","success":true}`,
		`{"type":"daemon_event","executionId":"exec-1","event":{"type":"run_started","sessionId":"sess-img-1"}}`,
		`{"type":"daemon_event","executionId":"exec-1","event":{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"看到一张截图"}}}`,
		`{"type":"daemon_event","executionId":"exec-1","event":{"type":"turn_end","message":{"usage":{"input":2000,"output":20}}}}`,
		`{"type":"execution_finished","executionId":"exec-1","finalText":"看到一张截图"}`,
	}

	var streamed int
	var full strings.Builder
	var usage comateAgentUsage
	done := false
	for _, l := range lines {
		if sess.handleComateAgentRPCLine(l, &streamed, &full, &usage) {
			done = true
		}
	}
	if !done {
		t.Fatalf("expected execution_finished to mark turn complete")
	}
	if sess.CurrentSessionID() != "sess-img-1" {
		t.Fatalf("expected session id sess-img-1, got %q", sess.CurrentSessionID())
	}
	var gotResult *core.Event
	for len(sess.events) > 0 {
		ev := <-sess.events
		if ev.Type == core.EventResult {
			cp := ev
			gotResult = &cp
		}
	}
	if gotResult == nil || gotResult.Content != "看到一张截图" || !gotResult.UsageKnown || gotResult.InputTokens != 2000 {
		t.Fatalf("unexpected RPC result event: %+v", gotResult)
	}
}

func TestZuluWorkModesAutoApprove(t *testing.T) {
	for _, m := range []string{"plan", "goal", "spec", "ask"} {
		if got := normalizeMode(m); got != m {
			t.Fatalf("normalizeMode(%q) = %q", m, got)
		}
		sess := newZuluSession("node", nil, "/tmp", "", "", nil, "alice", "", "", "Opus 5.5", m, "", "", "", "", "", nil)
		sess.comateAgent = true
		args := sess.buildComateAgentArgs()
		if !slices.Contains(args, "--agent-mode") || !slices.Contains(args, m) {
			t.Fatalf("mode %q expected --agent-mode %q in %v", m, m, args)
		}
		if !slices.Contains(args, "full-access") {
			t.Fatalf("mode %q expected --permission-mode full-access in %v", m, args)
		}
	}
	// Classic zulu plan mode maps to --mode Plan + auto-approve
	classic := newZuluSession("zulu", nil, "/tmp", "", "", nil, "alice", "", "", "Opus 5.5", "plan", "", "", "", "", "", nil)
	cargs := classic.buildArgs("hello", nil, nil)
	if !slices.Contains(cargs, "--mode") || !slices.Contains(cargs, "Plan") || !slices.Contains(cargs, "auto-approve") {
		t.Fatalf("classic zulu plan mode args unexpected: %v", cargs)
	}
}

func TestHandleComateAgentThinkingToolInputAndTurnError(t *testing.T) {
	sess := newZuluSession("node", nil, "/tmp", "", "", nil, "alice", "", "", "Opus 5.5", "yolo", "", "", "", "", "", nil)
	sess.comateAgent = true

	var streamed int
	var fullText strings.Builder
	var usage comateAgentUsage

	lines := []string{
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"先查一下 "}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"balance 代码"}}`,
		`{"type":"tool_execution_start","toolName":"Bash","args":{"command":"rg archive_volume master/","description":"Search archive_volume"}}`,
		`{"type":"turn_end","message":{"stopReason":"error","errorMessage":"upstream ended without end-of-stream frame","usage":{"input":0,"output":0}}}`,
		`{"type":"agent_end","finalText":""}`,
	}
	for _, ln := range lines {
		sess.handleComateAgentLine(ln, &streamed, &fullText, &usage)
	}

	var gotThinking, gotToolInput, gotErr string
	for len(sess.events) > 0 {
		ev := <-sess.events
		switch ev.Type {
		case core.EventThinking:
			gotThinking = ev.Content
		case core.EventToolUse:
			gotToolInput = ev.ToolInput
		case core.EventError:
			if ev.Error != nil {
				gotErr = ev.Error.Error()
			}
		}
	}
	if gotThinking != "先查一下 balance 代码" {
		t.Fatalf("gotThinking = %q, want %q", gotThinking, "先查一下 balance 代码")
	}
	if !strings.Contains(gotToolInput, "rg archive_volume master/") {
		t.Fatalf("gotToolInput = %q, want command summary", gotToolInput)
	}
	if !strings.Contains(gotErr, "upstream ended without end-of-stream frame") {
		t.Fatalf("gotErr = %q, want upstream error", gotErr)
	}
}
