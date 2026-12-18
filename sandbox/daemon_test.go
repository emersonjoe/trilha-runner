package sandbox

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// fakeDockerVersion is the fake client answering `version` with the given
// text, so Prepare's daemon check can be driven without a daemon.
func fakeDockerVersion(t *testing.T, version string) string {
	t.Helper()
	binary, _ := fakeDocker(t, "true")
	body, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	patched := strings.Replace(string(body), "case \"$1\" in\n", "case \"$1\" in\n  version) echo '"+version+"'; exit 0 ;;\n", 1)
	if err := os.WriteFile(binary, []byte(patched), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary
}

func TestDaemonVersionParsing(t *testing.T) {
	cases := []struct {
		raw                 string
		major, minor, patch int
		ok                  bool
	}{
		{"29.7.2", 29, 7, 2, true},
		{"25.0.5\n", 25, 0, 5, true},
		{"26.1.0-rc1", 26, 1, 0, true},
		{"27.0.3+azure", 27, 0, 3, true},
		{"24.0", 24, 0, 0, true},
		{"", 0, 0, 0, false},
		{"fake-id", 0, 0, 0, false},
		{"26", 0, 0, 0, false},
		{"1.2.3.4", 0, 0, 0, false},
		{"26.x.1", 0, 0, 0, false},
		{"-1.0.0", 0, 0, 0, false},
	}
	for _, c := range cases {
		major, minor, patch, ok := daemonVersion(c.raw)
		if ok != c.ok || major != c.major || minor != c.minor || patch != c.patch {
			t.Errorf("daemonVersion(%q) = %d.%d.%d %v", c.raw, major, minor, patch, ok)
		}
	}
}

// The versions that still forward DNS from an internal network: everything
// before 25.0.5 and the 24 line; 25.0.5, 26.0.0 and later do not.
func TestDaemonForwardsDNSDecision(t *testing.T) {
	for raw, want := range map[string]bool{
		"20.10.24": true, "23.0.6": true, "24.0.9": true, "25.0.0": true, "25.0.4": true,
		"25.0.5": false, "25.0.14": false, "26.0.0": false, "26.0.0-rc2": false, "27.3.1": false, "29.7.2": false,
		"garbage": false, "": false,
	} {
		if got, _ := daemonForwardsDNS(raw); got != want {
			t.Errorf("daemonForwardsDNS(%q) = %v, want %v", raw, got, want)
		}
	}
	if w := daemonWarning("24.0.9"); !strings.Contains(w, "24.0.9") || !strings.Contains(w, "CVE-2024-29018") || !strings.Contains(w, "upgrade") {
		t.Errorf("warning = %q", w)
	}
	if w := daemonWarning("29.7.2"); w != "" {
		t.Errorf("warning for a current daemon: %q", w)
	}
}

// An old daemon is a warning on the run, not a refusal: the network is still
// internal. A current one, an unknown one and network: open say nothing.
func TestPrepareWarnsOnOldDaemon(t *testing.T) {
	run := func(version string, open bool) Env {
		t.Helper()
		environment, release, err := Docker{Image: "alpine:3", Binary: fakeDockerVersion(t, version), Open: open}.Prepare(context.Background(), t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		return environment
	}
	if env := run("24.0.9", false); !strings.Contains(env.Warning, "24.0.9") || env.Isolation != IsolationMacvlan {
		t.Fatalf("old daemon: warning %q isolation %q", env.Warning, env.Isolation)
	}
	for _, c := range []struct {
		version string
		open    bool
	}{{"26.0.0", false}, {"not-a-version", false}, {"24.0.9", true}} {
		if env := run(c.version, c.open); env.Warning != "" {
			t.Errorf("%s open=%v: unexpected warning %q", c.version, c.open, env.Warning)
		}
	}
}

// The real daemon's version parses, and a run on it carries no warning unless
// the daemon is really old.
func TestDockerDaemonVersionIsRecognised(t *testing.T) {
	requireDocker(t)
	output, err := exec.Command("docker", "version", "--format", "{{.Server.Version}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := daemonVersion(string(output)); !ok {
		t.Fatalf("the daemon's version %q does not parse", output)
	}
	environment, release, err := Docker{Image: "alpine:3"}.Prepare(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if old, _ := daemonForwardsDNS(string(output)); old != strings.Contains(environment.Warning, "CVE-2024-29018") {
		t.Fatalf("daemon %s: warning %q", strings.TrimSpace(string(output)), environment.Warning)
	}
}
