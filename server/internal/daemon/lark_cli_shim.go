package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	agentLarkCLIShimDir     = "multica-agent-tools"
	agentLarkCLIBashEnvFile = "bash-env"
)

// installAgentLarkCLIShim exposes the task-scoped Lark broker under lark-cli's
// native command name. The shim contains no Lark credentials: it delegates to
// the Multica CLI, which authenticates to the API with the existing task token.
//
// Only Feishu-backed tasks receive the shim. The API independently reloads and
// verifies the task, Agent installation, workspace member, and channel user
// binding before it lets the backend-private lark-cli profile run.
func installAgentLarkCLIShim(taskTempDir, multicaBinary, channelType string) (string, error) {
	if strings.TrimSpace(channelType) != "feishu" {
		return "", nil
	}
	taskTempDir = strings.TrimSpace(taskTempDir)
	multicaBinary = strings.TrimSpace(multicaBinary)
	if taskTempDir == "" || multicaBinary == "" {
		return "", fmt.Errorf("install lark-cli shim: task temp dir and Multica binary are required")
	}

	binDir := filepath.Join(taskTempDir, agentLarkCLIShimDir)
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return "", fmt.Errorf("install lark-cli shim: create directory: %w", err)
	}

	if runtime.GOOS == "windows" {
		path := filepath.Join(binDir, "lark-cli.cmd")
		body := "@echo off\r\n\"" + strings.ReplaceAll(multicaBinary, `"`, `""`) + "\" lark %*\r\n"
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			return "", fmt.Errorf("install lark-cli shim: write Windows wrapper: %w", err)
		}
		return binDir, nil
	}

	path := filepath.Join(binDir, "lark-cli")
	body := "#!/bin/sh\nexec " + shellSingleQuote(multicaBinary) + " lark \"$@\"\n"
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		return "", fmt.Errorf("install lark-cli shim: write wrapper: %w", err)
	}

	// Codex shell tools commonly invoke `/bin/bash -lc`. A login shell may
	// replace PATH from /etc/profile, which would bypass the task shim and
	// resolve a host-installed lark-cli instead. BASH_ENV is read after that
	// login setup for non-interactive commands, so reassert both PATH and a
	// shell function that delegates to the credential-free task wrapper.
	//
	// This file contains only task-local paths. App credentials and OAuth
	// tokens remain in the backend-private broker state.
	bashEnvPath := filepath.Join(binDir, agentLarkCLIBashEnvFile)
	bashEnvBody := "export PATH=" + shellSingleQuote(binDir) + ":${PATH:-}\n" +
		"lark-cli() { " + shellSingleQuote(path) + " \"$@\"; }\n"
	if err := os.WriteFile(bashEnvPath, []byte(bashEnvBody), 0o600); err != nil {
		return "", fmt.Errorf("install lark-cli shim: write bash environment: %w", err)
	}
	return binDir, nil
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
