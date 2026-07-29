package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func newLarkTestCommand(stdin string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	cmd := &cobra.Command{Use: "lark"}
	cmd.SetIn(strings.NewReader(stdin))
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return cmd, stdout, stderr
}

func setLarkAgentTestEnv(t *testing.T, serverURL string) {
	t.Helper()
	t.Setenv("MULTICA_SERVER_URL", serverURL)
	t.Setenv("MULTICA_WORKSPACE_ID", "workspace-1")
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	t.Setenv("MULTICA_AGENT_ID", "agent-1")
	t.Setenv("MULTICA_TASK_ID", "task-1")
}

func TestRunLarkCommandForwardsTaskTokenArgsAndStdin(t *testing.T) {
	var got larkCommandRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/agent/lark/command" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer mat_test-token" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("X-Agent-ID") != "agent-1" || r.Header.Get("X-Task-ID") != "task-1" {
			t.Fatalf("missing agent task headers: %#v", r.Header)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(larkCommandResponse{
			OK:       true,
			Stdout:   `{"ok":true,"data":{"token":"docx_x"}}`,
			ExitCode: 0,
		})
	}))
	defer srv.Close()
	setLarkAgentTestEnv(t, srv.URL)

	cmd, stdout, _ := newLarkTestCommand("<title>Report</title>")
	args := []string{"docs", "+create", "--title", "Report", "--content", "-"}
	if err := runLarkCommand(cmd, args); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Args, " ") != strings.Join(args, " ") {
		t.Fatalf("argv = %#v, want %#v", got.Args, args)
	}
	if got.Stdin != "<title>Report</title>" {
		t.Fatalf("stdin = %q", got.Stdin)
	}
	if !strings.Contains(stdout.String(), `"token":"docx_x"`) {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestRunLarkCommandRequiresTaskScopedAgentContext(t *testing.T) {
	t.Setenv("MULTICA_TOKEN", "mul_personal")
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	cmd, _, _ := newLarkTestCommand("")
	err := runLarkCommand(cmd, []string{"auth", "status"})
	if err == nil || !strings.Contains(err.Error(), "Feishu-backed Multica Agent task") {
		t.Fatalf("error = %v", err)
	}
}

func TestRunLarkCommandReturnsRemoteStderrWithoutWrapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(larkCommandResponse{
			OK:       false,
			Stderr:   `{"ok":false,"error":{"message":"authorization required"}}`,
			ExitCode: 1,
		})
	}))
	defer srv.Close()
	setLarkAgentTestEnv(t, srv.URL)

	cmd, _, stderr := newLarkTestCommand("")
	err := runLarkCommand(cmd, []string{"auth", "status"})
	if !errorsIsSilent(err) {
		t.Fatalf("error = %v, want errSilent", err)
	}
	if !strings.Contains(stderr.String(), "authorization required") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func errorsIsSilent(err error) bool {
	return err == errSilent
}
