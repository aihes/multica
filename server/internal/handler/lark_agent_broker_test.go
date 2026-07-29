package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/integrations/lark"
)

type recordingLarkTaskBroker struct {
	called   int
	identity lark.CLIBrokerIdentity
	request  lark.CLIBrokerRequest
	result   lark.CLIBrokerResult
	err      error
}

func (b *recordingLarkTaskBroker) Execute(_ context.Context, identity lark.CLIBrokerIdentity, req lark.CLIBrokerRequest) (lark.CLIBrokerResult, error) {
	b.called++
	b.identity = identity
	b.request = req
	return b.result, b.err
}

type fixedLarkCredentials struct{ secret string }

func (c fixedLarkCredentials) DecryptAppSecret(lark.Installation) (string, error) {
	return c.secret, nil
}

func TestPostAgentLarkCommandResolvesCurrentBindingAndHidesCredentials(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	fixture := seedClaimChannelIdentityFixture(t, ctx, "feishu", testUserID, "ou_broker_sender")
	if _, err := testPool.Exec(ctx, `
		UPDATE channel_installation
		SET config = jsonb_build_object('app_id', 'cli_broker_test', 'region', 'feishu')
		WHERE id = $1
	`, fixture.InstallationID); err != nil {
		t.Fatal(err)
	}

	broker := &recordingLarkTaskBroker{
		result: lark.CLIBrokerResult{
			OK:       true,
			Stdout:   `{"ok":true,"data":{"token":"docx_x"}}`,
			ExitCode: 0,
		},
	}
	oldBroker, oldCredentials := testHandler.LarkCLIBroker, testHandler.LarkCLICredentials
	testHandler.LarkCLIBroker = broker
	testHandler.LarkCLICredentials = fixedLarkCredentials{secret: "server-only-secret"}
	t.Cleanup(func() {
		testHandler.LarkCLIBroker = oldBroker
		testHandler.LarkCLICredentials = oldCredentials
	})

	body, _ := json.Marshal(lark.CLIBrokerRequest{
		Args:  []string{"docs", "+create", "--title", "Report", "--content", "-"},
		Stdin: "<title>Report</title>",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/agent/lark/command", bytes.NewReader(body))
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Task-ID", fixture.TaskID)
	req = withChatTestWorkspaceCtx(t, req)
	w := httptest.NewRecorder()
	testHandler.PostAgentLarkCommand(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if broker.called != 1 {
		t.Fatalf("broker calls = %d", broker.called)
	}
	if broker.identity.AppID != "cli_broker_test" || broker.identity.AppSecret != "server-only-secret" {
		t.Fatalf("broker identity = %#v", broker.identity)
	}
	if uuidToString(broker.identity.InstallationID) != fixture.InstallationID ||
		uuidToString(broker.identity.MulticaUserID) != testUserID {
		t.Fatalf("broker identity is not task scoped: %#v", broker.identity)
	}
	if broker.identity.ChannelUserID != "ou_broker_sender" {
		t.Fatalf("broker sender identity = %q, want current binding", broker.identity.ChannelUserID)
	}
	if strings.Join(broker.request.Args, " ") != "docs +create --title Report --content -" {
		t.Fatalf("broker argv = %#v", broker.request.Args)
	}
	if strings.Contains(w.Body.String(), "server-only-secret") ||
		strings.Contains(w.Body.String(), "cli_broker_test") ||
		strings.Contains(w.Body.String(), fixture.InstallationID) {
		t.Fatalf("response leaked credential or installation metadata: %s", w.Body.String())
	}
}

func TestPostAgentLarkCommandRejectsNonTaskCallerBeforeBroker(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler not available")
	}
	broker := &recordingLarkTaskBroker{}
	oldBroker, oldCredentials := testHandler.LarkCLIBroker, testHandler.LarkCLICredentials
	testHandler.LarkCLIBroker = broker
	testHandler.LarkCLICredentials = fixedLarkCredentials{secret: "secret"}
	t.Cleanup(func() {
		testHandler.LarkCLIBroker = oldBroker
		testHandler.LarkCLICredentials = oldCredentials
	})

	req := httptest.NewRequest(http.MethodPost, "/api/agent/lark/command", strings.NewReader(`{"argv":["auth","status"]}`))
	w := httptest.NewRecorder()
	testHandler.PostAgentLarkCommand(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if broker.called != 0 {
		t.Fatal("broker ran for a non-task caller")
	}
}
