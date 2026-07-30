package lark

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	DefaultCLIBrokerStateRoot = "./data/lark-cli-broker"
	cliBrokerProfileName      = "multica"
	cliBrokerMaxStdinBytes    = 200 * 1024
	cliBrokerMaxOutputBytes   = 2 * 1024 * 1024
	cliBrokerMaxArgs          = 64
	cliBrokerMaxArgBytes      = 8 * 1024
)

var (
	errCLIBrokerOutputLimit = errors.New("lark-cli output exceeded limit")
	// ErrCLIBrokerRequest marks a caller-controlled command validation error.
	// HTTP handlers may safely translate it to 400; all other broker errors are
	// server/configuration failures and must stay generic.
	ErrCLIBrokerRequest = errors.New("lark-cli broker request rejected")
	// ErrCLIBrokerUserAuthorization means that the private lark-cli profile is
	// not authorized as the Feishu user who initiated the current task. It is
	// safe for HTTP handlers to translate this sentinel to a generic 403.
	ErrCLIBrokerUserAuthorization = errors.New("current Feishu user authorization is required")
	tokenJSONKeyPattern           = regexp.MustCompile(`(?i)"(access_token|refresh_token|tenant_access_token|app_secret)"\s*:\s*"[^"]*"`)
	bearerTokenPattern            = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{12,}`)
)

// CLIBrokerIdentity is server-attested task identity. None of these values is
// accepted from the Agent request. AppSecret is held only long enough to
// initialize the server-private lark-cli profile and is never placed in the
// Agent environment, command line, response, or logs.
type CLIBrokerIdentity struct {
	InstallationID pgtype.UUID
	MulticaUserID  pgtype.UUID
	ChannelUserID  string
	AppID          string
	AppSecret      string
	Region         string
}

// CLIBrokerRequest is the narrow Agent-facing command envelope. Args omit the
// executable name (for example: ["docs", "+create", ...]). Document bodies
// must use "--content -" and travel in Stdin so they do not appear in process
// listings.
type CLIBrokerRequest struct {
	Args  []string `json:"argv"`
	Stdin string   `json:"stdin,omitempty"`
}

type CLIBrokerResult struct {
	OK       bool   `json:"ok"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	ExitCode int    `json:"exit_code"`
}

// CLIRunner is injectable so security tests can assert that App Secret is sent
// only to the trusted profile initializer's stdin.
type CLIRunner interface {
	Run(ctx context.Context, binary string, args, env []string, stdin string) (stdout, stderr string, exitCode int, err error)
}

type osCLIRunner struct{}

func (osCLIRunner) Run(ctx context.Context, binary string, args, env []string, stdin string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	stdout := &limitedBuffer{limit: cliBrokerMaxOutputBytes}
	stderr := &limitedBuffer{limit: cliBrokerMaxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if errors.Is(stdout.err, errCLIBrokerOutputLimit) || errors.Is(stderr.err, errCLIBrokerOutputLimit) {
		return stdout.String(), stderr.String(), 1, errCLIBrokerOutputLimit
	}
	if err == nil {
		return stdout.String(), stderr.String(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), stderr.String(), exitErr.ExitCode(), nil
	}
	return stdout.String(), stderr.String(), 1, err
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
	err   error
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.err = errCLIBrokerOutputLimit
		return 0, b.err
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.err = errCLIBrokerOutputLimit
		return remaining, b.err
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string { return b.buf.String() }

// CLIBroker executes a deliberately small lark-cli surface on the API host.
// Its state root must be backend-private and persistent. The daemon/Agent only
// sees the ordinary task-scoped MULTICA_TOKEN and the command result.
type CLIBroker struct {
	binary    string
	stateRoot string
	runner    CLIRunner
	logger    *slog.Logger

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

type CLIBrokerConfig struct {
	BinaryPath string
	StateRoot  string
	Runner     CLIRunner
	Logger     *slog.Logger
}

func NewCLIBroker(cfg CLIBrokerConfig) (*CLIBroker, error) {
	binary := strings.TrimSpace(cfg.BinaryPath)
	if binary == "" {
		return nil, errors.New("lark-cli broker: binary path is required")
	}
	resolvedBinary, err := exec.LookPath(binary)
	if err != nil {
		return nil, fmt.Errorf("lark-cli broker: resolve binary: %w", err)
	}
	root := strings.TrimSpace(cfg.StateRoot)
	if root == "" {
		root = DefaultCLIBrokerStateRoot
	}
	root, err = filepath.Abs(filepath.Clean(root))
	if err != nil {
		return nil, fmt.Errorf("lark-cli broker: resolve state root: %w", err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("lark-cli broker: create state root: %w", err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return nil, fmt.Errorf("lark-cli broker: secure state root: %w", err)
	}
	runner := cfg.Runner
	if runner == nil {
		runner = osCLIRunner{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &CLIBroker{
		binary:    resolvedBinary,
		stateRoot: root,
		runner:    runner,
		logger:    logger,
		locks:     make(map[string]*sync.Mutex),
	}, nil
}

func (b *CLIBroker) Execute(ctx context.Context, identity CLIBrokerIdentity, req CLIBrokerRequest) (CLIBrokerResult, error) {
	args, timeout, err := validateCLIBrokerCommand(req)
	if err != nil {
		return CLIBrokerResult{}, fmt.Errorf("%w: %v", ErrCLIBrokerRequest, err)
	}
	if !identity.InstallationID.Valid || !identity.MulticaUserID.Valid ||
		strings.TrimSpace(identity.ChannelUserID) == "" ||
		strings.TrimSpace(identity.AppID) == "" || identity.AppSecret == "" {
		return CLIBrokerResult{}, errors.New("lark-cli broker: incomplete server identity")
	}

	stateDir := b.identityStateDir(identity)
	lock := b.identityLock(stateDir)
	lock.Lock()
	defer lock.Unlock()

	if err := b.migrateLegacyIdentityState(identity, stateDir); err != nil {
		return CLIBrokerResult{}, err
	}
	if err := b.ensureProfile(ctx, stateDir, identity); err != nil {
		return CLIBrokerResult{}, err
	}

	// A non-blocking login may be requested after a prior conversation claimed
	// that this sender was already authorized. Verify any existing state against
	// the current Feishu open_id first. Missing authorization is expected and
	// falls through to device flow; mismatched authorization is revoked by
	// verifyAuthorizedUser before a fresh flow starts.
	if commandStartsAuthorization(args) {
		if err := b.verifyAuthorizedUser(ctx, stateDir, identity); err != nil &&
			!errors.Is(err, ErrCLIBrokerUserAuthorization) {
			return CLIBrokerResult{}, err
		}
	}

	if commandRequiresAuthorizedUser(args) {
		if err := b.verifyAuthorizedUser(ctx, stateDir, identity); err != nil {
			return CLIBrokerResult{}, err
		}
	}

	args = append(args, "--profile", cliBrokerProfileName)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout, stderr, exitCode, runErr := b.runner.Run(runCtx, b.binary, args, b.commandEnv(stateDir), req.Stdin)
	stdout = b.sanitizeOutput(stdout, stateDir, identity.AppSecret)
	stderr = b.sanitizeOutput(stderr, stateDir, identity.AppSecret)
	if runErr != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return CLIBrokerResult{}, errors.New("lark-cli broker: command timed out")
		}
		if errors.Is(runErr, errCLIBrokerOutputLimit) {
			return CLIBrokerResult{}, errors.New("lark-cli broker: command output exceeded limit")
		}
		return CLIBrokerResult{}, fmt.Errorf("lark-cli broker: command failed to start: %w", runErr)
	}
	if exitCode == 0 && commandCompletesAuthorization(args) {
		if err := b.verifyAuthorizedUser(ctx, stateDir, identity); err != nil {
			return CLIBrokerResult{}, err
		}
	}
	return CLIBrokerResult{
		OK:       exitCode == 0,
		Stdout:   stdout,
		Stderr:   stderr,
		ExitCode: exitCode,
	}, nil
}

type cliWhoamiResult struct {
	Profile    string `json:"profile"`
	AppID      string `json:"appId"`
	Identity   string `json:"identity"`
	Available  bool   `json:"available"`
	OnBehalfOf *struct {
		OpenID string `json:"openId"`
	} `json:"onBehalfOf,omitempty"`
}

// verifyAuthorizedUser binds the lark-cli OAuth state to the already-attested
// Feishu sender. The expected open_id comes from channel_user_binding, never
// from Agent input. Neither the token nor the raw diagnostic output leaves the
// API host.
func (b *CLIBroker) verifyAuthorizedUser(ctx context.Context, stateDir string, identity CLIBrokerIdentity) error {
	verifyCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := []string{"whoami", "--as", "user", "--profile", cliBrokerProfileName}
	stdout, stderr, exitCode, runErr := b.runner.Run(verifyCtx, b.binary, args, b.commandEnv(stateDir), "")
	if runErr != nil || exitCode != 0 {
		return ErrCLIBrokerUserAuthorization
	}

	var result cliWhoamiResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		return errors.New("lark-cli broker: could not verify the authorized Feishu user")
	}
	if result.Profile != cliBrokerProfileName || result.AppID != identity.AppID || result.Identity != "user" {
		return errors.New("lark-cli broker: private profile identity is inconsistent")
	}
	if !result.Available || result.OnBehalfOf == nil || strings.TrimSpace(result.OnBehalfOf.OpenID) == "" {
		return ErrCLIBrokerUserAuthorization
	}
	if result.OnBehalfOf.OpenID != identity.ChannelUserID {
		// A wrong user may have completed the device flow. Revoke and clear that
		// private profile immediately so the intended sender can authorize it.
		b.clearAuthorizedUser(ctx, stateDir)
		return ErrCLIBrokerUserAuthorization
	}
	_ = stderr // Deliberately discard diagnostics; they may contain identity data.
	return nil
}

func (b *CLIBroker) clearAuthorizedUser(ctx context.Context, stateDir string) {
	logoutCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, _, _, _ = b.runner.Run(
		logoutCtx,
		b.binary,
		[]string{"auth", "logout", "--json", "--profile", cliBrokerProfileName},
		b.commandEnv(stateDir),
		"",
	)
}

func commandRequiresAuthorizedUser(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "whoami", "docs", "drive", "base":
		return true
	case "auth":
		return len(args) > 1 && args[1] != "login"
	default:
		return false
	}
}

func commandCompletesAuthorization(args []string) bool {
	return len(args) > 2 &&
		args[0] == "auth" &&
		args[1] == "login" &&
		flagValue(args, "--device-code") != ""
}

func commandStartsAuthorization(args []string) bool {
	return len(args) > 2 &&
		args[0] == "auth" &&
		args[1] == "login" &&
		hasFlag(args, "--no-wait")
}

func (b *CLIBroker) identityStateDir(identity CLIBrokerIdentity) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(identity.ChannelUserID)))
	return filepath.Join(
		b.stateRoot,
		"installations",
		uuidString(identity.InstallationID),
		"feishu-users",
		fmt.Sprintf("%x", sum[:]),
	)
}

func (b *CLIBroker) legacyIdentityStateDir(identity CLIBrokerIdentity) string {
	return filepath.Join(
		b.stateRoot,
		"installations",
		uuidString(identity.InstallationID),
		"users",
		uuidString(identity.MulticaUserID),
	)
}

// migrateLegacyIdentityState preserves profiles created before authorization
// became keyed directly by the installation-scoped Feishu open_id. The move is
// atomic because both paths live under the same persistent state root. The
// first subsequent whoami check still verifies the stored OAuth identity and
// revokes it if the historical Multica binding pointed at a different sender.
func (b *CLIBroker) migrateLegacyIdentityState(identity CLIBrokerIdentity, stateDir string) error {
	if _, err := os.Stat(stateDir); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("lark-cli broker: inspect identity state: %w", err)
	}

	legacyDir := b.legacyIdentityStateDir(identity)
	if _, err := os.Stat(legacyDir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("lark-cli broker: inspect legacy identity state: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(stateDir), 0o700); err != nil {
		return fmt.Errorf("lark-cli broker: create identity state parent: %w", err)
	}
	if err := os.Chmod(filepath.Dir(stateDir), 0o700); err != nil {
		return fmt.Errorf("lark-cli broker: secure identity state parent: %w", err)
	}
	if err := os.Rename(legacyDir, stateDir); err != nil {
		return fmt.Errorf("lark-cli broker: migrate legacy identity state: %w", err)
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return fmt.Errorf("lark-cli broker: secure migrated identity state: %w", err)
	}
	return nil
}

func (b *CLIBroker) identityLock(key string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	if lock := b.locks[key]; lock != nil {
		return lock
	}
	lock := &sync.Mutex{}
	b.locks[key] = lock
	return lock
}

type cliProfileMarker struct {
	Version int    `json:"version"`
	AppID   string `json:"app_id"`
	Brand   string `json:"brand"`
}

func (b *CLIBroker) ensureProfile(ctx context.Context, stateDir string, identity CLIBrokerIdentity) error {
	if err := os.MkdirAll(filepath.Join(stateDir, "tmp"), 0o700); err != nil {
		return fmt.Errorf("lark-cli broker: create identity state: %w", err)
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return fmt.Errorf("lark-cli broker: secure identity state: %w", err)
	}
	markerPath := filepath.Join(stateDir, ".multica-profile.json")
	brand := "feishu"
	if RegionOrDefault(identity.Region) == RegionLark {
		brand = "lark"
	}
	if marker, err := readCLIProfileMarker(markerPath); err == nil {
		if marker.AppID != identity.AppID || marker.Brand != brand {
			return errors.New("lark-cli broker: stored profile does not match the active installation")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("lark-cli broker: read profile marker: %w", err)
	}

	initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	env := b.commandEnv(stateDir)
	initArgs := []string{
		"profile", "add",
		"--name", cliBrokerProfileName,
		"--app-id", identity.AppID,
		"--app-secret-stdin",
		"--brand", brand,
	}
	stdout, stderr, exitCode, runErr := b.runner.Run(initCtx, b.binary, initArgs, env, identity.AppSecret)
	if runErr != nil || exitCode != 0 {
		return b.profileInitError("add profile", stdout, stderr, runErr, stateDir, identity.AppSecret)
	}
	for _, policyArgs := range [][]string{
		{"config", "strict-mode", "user", "--profile", cliBrokerProfileName},
		{"config", "default-as", "user", "--profile", cliBrokerProfileName},
	} {
		stdout, stderr, exitCode, runErr = b.runner.Run(initCtx, b.binary, policyArgs, env, "")
		if runErr != nil || exitCode != 0 {
			return b.profileInitError("apply user identity policy", stdout, stderr, runErr, stateDir, identity.AppSecret)
		}
	}

	markerBytes, _ := json.Marshal(cliProfileMarker{Version: 1, AppID: identity.AppID, Brand: brand})
	tmpPath := markerPath + ".tmp"
	if err := os.WriteFile(tmpPath, markerBytes, 0o600); err != nil {
		return fmt.Errorf("lark-cli broker: write profile marker: %w", err)
	}
	if err := os.Rename(tmpPath, markerPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("lark-cli broker: publish profile marker: %w", err)
	}
	return nil
}

func readCLIProfileMarker(path string) (cliProfileMarker, error) {
	f, err := os.Open(path)
	if err != nil {
		return cliProfileMarker{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return cliProfileMarker{}, err
	}
	if len(data) > 4096 {
		return cliProfileMarker{}, errors.New("profile marker is too large")
	}
	var marker cliProfileMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return cliProfileMarker{}, err
	}
	if marker.Version != 1 || marker.AppID == "" || marker.Brand == "" {
		return cliProfileMarker{}, errors.New("profile marker is invalid")
	}
	return marker, nil
}

func (b *CLIBroker) profileInitError(stage, stdout, stderr string, runErr error, stateDir, secret string) error {
	detail := strings.TrimSpace(stderr)
	if detail == "" {
		detail = strings.TrimSpace(stdout)
	}
	detail = b.sanitizeOutput(detail, stateDir, secret)
	if len(detail) > 512 {
		detail = detail[:512]
	}
	if runErr != nil {
		return fmt.Errorf("lark-cli broker: %s: %w", stage, runErr)
	}
	if detail == "" {
		detail = "lark-cli returned a non-zero exit code"
	}
	return fmt.Errorf("lark-cli broker: %s: %s", stage, detail)
}

func (b *CLIBroker) commandEnv(stateDir string) []string {
	env := make([]string, 0, 12)
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "TZ"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	env = append(env,
		"HOME="+stateDir,
		"XDG_CONFIG_HOME="+filepath.Join(stateDir, ".config"),
		"XDG_DATA_HOME="+filepath.Join(stateDir, ".local", "share"),
		"XDG_CACHE_HOME="+filepath.Join(stateDir, ".cache"),
		"TMPDIR="+filepath.Join(stateDir, "tmp"),
	)
	return env
}

func (b *CLIBroker) sanitizeOutput(raw, stateDir, secret string) string {
	out := strings.ReplaceAll(raw, secret, "[REDACTED]")
	out = strings.ReplaceAll(out, stateDir, "[LARK_STATE]")
	out = tokenJSONKeyPattern.ReplaceAllString(out, `"$1":"[REDACTED]"`)
	out = bearerTokenPattern.ReplaceAllString(out, "Bearer [REDACTED]")
	return out
}

func validateCLIBrokerCommand(req CLIBrokerRequest) ([]string, time.Duration, error) {
	if len(req.Args) < 1 || len(req.Args) > cliBrokerMaxArgs {
		return nil, 0, fmt.Errorf("lark-cli broker: argv must contain 1 to %d entries", cliBrokerMaxArgs)
	}
	if len(req.Stdin) > cliBrokerMaxStdinBytes {
		return nil, 0, fmt.Errorf("lark-cli broker: stdin exceeds %d bytes", cliBrokerMaxStdinBytes)
	}
	args := make([]string, len(req.Args))
	for i, raw := range req.Args {
		arg := strings.TrimSpace(raw)
		if arg == "" || len(arg) > cliBrokerMaxArgBytes || strings.ContainsAny(arg, "\x00\r\n") {
			return nil, 0, errors.New("lark-cli broker: argv contains an invalid value")
		}
		if arg == "--yes" || strings.HasPrefix(arg, "--yes=") ||
			arg == "--profile" || strings.HasPrefix(arg, "--profile=") ||
			arg == "--as" || strings.HasPrefix(arg, "--as=") {
			return nil, 0, fmt.Errorf("lark-cli broker: flag %q is controlled by the server", arg)
		}
		if strings.HasPrefix(arg, "@") || filepath.IsAbs(arg) || strings.Contains(arg, `..\`) {
			return nil, 0, errors.New("lark-cli broker: local file paths are not allowed")
		}
		args[i] = arg
	}

	switch args[0] {
	case "whoami":
		if len(args) != 1 {
			return nil, 0, errors.New("lark-cli broker: whoami takes no arguments")
		}
		return append(args, "--as", "user"), 30 * time.Second, nil
	case "skills":
		if err := validateSkillsCommand(args); err != nil {
			return nil, 0, err
		}
		return args, 15 * time.Second, nil
	case "auth":
		if err := validateAuthCommand(args); err != nil {
			return nil, 0, err
		}
		if !hasFlag(args, "--json") {
			args = append(args, "--json")
		}
		timeout := 30 * time.Second
		if len(args) > 1 && args[1] == "login" {
			timeout = 70 * time.Second
		}
		return args, timeout, nil
	case "docs":
		if err := validateDocsCommand(args, req.Stdin); err != nil {
			return nil, 0, err
		}
		return append(args, "--as", "user", "--format", "json"), 65 * time.Second, nil
	case "drive":
		if err := validateDriveCommand(args); err != nil {
			return nil, 0, err
		}
		return append(args, "--as", "user", "--format", "json"), 35 * time.Second, nil
	case "base":
		write, err := validateBaseCommand(args, req.Stdin)
		if err != nil {
			return nil, 0, err
		}
		timeout := 45 * time.Second
		if write {
			timeout = 65 * time.Second
		}
		return append(args, "--as", "user", "--format", "json"), timeout, nil
	default:
		return nil, 0, fmt.Errorf("lark-cli broker: command %q is not allowed", args[0])
	}
}

func validateSkillsCommand(args []string) error {
	if len(args) < 3 || args[1] != "read" {
		return errors.New("lark-cli broker: only skills read is allowed")
	}
	if args[2] != "lark-shared" && args[2] != "lark-doc" && args[2] != "lark-drive" && args[2] != "lark-base" {
		return errors.New("lark-cli broker: only the shared, document, drive, and Base skills are allowed")
	}
	for _, arg := range args[2:] {
		if strings.Contains(arg, "..") || strings.HasPrefix(arg, "/") {
			return errors.New("lark-cli broker: invalid skill reference path")
		}
	}
	return nil
}

func validateAuthCommand(args []string) error {
	if len(args) < 2 {
		return errors.New("lark-cli broker: auth subcommand is required")
	}
	switch args[1] {
	case "status", "check", "scopes", "list":
		return nil
	case "login":
		if !hasFlag(args, "--no-wait") && flagValue(args, "--device-code") == "" {
			return errors.New("lark-cli broker: auth login requires --no-wait or --device-code")
		}
		return nil
	default:
		return fmt.Errorf("lark-cli broker: auth %q is not allowed", args[1])
	}
}

func validateDocsCommand(args []string, stdin string) error {
	if len(args) < 2 {
		return errors.New("lark-cli broker: docs subcommand is required")
	}
	switch args[1] {
	case "+search", "+fetch":
		if stdin != "" {
			return errors.New("lark-cli broker: stdin is not accepted for document reads")
		}
	case "+create":
		if err := validateStdinContent(args, stdin); err != nil {
			return err
		}
	case "+update":
		if err := validateStdinContent(args, stdin); err != nil {
			return err
		}
		switch command := flagValue(args, "--command"); command {
		case "append", "block_insert_after", "block_replace":
		case "str_replace":
			if strings.TrimSpace(flagValue(args, "--pattern")) == "" {
				return errors.New("lark-cli broker: str_replace requires a non-empty --pattern")
			}
		default:
			return fmt.Errorf("lark-cli broker: update command %q is not allowed", command)
		}
	default:
		return fmt.Errorf("lark-cli broker: docs %q is not allowed", args[1])
	}
	for _, disallowed := range []string{"--reference-map", "--format", "--json"} {
		if hasFlag(args, disallowed) {
			return fmt.Errorf("lark-cli broker: flag %s is controlled by the server", disallowed)
		}
	}
	return nil
}

func validateStdinContent(args []string, stdin string) error {
	content := flagValue(args, "--content")
	switch {
	case content == "" && stdin == "":
		return nil
	case content != "-":
		return errors.New("lark-cli broker: document content must use --content - and stdin")
	case stdin == "":
		return errors.New("lark-cli broker: --content - requires non-empty stdin")
	default:
		return nil
	}
}

func validateDriveCommand(args []string) error {
	if len(args) < 2 || (args[1] != "+search" && args[1] != "+inspect") {
		return errors.New("lark-cli broker: only drive +search and drive +inspect are allowed")
	}
	for _, disallowed := range []string{"--format", "--json"} {
		if hasFlag(args, disallowed) {
			return fmt.Errorf("lark-cli broker: flag %s is controlled by the server", disallowed)
		}
	}
	return nil
}

func validateBaseCommand(args []string, stdin string) (bool, error) {
	if len(args) < 2 {
		return false, errors.New("lark-cli broker: base subcommand is required")
	}
	if stdin != "" {
		return false, errors.New("lark-cli broker: stdin is not accepted for Base commands")
	}

	readCommands := map[string]struct{}{
		"+url-resolve":          {},
		"+title-resolve":        {},
		"+base-get":             {},
		"+base-block-list":      {},
		"+table-list":           {},
		"+table-get":            {},
		"+field-list":           {},
		"+field-get":            {},
		"+field-search-options": {},
		"+record-list":          {},
		"+record-get":           {},
		"+record-search":        {},
	}
	writeCommands := map[string]struct{}{
		"+base-create":         {},
		"+table-create":        {},
		"+field-create":        {},
		"+record-upsert":       {},
		"+record-batch-create": {},
	}

	subcommand := args[1]
	_, read := readCommands[subcommand]
	_, write := writeCommands[subcommand]
	if !read && !write {
		return false, fmt.Errorf("lark-cli broker: base %q is not allowed", subcommand)
	}
	if hasFlag(args, "--format") {
		return false, errors.New("lark-cli broker: flag --format is controlled by the server")
	}

	switch subcommand {
	case "+base-create":
		if hasFlag(args, "--json") {
			return false, errors.New("lark-cli broker: output flag --json is controlled by the server")
		}
		if err := validateOptionalJSONArrayFlag(args, "--fields"); err != nil {
			return false, err
		}
	case "+table-create":
		if hasFlag(args, "--json") {
			return false, errors.New("lark-cli broker: output flag --json is controlled by the server")
		}
		if err := validateOptionalJSONArrayFlag(args, "--fields"); err != nil {
			return false, err
		}
		if err := validateOptionalJSONObjectOrArrayFlag(args, "--view"); err != nil {
			return false, err
		}
	case "+field-create":
		if err := validateRequiredJSONObjectFlag(args, "--json"); err != nil {
			return false, err
		}
	case "+record-upsert":
		// The initial Base capability is additive: it may create records but
		// may not edit an existing record by supplying --record-id.
		if hasFlag(args, "--record-id") {
			return false, errors.New("lark-cli broker: updating an existing Base record is not allowed")
		}
		if err := validateRequiredJSONObjectFlag(args, "--json"); err != nil {
			return false, err
		}
	case "+record-batch-create":
		value, err := requiredFlagValue(args, "--json")
		if err != nil {
			return false, err
		}
		var payload struct {
			CreateRecords []map[string]any `json:"create_records"`
		}
		if err := json.Unmarshal([]byte(value), &payload); err != nil {
			return false, errors.New("lark-cli broker: --json must be a valid Base batch-create object")
		}
		if len(payload.CreateRecords) < 1 || len(payload.CreateRecords) > 200 {
			return false, errors.New("lark-cli broker: Base batch create requires 1 to 200 records")
		}
	case "+record-list":
		if hasFlag(args, "--json") {
			return false, errors.New("lark-cli broker: output flag --json is controlled by the server")
		}
		if err := validateOptionalJSONObjectFlag(args, "--filter-json"); err != nil {
			return false, err
		}
		if err := validateOptionalJSONArrayOrWrappedSortFlag(args, "--sort-json"); err != nil {
			return false, err
		}
	case "+record-search":
		if hasFlag(args, "--json") {
			if err := validateRequiredJSONObjectFlag(args, "--json"); err != nil {
				return false, err
			}
		}
		if err := validateOptionalJSONObjectFlag(args, "--filter-json"); err != nil {
			return false, err
		}
		if err := validateOptionalJSONArrayOrWrappedSortFlag(args, "--sort-json"); err != nil {
			return false, err
		}
	default:
		if hasFlag(args, "--json") {
			return false, errors.New("lark-cli broker: output flag --json is controlled by the server")
		}
	}
	return write, nil
}

func requiredFlagValue(args []string, name string) (string, error) {
	for i, arg := range args {
		if arg == name {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
				return "", fmt.Errorf("lark-cli broker: %s requires a value", name)
			}
			return args[i+1], nil
		}
		if strings.HasPrefix(arg, name+"=") {
			value := strings.TrimPrefix(arg, name+"=")
			if value == "" {
				return "", fmt.Errorf("lark-cli broker: %s requires a value", name)
			}
			return value, nil
		}
	}
	return "", fmt.Errorf("lark-cli broker: %s is required", name)
}

func validateRequiredJSONObjectFlag(args []string, name string) error {
	value, err := requiredFlagValue(args, name)
	if err != nil {
		return err
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(value), &payload); err != nil || payload == nil {
		return fmt.Errorf("lark-cli broker: %s must be a valid JSON object", name)
	}
	return nil
}

func validateOptionalJSONObjectFlag(args []string, name string) error {
	if !hasFlag(args, name) {
		return nil
	}
	return validateRequiredJSONObjectFlag(args, name)
}

func validateOptionalJSONArrayFlag(args []string, name string) error {
	if !hasFlag(args, name) {
		return nil
	}
	value, err := requiredFlagValue(args, name)
	if err != nil {
		return err
	}
	var payload []any
	if err := json.Unmarshal([]byte(value), &payload); err != nil || payload == nil {
		return fmt.Errorf("lark-cli broker: %s must be a valid JSON array", name)
	}
	return nil
}

func validateOptionalJSONObjectOrArrayFlag(args []string, name string) error {
	if !hasFlag(args, name) {
		return nil
	}
	value, err := requiredFlagValue(args, name)
	if err != nil {
		return err
	}
	var payload any
	if err := json.Unmarshal([]byte(value), &payload); err != nil {
		return fmt.Errorf("lark-cli broker: %s must be valid JSON", name)
	}
	switch payload.(type) {
	case map[string]any, []any:
		return nil
	default:
		return fmt.Errorf("lark-cli broker: %s must be a JSON object or array", name)
	}
}

func validateOptionalJSONArrayOrWrappedSortFlag(args []string, name string) error {
	if !hasFlag(args, name) {
		return nil
	}
	value, err := requiredFlagValue(args, name)
	if err != nil {
		return err
	}
	var payload any
	if err := json.Unmarshal([]byte(value), &payload); err != nil {
		return fmt.Errorf("lark-cli broker: %s must be valid JSON", name)
	}
	switch typed := payload.(type) {
	case []any:
		return nil
	case map[string]any:
		if _, ok := typed["sort_config"]; ok {
			return nil
		}
	}
	return fmt.Errorf("lark-cli broker: %s must be a JSON array or contain sort_config", name)
}

func hasFlag(args []string, name string) bool {
	for _, arg := range args {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

func flagValue(args []string, name string) string {
	for i, arg := range args {
		if arg == name {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if strings.HasPrefix(arg, name+"=") {
			return strings.TrimPrefix(arg, name+"=")
		}
	}
	return ""
}
