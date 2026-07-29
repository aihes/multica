package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const maxLarkCommandStdinBytes = 200 * 1024

var larkCmd = &cobra.Command{
	Use:   "lark <command> [args...]",
	Short: "Use the current Feishu sender's authorized Lark capabilities",
	Long: `Forward a restricted lark-cli command through Multica's task-scoped
credential broker. This command only works inside a Feishu-backed Agent task.

The App Secret and user OAuth tokens remain on the Multica API host. They are
never added to the Agent environment. Feishu-backed tasks normally expose this
command through the native-compatible "lark-cli" task shim. When authorization
is needed, start it with:

  lark-cli auth login --domain all --no-wait

Send the returned verification URL to the user. After the user authorizes, use
the returned device code:

  lark-cli auth login --device-code <code>

For document bodies, pass content over stdin so it is not visible in process
arguments:

  printf '%s' '<title>Report</title><text>...</text>' |
    lark-cli docs +create --title Report --content -`,
	Args:               cobra.MinimumNArgs(1),
	DisableFlagParsing: true,
	RunE:               runLarkCommand,
}

type larkCommandRequest struct {
	Args  []string `json:"argv"`
	Stdin string   `json:"stdin,omitempty"`
}

type larkCommandResponse struct {
	OK       bool   `json:"ok"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

func runLarkCommand(cmd *cobra.Command, args []string) error {
	if !inAgentExecutionContext() || !strings.HasPrefix(strings.TrimSpace(os.Getenv("MULTICA_TOKEN")), "mat_") {
		return errors.New("lark commands require a Feishu-backed Multica Agent task")
	}
	stdin, err := readOptionalLarkStdin(cmd.InOrStdin())
	if err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	// Device-flow completion can legitimately wait longer than the ordinary
	// 30-second API timeout. This still has a hard upper bound.
	client.HTTPClient = &http.Client{Timeout: 80 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 85*time.Second)
	defer cancel()

	var resp larkCommandResponse
	if err := client.PostJSON(ctx, "/api/agent/lark/command", larkCommandRequest{
		Args:  args,
		Stdin: stdin,
	}, &resp); err != nil {
		return fmt.Errorf("lark command: %w", err)
	}
	if resp.Stdout != "" {
		fmt.Fprint(cmd.OutOrStdout(), resp.Stdout)
		if !strings.HasSuffix(resp.Stdout, "\n") {
			fmt.Fprintln(cmd.OutOrStdout())
		}
	}
	if resp.Stderr != "" {
		fmt.Fprint(cmd.ErrOrStderr(), resp.Stderr)
		if !strings.HasSuffix(resp.Stderr, "\n") {
			fmt.Fprintln(cmd.ErrOrStderr())
		}
	}
	if !resp.OK || resp.ExitCode != 0 {
		return errSilent
	}
	return nil
}

func readOptionalLarkStdin(r io.Reader) (string, error) {
	if file, ok := r.(*os.File); ok {
		info, err := file.Stat()
		if err == nil && info.Mode()&os.ModeCharDevice != 0 {
			return "", nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(r, maxLarkCommandStdinBytes+1))
	if err != nil {
		return "", fmt.Errorf("read lark command stdin: %w", err)
	}
	if len(data) > maxLarkCommandStdinBytes {
		return "", fmt.Errorf("lark command stdin exceeds %d bytes", maxLarkCommandStdinBytes)
	}
	return string(data), nil
}
