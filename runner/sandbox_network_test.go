package runner

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/emersonjoe/trilha-runner/driver"
	"github.com/emersonjoe/trilha-runner/sandbox"
	"github.com/emersonjoe/trilha-runner/sandbox/egress"
	"github.com/emersonjoe/trilha-spec/task"
)

// networkDocker is a sandbox that says it is Docker, records the environment
// it was handed and answers a network mode and an egress log, as the real
// Docker sandbox does.
type networkDocker struct {
	env       []string
	mode      string
	allow     []string
	decisions []egress.Decision
	isolation string
	warning   string
}

func (*networkDocker) Name() string { return "docker" }
func (d *networkDocker) Prepare(ctx context.Context, dir string, env []string) (sandbox.Env, func() error, error) {
	d.env = append([]string(nil), env...)
	return sandbox.Env{Dir: dir, Env: env, Network: d.mode, Allow: d.allow, Isolation: d.isolation, Warning: d.warning,
		Egress: func() []egress.Decision { return d.decisions }}, func() error { return nil }, nil
}

// The ai driver calls the model from the runner's process, on the host: the
// container that runs its checks never needs the credential, so it never
// gets it — on the project's own code as on a fork's. A driver whose agent
// runs inside the container (claude-code, exec) still gets it there.
func TestTheAIDriverNeverPutsTheCredentialInTheSandbox(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	for _, name := range []string{"ai", "exec", "claude-code"} {
		t.Run(name, func(t *testing.T) {
			r, err := New(repo(t))
			if err != nil {
				t.Fatal(err)
			}
			r.Log = func(string) {}
			r.AI = &driver.AIConfig{Provider: "anthropic", Credential: "project-SECRET-0042"}
			box := &networkDocker{mode: "none"}
			r.Sandbox = box
			r.Driver = &actor{t: t, name: name, act: func(t *testing.T, job driver.Job) {
				os.WriteFile(filepath.Join(job.Dir, "GREETING.txt"), []byte("hello\n"), 0o644)
			}}
			if _, err := r.Run(context.Background(), agentTask(t, r).ID); err != nil {
				t.Fatal(err)
			}
			inside := envValue(box.env, "ANTHROPIC_API_KEY")
			if name == "ai" && inside != "" {
				t.Fatalf("the ai driver put the credential in the container: %v", box.env)
			}
			if name != "ai" && inside != "project-SECRET-0042" {
				t.Fatalf("%s needs the credential inside the container: %v", name, box.env)
			}
		})
	}
}

// The run's evidence says which network the sandbox had, what it allowed and
// every destination the proxy let through or refused.
func TestSandboxNetworkIsRecordedInTheRunEvidence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	r, err := New(repo(t))
	if err != nil {
		t.Fatal(err)
	}
	var logged []string
	r.Log = func(line string) { logged = append(logged, line) }
	box := &networkDocker{mode: "allow", allow: []string{"proxy.golang.example:443"}, isolation: "bridge", warning: "macvlan is unavailable", decisions: []egress.Decision{
		{Allowed: true, Destination: "proxy.golang.example:443", Address: "93.184.215.14:443"},
		{Allowed: true, Destination: "proxy.golang.example:443", Address: "93.184.215.14:443"},
		{Allowed: false, Destination: "registry.npmjs.example:443", Reason: "not in the allow list"},
	}}
	r.Sandbox = box
	r.Driver = &actor{t: t, name: "ai", act: func(t *testing.T, job driver.Job) {
		os.WriteFile(filepath.Join(job.Dir, "GREETING.txt"), []byte("hello\n"), 0o644)
	}}
	res, err := r.Run(context.Background(), agentTask(t, r).ID)
	if err != nil {
		t.Fatal(err)
	}
	var record *task.Evidence
	for i, evidence := range res.Evidence {
		if evidence.Kind == "run" && evidence.Meta["stage"] == "sandbox_network" {
			record = &res.Evidence[i]
		}
	}
	if record == nil {
		t.Fatalf("no sandbox network evidence in %+v", res.Evidence)
	}
	if record.Meta["network"] != "allow" || record.Meta["isolation"] != "bridge" || !strings.Contains(record.Note, "macvlan is unavailable") || record.Meta["allow"] != "proxy.golang.example:443" ||
		record.Meta["allowed"] != "proxy.golang.example:443" || record.Meta["denied"] != "registry.npmjs.example:443" {
		t.Fatalf("meta = %v", record.Meta)
	}
	if !strings.Contains(record.Note, "registry.npmjs.example:443") || !strings.Contains(record.Note, "allow:") {
		t.Fatalf("note does not say what was denied and how to allow it: %q", record.Note)
	}
	joined := strings.Join(logged, "\n")
	if !strings.Contains(joined, "registry.npmjs.example:443") || !strings.Contains(joined, "warning: macvlan is unavailable") {
		t.Fatalf("the operator's log does not name the denied destination:\n%s", joined)
	}
}

// claude-code and exec call the model from inside the container, so the
// provider's host joins the allow list by themselves — and the operator is
// told. The ai driver calls it from the host and adds nothing.
func TestProviderHostJoinsTheAllowListForAgentsInsideTheContainer(t *testing.T) {
	cases := []struct {
		driver string
		ai     *driver.AIConfig
		want   string
	}{
		{"claude-code", nil, "api.anthropic.com:443"},
		{"exec", &driver.AIConfig{BaseURL: "https://gateway.example:8443/v1"}, "gateway.example:8443"},
		{"exec", &driver.AIConfig{BaseURL: "http://models.example/v1"}, "models.example:80"},
		{"claude-code", &driver.AIConfig{BaseURL: "https://llm.example"}, "llm.example:443"},
		{"ai", nil, ""},
		{"echo", nil, ""},
	}
	for _, c := range cases {
		if got := providerDestination(c.driver, c.ai); got != c.want {
			t.Errorf("providerDestination(%s, %+v) = %q, want %q", c.driver, c.ai, got, c.want)
		}
	}
}
