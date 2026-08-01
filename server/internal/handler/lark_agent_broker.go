package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const larkAgentBrokerBodyLimit = 256 * 1024

// PostAgentLarkCommand lets a channel-backed Agent task use the Lark identity
// that sent the current conversation without ever receiving the installation's
// App Secret or the user's OAuth token. The task-scoped mat_ token is the sole
// authorization input; all channel relationships are reloaded from the DB.
func (h *Handler) PostAgentLarkCommand(w http.ResponseWriter, r *http.Request) {
	if h.LarkCLIBroker == nil || h.LarkCLICredentials == nil {
		writeError(w, http.StatusServiceUnavailable, "lark agent operations are not configured")
		return
	}
	if r.Header.Get("X-Actor-Source") != "task_token" {
		writeError(w, http.StatusForbidden, "lark agent operations are only available from within an agent task")
		return
	}

	identity, ok := h.resolveLarkBrokerIdentity(w, r)
	if !ok {
		return
	}

	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, larkAgentBrokerBodyLimit))
	decoder.DisallowUnknownFields()
	var req lark.CLIBrokerRequest
	if err := decoder.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid lark command request")
		return
	}

	result, err := h.LarkCLIBroker.Execute(r.Context(), identity, req)
	if err != nil {
		if errors.Is(err, lark.ErrCLIBrokerRequest) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, lark.ErrCLIBrokerUserAuthorization) {
			writeError(w, http.StatusForbidden, lark.ErrCLIBrokerUserAuthorization.Error())
			return
		}
		slog.Error("agent lark command failed", append(logger.RequestAttrs(r),
			"error", err,
			"operation", safeLarkOperation(req.Args),
		)...)
		writeError(w, http.StatusBadGateway, "lark command could not be completed")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) resolveLarkBrokerIdentity(w http.ResponseWriter, r *http.Request) (lark.CLIBrokerIdentity, bool) {
	taskIDHeader := strings.TrimSpace(r.Header.Get("X-Task-ID"))
	if taskIDHeader == "" {
		writeError(w, http.StatusBadRequest, "missing task context")
		return lark.CLIBrokerIdentity{}, false
	}
	taskID, err := util.ParseUUID(taskIDHeader)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid task context")
		return lark.CLIBrokerIdentity{}, false
	}
	task, err := h.Queries.GetAgentTask(r.Context(), taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "task not found")
		} else {
			writeError(w, http.StatusInternalServerError, "failed to resolve task")
		}
		return lark.CLIBrokerIdentity{}, false
	}
	if !task.ChatSessionID.Valid {
		writeError(w, http.StatusBadRequest, "this task is not a channel conversation")
		return lark.CLIBrokerIdentity{}, false
	}
	if !task.InitiatorUserID.Valid || !task.OriginatorUserID.Valid ||
		!task.OriginatorSource.Valid || task.OriginatorSource.String != "direct_human" ||
		task.InitiatorUserID.Bytes != task.OriginatorUserID.Bytes {
		writeError(w, http.StatusForbidden, "this task has no directly authorized channel user")
		return lark.CLIBrokerIdentity{}, false
	}

	session, err := h.Queries.GetChatSession(r.Context(), task.ChatSessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "chat session not found")
		return lark.CLIBrokerIdentity{}, false
	}
	workspaceID := ctxWorkspaceID(r.Context())
	if workspaceID == "" || workspaceID != uuidToString(session.WorkspaceID) {
		writeError(w, http.StatusForbidden, "chat session does not belong to this workspace")
		return lark.CLIBrokerIdentity{}, false
	}

	chatBinding, err := h.Queries.GetChannelChatSessionBindingBySession(r.Context(), db.GetChannelChatSessionBindingBySessionParams{
		ChatSessionID: task.ChatSessionID,
		ChannelType:   "feishu",
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "this conversation is not connected to Feishu")
		return lark.CLIBrokerIdentity{}, false
	}
	installation, err := lark.NewChannelStore(h.Queries).GetLarkInstallation(r.Context(), chatBinding.InstallationID)
	if err != nil || installation.Status != "active" ||
		installation.WorkspaceID.Bytes != session.WorkspaceID.Bytes ||
		installation.AgentID.Bytes != task.AgentID.Bytes {
		writeError(w, http.StatusForbidden, "the Feishu installation is no longer available to this task")
		return lark.CLIBrokerIdentity{}, false
	}
	bindings, err := h.Queries.ListChannelUserBindingsForClaim(r.Context(), db.ListChannelUserBindingsForClaimParams{
		WorkspaceID:    session.WorkspaceID,
		InstallationID: chatBinding.InstallationID,
		ChannelType:    "feishu",
		MulticaUserID:  task.InitiatorUserID,
	})
	if err != nil || len(bindings) != 1 || strings.TrimSpace(bindings[0].ChannelUserID) == "" {
		writeError(w, http.StatusForbidden, "the Feishu user binding is missing or ambiguous")
		return lark.CLIBrokerIdentity{}, false
	}
	if _, err := h.Queries.GetMemberByUserAndWorkspace(r.Context(), db.GetMemberByUserAndWorkspaceParams{
		UserID:      task.InitiatorUserID,
		WorkspaceID: session.WorkspaceID,
	}); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) || !featureflags.LarkChannelGuestsEnabled(r.Context(), h.FeatureFlags) {
			writeError(w, http.StatusForbidden, "the Feishu user is not authorized for this Agent")
			return lark.CLIBrokerIdentity{}, false
		}
	}

	appSecret, err := h.LarkCLICredentials.DecryptAppSecret(installation)
	if err != nil {
		slog.Error("agent lark credential decrypt failed", append(logger.RequestAttrs(r),
			"installation_id", uuidToString(chatBinding.InstallationID),
		)...)
		writeError(w, http.StatusBadGateway, "the Feishu installation credentials are unavailable")
		return lark.CLIBrokerIdentity{}, false
	}
	return lark.CLIBrokerIdentity{
		InstallationID: chatBinding.InstallationID,
		MulticaUserID:  task.InitiatorUserID,
		ChannelUserID:  bindings[0].ChannelUserID,
		AppID:          installation.AppID,
		AppSecret:      appSecret,
		Region:         installation.Region,
	}, true
}

func safeLarkOperation(args []string) string {
	if len(args) == 0 {
		return "unknown"
	}
	if len(args) == 1 {
		return args[0]
	}
	return args[0] + " " + args[1]
}
