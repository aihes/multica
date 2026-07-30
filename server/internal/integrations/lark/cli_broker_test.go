package lark

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

type brokerRunCall struct {
	args  []string
	env   []string
	stdin string
}

type recordingBrokerRunner struct {
	mu     sync.Mutex
	calls  []brokerRunCall
	result func([]string) (string, string, int, error)
}

func (r *recordingBrokerRunner) Run(_ context.Context, _ string, args, env []string, stdin string) (string, string, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, brokerRunCall{
		args:  append([]string(nil), args...),
		env:   append([]string(nil), env...),
		stdin: stdin,
	})
	if r.result != nil {
		return r.result(args)
	}
	return `{"ok":true}`, "", 0, nil
}

func brokerUUID(raw string) pgtype.UUID {
	return pgtype.UUID{Bytes: uuid.MustParse(raw), Valid: true}
}

func TestCLIBrokerKeepsCredentialsServerSideAndReusesProfile(t *testing.T) {
	const secret = "super-secret-app-value"
	runner := &recordingBrokerRunner{
		result: func(args []string) (string, string, int, error) {
			if len(args) > 0 && args[0] == "whoami" {
				return `{"profile":"multica","appId":"cli_test","identity":"user","available":true,"onBehalfOf":{"openId":"ou_sender"}}`, "", 0, nil
			}
			if len(args) > 1 && args[0] == "docs" {
				return `{"access_token":"leak","result":"ok"}`, "Bearer abcdefghijklmnop", 0, nil
			}
			return `{"ok":true}`, "", 0, nil
		},
	}
	root := t.TempDir()
	broker, err := NewCLIBroker(CLIBrokerConfig{
		BinaryPath: os.Args[0],
		StateRoot:  root,
		Runner:     runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := CLIBrokerIdentity{
		InstallationID: brokerUUID("11111111-1111-4111-8111-111111111111"),
		MulticaUserID:  brokerUUID("22222222-2222-4222-8222-222222222222"),
		ChannelUserID:  "ou_sender",
		AppID:          "cli_test",
		AppSecret:      secret,
		Region:         "feishu",
	}
	req := CLIBrokerRequest{
		Args:  []string{"docs", "+create", "--title", "Report", "--content", "-"},
		Stdin: "<title>Report</title><text>Body</text>",
	}
	result, err := broker.Execute(context.Background(), identity, req)
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.ExitCode != 0 {
		t.Fatalf("unexpected result: %#v", result)
	}
	if strings.Contains(result.Stdout, "leak") || strings.Contains(result.Stderr, "abcdefghijklmnop") {
		t.Fatalf("credential-shaped output was not redacted: %#v", result)
	}

	if len(runner.calls) != 5 {
		t.Fatalf("calls = %d, want profile init + two policies + identity check + command", len(runner.calls))
	}
	initCall := runner.calls[0]
	if initCall.stdin != secret {
		t.Fatal("profile initializer did not receive App Secret over stdin")
	}
	for _, call := range runner.calls {
		if strings.Contains(strings.Join(call.args, " "), secret) || strings.Contains(strings.Join(call.env, "\n"), secret) {
			t.Fatal("App Secret leaked into argv or environment")
		}
	}
	whoamiCall := runner.calls[3]
	if got := strings.Join(whoamiCall.args, " "); !strings.Contains(got, "whoami --as user --profile "+cliBrokerProfileName) {
		t.Fatalf("server-side identity check missing: %q", got)
	}
	commandCall := runner.calls[4]
	joined := strings.Join(commandCall.args, " ")
	for _, required := range []string{"--as user", "--format json", "--profile " + cliBrokerProfileName} {
		if !strings.Contains(joined, required) {
			t.Fatalf("server-controlled flag %q missing from %q", required, joined)
		}
	}
	if commandCall.stdin != req.Stdin {
		t.Fatal("document body did not remain on stdin")
	}

	stateDir := broker.identityStateDir(identity)
	info, err := os.Stat(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode = %o, want 700", info.Mode().Perm())
	}
	markerInfo, err := os.Stat(filepath.Join(stateDir, ".multica-profile.json"))
	if err != nil {
		t.Fatal(err)
	}
	if markerInfo.Mode().Perm() != 0o600 {
		t.Fatalf("marker mode = %o, want 600", markerInfo.Mode().Perm())
	}

	if _, err := broker.Execute(context.Background(), identity, CLIBrokerRequest{
		Args: []string{"docs", "+search", "--query", "roadmap"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 7 {
		t.Fatalf("profile was initialized again; calls = %d", len(runner.calls))
	}
}

func TestCLIBrokerRejectsAndClearsMismatchedAuthorizedUser(t *testing.T) {
	runner := &recordingBrokerRunner{
		result: func(args []string) (string, string, int, error) {
			if len(args) > 0 && args[0] == "whoami" {
				return `{"profile":"multica","appId":"cli_test","identity":"user","available":true,"onBehalfOf":{"openId":"ou_other"}}`, "", 0, nil
			}
			return `{"ok":true}`, "", 0, nil
		},
	}
	broker, err := NewCLIBroker(CLIBrokerConfig{
		BinaryPath: os.Args[0],
		StateRoot:  t.TempDir(),
		Runner:     runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := CLIBrokerIdentity{
		InstallationID: brokerUUID("11111111-1111-4111-8111-111111111111"),
		MulticaUserID:  brokerUUID("22222222-2222-4222-8222-222222222222"),
		ChannelUserID:  "ou_sender",
		AppID:          "cli_test",
		AppSecret:      "server-secret",
		Region:         "feishu",
	}
	_, err = broker.Execute(context.Background(), identity, CLIBrokerRequest{
		Args: []string{"auth", "login", "--device-code", "opaque-code"},
	})
	if !errors.Is(err, ErrCLIBrokerUserAuthorization) {
		t.Fatalf("error = %v, want authorization sentinel", err)
	}
	var sawLogout bool
	for _, call := range runner.calls {
		if len(call.args) >= 2 && call.args[0] == "auth" && call.args[1] == "logout" {
			sawLogout = true
		}
	}
	if !sawLogout {
		t.Fatal("mismatched OAuth user was not cleared from the private profile")
	}
}

func TestCLIBrokerBlocksDocumentCommandUntilCurrentSenderAuthorizes(t *testing.T) {
	var docsCalls int
	runner := &recordingBrokerRunner{
		result: func(args []string) (string, string, int, error) {
			if len(args) > 0 && args[0] == "whoami" {
				return `{"profile":"multica","appId":"cli_test","identity":"user","available":false,"tokenStatus":"missing"}`, "", 0, nil
			}
			if len(args) > 0 && args[0] == "docs" {
				docsCalls++
			}
			return `{"ok":true}`, "", 0, nil
		},
	}
	broker, err := NewCLIBroker(CLIBrokerConfig{
		BinaryPath: os.Args[0],
		StateRoot:  t.TempDir(),
		Runner:     runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := CLIBrokerIdentity{
		InstallationID: brokerUUID("11111111-1111-4111-8111-111111111111"),
		MulticaUserID:  brokerUUID("22222222-2222-4222-8222-222222222222"),
		ChannelUserID:  "ou_sender",
		AppID:          "cli_test",
		AppSecret:      "server-secret",
		Region:         "feishu",
	}
	_, err = broker.Execute(context.Background(), identity, CLIBrokerRequest{
		Args: []string{"docs", "+search", "--query", "roadmap"},
	})
	if !errors.Is(err, ErrCLIBrokerUserAuthorization) {
		t.Fatalf("error = %v, want authorization sentinel", err)
	}
	if docsCalls != 0 {
		t.Fatalf("document command ran %d times before sender authorization", docsCalls)
	}
}

func TestCLIBrokerBlocksBaseCommandUntilCurrentSenderAuthorizes(t *testing.T) {
	var baseCalls int
	runner := &recordingBrokerRunner{
		result: func(args []string) (string, string, int, error) {
			if len(args) > 0 && args[0] == "whoami" {
				return `{"profile":"multica","appId":"cli_test","identity":"user","available":false,"tokenStatus":"missing"}`, "", 0, nil
			}
			if len(args) > 0 && args[0] == "base" {
				baseCalls++
			}
			return `{"ok":true}`, "", 0, nil
		},
	}
	broker, err := NewCLIBroker(CLIBrokerConfig{
		BinaryPath: os.Args[0],
		StateRoot:  t.TempDir(),
		Runner:     runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := CLIBrokerIdentity{
		InstallationID: brokerUUID("11111111-1111-4111-8111-111111111111"),
		MulticaUserID:  brokerUUID("22222222-2222-4222-8222-222222222222"),
		ChannelUserID:  "ou_sender",
		AppID:          "cli_test",
		AppSecret:      "server-secret",
		Region:         "feishu",
	}
	_, err = broker.Execute(context.Background(), identity, CLIBrokerRequest{
		Args: []string{"base", "+table-list", "--base-token", "bas_test"},
	})
	if !errors.Is(err, ErrCLIBrokerUserAuthorization) {
		t.Fatalf("error = %v, want authorization sentinel", err)
	}
	if baseCalls != 0 {
		t.Fatalf("Base command ran %d times before sender authorization", baseCalls)
	}
}

func TestCLIBrokerExecutesBaseAsAttestedUser(t *testing.T) {
	runner := &recordingBrokerRunner{
		result: func(args []string) (string, string, int, error) {
			if len(args) > 0 && args[0] == "whoami" {
				return `{"profile":"multica","appId":"cli_test","identity":"user","available":true,"onBehalfOf":{"openId":"ou_sender"}}`, "", 0, nil
			}
			return `{"base":{"token":"bas_created"}}`, "", 0, nil
		},
	}
	broker, err := NewCLIBroker(CLIBrokerConfig{
		BinaryPath: os.Args[0],
		StateRoot:  t.TempDir(),
		Runner:     runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := CLIBrokerIdentity{
		InstallationID: brokerUUID("11111111-1111-4111-8111-111111111111"),
		MulticaUserID:  brokerUUID("22222222-2222-4222-8222-222222222222"),
		ChannelUserID:  "ou_sender",
		AppID:          "cli_test",
		AppSecret:      "server-secret",
		Region:         "feishu",
	}
	result, err := broker.Execute(context.Background(), identity, CLIBrokerRequest{
		Args: []string{
			"base", "+base-create", "--name", "Broker test",
			"--table-name", "Tasks",
			"--fields", `[{"name":"Title","type":"text"}]`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK {
		t.Fatalf("unexpected result: %#v", result)
	}
	commandCall := runner.calls[len(runner.calls)-1]
	joined := strings.Join(commandCall.args, " ")
	for _, required := range []string{"base +base-create", "--as user", "--format json", "--profile " + cliBrokerProfileName} {
		if !strings.Contains(joined, required) {
			t.Fatalf("server-controlled Base flag %q missing from %q", required, joined)
		}
	}
}

func TestValidateCLIBrokerCommandSecurityBoundary(t *testing.T) {
	tests := []struct {
		name    string
		req     CLIBrokerRequest
		wantErr string
	}{
		{
			name:    "raw api",
			req:     CLIBrokerRequest{Args: []string{"api", "GET", "/open-apis/drive/v1/files"}},
			wantErr: "not allowed",
		},
		{
			name:    "profile override",
			req:     CLIBrokerRequest{Args: []string{"docs", "+search", "--profile", "other"}},
			wantErr: "controlled by the server",
		},
		{
			name:    "high risk confirmation",
			req:     CLIBrokerRequest{Args: []string{"docs", "+update", "--yes"}},
			wantErr: "controlled by the server",
		},
		{
			name:    "inline content",
			req:     CLIBrokerRequest{Args: []string{"docs", "+create", "--content", "secret body"}},
			wantErr: "--content -",
		},
		{
			name: "whole document overwrite",
			req: CLIBrokerRequest{
				Args:  []string{"docs", "+update", "--doc", "docx_x", "--command", "overwrite", "--content", "-"},
				Stdin: "body",
			},
			wantErr: "not allowed",
		},
		{
			name: "empty replace pattern",
			req: CLIBrokerRequest{
				Args:  []string{"docs", "+update", "--doc", "docx_x", "--command", "str_replace", "--pattern", "", "--content", "-"},
				Stdin: "body",
			},
			wantErr: "invalid value",
		},
		{
			name:    "blocking login",
			req:     CLIBrokerRequest{Args: []string{"auth", "login", "--domain", "docs"}},
			wantErr: "--no-wait or --device-code",
		},
		{
			name:    "local file",
			req:     CLIBrokerRequest{Args: []string{"docs", "+fetch", "--doc", "@/etc/passwd"}},
			wantErr: "local file paths",
		},
		{
			name:    "destructive drive command",
			req:     CLIBrokerRequest{Args: []string{"drive", "+delete", "--token", "x"}},
			wantErr: "only drive",
		},
		{
			name:    "destructive base command",
			req:     CLIBrokerRequest{Args: []string{"base", "+record-delete", "--base-token", "bas_x", "--table-id", "tbl_x"}},
			wantErr: "not allowed",
		},
		{
			name:    "guessed base plus create alias",
			req:     CLIBrokerRequest{Args: []string{"base", "+create", "--name", "Test"}},
			wantErr: "not allowed",
		},
		{
			name:    "guessed base create alias",
			req:     CLIBrokerRequest{Args: []string{"base", "create", "--name", "Test"}},
			wantErr: "not allowed",
		},
		{
			name:    "guessed base app create alias",
			req:     CLIBrokerRequest{Args: []string{"base", "app", "create", "--name", "Test"}},
			wantErr: "not allowed",
		},
		{
			name:    "bitable alias",
			req:     CLIBrokerRequest{Args: []string{"bitable", "+create", "--name", "Test"}},
			wantErr: "not allowed",
		},
		{
			name:    "sheets alias",
			req:     CLIBrokerRequest{Args: []string{"sheets", "+create", "--name", "Test"}},
			wantErr: "not allowed",
		},
		{
			name:    "base record update",
			req:     CLIBrokerRequest{Args: []string{"base", "+record-upsert", "--base-token", "bas_x", "--table-id", "tbl_x", "--record-id", "rec_x", "--json", `{"Name":"changed"}`}},
			wantErr: "updating an existing",
		},
		{
			name:    "base local json file",
			req:     CLIBrokerRequest{Args: []string{"base", "+record-batch-create", "--base-token", "bas_x", "--table-id", "tbl_x", "--json", "@records.json"}},
			wantErr: "local file paths",
		},
		{
			name:    "base identity override",
			req:     CLIBrokerRequest{Args: []string{"base", "+table-list", "--base-token", "bas_x", "--as", "bot"}},
			wantErr: "controlled by the server",
		},
		{
			name:    "base permissions",
			req:     CLIBrokerRequest{Args: []string{"base", "+advperm-enable", "--base-token", "bas_x"}},
			wantErr: "not allowed",
		},
		{
			name:    "invalid base schema",
			req:     CLIBrokerRequest{Args: []string{"base", "+base-create", "--name", "Test", "--fields", `{"not":"an array"}`}},
			wantErr: "JSON array",
		},
		{
			name:    "oversized base batch count",
			req:     CLIBrokerRequest{Args: []string{"base", "+record-batch-create", "--base-token", "bas_x", "--table-id", "tbl_x", "--json", `{"create_records":[]}`}},
			wantErr: "1 to 200",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := validateCLIBrokerCommand(tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateCLIBrokerCommandAllowsDeviceAuthAndSafeDocs(t *testing.T) {
	for _, req := range []CLIBrokerRequest{
		{Args: []string{"auth", "login", "--domain", "docs,drive", "--no-wait"}},
		{Args: []string{"auth", "login", "--device-code", "device-code"}},
		{Args: []string{"auth", "status", "--verify"}},
		{Args: []string{"docs", "+fetch", "--doc", "docx_x"}},
		{Args: []string{"docs", "+update", "--doc", "docx_x", "--command", "append", "--content", "-"}, Stdin: "body"},
		{Args: []string{"drive", "+inspect", "--url", "https://example.feishu.cn/docx/x"}},
		{Args: []string{"skills", "read", "lark-doc", "references/lark-doc-fetch.md"}},
		{Args: []string{"skills", "read", "lark-base", "references/lark-base-field-json.md"}},
		{Args: []string{"base", "+base-create", "--name", "Test", "--table-name", "Tasks", "--fields", `[{"name":"Title","type":"text"}]`}},
		{Args: []string{"base", "+table-create", "--base-token", "bas_x", "--name", "Contacts", "--fields", `[{"name":"Name","type":"text"}]`}},
		{Args: []string{"base", "+field-create", "--base-token", "bas_x", "--table-id", "tbl_x", "--json", `{"name":"Status","type":"text"}`}},
		{Args: []string{"base", "+record-upsert", "--base-token", "bas_x", "--table-id", "tbl_x", "--json", `{"Title":"First"}`}},
		{Args: []string{"base", "+record-batch-create", "--base-token", "bas_x", "--table-id", "tbl_x", "--json", `{"create_records":[{"Title":"A"},{"Title":"B"}]}`}},
		{Args: []string{"base", "+url-resolve", "--url", "https://example.feishu.cn/base/bas_x"}},
		{Args: []string{"base", "+base-get", "--base-token", "bas_x"}},
		{Args: []string{"base", "+table-list", "--base-token", "bas_x"}},
		{Args: []string{"base", "+field-list", "--base-token", "bas_x", "--table-id", "tbl_x"}},
		{Args: []string{"base", "+record-list", "--base-token", "bas_x", "--table-id", "tbl_x", "--filter-json", `{"logic":"and","conditions":[]}`, "--sort-json", `[{"field":"Title","desc":false}]`}},
		{Args: []string{"base", "+record-search", "--base-token", "bas_x", "--table-id", "tbl_x", "--keyword", "First", "--search-field", "Title"}},
	} {
		if _, _, err := validateCLIBrokerCommand(req); err != nil {
			t.Fatalf("%v rejected: %v", req.Args, err)
		}
	}
}

func TestCLIBrokerSeparatesFeishuUserAndInstallationState(t *testing.T) {
	broker, err := NewCLIBroker(CLIBrokerConfig{
		BinaryPath: os.Args[0],
		StateRoot:  t.TempDir(),
		Runner:     &recordingBrokerRunner{},
	})
	if err != nil {
		t.Fatal(err)
	}
	a := CLIBrokerIdentity{
		InstallationID: brokerUUID("11111111-1111-4111-8111-111111111111"),
		MulticaUserID:  brokerUUID("22222222-2222-4222-8222-222222222222"),
		ChannelUserID:  "ou_sender_a",
	}
	b := a
	b.ChannelUserID = "ou_sender_b"
	if broker.identityStateDir(a) == broker.identityStateDir(b) {
		t.Fatal("different Feishu users share one lark-cli state directory")
	}

	c := a
	c.InstallationID = brokerUUID("44444444-4444-4444-8444-444444444444")
	if broker.identityStateDir(a) == broker.identityStateDir(c) {
		t.Fatal("different Agent installations share one lark-cli state directory")
	}

	d := a
	d.MulticaUserID = brokerUUID("33333333-3333-4333-8333-333333333333")
	if broker.identityStateDir(a) != broker.identityStateDir(d) {
		t.Fatal("the same installation-scoped Feishu user did not retain its lark-cli state after a Multica rebind")
	}
}

func TestCLIBrokerUsesSeparatePrivateConfigRootsForFeishuUsers(t *testing.T) {
	runner := &recordingBrokerRunner{
		result: func(args []string) (string, string, int, error) {
			if len(args) > 0 && args[0] == "whoami" {
				return `{"profile":"multica","appId":"cli_test","identity":"user","available":false,"tokenStatus":"missing"}`, "", 0, nil
			}
			return `{"ok":true}`, "", 0, nil
		},
	}
	broker, err := NewCLIBroker(CLIBrokerConfig{
		BinaryPath: os.Args[0],
		StateRoot:  t.TempDir(),
		Runner:     runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	base := CLIBrokerIdentity{
		InstallationID: brokerUUID("11111111-1111-4111-8111-111111111111"),
		MulticaUserID:  brokerUUID("22222222-2222-4222-8222-222222222222"),
		AppID:          "cli_test",
		AppSecret:      "server-secret",
		Region:         "feishu",
	}
	first := base
	first.ChannelUserID = "ou_sender_a"
	second := base
	second.ChannelUserID = "ou_sender_b"

	for _, identity := range []CLIBrokerIdentity{first, second} {
		if _, err := broker.Execute(context.Background(), identity, CLIBrokerRequest{
			Args: []string{"auth", "login", "--domain", "all", "--no-wait"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	firstDir := broker.identityStateDir(first)
	secondDir := broker.identityStateDir(second)
	if firstDir == secondDir {
		t.Fatal("different Feishu senders received the same private state directory")
	}
	for _, dir := range []string{firstDir, secondDir} {
		if _, err := os.Stat(filepath.Join(dir, ".multica-profile.json")); err != nil {
			t.Fatalf("private profile was not initialized under %q: %v", dir, err)
		}
	}

	seenHomes := make(map[string]bool)
	for _, call := range runner.calls {
		for _, item := range call.env {
			if strings.HasPrefix(item, "HOME=") {
				seenHomes[strings.TrimPrefix(item, "HOME=")] = true
			}
		}
	}
	if !seenHomes[firstDir] || !seenHomes[secondDir] || len(seenHomes) != 2 {
		t.Fatalf("lark-cli HOME roots = %#v, want exactly two sender-private roots", seenHomes)
	}
}

func TestCLIBrokerMigratesLegacyMulticaUserState(t *testing.T) {
	root := t.TempDir()
	broker, err := NewCLIBroker(CLIBrokerConfig{
		BinaryPath: os.Args[0],
		StateRoot:  root,
		Runner: &recordingBrokerRunner{
			result: func(args []string) (string, string, int, error) {
				if len(args) > 0 && args[0] == "whoami" {
					return `{"profile":"multica","appId":"cli_test","identity":"user","available":true,"onBehalfOf":{"openId":"ou_sender"}}`, "", 0, nil
				}
				return `{"ok":true}`, "", 0, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := CLIBrokerIdentity{
		InstallationID: brokerUUID("11111111-1111-4111-8111-111111111111"),
		MulticaUserID:  brokerUUID("22222222-2222-4222-8222-222222222222"),
		ChannelUserID:  "ou_sender",
		AppID:          "cli_test",
		AppSecret:      "server-secret",
		Region:         "feishu",
	}
	legacyDir := broker.legacyIdentityStateDir(identity)
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	marker, _ := json.Marshal(cliProfileMarker{Version: 1, AppID: identity.AppID, Brand: "feishu"})
	if err := os.WriteFile(filepath.Join(legacyDir, ".multica-profile.json"), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "existing-token-state"), []byte("opaque"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := broker.Execute(context.Background(), identity, CLIBrokerRequest{
		Args: []string{"auth", "status", "--verify"},
	}); err != nil {
		t.Fatal(err)
	}
	stateDir := broker.identityStateDir(identity)
	if _, err := os.Stat(filepath.Join(stateDir, "existing-token-state")); err != nil {
		t.Fatalf("legacy authorization state was not moved to the Feishu-user directory: %v", err)
	}
	if _, err := os.Stat(legacyDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy state still exists after migration: %v", err)
	}
}
