package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const (
	AutopilotNotificationRecipientCreator = "creator"

	AutopilotNotificationEventCompleted = "completed"
	AutopilotNotificationEventFailed    = "failed"
	AutopilotNotificationEventSkipped   = "skipped"
)

var allowedAutopilotNotificationEvents = []string{
	AutopilotNotificationEventCompleted,
	AutopilotNotificationEventFailed,
	AutopilotNotificationEventSkipped,
}

// AutopilotNotificationChannels controls the two delivery surfaces supported by
// the first version. Lark delivery intentionally requires Inbox=true because
// inbox_item is the durable, user-visible source of truth for the outbound.
type AutopilotNotificationChannels struct {
	Inbox bool `json:"inbox"`
	Lark  bool `json:"lark"`
}

// AutopilotNotificationConfig is stored as validated JSON on the Autopilot
// definition. It contains routing policy only; provider-native user identifiers
// remain in channel_user_binding and are resolved again at send time.
type AutopilotNotificationConfig struct {
	RecipientMode      string                        `json:"recipient_mode"`
	Channels           AutopilotNotificationChannels `json:"channels"`
	Events             []string                      `json:"events"`
	LarkInstallationID *string                       `json:"lark_installation_id"`
}

// ParseAutopilotNotificationConfig decodes the persisted JSON. An empty object
// is the backwards-compatible "notifications disabled" state for rows created
// before this feature.
func ParseAutopilotNotificationConfig(raw []byte) (AutopilotNotificationConfig, error) {
	if len(raw) == 0 || string(raw) == "{}" || string(raw) == "null" {
		return AutopilotNotificationConfig{}, nil
	}
	var cfg AutopilotNotificationConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return AutopilotNotificationConfig{}, fmt.Errorf("decode notification_config: %w", err)
	}
	if err := ValidateAutopilotNotificationConfig(cfg); err != nil {
		return AutopilotNotificationConfig{}, err
	}
	return cfg, nil
}

// MarshalAutopilotNotificationConfig validates and canonicalizes a config for a
// database write. The zero value is encoded as {} so old clients and explicitly
// disabled configurations have the same durable representation.
func MarshalAutopilotNotificationConfig(cfg *AutopilotNotificationConfig) ([]byte, error) {
	if cfg == nil || isZeroAutopilotNotificationConfig(*cfg) {
		return []byte(`{}`), nil
	}
	if err := ValidateAutopilotNotificationConfig(*cfg); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("encode notification_config: %w", err)
	}
	return raw, nil
}

func isZeroAutopilotNotificationConfig(cfg AutopilotNotificationConfig) bool {
	return cfg.RecipientMode == "" &&
		!cfg.Channels.Inbox &&
		!cfg.Channels.Lark &&
		len(cfg.Events) == 0 &&
		cfg.LarkInstallationID == nil
}

// ValidateAutopilotNotificationConfig validates provider-independent shape.
// Installation ownership and creator binding are request-boundary checks in the
// handler because they require the current workspace and live Lark services.
func ValidateAutopilotNotificationConfig(cfg AutopilotNotificationConfig) error {
	if isZeroAutopilotNotificationConfig(cfg) {
		return nil
	}
	if cfg.RecipientMode != AutopilotNotificationRecipientCreator {
		return errors.New("notification_config.recipient_mode must be creator")
	}
	if !cfg.Channels.Inbox && !cfg.Channels.Lark {
		return errors.New("notification_config must enable at least one channel")
	}
	if cfg.Channels.Lark && !cfg.Channels.Inbox {
		return errors.New("Lark notifications require inbox notifications")
	}
	if len(cfg.Events) == 0 {
		return errors.New("notification_config.events must not be empty")
	}
	seen := make(map[string]struct{}, len(cfg.Events))
	for _, event := range cfg.Events {
		if !slices.Contains(allowedAutopilotNotificationEvents, event) {
			return fmt.Errorf("unsupported notification event %q", event)
		}
		if _, exists := seen[event]; exists {
			return fmt.Errorf("duplicate notification event %q", event)
		}
		seen[event] = struct{}{}
	}
	if cfg.Channels.Lark {
		if cfg.LarkInstallationID == nil || strings.TrimSpace(*cfg.LarkInstallationID) == "" {
			return errors.New("notification_config.lark_installation_id is required")
		}
	} else if cfg.LarkInstallationID != nil {
		return errors.New("notification_config.lark_installation_id requires the Lark channel")
	}
	return nil
}

func (cfg AutopilotNotificationConfig) enabledFor(status string) bool {
	return slices.Contains(cfg.Events, status)
}

func autopilotTerminalInboxType(status string) string {
	switch status {
	case AutopilotNotificationEventCompleted:
		return "autopilot_run_completed"
	case AutopilotNotificationEventFailed:
		return "autopilot_run_failed"
	case AutopilotNotificationEventSkipped:
		return "autopilot_run_skipped"
	default:
		return ""
	}
}

func autopilotTerminalInboxBody(status string) string {
	switch status {
	case AutopilotNotificationEventCompleted:
		return "The automation completed successfully."
	case AutopilotNotificationEventFailed:
		return "The automation failed. Open the run details to review the error."
	case AutopilotNotificationEventSkipped:
		return "The automation was skipped. Open the run details to review why."
	default:
		return ""
	}
}

// notifyAutopilotCreatorTerminal writes the one durable notification record
// shared by the in-product Inbox and the Lark delivery worker. It is idempotent:
// the partial unique index on recipient + run_id turns duplicate terminal events
// into pgx.ErrNoRows through ON CONFLICT DO NOTHING.
func (s *AutopilotService) notifyAutopilotCreatorTerminal(
	ctx context.Context,
	ap db.Autopilot,
	run db.AutopilotRun,
	status string,
) {
	if ap.CreatedByType != "member" || !ap.CreatedByID.Valid {
		return
	}
	cfg, err := ParseAutopilotNotificationConfig(ap.NotificationConfig)
	if err != nil {
		slog.Error("autopilot notification config is invalid",
			"autopilot_id", util.UUIDToString(ap.ID),
			"run_id", util.UUIDToString(run.ID),
			"error", err,
		)
		return
	}
	if isZeroAutopilotNotificationConfig(cfg) || !cfg.enabledFor(status) {
		return
	}
	inboxType := autopilotTerminalInboxType(status)
	if inboxType == "" {
		return
	}

	details := map[string]any{
		"source":           "autopilot",
		"autopilot_id":     util.UUIDToString(ap.ID),
		"autopilot_run_id": util.UUIDToString(run.ID),
		"autopilot_title":  ap.Title,
		"run_status":       status,
		"triggered_at":     util.TimestampToString(run.TriggeredAt),
		"completed_at":     util.TimestampToPtr(run.CompletedAt),
	}
	if cfg.Channels.Lark && cfg.LarkInstallationID != nil {
		details["lark_delivery"] = map[string]any{
			"installation_id": *cfg.LarkInstallationID,
			"status":          "pending",
			"attempts":        0,
			"available_at":    time.Now().UTC().Format(time.RFC3339Nano),
			"error_code":      nil,
		}
	}
	rawDetails, err := json.Marshal(details)
	if err != nil {
		slog.Error("autopilot notification details encode failed",
			"autopilot_id", util.UUIDToString(ap.ID),
			"run_id", util.UUIDToString(run.ID),
			"error", err,
		)
		return
	}

	severity := "info"
	if status == AutopilotNotificationEventFailed {
		severity = "action_required"
	}
	item, err := s.Queries.CreateAutopilotRunInboxItem(ctx, db.CreateAutopilotRunInboxItemParams{
		WorkspaceID: ap.WorkspaceID,
		RecipientID: ap.CreatedByID,
		Type:        inboxType,
		Severity:    severity,
		IssueID:     run.IssueID,
		Title:       ap.Title,
		Body:        pgtype.Text{String: autopilotTerminalInboxBody(status), Valid: true},
		Details:     rawDetails,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		slog.Error("autopilot terminal inbox write failed",
			"autopilot_id", util.UUIDToString(ap.ID),
			"run_id", util.UUIDToString(run.ID),
			"recipient_id", util.UUIDToString(ap.CreatedByID),
			"error", err,
		)
		return
	}
	s.publishAutopilotTerminalInbox(item)
}

func (s *AutopilotService) publishAutopilotTerminalInbox(item db.InboxItem) {
	if s.Bus == nil {
		return
	}
	s.Bus.Publish(events.Event{
		Type:        protocol.EventInboxNew,
		WorkspaceID: util.UUIDToString(item.WorkspaceID),
		ActorType:   "system",
		Payload: map[string]any{
			"item": map[string]any{
				"id":             util.UUIDToString(item.ID),
				"workspace_id":   util.UUIDToString(item.WorkspaceID),
				"recipient_type": item.RecipientType,
				"recipient_id":   util.UUIDToString(item.RecipientID),
				"type":           item.Type,
				"severity":       item.Severity,
				"issue_id":       util.UUIDToPtr(item.IssueID),
				"issue_status":   "",
				"title":          item.Title,
				"body":           util.TextToPtr(item.Body),
				"read":           item.Read,
				"archived":       item.Archived,
				"created_at":     util.TimestampToString(item.CreatedAt),
				"actor_type":     util.TextToPtr(item.ActorType),
				"actor_id":       util.UUIDToPtr(item.ActorID),
				"details":        json.RawMessage(item.Details),
			},
		},
	})
}
