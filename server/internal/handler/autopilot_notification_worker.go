package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	autopilotNotificationPollInterval = time.Second
	autopilotNotificationMaxAttempts  = 3
	autopilotNotificationSendTimeout  = 30 * time.Second
)

type autopilotNotificationDetails struct {
	AutopilotID    string `json:"autopilot_id"`
	AutopilotRunID string `json:"autopilot_run_id"`
	AutopilotTitle string `json:"autopilot_title"`
	RunStatus      string `json:"run_status"`
	LarkDelivery   struct {
		InstallationID string `json:"installation_id"`
		Attempts       int    `json:"attempts"`
		ClaimToken     string `json:"claim_token"`
	} `json:"lark_delivery"`
}

// AutopilotNotificationWorker delivers terminal-run Inbox records to the
// creator's currently-bound Lark account. inbox_item.details is both the
// user-visible source and the durable lease/retry ledger, so no second
// notification table or provider-native identifier is needed.
type AutopilotNotificationWorker struct {
	h    *Handler
	done chan struct{}
}

func NewAutopilotNotificationWorker(h *Handler) *AutopilotNotificationWorker {
	return &AutopilotNotificationWorker{h: h, done: make(chan struct{})}
}

func (w *AutopilotNotificationWorker) Run(ctx context.Context) {
	if w == nil {
		return
	}
	defer close(w.done)
	if w.h == nil || w.h.Queries == nil {
		return
	}
	ticker := time.NewTicker(autopilotNotificationPollInterval)
	defer ticker.Stop()
	for {
		worked, err := w.ProcessNext(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("autopilot notification worker failed", "error_code", "delivery_processing_failed")
		}
		if worked {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *AutopilotNotificationWorker) WaitWithTimeout(timeout time.Duration) bool {
	if w == nil {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-w.done:
		return true
	case <-timer.C:
		return false
	}
}

func (w *AutopilotNotificationWorker) ProcessNext(ctx context.Context) (bool, error) {
	item, err := w.h.Queries.ClaimPendingAutopilotLarkDelivery(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim Lark notification: %w", err)
	}

	// Read the lease independently before decoding the full payload. If a
	// persisted delivery has a malformed non-lease field, the worker must still
	// be able to close it instead of reclaiming the same poisoned row forever.
	claimToken := autopilotLarkClaimToken(item.Details)
	var details autopilotNotificationDetails
	if err := json.Unmarshal(item.Details, &details); err != nil {
		return true, w.finish(ctx, item, claimToken, "failed", "invalid_delivery_details")
	}
	if claimToken == "" {
		claimToken = details.LarkDelivery.ClaimToken
	}
	if claimToken == "" {
		return true, errors.New("claimed Lark notification has no claim token")
	}
	if item.RecipientType != "member" || !item.RecipientID.Valid {
		return true, w.finish(ctx, item, claimToken, "skipped", "invalid_recipient")
	}

	installationID, err := util.ParseUUID(details.LarkDelivery.InstallationID)
	if err != nil {
		return true, w.finish(ctx, item, claimToken, "failed", "invalid_installation")
	}
	if w.h.LarkInstallations == nil {
		return true, w.finish(ctx, item, claimToken, "failed", "lark_unavailable")
	}
	sender, ok := w.h.LarkAPIClient.(lark.UserNotificationSender)
	if !ok {
		return true, w.finish(ctx, item, claimToken, "failed", "lark_transport_unavailable")
	}

	if _, err := w.h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID:      item.RecipientID,
		WorkspaceID: item.WorkspaceID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return true, w.finish(ctx, item, claimToken, "skipped", "creator_not_member")
		}
		return true, w.retryOrFail(ctx, item, details, "membership_lookup_failed")
	}

	installation, err := w.h.LarkInstallations.GetInWorkspace(ctx, installationID, item.WorkspaceID)
	if err != nil {
		if errors.Is(err, lark.ErrInstallationNotFound) {
			return true, w.finish(ctx, item, claimToken, "skipped", "installation_not_found")
		}
		return true, w.retryOrFail(ctx, item, details, "installation_lookup_failed")
	}
	if lark.InstallationStatus(installation.Status) != lark.InstallationActive {
		return true, w.finish(ctx, item, claimToken, "skipped", "installation_inactive")
	}
	bindings, err := w.h.Queries.ListChannelUserBindingsForClaim(ctx, db.ListChannelUserBindingsForClaimParams{
		WorkspaceID:    item.WorkspaceID,
		InstallationID: installationID,
		ChannelType:    "feishu",
		MulticaUserID:  item.RecipientID,
	})
	if err != nil {
		return true, w.retryOrFail(ctx, item, details, "binding_lookup_failed")
	}
	if len(bindings) == 0 {
		return true, w.finish(ctx, item, claimToken, "skipped", "binding_not_found")
	}
	if len(bindings) != 1 {
		return true, w.finish(ctx, item, claimToken, "skipped", "binding_ambiguous")
	}

	appSecret, err := w.h.LarkInstallations.DecryptAppSecret(installation)
	if err != nil {
		return true, w.retryOrFail(ctx, item, details, "credentials_unavailable")
	}
	credentials := lark.InstallationCredentials{
		AppID:     installation.AppID,
		AppSecret: appSecret,
		Region:    lark.RegionOrDefault(installation.Region),
	}
	if installation.TenantKey.Valid {
		credentials.TenantKey = installation.TenantKey.String
	}

	title, body, summary := autopilotLarkNotificationCopy(details)
	actionURL := w.autopilotActionURL(ctx, item.WorkspaceID, details.AutopilotID)
	sendCtx, cancel := context.WithTimeout(ctx, autopilotNotificationSendTimeout)
	defer cancel()
	err = sender.SendUserNotificationCard(sendCtx, lark.UserNotificationParams{
		InstallationID: credentials,
		OpenID:         lark.OpenID(bindings[0].ChannelUserID),
		Title:          title,
		Markdown:       body,
		Summary:        summary,
		ActionURL:      actionURL,
		ActionText:     "查看详情",
	})
	if err != nil {
		return true, w.retryOrFail(ctx, item, details, "send_failed")
	}
	_, err = w.h.Queries.MarkAutopilotLarkDeliveryDelivered(ctx, db.MarkAutopilotLarkDeliveryDeliveredParams{
		ID:         item.ID,
		ClaimToken: claimToken,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	return true, err
}

func (w *AutopilotNotificationWorker) retryOrFail(
	ctx context.Context,
	item db.InboxItem,
	details autopilotNotificationDetails,
	errorCode string,
) error {
	if details.LarkDelivery.Attempts >= autopilotNotificationMaxAttempts {
		return w.finish(ctx, item, details.LarkDelivery.ClaimToken, "failed", errorCode)
	}
	delay := time.Minute << max(details.LarkDelivery.Attempts-1, 0)
	_, err := w.h.Queries.RetryAutopilotLarkDelivery(ctx, db.RetryAutopilotLarkDeliveryParams{
		AvailableAt: pgtype.Timestamptz{Time: time.Now().UTC().Add(delay), Valid: true},
		ErrorCode:   errorCode,
		ID:          item.ID,
		ClaimToken:  details.LarkDelivery.ClaimToken,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func (w *AutopilotNotificationWorker) finish(
	ctx context.Context,
	item db.InboxItem,
	claimToken string,
	status string,
	errorCode string,
) error {
	if claimToken == "" {
		return errors.New("cannot finish Lark notification without claim token")
	}
	_, err := w.h.Queries.FinishAutopilotLarkDelivery(ctx, db.FinishAutopilotLarkDeliveryParams{
		Status:     status,
		ErrorCode:  errorCode,
		ID:         item.ID,
		ClaimToken: claimToken,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func (w *AutopilotNotificationWorker) autopilotActionURL(
	ctx context.Context,
	workspaceID pgtype.UUID,
	autopilotID string,
) string {
	baseURL := resolveFrontendAppURL()
	if baseURL == "" || autopilotID == "" {
		return ""
	}
	workspace, err := w.h.Queries.GetWorkspace(ctx, workspaceID)
	if err != nil || workspace.Slug == "" {
		return ""
	}
	return fmt.Sprintf(
		"%s/%s/autopilots/%s",
		baseURL,
		url.PathEscape(workspace.Slug),
		url.PathEscape(autopilotID),
	)
}

func autopilotLarkNotificationCopy(details autopilotNotificationDetails) (title, body, summary string) {
	switch details.RunStatus {
	case "completed":
		title = "自动化已完成"
		body = fmt.Sprintf("**%s** 已运行完成。", details.AutopilotTitle)
	case "failed":
		title = "自动化运行失败"
		body = fmt.Sprintf("**%s** 运行失败，请查看运行详情。", details.AutopilotTitle)
	case "skipped":
		title = "自动化已跳过"
		body = fmt.Sprintf("**%s** 本次运行已跳过，请查看运行详情。", details.AutopilotTitle)
	default:
		title = "自动化运行更新"
		body = fmt.Sprintf("**%s** 的运行状态已更新。", details.AutopilotTitle)
	}
	return title, body, title + "：" + details.AutopilotTitle
}

func autopilotLarkClaimToken(raw []byte) string {
	var lease struct {
		LarkDelivery struct {
			ClaimToken string `json:"claim_token"`
		} `json:"lark_delivery"`
	}
	if err := json.Unmarshal(raw, &lease); err != nil {
		return ""
	}
	return lease.LarkDelivery.ClaimToken
}
