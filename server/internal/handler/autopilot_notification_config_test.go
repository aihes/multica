package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestValidateAutopilotNotificationConfigInboxOnly(t *testing.T) {
	h := &Handler{}
	cfg := &service.AutopilotNotificationConfig{
		RecipientMode: service.AutopilotNotificationRecipientCreator,
		Channels: service.AutopilotNotificationChannels{
			Inbox: true,
		},
		Events: []string{service.AutopilotNotificationEventCompleted},
	}
	rec := httptest.NewRecorder()
	raw, ok := h.validateAutopilotNotificationConfig(
		rec,
		httptest.NewRequest(http.MethodPost, "/", nil),
		cfg,
		pgtype.UUID{},
		pgtype.UUID{},
	)
	if !ok {
		t.Fatalf("inbox-only config rejected with status %d", rec.Code)
	}
	var got service.AutopilotNotificationConfig
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	if !got.Channels.Inbox || got.Channels.Lark {
		t.Fatalf("unexpected channels: %#v", got.Channels)
	}
}

func TestValidateAutopilotNotificationConfigRejectsLarkWhenUnavailable(t *testing.T) {
	installationID := "63f8c193-6dd2-44ee-957b-bf8f2046c70d"
	h := &Handler{}
	cfg := &service.AutopilotNotificationConfig{
		RecipientMode: service.AutopilotNotificationRecipientCreator,
		Channels: service.AutopilotNotificationChannels{
			Inbox: true,
			Lark:  true,
		},
		Events:             []string{service.AutopilotNotificationEventCompleted},
		LarkInstallationID: &installationID,
	}
	rec := httptest.NewRecorder()
	_, ok := h.validateAutopilotNotificationConfig(
		rec,
		httptest.NewRequest(http.MethodPost, "/", nil),
		cfg,
		pgtype.UUID{},
		pgtype.UUID{},
	)
	if ok {
		t.Fatal("Lark config unexpectedly accepted without an installation service")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestAutopilotLarkClaimTokenSurvivesMalformedDeliveryField(t *testing.T) {
	raw := []byte(`{
		"lark_delivery": {
			"claim_token": "lease-123",
			"attempts": "not-an-integer"
		}
	}`)
	if got := autopilotLarkClaimToken(raw); got != "lease-123" {
		t.Fatalf("claim token = %q, want lease-123", got)
	}
	var full autopilotNotificationDetails
	if err := json.Unmarshal(raw, &full); err == nil {
		t.Fatal("full delivery unexpectedly decoded; fixture must exercise the poison-row path")
	}
}

func TestAutopilotNotificationWorkerDeliversToCurrentBinding(t *testing.T) {
	if testPool == nil || testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	var schemaReady bool
	if err := testPool.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1
  FROM information_schema.columns
  WHERE table_name = 'autopilot' AND column_name = 'notification_config'
)`).Scan(&schemaReady); err != nil || !schemaReady {
		t.Skip("autopilot notification migration is not applied")
	}

	var sends atomic.Int32
	fakeLark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":                0,
				"msg":                 "ok",
				"tenant_access_token": "test-token",
				"expire":              7200,
			})
		case "/open-apis/im/v1/messages":
			sends.Add(1)
			if r.URL.Query().Get("receive_id_type") != "open_id" {
				t.Errorf("notification did not use open_id routing")
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode send body: %v", err)
			}
			if body["receive_id"] != "ou_current_creator" {
				t.Errorf("receive_id = %q", body["receive_id"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeLark.Close()

	box, err := secretbox.New(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatalf("secretbox.New: %v", err)
	}
	installSvc, err := lark.NewInstallationService(testHandler.Queries, box)
	if err != nil {
		t.Fatalf("NewInstallationService: %v", err)
	}
	workspaceID := util.MustParseUUID(testWorkspaceID)
	userID := util.MustParseUUID(testUserID)
	var agentID pgtype.UUID
	if err := testPool.QueryRow(ctx, `
INSERT INTO agent (
  workspace_id, name, description, runtime_mode, runtime_config,
  runtime_id, visibility, permission_mode, max_concurrent_tasks, owner_id
) VALUES ($1, 'Autopilot Notify Test', '', 'cloud', '{}'::jsonb, $2, 'workspace', 'public_to', 1, $3)
RETURNING id`, workspaceID, util.MustParseUUID(testRuntimeID), userID).Scan(&agentID); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent WHERE id = $1`, agentID)
	})
	installation, err := installSvc.Upsert(ctx, lark.InstallationParams{
		WorkspaceID:     workspaceID,
		AgentID:         agentID,
		AppID:           "cli_autopilot_notify_test",
		AppSecret:       "not-persisted-plaintext",
		BotOpenID:       "ou_test_bot",
		InstallerUserID: userID,
		Region:          lark.RegionFeishu,
	})
	if err != nil {
		t.Fatalf("create installation: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM channel_installation WHERE id = $1`, installation.ID)
	})
	binding, err := lark.NewChannelStore(testHandler.Queries).CreateLarkUserBinding(ctx, lark.CreateUserBindingParams{
		WorkspaceID:    workspaceID,
		MulticaUserID:  userID,
		InstallationID: installation.ID,
		ChannelUserID:  "ou_current_creator",
	})
	if err != nil {
		t.Fatalf("create binding: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM channel_user_binding WHERE id = $1`, binding.ID)
	})

	details, err := json.Marshal(map[string]any{
		"source":           "autopilot",
		"autopilot_id":     "9cae0ca3-b8e8-45f8-a717-b3a26bc0fe75",
		"autopilot_run_id": "b4c01137-8fb6-44e2-a2cd-d6dc3ade242b",
		"autopilot_title":  "Daily report",
		"run_status":       "completed",
		"lark_delivery": map[string]any{
			"installation_id": util.UUIDToString(installation.ID),
			"status":          "pending",
			"attempts":        0,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	item, err := testHandler.Queries.CreateAutopilotRunInboxItem(ctx, db.CreateAutopilotRunInboxItemParams{
		WorkspaceID: workspaceID,
		RecipientID: userID,
		Type:        "autopilot_run_completed",
		Severity:    "info",
		Title:       "Daily report",
		Body:        pgtype.Text{String: "Completed", Valid: true},
		Details:     details,
	})
	if err != nil {
		t.Fatalf("create inbox delivery: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM inbox_item WHERE id = $1`, item.ID)
	})

	prevInstallations, prevClient := testHandler.LarkInstallations, testHandler.LarkAPIClient
	testHandler.LarkInstallations = installSvc
	testHandler.LarkAPIClient = lark.NewHTTPAPIClient(lark.HTTPClientConfig{BaseURL: fakeLark.URL})
	t.Cleanup(func() {
		testHandler.LarkInstallations = prevInstallations
		testHandler.LarkAPIClient = prevClient
	})

	worked, err := NewAutopilotNotificationWorker(testHandler).ProcessNext(ctx)
	if err != nil {
		t.Fatalf("ProcessNext: %v", err)
	}
	if !worked || sends.Load() != 1 {
		t.Fatalf("worked=%v sends=%d", worked, sends.Load())
	}
	stored, err := testHandler.Queries.GetInboxItem(ctx, item.ID)
	if err != nil {
		t.Fatalf("reload inbox item: %v", err)
	}
	var storedDetails map[string]any
	if err := json.Unmarshal(stored.Details, &storedDetails); err != nil {
		t.Fatal(err)
	}
	delivery, _ := storedDetails["lark_delivery"].(map[string]any)
	if delivery["status"] != "delivered" {
		t.Fatalf("delivery status = %#v", delivery["status"])
	}
}
