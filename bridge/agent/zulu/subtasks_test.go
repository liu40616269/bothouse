package zulu

import (
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestComateAgentSubTaskReporter(t *testing.T) {
	sess := newZuluSession("node", nil, "/tmp", "", "", nil, "alice", "", "", "GPT-6.2-Sol", "yolo", "", "", "", "", "", nil)
	defer sess.Close()
	sess.comateAgent = true

	var streamed int
	var fullText strings.Builder
	var usage comateAgentUsage

	// 1. Spawn two parallel Agent sub-tasks.
	sess.handleComateAgentLine(`{"type":"tool_execution_start","toolCallId":"call_1","toolName":"Agent","args":{"description":"分析 balance_scheduler","subagent_type":"Explore"}}`, &streamed, &fullText, &usage)
	sess.handleComateAgentLine(`{"type":"tool_execution_start","toolCallId":"call_2","toolName":"Agent","args":{"description":"检查单测覆盖","subagent_type":"Explore"}}`, &streamed, &fullText, &usage)

	gen, tasks, prev := sess.SubTasks()
	if gen != 0 || len(tasks) != 2 || len(prev) != 0 {
		t.Fatalf("unexpected batch 0: gen=%d len=%d prev=%d", gen, len(tasks), len(prev))
	}
	if tasks[0].Status != core.SubTaskRunning || tasks[0].Name != "Explore" || !strings.Contains(tasks[0].Description, "balance_scheduler") {
		t.Fatalf("unexpected task[0]: %+v", tasks[0])
	}

	// Verify change notification channel fired.
	select {
	case <-sess.SubTasksChanged():
	default:
		t.Fatal("expected SubTasksChanged signal")
	}

	// 2. Finish both sub-tasks (one ok, one error).
	sess.handleComateAgentLine(`{"type":"tool_execution_end","toolCallId":"call_1","toolName":"Agent","isError":false,"result":[{"type":"text","text":"已定位 8 处调用点\n详细列表..."}]}`, &streamed, &fullText, &usage)
	sess.handleComateAgentLine(`{"type":"tool_execution_end","toolCallId":"call_2","toolName":"Agent","isError":true,"result":[{"type":"text","text":"timeout"}]}`, &streamed, &fullText, &usage)

	_, tasks, _ = sess.SubTasks()
	if tasks[0].Status != core.SubTaskCompleted || tasks[0].Summary != "已定位 8 处调用点" {
		t.Fatalf("unexpected completed task[0]: %+v", tasks[0])
	}
	if tasks[1].Status != core.SubTaskFailed || tasks[1].Summary != "timeout" {
		t.Fatalf("unexpected failed task[1]: %+v", tasks[1])
	}

	// 3. New batch rotates generation and preserves previous.
	sess.handleComateAgentLine(`{"type":"tool_execution_start","toolCallId":"call_3","toolName":"Agent","args":{"description":"第二轮复核"}}`, &streamed, &fullText, &usage)
	gen, tasks, prev = sess.SubTasks()
	if gen != 1 || len(tasks) != 1 || len(prev) != 2 {
		t.Fatalf("expected generation rotation: gen=%d len=%d prev=%d", gen, len(tasks), len(prev))
	}
}
