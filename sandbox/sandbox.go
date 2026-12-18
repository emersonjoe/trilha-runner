// Package sandbox confines execution. None uses the task worktree directly;
// Docker mounts that worktree as the only writable host path and starts any
// declared services on a private per-run network.
//
// A run's environment is handed to Prepare rather than to each command,
// because a secret belongs in the container and not on a command line: an
// argument of `docker exec` is an argument of a host process, and `ps` shows
// it to every user on the machine.
package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/emersonjoe/trilha-runner/sandbox/egress"
	"github.com/emersonjoe/trilha-spec/agent"
)

// Env is what a prepared sandbox hands the driver: the host worktree, extra
// environment variables and an argv prefix used to enter the sandbox.
type Env struct {
	Dir    string
	Env    []string
	Prefix []string
	// Network is the sandbox's way out: NetworkNone, NetworkAllow or
	// NetworkOpen; empty when there is no container (None).
	Network string
	// Allow are the destinations (host:port) the egress proxy forwards to.
	Allow []string
	// Egress answers what the proxy let through and refused so far. Call it
	// before the release: the proxy's log goes with its container.
	Egress func() []egress.Decision
	// Isolation is how a closed network was made: IsolationMacvlan, or
	// IsolationBridge when macvlan was unavailable; Warning then says what
	// that leaves reachable.
	Isolation string
	Warning   string
}

// How a closed network keeps the host out.
const (
	IsolationMacvlan = "macvlan"
	IsolationBridge  = "bridge"
)

// The network a Docker sandbox gives a run.
const (
	// NetworkNone is the default: an internal network, with the run's
	// services and no way out.
	NetworkNone = "none"
	// NetworkAllow is the internal network plus the egress proxy, which
	// forwards to the manifest's allow list only.
	NetworkAllow = "allow"
	// NetworkOpen is a bridge network with the host's way out, as before
	// 0.8.0: declared in the manifest, logged and recorded.
	NetworkOpen = "open"
)

// Sandbox prepares and releases an execution environment. env is the run's
// environment as KEY=VALUE, including any credential the queue supplied: a
// sandbox that moves execution elsewhere must carry it there without putting
// it on a command line.
type Sandbox interface {
	Name() string
	Prepare(ctx context.Context, dir string, env []string) (Env, func() error, error)
}

// None runs in place: the worktree is the sandbox.
type None struct{}

func (None) Name() string { return "none" }

// Prepare answers the directory as is. The environment travels with the
// process, as it always did, so it is handed straight back.
func (None) Prepare(ctx context.Context, dir string, env []string) (Env, func() error, error) {
	return Env{Dir: dir, Env: env}, func() error { return nil }, nil
}

// Service is a private dependency container declared by the agent manifest.
type Service struct {
	Name  string            `json:"name"`
	Image string            `json:"image"`
	Env   map[string]string `json:"env,omitempty"`
	Ready []string          `json:"ready,omitempty"`
}

// Docker runs an exec driver and checks in a locked-down container. Services
// share a private network, internal unless the manifest declares it open,
// but no Docker socket or host paths.
type Docker struct {
	Image    string
	Services []Service
	Binary   string
	// ReadOnly mounts the worktree read-only (`:ro`): a hunt or a
	// report-mode review cannot write it even if it tries.
	ReadOnly bool
	// TmpSize is the size of each writable tmpfs (`1g`, `512m`); empty means
	// DefaultTmpSize, the memory limit those pages already count against.
	TmpSize string
	// NoFile is the file-descriptor ceiling (`--ulimit nofile`); 0 means
	// DefaultNoFile.
	NoFile int
	// Open gives the run a bridge network with a way out (`network: open`).
	// Without it the network is internal.
	Open bool
	// Allow are the destinations, host:port as egress.ParseList answers
	// them, reachable through the egress proxy. Ignored when Open.
	Allow []string
}

// Mode answers the network a run of this sandbox gets.
func (d Docker) Mode() string {
	switch {
	case d.Open:
		return NetworkOpen
	case len(d.Allow) > 0:
		return NetworkAllow
	default:
		return NetworkNone
	}
}

// WithAllow answers the sandbox with destination added to its allow list,
// once.
func (d Docker) WithAllow(destination string) Docker {
	for _, existing := range d.Allow {
		if existing == destination {
			return d
		}
	}
	d.Allow = append(append([]string(nil), d.Allow...), destination)
	return d
}

// Defaults that change nothing a run could do inside the container's other
// limits: tmpfs pages are charged to --memory 1g, and 65536 descriptors is
// far above what a build or a test suite opens.
const (
	DefaultTmpSize = "1g"
	DefaultNoFile  = 65536
)

var tmpSizePattern = regexp.MustCompile(`^[1-9][0-9]{0,5}[kmg]$`)

func (d Docker) tmpSize() string { return first(d.TmpSize, DefaultTmpSize) }

func (d Docker) noFile() int {
	if d.NoFile > 0 {
		return d.NoFile
	}
	return DefaultNoFile
}

// limits are the flags every container gets: the resource limits plus the
// descriptor ceiling.
func (d Docker) limits() []string {
	n := strconv.Itoa(d.noFile())
	return append(resourceLimits(), "--ulimit", "nofile="+n+":"+n)
}

func (Docker) Name() string { return "docker" }

var safeName = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

// FromAgent reads the runner-specific one-level sandbox map. services is a
// JSON array because Trilha front matter deliberately supports only scalars,
// scalar lists and one-level maps.
func FromAgent(manifest *agent.Agent) (Sandbox, bool, error) {
	if manifest == nil {
		return nil, false, nil
	}
	rawFields, _ := manifest.Fields.Map()["sandbox"].(map[string]string)
	return fromFields(rawFields)
}

func fromFields(fields map[string]string) (Sandbox, bool, error) {
	if len(fields) == 0 {
		return nil, false, nil
	}
	kind := strings.ToLower(strings.TrimSpace(fields["type"]))
	if kind == "" {
		kind = "docker"
	}
	if kind != "docker" {
		return nil, false, fmt.Errorf("sandbox: unsupported type %q", kind)
	}
	config := Docker{Image: strings.TrimSpace(fields["image"])}
	if config.Image == "" {
		return nil, false, errors.New("sandbox: docker image is required")
	}
	if raw := strings.TrimSpace(fields["tmp_size"]); raw != "" {
		if !tmpSizePattern.MatchString(raw) {
			return nil, false, fmt.Errorf("sandbox: tmp_size %q is not a size such as 512m or 2g", raw)
		}
		config.TmpSize = raw
	}
	if raw := strings.TrimSpace(fields["nofile"]); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1048576 {
			return nil, false, fmt.Errorf("sandbox: nofile %q is not a count between 1 and 1048576", raw)
		}
		config.NoFile = n
	}
	switch network := strings.ToLower(strings.TrimSpace(fields["network"])); network {
	case "", NetworkNone:
	case NetworkOpen:
		config.Open = true
	default:
		return nil, false, fmt.Errorf("sandbox: network %q is not none or open", network)
	}
	allow, err := egress.ParseList(fields["allow"])
	if err != nil {
		return nil, false, fmt.Errorf("sandbox: allow: %w", err)
	}
	if config.Open && len(allow) > 0 {
		return nil, false, errors.New("sandbox: network: open already reaches everything; drop allow, or drop network: open to keep the list")
	}
	config.Allow = allow
	if raw := strings.TrimSpace(fields["services"]); raw != "" {
		if err := json.Unmarshal([]byte(raw), &config.Services); err != nil {
			return nil, false, fmt.Errorf("sandbox: services: %w", err)
		}
	}
	for _, service := range config.Services {
		if strings.TrimSpace(service.Name) == "" || strings.TrimSpace(service.Image) == "" {
			return nil, false, errors.New("sandbox: every service needs name and image")
		}
	}
	return config, true, nil
}

func (d Docker) command(ctx context.Context, args ...string) *exec.Cmd {
	binary := d.Binary
	if binary == "" {
		binary = "docker"
	}
	return exec.CommandContext(ctx, binary, args...)
}

func (d Docker) Prepare(ctx context.Context, dir string, env []string) (Env, func() error, error) {
	if _, err := exec.LookPath(first(d.Binary, "docker")); err != nil {
		return Env{}, nil, fmt.Errorf("sandbox: docker unavailable: %w", err)
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return Env{}, nil, err
	}
	id := fmt.Sprintf("trilha-%d", time.Now().UnixNano())
	network := id + "-net"
	outside := id + "-out"
	mainContainer := id + "-agent"
	proxyContainer := id + "-egress"
	containers := []string{}
	networks := []string{network}
	cleanup := func() error {
		var failures []string
		for index := len(containers) - 1; index >= 0; index-- {
			if output, err := d.command(context.Background(), "rm", "-f", containers[index]).CombinedOutput(); err != nil && !strings.Contains(string(output), "No such container") {
				failures = append(failures, strings.TrimSpace(string(output)))
			}
		}
		for _, name := range networks {
			if output, err := d.command(context.Background(), "network", "rm", name).CombinedOutput(); err != nil && !strings.Contains(string(output), "not found") {
				failures = append(failures, strings.TrimSpace(string(output)))
			}
		}
		if len(failures) > 0 {
			return errors.New(strings.Join(failures, "; "))
		}
		return nil
	}
	// On failure whatever was created is removed here and now, and the
	// release answered is a no-op rather than nil: a caller that defers it
	// without checking the error should not panic for being careless.
	fail := func(cause error) (Env, func() error, error) {
		_ = cleanup()
		return Env{}, func() error { return nil }, cause
	}
	mode := d.Mode()
	isolation, warning := "", ""
	if output, err := d.command(ctx, networkCreate(id, network, mode, false)...).CombinedOutput(); err == nil {
		if mode != NetworkOpen {
			isolation = IsolationMacvlan
		}
	} else if mode == NetworkOpen {
		return fail(fmt.Errorf("sandbox: create network: %w: %s", err, strings.TrimSpace(string(output))))
	} else if fallback, fallbackErr := d.command(ctx, networkCreate(id, network, mode, true)...).CombinedOutput(); fallbackErr != nil {
		return fail(fmt.Errorf("sandbox: create network: %w: %s; internal bridge: %s", err, strings.TrimSpace(string(output)), strings.TrimSpace(string(fallback))))
	} else {
		// Rootless Docker, or a kernel without macvlan: an internal bridge
		// still has no way to the internet, but the host owns its gateway
		// address, so a service listening on every interface of the host is
		// reachable. Said, not hidden.
		isolation = IsolationBridge
		warning = "macvlan is unavailable (" + strings.TrimSpace(string(output)) + "), so the run's network is an internal bridge: no internet, but the host's own services listening on every interface are reachable through the network's gateway"
	}
	if mode != NetworkOpen {
		if old := d.checkDaemon(ctx); old != "" {
			if warning != "" {
				warning += "; "
			}
			warning += old
		}
	}
	runEnv := []string{"TRILHA_EGRESS=" + mode}
	if mode == NetworkAllow {
		if err := d.ensureEgressImage(ctx); err != nil {
			return fail(err)
		}
		// The proxy is the one container with a foot in each network: the
		// run's internal one, where the agent reaches it by its alias, and a
		// bridge of its own with the way out.
		networks = append(networks, outside)
		if output, err := d.command(ctx, "network", "create", "--label", "trilha.run="+id, outside).CombinedOutput(); err != nil {
			return fail(fmt.Errorf("sandbox: create egress network: %w: %s", err, strings.TrimSpace(string(output))))
		}
		if output, err := d.command(ctx, proxyRun(id, proxyContainer, outside, d.Allow)...).CombinedOutput(); err != nil {
			return fail(fmt.Errorf("sandbox: start egress proxy: %w: %s", err, strings.TrimSpace(string(output))))
		}
		containers = append(containers, proxyContainer)
		if output, err := d.command(ctx, "network", "connect", "--alias", egress.Alias, network, proxyContainer).CombinedOutput(); err != nil {
			return fail(fmt.Errorf("sandbox: connect egress proxy: %w: %s", err, strings.TrimSpace(string(output))))
		}
		if err := d.ensureUp(ctx, proxyContainer, "the egress proxy"); err != nil {
			return fail(err)
		}
		runEnv = append(runEnv, proxyEnvironment(d.Services)...)
	}
	if err := d.ensureImage(ctx, d.Image, absolute); err != nil {
		return fail(err)
	}
	for _, service := range d.Services {
		if err := d.ensureImage(ctx, service.Image, absolute); err != nil {
			return fail(err)
		}
		name := id + "-" + safeName.ReplaceAllString(service.Name, "-")
		args := []string{"run", "-d", "--name", name, "--label", "trilha.run=" + id, "--network", network, "--network-alias", service.Name}
		args = append(args, d.limits()...)
		args = append(args, "--tmpfs", "/tmp:rw,nosuid,nodev,size="+d.tmpSize(), "--tmpfs", "/run:rw,nosuid,nodev,size=64m", "--tmpfs", "/var/lib/postgresql/data:rw,nosuid,nodev,size="+d.tmpSize())
		for key, value := range service.Env {
			args = append(args, "--env", key+"="+value)
		}
		args = append(args, service.Image)
		if output, err := d.command(ctx, args...).CombinedOutput(); err != nil {
			return fail(fmt.Errorf("sandbox: start service %s: %w: %s", service.Name, err, strings.TrimSpace(string(output))))
		}
		containers = append(containers, name)
		if err := d.ensureUp(ctx, name, "service "+service.Name); err != nil {
			return fail(err)
		}
		if len(service.Ready) > 0 {
			if err := d.waitReady(ctx, name, service.Ready); err != nil {
				return fail(fmt.Errorf("sandbox: service %s: %w", service.Name, err))
			}
		}
	}
	// The run's environment enters the container once, through a file only
	// this user can read, so no secret is ever an argument of a host process.
	environmentFile, err := writeEnvironmentFile(append(runEnv, env...))
	if environmentFile != "" {
		previous := cleanup
		cleanup = func() error { defer os.Remove(environmentFile); return previous() }
	}
	if err != nil {
		return fail(err)
	}
	args := []string{"run", "-d", "--name", mainContainer, "--label", "trilha.run=" + id, "--network", network}
	args = append(args, d.limits()...)
	args = append(args, agentPrivileges()...)
	args = append(args,
		"--tmpfs", "/tmp:rw,nosuid,nodev,size="+d.tmpSize(),
		"--tmpfs", "/run:rw,nosuid,nodev,size=64m",
		"--env-file", environmentFile,
		"--mount", workspaceMount(absolute, d.ReadOnly),
		"--workdir", "/workspace", d.Image, "tail", "-f", "/dev/null",
	)
	if output, err := d.command(ctx, args...).CombinedOutput(); err != nil {
		return fail(fmt.Errorf("sandbox: start agent: %w: %s", err, strings.TrimSpace(string(output))))
	}
	containers = append(containers, mainContainer)
	if err := d.ensureUp(ctx, mainContainer, "the agent container"); err != nil {
		return fail(err)
	}
	// No `env` on the prefix: the container already holds the environment.
	prepared := Env{Dir: absolute, Prefix: []string{first(d.Binary, "docker"), "exec", "-i", "--workdir", "/workspace", mainContainer},
		Network: mode, Allow: append([]string(nil), d.Allow...), Egress: func() []egress.Decision { return nil },
		Isolation: isolation, Warning: warning}
	if mode == NetworkOpen {
		prepared.Allow = nil
	}
	if mode == NetworkAllow {
		prepared.Egress = func() []egress.Decision {
			output, err := d.command(context.Background(), "logs", proxyContainer).Output()
			if err != nil {
				return nil
			}
			return egress.ParseLog(string(output))
		}
	}
	return prepared, cleanup, nil
}

// networkCreate is the `docker network create` of a run. Only an open
// network has a way out. The default is an internal macvlan network: its
// containers reach each other and nothing else — no route out, no address of
// the host (an internal *bridge* still gives the host its gateway address,
// and a container reaches any host service listening on every interface;
// macvlan keeps the host off the network), and Docker's resolver answers no
// name outside it. bridge asks for the internal bridge, the fallback where
// macvlan is unavailable.
func networkCreate(id, network, mode string, bridge bool) []string {
	args := []string{"network", "create", "--label", "trilha.run=" + id}
	if mode != NetworkOpen {
		if !bridge {
			args = append(args, "--driver", "macvlan")
		}
		args = append(args, "--internal")
	}
	return append(args, network)
}

// proxyRun starts the egress proxy as locked down as the agent: no
// capabilities, read-only root, a nobody user, small limits. The allow list
// is an argument because it is not a secret.
func proxyRun(id, container, network string, allow []string) []string {
	return []string{"run", "-d", "--name", container, "--label", "trilha.run=" + id, "--network", network,
		"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--pids-limit", "64", "--memory", "128m", "--cpus", "0.5", "--user", "65534:65534",
		egress.Image(), "-listen", ":" + egress.Port, "-allow", strings.Join(allow, ",")}
}

// proxyEnvironment points HTTP clients at the egress proxy, in both the
// upper- and lower-case spellings tools read, and keeps the run's services
// and loopback off the proxy.
func proxyEnvironment(services []Service) []string {
	proxy := "http://" + egress.Alias + ":" + egress.Port
	direct := []string{"localhost", "127.0.0.1", "::1"}
	for _, service := range services {
		direct = append(direct, service.Name)
	}
	noProxy := strings.Join(direct, ",")
	return []string{
		"HTTP_PROXY=" + proxy, "HTTPS_PROXY=" + proxy, "http_proxy=" + proxy, "https_proxy=" + proxy,
		"NO_PROXY=" + noProxy, "no_proxy=" + noProxy,
	}
}

// ensureEgressImage builds the proxy's image from the source compiled into
// this binary, once per version of that source.
func (d Docker) ensureEgressImage(ctx context.Context) error {
	image := egress.Image()
	if err := d.command(ctx, "image", "inspect", image).Run(); err == nil {
		return nil
	}
	buildContext, err := egress.Context()
	if err != nil {
		return err
	}
	build := d.command(ctx, "build", "--label", "trilha.egress=1", "-t", image, "-")
	build.Stdin = bytes.NewReader(buildContext)
	if output, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("sandbox: build egress proxy image %s (needs %s): %w: %s", image, egress.BuilderImage, err, tail(string(output)))
	}
	return nil
}

func tail(output string) string {
	output = strings.TrimSpace(output)
	if len(output) > 2000 {
		output = "…" + output[len(output)-2000:]
	}
	return output
}

// agentPrivileges drops what the agent does not need and runs it as the user
// that owns the worktree.
//
// The two go together and cannot be separated. Dropping every capability
// removes CAP_DAC_OVERRIDE, and root then stops bypassing file permission
// checks — so a worktree owned by the operator becomes unwritable by a root
// agent, and the sandbox quietly stops being able to do its job. Running as
// the owner is what keeps the one writable path writable, and it makes the
// agent something less than root while it is there.
func agentPrivileges() []string {
	out := []string{"--cap-drop", "ALL"}
	if uid := os.Getuid(); uid >= 0 {
		out = append(out, "--user", strconv.Itoa(uid)+":"+strconv.Itoa(os.Getgid()))
	}
	return out
}

// writeEnvironmentFile puts the run's environment where only this user can
// read it. HOME comes first so anything the run sets overrides it: a plain uid
// has no home of its own and most toolchains want one, and the tmpfs is the
// writable path that is not the worktree.
func writeEnvironmentFile(env []string) (string, error) {
	file, err := os.CreateTemp("", "trilha-sandbox-*.env")
	if err != nil {
		return "", err
	}
	defer file.Close()
	if err := file.Chmod(0o600); err != nil {
		return file.Name(), err
	}
	for _, line := range append([]string{"HOME=/tmp", "TRILHA_WORKTREE=/workspace"}, env...) {
		// An env file is one KEY=VALUE per line, so a value with a newline in
		// it would smuggle in a second variable.
		if strings.ContainsAny(line, "\n\x00") {
			return file.Name(), errors.New("sandbox: an environment value contains a newline")
		}
		if _, err := fmt.Fprintln(file, line); err != nil {
			return file.Name(), err
		}
	}
	return file.Name(), nil
}

// up answers whether a container is still running.
func (d Docker) up(ctx context.Context, container string) (bool, error) {
	output, err := d.command(ctx, "inspect", "--format", "{{.State.Running}}", container).Output()
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(output)) == "true", nil
}

// ensureUp fails with the container's own output when it did not stay up — an
// image whose keep-alive command is missing, a service whose entrypoint exited
// — instead of leaving that to surface later as an unexplained `docker exec`
// failure, or as a readiness timeout spent waiting for something already gone.
func (d Docker) ensureUp(ctx context.Context, container, what string) error {
	running, err := d.up(ctx, container)
	if err != nil {
		return fmt.Errorf("sandbox: inspect %s: %w", container, err)
	}
	if running {
		return nil
	}
	message := fmt.Sprintf("sandbox: %s exited instead of staying up (container %s)", what, container)
	if logs, err := d.command(ctx, "logs", "--tail", "20", container).CombinedOutput(); err == nil {
		if text := strings.TrimSpace(string(logs)); text != "" {
			message += ": " + text
		}
	}
	return errors.New(message)
}

func resourceLimits() []string {
	return []string{"--read-only", "--security-opt", "no-new-privileges", "--pids-limit", "256", "--memory", "1g", "--cpus", "1"}
}

func (d Docker) ensureImage(ctx context.Context, image, buildDir string) error {
	if err := d.command(ctx, "image", "inspect", image).Run(); err == nil {
		return nil
	}
	if output, err := d.command(ctx, "pull", image).CombinedOutput(); err == nil {
		return nil
	} else if _, statErr := os.Stat(filepath.Join(buildDir, "Dockerfile")); statErr != nil {
		return fmt.Errorf("sandbox: pull image %s: %w: %s", image, err, strings.TrimSpace(string(output)))
	}
	if output, err := d.command(ctx, "build", "-t", image, buildDir).CombinedOutput(); err != nil {
		return fmt.Errorf("sandbox: build image %s: %w: %s", image, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (d Docker) waitReady(ctx context.Context, container string, ready []string) error {
	deadline := time.Now().Add(90 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		args := append([]string{"exec", container}, ready...)
		output, err := d.command(ctx, args...).CombinedOutput()
		last = strings.TrimSpace(string(output))
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("readiness timed out: %s", last)
}

func first(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

// workspaceMount is the bind mount of the worktree at /workspace, read-only
// when the run may change nothing.
func workspaceMount(dir string, readOnly bool) string {
	mount := "type=bind,src=" + dir + ",dst=/workspace"
	if readOnly {
		mount += ",readonly"
	}
	return mount
}
