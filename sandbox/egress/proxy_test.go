package egress

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// publicAddress stands for a public server: example.com's documented
// address. No test dials it — dial is replaced and goes to a loopback
// stand-in — but the policy sees a public address, as it would in a run.
const publicAddress = "93.184.215.14"

type fakeResolver map[string][]string

func (f fakeResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	answers, ok := f[host]
	if !ok {
		return nil, errors.New("no such host")
	}
	var out []netip.Addr
	for _, a := range answers {
		out = append(out, netip.MustParseAddr(a))
	}
	return out, nil
}

func TestParseList(t *testing.T) {
	got, err := ParseList(" Proxy.Golang.example, sum.golang.example:443 registry.example.:8443,[2606:4700::1]:443, proxy.golang.example ")
	if err != nil {
		t.Fatal(err)
	}
	want := "proxy.golang.example:443,sum.golang.example:443,registry.example:8443,[2606:4700::1]:443"
	if strings.Join(got, ",") != want {
		t.Fatalf("ParseList = %v, want %s", got, want)
	}
	if got, err := ParseList(""); err != nil || len(got) != 0 {
		t.Fatalf("empty list = %v, %v", got, err)
	}
	for _, bad := range []string{
		"https://pkg.example", "*.example", "pkg.example/path", "user@pkg.example",
		"pkg.example:0", "pkg.example:70000", "pkg.example:http",
		"10.0.0.1", "127.0.0.1:80", "169.254.169.254", "[::1]:443", "[fd00::1]:443", "192.168.1.10:5432",
		"2606:4700::1", "bad_label-.example", "-dash.example",
	} {
		if _, err := ParseList(bad); err == nil {
			t.Errorf("ParseList(%q) accepted it", bad)
		}
	}
}

func TestPublic(t *testing.T) {
	for address, want := range map[string]bool{
		publicAddress: true, "2606:4700::1": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.0.1": false,
		"169.254.169.254": false, "100.100.100.200": false, "0.0.0.0": false, "255.255.255.255": false,
		"::1": false, "fe80::1": false, "fd00:ec2::254": false, "::ffff:10.0.0.1": false,
		"::ffff:" + publicAddress: true, "64:ff9b::a9fe:a9fe": false, "2002:a9fe:a9fe::1": false,
		"224.0.0.1": false, "198.51.100.7": false,
	} {
		if got := Public(netip.MustParseAddr(address)); got != want {
			t.Errorf("Public(%s) = %v, want %v", address, got, want)
		}
	}
}

// harness is a proxy whose policy resolves through fakeResolver and whose
// connections all land on one loopback upstream, recording what was dialed.
type harness struct {
	proxy    *httptest.Server
	log      *bytes.Buffer
	mu       sync.Mutex
	dialed   []string
	upstream *httptest.Server
}

type lockedBuffer struct {
	mu sync.Mutex
	*bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Buffer.Write(p)
}

func newHarness(t *testing.T, allow string, resolver fakeResolver) *harness {
	t.Helper()
	destinations, err := ParseList(allow)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{log: &bytes.Buffer{}}
	h.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "upstream saw "+r.Method+" "+r.URL.Path+" host="+r.Host)
	}))
	t.Cleanup(h.upstream.Close)
	policy := NewPolicy(destinations)
	policy.Resolver = resolver
	proxy := &Proxy{Policy: policy, Log: &lockedBuffer{Buffer: h.log}, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		h.mu.Lock()
		h.dialed = append(h.dialed, address)
		h.mu.Unlock()
		return net.Dial("tcp", h.upstream.Listener.Addr().String())
	}}
	h.proxy = httptest.NewServer(proxy)
	t.Cleanup(h.proxy.Close)
	return h
}

// connect sends CONNECT for destination and, when the tunnel opens, one
// GET through it; it answers the CONNECT status and what came back.
func (h *harness) connect(t *testing.T, destination string) (int, string) {
	t.Helper()
	conn, err := net.Dial("tcp", h.proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "CONNECT "+destination+" HTTP/1.1\r\nHost: "+destination+"\r\n\r\n")
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	io.WriteString(conn, "GET /through HTTP/1.1\r\nHost: tunnel.example\r\nConnection: close\r\n\r\n")
	inner, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(inner.Body)
	return response.StatusCode, string(body)
}

func (h *harness) get(t *testing.T, target string) (int, string) {
	t.Helper()
	proxyURL, _ := url.Parse(h.proxy.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	response, err := client.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func (h *harness) decisions() []Decision { return ParseLog(h.log.String()) }

func TestProxyAllowsOnlyTheList(t *testing.T) {
	h := newHarness(t, "pkg.example, registry.example:8443, "+publicAddress+":443",
		fakeResolver{"pkg.example": {publicAddress}, "registry.example": {"2606:4700::1"}, "other.example": {publicAddress}})

	t.Run("allowed name", func(t *testing.T) {
		status, body := h.connect(t, "pkg.example:443")
		if status != 200 || !strings.Contains(body, "upstream saw GET /through") {
			t.Fatalf("status %d body %q", status, body)
		}
		if last := h.dialed[len(h.dialed)-1]; last != publicAddress+":443" {
			t.Fatalf("dialed %s, want the checked address", last)
		}
	})
	t.Run("name not listed", func(t *testing.T) {
		status, body := h.connect(t, "other.example:443")
		if status != 403 || !strings.Contains(body, "other.example:443 denied: not in the allow list") || !strings.Contains(body, "allow:") {
			t.Fatalf("status %d body %q", status, body)
		}
	})
	t.Run("host with port", func(t *testing.T) {
		if status, _ := h.connect(t, "registry.example:8443"); status != 200 {
			t.Fatalf("listed port refused: %d", status)
		}
		if status, _ := h.connect(t, "registry.example:443"); status != 403 {
			t.Fatalf("unlisted port allowed: %d", status)
		}
		if status, _ := h.connect(t, "pkg.example:22"); status != 403 {
			t.Fatalf("a name listed without port opened port 22: %d", status)
		}
	})
	t.Run("IP literal", func(t *testing.T) {
		if status, _ := h.connect(t, publicAddress+":443"); status != 200 {
			t.Fatalf("listed literal refused: %d", status)
		}
		if status, _ := h.connect(t, publicAddress+":80"); status != 403 {
			t.Fatalf("literal on an unlisted port allowed: %d", status)
		}
		if status, _ := h.connect(t, "[2606:4700::1]:8443"); status != 403 {
			t.Fatalf("a literal the list does not name allowed: %d", status)
		}
	})
	t.Run("plain http", func(t *testing.T) {
		h := newHarness(t, "pkg.example:80", fakeResolver{"pkg.example": {publicAddress}})
		status, body := h.get(t, "http://pkg.example/mod/list")
		if status != 200 || body != "upstream saw GET /mod/list host=pkg.example" {
			t.Fatalf("status %d body %q", status, body)
		}
		if status, body := h.get(t, "http://other.example/x"); status != 403 || !strings.Contains(body, "other.example:80 denied") {
			t.Fatalf("status %d body %q", status, body)
		}
	})
	t.Run("not a proxy request", func(t *testing.T) {
		response, err := http.Get(h.proxy.URL + "/direct")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 400 {
			t.Fatalf("origin-form request = %d", response.StatusCode)
		}
	})

	allowed, denied := 0, 0
	for _, d := range h.decisions() {
		if d.Allowed {
			allowed++
		} else {
			denied++
		}
		if d.Destination == "" || d.Time == "" {
			t.Errorf("decision without destination or time: %+v", d)
		}
	}
	if allowed != 3 || denied != 5 {
		t.Fatalf("log: %d allowed, %d denied:\n%s", allowed, denied, h.log)
	}
}

// A permitted name that resolves to the host's network, the metadata service
// or any private address is refused, and nothing is dialed: listing a name is
// not a way into the operator's network.
func TestProxyNeverReachesNonPublicAddresses(t *testing.T) {
	resolver := fakeResolver{
		"metadata.example": {"169.254.169.254"},
		"loop.example":     {"127.0.0.1"},
		"lan.example":      {"10.0.0.5"},
		"gateway.example":  {"172.17.0.1"},
		"v6lan.example":    {"fd00::1"},
		"v6loop.example":   {"::1"},
		"mixed.example":    {publicAddress, "192.168.1.1"},
		"mapped.example":   {"::ffff:169.254.169.254"},
	}
	var names []string
	for name := range resolver {
		names = append(names, name)
	}
	h := newHarness(t, strings.Join(names, ","), resolver)
	for _, name := range names {
		status, body := h.connect(t, name+":443")
		if status != 403 || !strings.Contains(body, "non-public address") {
			t.Errorf("%s: status %d body %q", name, status, body)
		}
	}
	// Addresses asked for directly: the list cannot name them, so they are
	// refused before any lookup.
	for _, destination := range []string{"169.254.169.254:80", "127.0.0.1:3128", "10.0.0.5:5432", "[::1]:443", "172.17.0.1:2375"} {
		if status, _ := h.connect(t, destination); status != 403 {
			t.Errorf("%s: status %d", destination, status)
		}
	}
	if status, body := h.get(t, "http"+"://169.254.169.254/latest/meta-data/"); status != 403 {
		t.Errorf("metadata over plain http: %d %q", status, body)
	}
	if len(h.dialed) != 0 {
		t.Fatalf("dialed %v", h.dialed)
	}
	if status, body := h.connect(t, "missing.example:443"); status != 403 || !strings.Contains(body, "not in the allow list") {
		t.Fatalf("status %d body %q", status, body)
	}
}

func TestDeniedMessageSaysHowToAllow(t *testing.T) {
	message := Denied(Decision{Destination: "proxy.golang.example:443", Reason: "not in the allow list"})
	for _, want := range []string{"proxy.golang.example:443 denied", "allow:", "sandbox:", "network: open"} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q lacks %q", message, want)
		}
	}
	message = Denied(Decision{Destination: "lan.example:443", Reason: "resolves to a non-public address 10.0.0.5"})
	if strings.Contains(message, "add ") || !strings.Contains(message, "never reaches") {
		t.Errorf("message %q", message)
	}
}

// The sidecar is built from this source in a module of its own: it may
// import only the standard library and this package.
func TestSidecarSourceUsesOnlyTheStandardLibrary(t *testing.T) {
	for _, file := range files() {
		if !strings.HasSuffix(file.name, ".go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file.name, file.body, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			if strings.Contains(strings.SplitN(path, "/", 2)[0], ".") && path != "github.com/emersonjoe/trilha-runner/sandbox/egress" {
				t.Errorf("%s imports %s", file.name, path)
			}
		}
	}
}

func TestBuildContextAndImageTag(t *testing.T) {
	data, err := Context()
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(bytes.NewReader(data))
	var names []string
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
	if strings.Join(names, ",") != "Dockerfile,go.mod,sandbox/egress/proxy.go,sandbox/egress/egressd/main.go" {
		t.Fatalf("context = %v", names)
	}
	if !strings.Contains(dockerfile, "@sha256:") || !strings.Contains(dockerfile, "USER 65534") {
		t.Fatalf("the builder is not pinned or the proxy runs as root:\n%s", dockerfile)
	}
	if Image() != Image() || !strings.HasPrefix(Image(), "trilha-runner-egress:") {
		t.Fatalf("image tag %q", Image())
	}
}
