package zulu

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Compile-time check that zuluSession satisfies core.SubTaskReporter.
var _ core.SubTaskReporter = (*zuluSession)(nil)

func isSubAgentTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "agent", "task", "delegate_subagent", "subagent":
		return true
	default:
		return false
	}
}

func (s *zuluSession) SubTasks() (uint64, []core.SubTask, []core.SubTask) {
	s.subTaskMu.Lock()
	defer s.subTaskMu.Unlock()
	cur := append([]core.SubTask(nil), s.subTasks...)
	prev := append([]core.SubTask(nil), s.prevSubTasks...)
	return s.subTaskGen, cur, prev
}

func (s *zuluSession) SubTasksChanged() <-chan struct{} {
	return s.subTaskCh
}

func (s *zuluSession) notifySubTasksLocked() {
	if s.subTaskClosed || s.subTaskCh == nil {
		return
	}
	select {
	case s.subTaskCh <- struct{}{}:
	default:
	}
}

func (s *zuluSession) startSubTask(callID, toolName string, args map[string]any) {
	if callID == "" {
		callID = toolName + "-" + time.Now().Format("150405.000")
	}
	desc := summarizeComateToolInput(toolName, args)
	if desc == "" {
		desc = toolName
	}
	name := ""
	for _, k := range []string{"subagent_type", "role", "name", "type"} {
		if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
			name = strings.TrimSpace(v)
			break
		}
	}

	s.subTaskMu.Lock()
	defer s.subTaskMu.Unlock()

	// Rotate generation when starting a new batch after every previous row finished.
	if len(s.subTasks) > 0 {
		anyLive := false
		for _, t := range s.subTasks {
			if t.Live() {
				anyLive = true
				break
			}
		}
		if !anyLive {
			s.prevSubTasks = append([]core.SubTask(nil), s.subTasks...)
			s.subTasks = nil
			s.subTaskGen++
		}
	}

	for i := range s.subTasks {
		if s.subTasks[i].ID == callID {
			s.subTasks[i].Description = desc
			if name != "" {
				s.subTasks[i].Name = name
			}
			s.subTasks[i].Status = core.SubTaskRunning
			s.notifySubTasksLocked()
			return
		}
	}

	s.subTasks = append(s.subTasks, core.SubTask{
		ID:          callID,
		Name:        name,
		Description: desc,
		Status:      core.SubTaskRunning,
		StartedAt:   time.Now(),
	})
	s.notifySubTasksLocked()
}

func (s *zuluSession) finishSubTask(callID string, isError bool, summary string) {
	if callID == "" {
		return
	}
	s.subTaskMu.Lock()
	defer s.subTaskMu.Unlock()

	for i := range s.subTasks {
		if s.subTasks[i].ID == callID {
			if isError {
				s.subTasks[i].Status = core.SubTaskFailed
			} else {
				s.subTasks[i].Status = core.SubTaskCompleted
			}
			s.subTasks[i].EndedAt = time.Now()
			if summary != "" {
				s.subTasks[i].Summary = summary
			}
			s.notifySubTasksLocked()
			return
		}
	}
}

func (s *zuluSession) finishAllRunningSubTasks(status core.SubTaskStatus) {
	s.subTaskMu.Lock()
	defer s.subTaskMu.Unlock()

	changed := false
	now := time.Now()
	for i := range s.subTasks {
		if s.subTasks[i].Live() {
			s.subTasks[i].Status = status
			s.subTasks[i].EndedAt = now
			changed = true
		}
	}
	if changed {
		s.notifySubTasksLocked()
	}
}

func (s *zuluSession) closeSubTasks() {
	s.subTaskMu.Lock()
	defer s.subTaskMu.Unlock()
	if !s.subTaskClosed && s.subTaskCh != nil {
		s.subTaskClosed = true
		close(s.subTaskCh)
	}
}

func extractComateToolResultSummary(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	var text string
	if err := json.Unmarshal(raw, &parts); err == nil {
		for _, p := range parts {
			if t := strings.TrimSpace(p.Text); t != "" {
				text = t
				break
			}
		}
	} else {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			text = strings.TrimSpace(s)
		}
	}
	if text == "" {
		return ""
	}
	// Take first non-empty line, truncated to 120 runes.
	for _, ln := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			r := []rune(t)
			if len(r) > 120 {
				return string(r[:120]) + "…"
			}
			return t
		}
	}
	return ""
}
