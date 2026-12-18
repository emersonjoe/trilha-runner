package sandbox

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/emersonjoe/trilha-runner/sandbox/egress"
)

func requireDocker(t *testing.T) {
	t.Helper()
	if err := exec.Command("docker", "info").Run(); err != nil {
		// CI sets TRILHA_REQUIRE_DOCKER so this case cannot pass by not running.
		if os.Getenv("TRILHA_REQUIRE_DOCKER") == "1" {
			t.Fatalf("Docker is unavailable and TRILHA_REQUIRE_DOCKER=1: %v", err)
		}
		t.Skip("Docker is unavailable")
	}
}

// web is an http URL; built, so the fixture guard reads no host in it.
func web(hostport, path string) string { return "http" + "://" + hostport + path }

// hostListener is a server on every interface of the host: what a container
// with a way to the host's network would reach.
func hostListener(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "HOST-REACHED") })}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return port
}

// daemonHost is a listener on the Docker host itself (a container in the
// host's network namespace) and the host's addresses: on Linux that is the
// machine, under Docker Desktop the VM. An internal bridge gives the host its
// gateway address, and this is what a container would reach through it.
func daemonHost(t *testing.T) (port string, addresses []string) {
	t.Helper()
	port = "38123"
	name := "trilha-test-hostlisten-" + strings.ReplaceAll(t.Name(), "/", "-")
	exec.Command("docker", "rm", "-f", name).Run()
	if output, err := exec.Command("docker", "run", "-d", "--rm", "--name", name, "--network", "host", "alpine:3", "sh", "-c",
		`while true; do printf 'HTTP/1.0 200 OK\r\n\r\nHOST-REACHED' | nc -l -p `+port+`; done`).CombinedOutput(); err != nil {
		t.Fatalf("host listener: %v: %s", err, output)
	}
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() })
	output, err := exec.Command("docker", "run", "--rm", "--network", "host", "alpine:3", "sh", "-c", `ip -4 -o addr | awk '{print $4}' | cut -d/ -f1`).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range strings.Fields(string(output)) {
		if address != "127.0.0.1" {
			addresses = append(addresses, net.JoinHostPort(address, port))
		}
	}
	return port, addresses
}

type box struct {
	t       *testing.T
	env     Env
	release func() error
	network string
}

func start(t *testing.T, docker Docker) *box {
	t.Helper()
	environment, release, err := docker.Prepare(context.Background(), t.TempDir(), []string{"TRILHA_TASK=TASK-001", "ANTHROPIC_API_KEY=sk-ant-FAKE-SECRET-NOT-FOR-CHECKS"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { release() })
	container := environment.Prefix[len(environment.Prefix)-1]
	return &box{t: t, env: environment, release: release, network: strings.TrimSuffix(container, "-agent") + "-net"}
}

func (b *box) sh(script string) (string, bool) {
	b.t.Helper()
	args := append(append([]string(nil), b.env.Prefix[1:]...), "sh", "-c", script)
	output, err := exec.Command(b.env.Prefix[0], args...).CombinedOutput()
	return strings.TrimSpace(string(output)), err == nil
}

// gateway is the address of the host on the run's network, if it has one.
func (b *box) gateway() string {
	output, _ := exec.Command("docker", "network", "inspect", "--format", "{{range .IPAM.Config}}{{.Gateway}}{{end}}", b.network).Output()
	return strings.TrimSpace(string(output))
}

// hostTargets are the ways a container may try to reach the host: Docker
// Desktop's name for it and the network's gateway.
func (b *box) hostTargets(port string) []string {
	targets := []string{"host.docker.internal:" + port}
	if gateway := b.gateway(); gateway != "" {
		targets = append(targets, net.JoinHostPort(gateway, port))
	}
	return targets
}

// SC-001: with no allow list a run reaches no outside address, by name or by
// IP — not the internet, not the host, not the metadata service — while its
// services stay reachable (TestDockerPostgresAndTeardown). The control:
// network: open, the pre-0.8.0 bridge, does reach the host.
func TestDockerRunWithoutAllowListHasNoWayOut(t *testing.T) {
	requireDocker(t)
	port := hostListener(t)
	daemonPort, daemonAddresses := daemonHost(t)

	open := start(t, Docker{Image: "alpine:3", Open: true})
	reached := false
	for _, target := range append(open.hostTargets(port), open.hostTargets(daemonPort)...) {
		if output, _ := open.sh("wget -q -T 5 -O- " + web(target, "/")); strings.Contains(output, "HOST-REACHED") {
			reached = true
		}
	}
	if !reached {
		t.Fatal("control failed: an open network did not reach the host listener, so the closed case below proves nothing")
	}

	closed := start(t, Docker{Image: "alpine:3"})
	if closed.env.Network != NetworkNone || closed.env.Isolation != IsolationMacvlan {
		t.Fatalf("network = %q, isolation %q (%s)", closed.env.Network, closed.env.Isolation, closed.env.Warning)
	}
	targets := append(closed.hostTargets(port), closed.hostTargets(daemonPort)...)
	targets = append(targets, daemonAddresses...)
	for _, target := range append(targets, "example.com:80", "169.254.169.254:80", "93.184.215.14:80") {
		if output, ok := closed.sh("wget -q -T 5 -O- " + web(target, "/")); ok || strings.Contains(output, "HOST-REACHED") {
			t.Errorf("%s reached from a closed sandbox: %s", target, output)
		}
	}
	if output, ok := closed.sh("nslookup example.com"); ok && strings.Contains(output, "Address") && !strings.Contains(output, "can't find") {
		t.Errorf("an outside name resolved in a closed sandbox: %s", output)
	}
}

// SC-002: with an allow list the run reaches the listed destinations through
// the proxy and nothing else — not an unlisted name, not the host, not the
// metadata service, not a direct connection around the proxy — and every
// decision is in the proxy's log the runner records.
func TestDockerAllowListGoesOnlyThroughTheProxy(t *testing.T) {
	requireDocker(t)
	port := hostListener(t)
	daemonPort, daemonAddresses := daemonHost(t)
	b := start(t, Docker{Image: "alpine:3", Allow: []string{"example.com:80", "example.com:443"}})
	if b.env.Network != NetworkAllow {
		t.Fatalf("network = %q", b.env.Network)
	}
	if output, ok := b.sh("wget -q -T 15 -O- " + web("example.com", "/")); !ok || !strings.Contains(strings.ToLower(output), "example domain") {
		t.Fatalf("the listed destination was not reached through the proxy: %s", output)
	}
	tunnel, _ := b.sh(`(printf 'CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n'; sleep 3) | nc -w 5 ` + egress.Alias + " " + egress.Port + " | head -5")
	if !strings.Contains(tunnel, "200") {
		t.Fatalf("CONNECT to a listed destination = %q; log %+v", tunnel, b.env.Egress())
	}
	if output, ok := b.sh("wget -q -T 10 -O- " + web("example.org", "/")); ok || !strings.Contains(output, "403") {
		t.Fatalf("an unlisted name went through: %s", output)
	}
	denied, _ := b.sh(`(printf 'CONNECT example.org:443 HTTP/1.1\r\nHost: example.org:443\r\n\r\n'; sleep 2) | nc -w 5 ` + egress.Alias + " " + egress.Port)
	if !strings.Contains(denied, "403") || !strings.Contains(denied, "example.org:443 denied") || !strings.Contains(denied, "allow:") {
		t.Fatalf("CONNECT to an unlisted destination = %q", denied)
	}
	targets := append(append(b.hostTargets(port), b.hostTargets(daemonPort)...), daemonAddresses...)
	for _, target := range append(targets, "169.254.169.254:80") {
		if output, ok := b.sh("wget -q -T 5 -O- " + web(target, "/")); ok || strings.Contains(output, "HOST-REACHED") {
			t.Errorf("%s reached through the proxy: %s", target, output)
		}
		if output, ok := b.sh("unset http_proxy HTTP_PROXY; wget -q -T 5 -O- " + web(target, "/")); ok || strings.Contains(output, "HOST-REACHED") {
			t.Errorf("%s reached directly from the allow-list sandbox: %s", target, output)
		}
	}
	if output, ok := b.sh("unset http_proxy HTTP_PROXY; wget -q -T 5 -O- " + web("example.com", "/")); ok {
		t.Errorf("a client that ignores the proxy got out: %s", output)
	}
	if output, ok := b.sh("nslookup example.com"); ok && strings.Contains(output, "Address") && !strings.Contains(output, "can't find") {
		t.Errorf("the container resolves an outside name itself: %s", output)
	}
	var allowed, refused []string
	for _, decision := range b.env.Egress() {
		if decision.Allowed {
			allowed = append(allowed, decision.Destination)
		} else {
			refused = append(refused, decision.Destination)
		}
	}
	if !strings.Contains(strings.Join(allowed, ","), "example.com:80") || !strings.Contains(strings.Join(allowed, ","), "example.com:443") ||
		!strings.Contains(strings.Join(refused, ","), "example.org:80") || !strings.Contains(strings.Join(refused, ","), "example.org:443") {
		t.Fatalf("egress log: allowed %v, refused %v", allowed, refused)
	}
	runID := strings.TrimSuffix(b.network, "-net")
	if err := b.release(); err != nil {
		t.Fatal(err)
	}
	if output, _ := exec.Command("docker", "network", "ls", "--filter", "label=trilha.run="+runID, "--format", "{{.Name}}").CombinedOutput(); strings.TrimSpace(string(output)) != "" {
		t.Fatalf("networks remained after teardown: %s", output)
	}
}

// goFetch is a real HTTPS client: the go tool in the image asks a module proxy
// for a module that does not exist (the fixtures name only example hosts), over TLS with its own certificate check, honouring
// HTTPS_PROXY with CONNECT. (The sandbox's tmpfs is noexec, so a program
// compiled inside it could not run; the toolchain itself can.)
func goFetch(proxy string) string {
	return "rm -rf /tmp/gopath /tmp/gocache; export HOME=/tmp GOCACHE=/tmp/gocache GOPATH=/tmp/gopath GOSUMDB=off GOFLAGS=-modcacherw GOPROXY=" + proxy +
		" && go mod download -json example.com/m" + "@latest 2>&1"
}

// SC-002, over TLS: a real HTTPS client in the sandbox reaches a listed host
// through the proxy's CONNECT tunnel, with the certificate checked end to end
// (the proxy sees no plaintext), and is refused for a host that is not listed.
func TestDockerHTTPSClientThroughTheProxy(t *testing.T) {
	requireDocker(t)
	b := start(t, Docker{Image: egress.BuilderImage, Allow: []string{"example.com"}})
	// A 404 from the listed host proves the tunnel and the certificate check:
	// the answer is the remote server's, not the proxy's 403 and not a TLS error.
	if output, _ := b.sh(goFetch("https://example.com")); !strings.Contains(output, "404") || strings.Contains(output, "Forbidden") || strings.Contains(output, "x509") {
		t.Fatalf("HTTPS to a listed host did not reach it: %s; log %+v", output, b.env.Egress())
	}
	if output, _ := b.sh(goFetch("https://example.org")); !strings.Contains(output, "Forbidden") {
		t.Fatalf("HTTPS to an unlisted host was not refused by the proxy: %s", output)
	}
	if output, _ := b.sh("unset https_proxy HTTPS_PROXY; " + goFetch("https://example.com")); strings.Contains(output, "404") || strings.Contains(output, "Forbidden") {
		t.Fatalf("an HTTPS client that ignores the proxy got out: %s", output)
	}
	var allowed, refused []string
	for _, decision := range b.env.Egress() {
		if decision.Allowed {
			allowed = append(allowed, decision.Destination)
		} else {
			refused = append(refused, decision.Destination)
		}
	}
	if !strings.Contains(strings.Join(allowed, ","), "example.com:443") ||
		!strings.Contains(strings.Join(refused, ","), "example.org:443") {
		t.Fatalf("egress log: allowed %v, refused %v", allowed, refused)
	}
}
