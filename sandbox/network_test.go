package sandbox

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/emersonjoe/trilha-runner/sandbox/egress"
)

// prepared runs Prepare against the fake client and answers the calls it
// made and the environment file the agent container got, read before the
// release removes it.
func prepared(t *testing.T, docker Docker) (Env, []string, string) {
	t.Helper()
	binary, logPath := fakeDocker(t, "true")
	docker.Binary = binary
	if docker.Image == "" {
		docker.Image = "alpine:3"
	}
	environment, release, err := docker.Prepare(context.Background(), t.TempDir(), []string{"TRILHA_TASK=TASK-001"})
	if err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(calls(t, logPath), "\n"))
	}
	run := agentRun(t, logPath)
	fields := strings.Fields(run)
	var envFile string
	for i, field := range fields {
		if field == "--env-file" && i+1 < len(fields) {
			envFile = fields[i+1]
		}
	}
	content, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	return environment, calls(t, logPath), string(content)
}

func linesWith(lines []string, prefix string) []string {
	var out []string
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}
	return out
}

// By default the run's network is internal: no route out, no outside name
// resolved, no proxy, nothing in the environment that points anywhere.
func TestDefaultNetworkIsInternalWithNoProxy(t *testing.T) {
	environment, lines, envFile := prepared(t, Docker{Services: []Service{{Name: "db", Image: "alpine:3"}}})
	creates := linesWith(lines, "network create")
	if len(creates) != 1 || !strings.Contains(creates[0], "--driver macvlan --internal") {
		t.Fatalf("network create = %v", creates)
	}
	if environment.Isolation != IsolationMacvlan || environment.Warning != "" {
		t.Fatalf("isolation %q, warning %q", environment.Isolation, environment.Warning)
	}
	for _, line := range lines {
		if strings.Contains(line, "-egress") || strings.HasPrefix(line, "build") {
			t.Fatalf("a proxy was started without an allow list: %s", line)
		}
	}
	if environment.Network != NetworkNone || len(environment.Allow) != 0 || len(environment.Egress()) != 0 {
		t.Fatalf("environment = %+v", environment)
	}
	if !strings.Contains(envFile, "TRILHA_EGRESS=none") || strings.Contains(strings.ToLower(envFile), "proxy") {
		t.Fatalf("env file:\n%s", envFile)
	}
}

// network: open is today's bridge, the explicit way back to it.
func TestOpenNetworkIsABridge(t *testing.T) {
	environment, lines, envFile := prepared(t, Docker{Open: true, Allow: []string{"pkg.example:443"}})
	creates := linesWith(lines, "network create")
	if len(creates) != 1 || strings.Contains(creates[0], "--internal") || strings.Contains(creates[0], "macvlan") {
		t.Fatalf("network create = %v", creates)
	}
	if environment.Network != NetworkOpen || environment.Allow != nil || environment.Isolation != "" {
		t.Fatalf("environment = %+v", environment)
	}
	if !strings.Contains(envFile, "TRILHA_EGRESS=open") {
		t.Fatalf("env file:\n%s", envFile)
	}
}

// An allow list starts the proxy: in its own bridge, joined to the run's
// internal network under its alias, locked down, with the list as its only
// configuration; the agent's environment points HTTP clients at it and keeps
// the services direct. Teardown removes both networks.
func TestAllowListStartsTheEgressProxy(t *testing.T) {
	environment, lines, envFile := prepared(t, Docker{
		Allow:    []string{"proxy.golang.example:443", "sum.golang.example:443"},
		Services: []Service{{Name: "db", Image: "alpine:3"}},
	})
	creates := linesWith(lines, "network create")
	if len(creates) != 2 || !strings.Contains(creates[0], "--driver macvlan --internal") || !strings.HasSuffix(creates[0], "-net") ||
		strings.Contains(creates[1], "--internal") || !strings.HasSuffix(creates[1], "-out") {
		t.Fatalf("network create = %v", creates)
	}
	var proxy string
	for _, line := range lines {
		if strings.HasPrefix(line, "run -d --name ") && strings.Contains(line, "-egress ") {
			proxy = line
		}
	}
	for _, want := range []string{"--network trilha-", "-out", "--read-only", "--cap-drop ALL", "--security-opt no-new-privileges", "--user 65534:65534",
		egress.Image(), "-allow proxy.golang.example:443,sum.golang.example:443"} {
		if !strings.Contains(proxy, want) {
			t.Errorf("proxy run lacks %q: %s", want, proxy)
		}
	}
	connects := linesWith(lines, "network connect")
	if len(connects) != 1 || !strings.Contains(connects[0], "--alias "+egress.Alias) || !strings.Contains(connects[0], "-net ") {
		t.Fatalf("network connect = %v", connects)
	}
	agent := ""
	for _, line := range lines {
		if strings.HasPrefix(line, "run -d ") && strings.Contains(line, "-agent ") {
			agent = line
		}
	}
	if !strings.Contains(agent, "-net ") || strings.Contains(agent, "-out") {
		t.Fatalf("the agent is not on the internal network alone: %s", agent)
	}
	proxyURL := "http" + "://" + egress.Alias + ":" + egress.Port
	for _, want := range []string{"TRILHA_EGRESS=allow", "HTTPS_PROXY=" + proxyURL, "https_proxy=" + proxyURL,
		"HTTP_PROXY=" + proxyURL, "NO_PROXY=localhost,127.0.0.1,::1,db"} {
		if !strings.Contains(envFile, want+"\n") {
			t.Errorf("env file lacks %s:\n%s", want, envFile)
		}
	}
	if environment.Network != NetworkAllow || strings.Join(environment.Allow, ",") != "proxy.golang.example:443,sum.golang.example:443" {
		t.Fatalf("environment = %+v", environment)
	}
	removed := linesWith(lines, "network rm")
	if len(removed) != 2 {
		t.Fatalf("network rm = %v", removed)
	}
}

func TestFromAgentReadsTheNetwork(t *testing.T) {
	read := func(fields map[string]string) (Docker, error) {
		fields["image"] = "alpine:3"
		configured, _, err := fromFields(fields)
		if err != nil {
			return Docker{}, err
		}
		return configured.(Docker), nil
	}
	if d, err := read(map[string]string{}); err != nil || d.Mode() != NetworkNone {
		t.Fatalf("default = %+v %v", d, err)
	}
	if d, err := read(map[string]string{"network": "open"}); err != nil || d.Mode() != NetworkOpen {
		t.Fatalf("open = %+v %v", d, err)
	}
	d, err := read(map[string]string{"allow": "proxy.golang.example, registry.example:8443"})
	if err != nil || d.Mode() != NetworkAllow || strings.Join(d.Allow, ",") != "proxy.golang.example:443,registry.example:8443" {
		t.Fatalf("allow = %+v %v", d, err)
	}
	if d.WithAllow("api.example:443").WithAllow("api.example:443").Mode() != NetworkAllow || len(d.WithAllow("api.example:443").Allow) != 3 || len(d.Allow) != 2 {
		t.Fatalf("WithAllow changed the original or added twice")
	}
	for _, bad := range []map[string]string{
		{"network": "bridge"},
		{"allow": "https://pkg.example"},
		{"allow": "169.254.169.254:80"},
		{"network": "open", "allow": "pkg.example"},
	} {
		if _, err := read(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// Where macvlan is unavailable (rootless Docker, a kernel without it) the run
// falls back to an internal bridge — still no internet — and says what that
// leaves open: the host's services through the gateway.
func TestInternalBridgeFallbackIsSaid(t *testing.T) {
	binary, logPath := fakeDocker(t, "true")
	wrapper := binary + "-macvlan-refused"
	script := "#!/bin/sh\ncase \"$*\" in *macvlan*) echo 'plugin macvlan not found' >&2; echo \"$@\" >> " + logPath + "; exit 1 ;; esac\nexec " + binary + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	environment, release, err := Docker{Image: "alpine:3", Binary: wrapper}.Prepare(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(calls(t, logPath), "\n"))
	}
	release()
	creates := linesWith(calls(t, logPath), "network create")
	if len(creates) != 2 || !strings.Contains(creates[0], "macvlan") || strings.Contains(creates[1], "macvlan") || !strings.Contains(creates[1], "--internal") {
		t.Fatalf("network create = %v", creates)
	}
	if environment.Isolation != IsolationBridge || !strings.Contains(environment.Warning, "plugin macvlan not found") || !strings.Contains(environment.Warning, "gateway") {
		t.Fatalf("isolation %q, warning %q", environment.Isolation, environment.Warning)
	}
}
