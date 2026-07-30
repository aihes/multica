package handler

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
)

func TestEffectiveSkillBundleFingerprintIsStableAndContentSensitive(t *testing.T) {
	refs := []service.AgentSkillRefData{
		{ID: "builtin:documents", Source: "builtin", Hash: "hash-docs"},
		{ID: "workspace-skill", Source: "workspace", Hash: "hash-workspace"},
	}
	disabled := []DisabledRuntimeSkill{
		{Provider: "codex", Root: "provider", Key: "secret-skill", Name: "Secret skill"},
		{Provider: "codex", Root: "plugin", Plugin: "tools", Key: "unsafe", Name: "Unsafe"},
	}

	want := effectiveSkillBundleFingerprint(refs, disabled)
	if want == "" {
		t.Fatal("fingerprint must not be empty")
	}

	reorderedRefs := []service.AgentSkillRefData{refs[1], refs[0]}
	reorderedDisabled := []DisabledRuntimeSkill{disabled[1], disabled[0]}
	if got := effectiveSkillBundleFingerprint(reorderedRefs, reorderedDisabled); got != want {
		t.Fatalf("reordering changed fingerprint: got %q want %q", got, want)
	}

	changedRefs := append([]service.AgentSkillRefData(nil), refs...)
	changedRefs[0].Hash = "hash-docs-v2"
	if got := effectiveSkillBundleFingerprint(changedRefs, disabled); got == want {
		t.Fatal("Skill content hash change must change the fingerprint")
	}

	changedDisabled := append([]DisabledRuntimeSkill(nil), disabled...)
	changedDisabled[0].Key = "another-skill"
	if got := effectiveSkillBundleFingerprint(refs, changedDisabled); got == want {
		t.Fatal("disabled Skill change must change the fingerprint")
	}
}

func TestMayResumeChatProviderSession(t *testing.T) {
	current := "current-fingerprint"
	same := pgtype.Text{String: current, Valid: true}
	different := pgtype.Text{String: "old-fingerprint", Valid: true}

	tests := []struct {
		name        string
		channelType string
		current     string
		stored      pgtype.Text
		want        bool
	}{
		{name: "same Feishu bundle resumes", channelType: "feishu", current: current, stored: same, want: true},
		{name: "changed Feishu bundle refreshes", channelType: "feishu", current: current, stored: different, want: false},
		{name: "legacy empty Feishu fingerprint refreshes once", channelType: "feishu", current: current, stored: pgtype.Text{}, want: false},
		{name: "missing current Feishu fingerprint fails closed", channelType: "feishu", current: "", stored: same, want: false},
		{name: "web chat unaffected", channelType: "", current: current, stored: different, want: true},
		{name: "Slack chat unaffected", channelType: "slack", current: current, stored: different, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := mayResumeChatProviderSession(tc.channelType, tc.current, tc.stored); got != tc.want {
				t.Fatalf("mayResumeChatProviderSession() = %v, want %v", got, tc.want)
			}
		})
	}
}
