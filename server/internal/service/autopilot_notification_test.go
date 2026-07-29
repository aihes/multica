package service

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAutopilotNotificationConfigRoundTrip(t *testing.T) {
	installationID := "63f8c193-6dd2-44ee-957b-bf8f2046c70d"
	want := AutopilotNotificationConfig{
		RecipientMode: AutopilotNotificationRecipientCreator,
		Channels: AutopilotNotificationChannels{
			Inbox: true,
			Lark:  true,
		},
		Events: []string{
			AutopilotNotificationEventCompleted,
			AutopilotNotificationEventFailed,
			AutopilotNotificationEventSkipped,
		},
		LarkInstallationID: &installationID,
	}
	raw, err := MarshalAutopilotNotificationConfig(&want)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	got, err := ParseAutopilotNotificationConfig(raw)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if got.RecipientMode != want.RecipientMode ||
		!got.Channels.Inbox ||
		!got.Channels.Lark ||
		got.LarkInstallationID == nil ||
		*got.LarkInstallationID != installationID {
		t.Fatalf("round trip mismatch: %#v", got)
	}
}

func TestAutopilotNotificationConfigDisabledIsEmptyObject(t *testing.T) {
	raw, err := MarshalAutopilotNotificationConfig(nil)
	if err != nil {
		t.Fatalf("marshal disabled config: %v", err)
	}
	if string(raw) != "{}" {
		t.Fatalf("disabled config = %s, want {}", raw)
	}
	if _, err := ParseAutopilotNotificationConfig(raw); err != nil {
		t.Fatalf("parse disabled config: %v", err)
	}
}

func TestAutopilotNotificationConfigRejectsUnsafeRouting(t *testing.T) {
	installationID := "63f8c193-6dd2-44ee-957b-bf8f2046c70d"
	tests := []struct {
		name string
		cfg  AutopilotNotificationConfig
		want string
	}{
		{
			name: "unsupported recipient",
			cfg: AutopilotNotificationConfig{
				RecipientMode: "arbitrary_user",
				Channels:      AutopilotNotificationChannels{Inbox: true},
				Events:        []string{AutopilotNotificationEventCompleted},
			},
			want: "recipient_mode",
		},
		{
			name: "lark without inbox ledger",
			cfg: AutopilotNotificationConfig{
				RecipientMode:      AutopilotNotificationRecipientCreator,
				Channels:           AutopilotNotificationChannels{Lark: true},
				Events:             []string{AutopilotNotificationEventCompleted},
				LarkInstallationID: &installationID,
			},
			want: "require inbox",
		},
		{
			name: "unknown event",
			cfg: AutopilotNotificationConfig{
				RecipientMode: AutopilotNotificationRecipientCreator,
				Channels:      AutopilotNotificationChannels{Inbox: true},
				Events:        []string{"running"},
			},
			want: "unsupported notification event",
		},
		{
			name: "provider id without lark",
			cfg: AutopilotNotificationConfig{
				RecipientMode:      AutopilotNotificationRecipientCreator,
				Channels:           AutopilotNotificationChannels{Inbox: true},
				Events:             []string{AutopilotNotificationEventCompleted},
				LarkInstallationID: &installationID,
			},
			want: "requires the Lark channel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(tt.cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ParseAutopilotNotificationConfig(raw)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want substring %q", err, tt.want)
			}
		})
	}
}
