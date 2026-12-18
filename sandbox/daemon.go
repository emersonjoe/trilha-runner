package sandbox

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// A daemon older than the fix for CVE-2024-29018 (moby/moby#47589, Docker
// Engine 26.0.0 release notes: "Do not forward requests to external DNS
// servers") forwards the DNS queries of containers on an `--internal` network
// to the host's resolvers, so a name can carry data out even though no packet
// does. The fix landed in 26.0.0 and was backported to 25.0.5 and 23.0.11
// (GHSA-mq39-4gv4-mvpx); only 26.0.0 and 25.0.5 are accepted here, because the
// 23.0.11 release was unconfirmed when this was written and 24.x never got it.
const (
	minDaemonMajor     = 26
	minDaemon25Release = 5
)

// daemonVersion is the numeric part of a `docker version` server version:
// "25.0.5", "26.1.0-rc1" and "27.0.0+azure" parse; anything else does not.
func daemonVersion(raw string) (major, minor, patch int, ok bool) {
	raw = strings.TrimSpace(raw)
	if cut := strings.IndexAny(raw, "-+"); cut >= 0 {
		raw = raw[:cut]
	}
	parts := strings.Split(raw, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, 0, false
	}
	numbers := []int{0, 0, 0}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return 0, 0, 0, false
		}
		numbers[i] = n
	}
	return numbers[0], numbers[1], numbers[2], true
}

// daemonForwardsDNS answers whether a daemon of this version still forwards
// the outside DNS queries of an internal network. An unparseable version is
// not reported: nothing is known, and a warning that may be wrong is noise.
func daemonForwardsDNS(raw string) (bool, string) {
	major, minor, patch, ok := daemonVersion(raw)
	if !ok {
		return false, ""
	}
	version := fmt.Sprintf("%d.%d.%d", major, minor, patch)
	switch {
	case major >= minDaemonMajor:
		return false, version
	case major == 25 && (minor > 0 || patch >= minDaemon25Release):
		return false, version
	}
	return true, version
}

// daemonWarning is the log and evidence text for an old daemon, "" when the
// version is fine or unknown.
func daemonWarning(raw string) string {
	old, version := daemonForwardsDNS(raw)
	if !old {
		return ""
	}
	return "the Docker daemon is " + version + ", older than 26.0.0 (or 25.0.5): it forwards DNS queries from an internal network to the host's resolvers (CVE-2024-29018), so the sandbox still has a DNS side channel; upgrade Docker Engine"
}

// checkDaemon asks the daemon its version; an unanswered question is no
// warning, since Prepare fails on its own if the daemon is unreachable.
func (d Docker) checkDaemon(ctx context.Context) string {
	output, err := d.command(ctx, "version", "--format", "{{.Server.Version}}").Output()
	if err != nil {
		return ""
	}
	return daemonWarning(string(output))
}
