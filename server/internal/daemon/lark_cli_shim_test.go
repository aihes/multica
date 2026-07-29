package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallAgentLarkCLIShimOnlyForFeishuTasks(t *testing.T) {
	dir, err := installAgentLarkCLIShim(t.TempDir(), "/opt/multica", "")
	if err != nil {
		t.Fatal(err)
	}
	if dir != "" {
		t.Fatalf("non-Feishu task received shim directory %q", dir)
	}
}

func TestInstallAgentLarkCLIShimDelegatesWithoutCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix wrapper assertion")
	}
	root := t.TempDir()
	binary := "/opt/KnowFlow's tools/multica"
	dir, err := installAgentLarkCLIShim(root, binary, "feishu")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "lark-cli")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.Contains(body, `exec '/opt/KnowFlow'"'"'s tools/multica' lark "$@"`) {
		t.Fatalf("wrapper does not safely delegate native arguments: %q", body)
	}
	for _, forbidden := range []string{"access_token", "refresh_token", "app_secret", "MULTICA_TOKEN"} {
		if strings.Contains(strings.ToLower(body), forbidden) {
			t.Fatalf("wrapper contains credential material %q: %q", forbidden, body)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("wrapper mode = %o, want 700", info.Mode().Perm())
	}

	bashEnvPath := filepath.Join(dir, agentLarkCLIBashEnvFile)
	bashEnv, err := os.ReadFile(bashEnvPath)
	if err != nil {
		t.Fatal(err)
	}
	bashEnvBody := string(bashEnv)
	if !strings.Contains(bashEnvBody, "export PATH="+shellSingleQuote(dir)+":${PATH:-}") ||
		!strings.Contains(bashEnvBody, "lark-cli() { "+shellSingleQuote(path)+` "$@"; }`) {
		t.Fatalf("bash environment does not pin the task shim: %q", bashEnvBody)
	}
	for _, forbidden := range []string{"access_token", "refresh_token", "app_secret", "MULTICA_TOKEN"} {
		if strings.Contains(strings.ToLower(bashEnvBody), forbidden) {
			t.Fatalf("bash environment contains credential material %q: %q", forbidden, bashEnvBody)
		}
	}
	bashEnvInfo, err := os.Stat(bashEnvPath)
	if err != nil {
		t.Fatal(err)
	}
	if bashEnvInfo.Mode().Perm() != 0o600 {
		t.Fatalf("bash environment mode = %o, want 600", bashEnvInfo.Mode().Perm())
	}
}

func TestAgentLarkCLIShimForwardsNativeArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix wrapper execution")
	}
	root := t.TempDir()
	argsFile := filepath.Join(root, "args")
	fakeMultica := filepath.Join(root, "multica")
	fakeBody := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellSingleQuote(argsFile) + "\n"
	if err := os.WriteFile(fakeMultica, []byte(fakeBody), 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := installAgentLarkCLIShim(root, fakeMultica, "feishu")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(dir, "lark-cli"), "docs", "+search", "--query", "quarterly review")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run shim: %v: %s", err, output)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "lark\ndocs\n+search\n--query\nquarterly review\n"; got != want {
		t.Fatalf("forwarded arguments = %q, want %q", got, want)
	}
}

func TestAgentLarkCLIShimSurvivesBashLoginPathReset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix login-shell assertion")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is unavailable")
	}

	root := t.TempDir()
	argsFile := filepath.Join(root, "args")
	fakeMultica := filepath.Join(root, "multica")
	fakeBody := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellSingleQuote(argsFile) + "\n"
	if err := os.WriteFile(fakeMultica, []byte(fakeBody), 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := installAgentLarkCLIShim(root, fakeMultica, "feishu")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bash, "-lc", "lark-cli auth login --domain all --no-wait")
	cmd.Env = []string{
		"HOME=" + root,
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"BASH_ENV=" + filepath.Join(dir, agentLarkCLIBashEnvFile),
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run shim through login shell: %v: %s", err, output)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "lark\nauth\nlogin\n--domain\nall\n--no-wait\n"; got != want {
		t.Fatalf("login-shell forwarded arguments = %q, want %q", got, want)
	}
}
