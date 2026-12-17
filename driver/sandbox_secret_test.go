package driver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/emersonjoe/trilha-spec/task"
)

const sandboxSecret = "sk-ant-oat-SECRET-0123456789"

// Inside a sandbox, no command may carry the project's credential: the prefix
// runs on the host, so its arguments are visible in `ps` to every user on the
// machine. The credential is in the container already, put there when the
// sandbox was prepared.
func TestSandboxedCommandCarriesNoCredential(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	dir := t.TempDir()
	// A stand-in for the docker client that records the argv it was given.
	fake := filepath.Join(dir, "docker")
	logPath := filepath.Join(dir, "argv.log")
	os.WriteFile(fake, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> "+logPath+"\n"), 0o700)

	job := Job{
		Task:   &task.Task{ID: "TASK-001", Title: "x"},
		Prompt: "prompt",
		Dir:    dir,
		// What a prepared Docker sandbox hands the driver.
		Prefix: []string{fake, "exec", "-i", "--workdir", "/workspace", "trilha-1-agent"},
		AI:     &AIConfig{Provider: "anthropic-oauth", Credential: sandboxSecret},
	}
	if _, err := (ClaudeCode{}).Execute(context.Background(), job); err != nil {
		t.Fatalf("execute: %v", err)
	}
	argv, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(argv), sandboxSecret) {
		t.Fatalf("the credential is on the host's command line, so `ps` shows it:\n%s", argv)
	}
	// Nor does anything else ride the argv as KEY=VALUE.
	for _, line := range strings.Split(strings.TrimSpace(string(argv)), "\n") {
		if strings.Contains(line, "=") && !strings.HasPrefix(line, "--") {
			t.Errorf("environment on the argv: %q", line)
		}
	}
	// The command itself still gets there.
	if !strings.Contains(string(argv), "claude") {
		t.Fatalf("the agent's command did not reach the sandbox:\n%s", argv)
	}
}

// CredentialEnv is the one place that names the variable, so the runner can put
// it in the sandbox before any command runs.
func TestCredentialEnv(t *testing.T) {
	if got := CredentialEnv(nil); got != nil {
		t.Fatalf("nil config = %v", got)
	}
	if got := CredentialEnv(&AIConfig{}); got != nil {
		t.Fatalf("no credential = %v", got)
	}
	got := CredentialEnv(&AIConfig{Provider: "anthropic", Credential: sandboxSecret})
	if len(got) != 1 || got[0] != "ANTHROPIC_API_KEY="+sandboxSecret {
		t.Fatalf("api key = %v", got)
	}
	got = CredentialEnv(&AIConfig{Provider: "anthropic-oauth", Credential: sandboxSecret})
	if len(got) != 1 || got[0] != "CLAUDE_CODE_OAUTH_TOKEN="+sandboxSecret {
		t.Fatalf("oauth token = %v", got)
	}
}

// An agent gets an allow-listed environment: the worker's own secrets and
// the parent agent's variables stay behind, while USER and LOGNAME go through
// — Claude Code on macOS finds a local login in the keychain by user, and
// without them answers "Not logged in".
func TestExecEnvironmentIsAnAllowList(t *testing.T) {
	t.Setenv("USER", "t")
	t.Setenv("LOGNAME", "t")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "FAKE-SECRET-value")
	t.Setenv("CLAUDECODE", "1")
	got := strings.Join(execEnvironment(), "\n")
	for _, want := range []string{"USER=t", "LOGNAME=t"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s not forwarded", want)
		}
	}
	for _, unwanted := range []string{"AWS_SECRET_ACCESS_KEY", "CLAUDECODE"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("%s forwarded", unwanted)
		}
	}
}

// run_check tells the model what a check reaches, and no more than is true.
// Before 0.8.0 it said "Network access and credentials are removed" in every
// case: on the host nothing restricts the network, and in a Docker sandbox
// the check kept the container's bridge network and environment.
func TestRunCheckDescriptionPromisesOnlyWhatItDoes(t *testing.T) {
	prefix := []string{"docker", "exec", "-i", "--workdir", "/workspace", "trilha-1-agent"}
	host := runCommand("/w", nil, nil, Network{}).Description
	if strings.Contains(host, "Network access") || !strings.Contains(host, "network is not restricted") || !strings.Contains(host, "no credentials") {
		t.Errorf("host: %q", host)
	}
	none := runCommand("/w", nil, prefix, Network{Mode: "none"}).Description
	if !strings.Contains(none, "without credentials or internet access") || !strings.Contains(none, "services") {
		t.Errorf("none: %q", none)
	}
	allow := runCommand("/w", nil, prefix, Network{Mode: "allow", Allow: []string{"proxy.golang.example:443"}}).Description
	if !strings.Contains(allow, "proxy.golang.example:443") || !strings.Contains(allow, "without credentials") {
		t.Errorf("allow: %q", allow)
	}
	open := runCommand("/w", nil, prefix, Network{Mode: "open"}).Description
	if !strings.Contains(open, "not restricted") || !strings.Contains(open, "network: open") {
		t.Errorf("open: %q", open)
	}
}
