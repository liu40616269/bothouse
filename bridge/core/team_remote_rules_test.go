package core

import (
	"strings"
	"testing"
)

func TestRemoteTeamRulesReplaceHostLocalBridgeInstructions(t *testing.T) {
	localEng := NewEngine("local", nil, nil, "", LangChinese)
	localRules := localEng.rulesForSession(DispatchMixed, "discord:123")
	if !strings.HasPrefix(localRules, "[团队模式规矩") {
		t.Fatalf("local engine should get full team-mode rules, got: %q", localRules[:min(80, len(localRules))])
	}

	remoteEng := NewEngine("remote", nil, nil, "", LangChinese)
	remoteEng.TeamRemote = true
	remoteRules := remoteEng.rulesForSession(DispatchMixed, "discord:123")
	if !strings.HasPrefix(remoteRules, "[远端执行角色规矩") {
		t.Fatalf("remote engine should get remote team rules, got: %q", remoteRules[:min(80, len(remoteRules))])
	}
	if strings.Contains(remoteRules, "跑 `ws-handoff") {
		t.Fatalf("remote rules must not instruct running ws-handoff: %q", remoteRules)
	}
	if !strings.Contains(remoteRules, "不要尝试查找或调用它们") {
		t.Fatalf("remote rules should explicitly warn against invoking host-local bridge CLIs: %q", remoteRules)
	}
}
