// Package egress is a run's only way out of its internal Docker network: an
// HTTP proxy that forwards CONNECT tunnels and plain HTTP requests to the
// destinations the agent manifest allows, and to nothing else.
//
// A destination is a host and a port. A name is resolved here, by the proxy,
// and every address it resolves to must be public: a permitted name that
// answers with a loopback, private, link-local (the cloud metadata service at
// 169.254.169.254 among them) or otherwise reserved address is refused, and
// the connection goes to the address that was checked, never to a second
// lookup. An IP literal is a destination only when the list names it.
//
// This file uses the standard library only. The runner builds the sidecar
// image from this very source (source.go), so what runs next to the agent is
// what this package's tests exercise.
package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Port is where the proxy listens inside the run's network; Alias is the
// name the agent reaches it by.
const (
	Port  = "3128"
	Alias = "trilha-egress"
)

// ParseList reads a manifest's allow list: destinations separated by commas
// or spaces, each `host` or `host:port` (an IPv6 literal in brackets). A
// destination without a port means 443. The answer is normalized, sorted in
// the order given, without duplicates.
func ParseList(raw string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		destination, err := Normalize(field)
		if err != nil {
			return nil, err
		}
		if !seen[destination] {
			seen[destination] = true
			out = append(out, destination)
		}
	}
	return out, nil
}

// Normalize answers one destination as host:port, lower case, without a
// trailing dot, refusing what cannot be a destination: a URL, a wildcard, a
// path, a port out of range, an address that is not public.
func Normalize(raw string) (string, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(value, "://") || strings.ContainsAny(value, "/*@?#") {
		return "", fmt.Errorf("egress: %q is not a destination: write host or host:port, without scheme, path or wildcard", raw)
	}
	host, port := value, "443"
	if strings.HasPrefix(value, "[") || strings.Count(value, ":") == 1 {
		h, p, err := net.SplitHostPort(value)
		if err != nil {
			return "", fmt.Errorf("egress: %q: %v", raw, err)
		}
		host, port = h, p
	} else if strings.Count(value, ":") > 1 {
		return "", fmt.Errorf("egress: %q: write an IPv6 address in brackets, [addr]:port", raw)
	}
	host = strings.TrimSuffix(host, ".")
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", fmt.Errorf("egress: %q: port %q is not between 1 and 65535", raw, port)
	}
	if address, err := netip.ParseAddr(host); err == nil {
		if !Public(address) {
			return "", fmt.Errorf("egress: %q is not a public address; the sandbox never reaches loopback, private or link-local addresses", raw)
		}
		return net.JoinHostPort(address.Unmap().String(), strconv.Itoa(number)), nil
	}
	if !validName(host) {
		return "", fmt.Errorf("egress: %q is not a host name", raw)
	}
	return net.JoinHostPort(host, strconv.Itoa(number)), nil
}

func validName(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
				return false
			}
		}
	}
	return true
}

// reserved are the ranges the standard library's predicates leave out:
// shared address space, documentation, benchmarking, the old class E,
// NAT64 and the tunnels that embed an IPv4 address.
var reserved = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"64:ff9b::/96", "64:ff9b:1::/48", "2001::/32", "2001:db8::/32", "2002::/16",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

// Public answers whether an address is one the sandbox may reach: global
// unicast and in no private, loopback, link-local or reserved range.
func Public(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsValid() || !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range reserved {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

// Resolver is the part of net.Resolver the policy uses.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Policy decides a destination.
type Policy struct {
	allow    map[string]bool
	Resolver Resolver
}

// NewPolicy answers a policy that allows exactly the destinations given, as
// ParseList answers them.
func NewPolicy(destinations []string) *Policy {
	allow := map[string]bool{}
	for _, d := range destinations {
		allow[d] = true
	}
	return &Policy{allow: allow, Resolver: net.DefaultResolver}
}

// Decision is one line of the proxy's log, and what the runner records.
type Decision struct {
	Time        string `json:"time"`
	Allowed     bool   `json:"allowed"`
	Destination string `json:"destination"`
	Address     string `json:"address,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Check answers the address to connect to for a destination (host:port as a
// client asked for it), or the reason it is refused.
func (p *Policy) Check(ctx context.Context, hostport string) (Decision, error) {
	decision := Decision{Time: time.Now().UTC().Format(time.RFC3339), Destination: hostport}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		decision.Reason = "not host:port"
		return decision, errors.New(decision.Reason)
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	destination := net.JoinHostPort(host, port)
	if address, err := netip.ParseAddr(host); err == nil {
		destination = net.JoinHostPort(address.Unmap().String(), port)
	}
	decision.Destination = destination
	if !p.allow[destination] {
		decision.Reason = "not in the allow list"
		return decision, errors.New(decision.Reason)
	}
	var addresses []netip.Addr
	if address, err := netip.ParseAddr(host); err == nil {
		addresses = []netip.Addr{address}
	} else {
		lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		addresses, err = p.Resolver.LookupNetIP(lookup, "ip", host)
		if err != nil || len(addresses) == 0 {
			decision.Reason = "does not resolve"
			return decision, errors.New(decision.Reason)
		}
	}
	for _, address := range addresses {
		if !Public(address) {
			decision.Reason = "resolves to a non-public address " + address.Unmap().String()
			return decision, errors.New(decision.Reason)
		}
	}
	decision.Allowed = true
	decision.Address = net.JoinHostPort(addresses[0].Unmap().String(), port)
	return decision, nil
}

// Proxy is the HTTP proxy. Log receives one JSON Decision per line.
type Proxy struct {
	Policy *Policy
	Log    io.Writer
	// Dial connects to a checked address; nil means net.Dialer.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	mu   sync.Mutex
}

func (p *Proxy) record(decision Decision) {
	if p.Log == nil {
		return
	}
	line, _ := json.Marshal(decision)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Log.Write(append(line, '\n'))
}

func (p *Proxy) dial(ctx context.Context, address string) (net.Conn, error) {
	if p.Dial != nil {
		return p.Dial(ctx, "tcp", address)
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	return dialer.DialContext(ctx, "tcp", address)
}

// Denied is the text a refused client gets: which destination, why, and
// how an operator lets it through when that is possible at all.
func Denied(decision Decision) string {
	message := fmt.Sprintf("trilha-runner egress: %s denied: %s.", decision.Destination, decision.Reason)
	if decision.Reason == "not in the allow list" {
		message += fmt.Sprintf(" To allow it, add %s to `allow:` in the agent manifest's `sandbox:` map (or declare `network: open`, which is logged).", decision.Destination)
	} else if strings.HasPrefix(decision.Reason, "resolves to a non-public") {
		message += " The sandbox never reaches loopback, private or link-local addresses, whatever the allow list says."
	}
	return message + "\n"
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var hostport string
	switch {
	case r.Method == http.MethodConnect:
		hostport = r.Host
	case r.URL.IsAbs() && r.URL.Scheme == "http":
		hostport = r.URL.Host
		if r.URL.Port() == "" {
			hostport = net.JoinHostPort(r.URL.Hostname(), "80")
		}
	default:
		http.Error(w, "trilha-runner egress: only CONNECT and absolute http:// requests are proxied\n", http.StatusBadRequest)
		return
	}
	decision, err := p.Policy.Check(r.Context(), hostport)
	if err != nil {
		p.record(decision)
		w.Header().Set("X-Trilha-Egress", "denied")
		http.Error(w, Denied(decision), http.StatusForbidden)
		return
	}
	upstream, err := p.dial(r.Context(), decision.Address)
	if err != nil {
		decision.Allowed, decision.Reason = false, "connect failed: "+err.Error()
		p.record(decision)
		http.Error(w, "trilha-runner egress: "+decision.Destination+": "+decision.Reason+"\n", http.StatusBadGateway)
		return
	}
	p.record(decision)
	if r.Method == http.MethodConnect {
		p.tunnel(w, upstream)
		return
	}
	p.forward(w, r, upstream)
}

func (p *Proxy) tunnel(w http.ResponseWriter, upstream net.Conn) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "trilha-runner egress: cannot tunnel\n", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		client.Close()
		upstream.Close()
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		// Whatever the client sent after the CONNECT line is already buffered.
		if n := buffered.Reader.Buffered(); n > 0 {
			pending, _ := buffered.Reader.Peek(n)
			upstream.Write(pending)
		}
		io.Copy(upstream, client)
		closeWrite(upstream)
		done <- struct{}{}
	}()
	go func() {
		io.Copy(client, upstream)
		closeWrite(client)
		done <- struct{}{}
	}()
	<-done
	<-done
	client.Close()
	upstream.Close()
}

func closeWrite(c net.Conn) {
	if tcp, ok := c.(interface{ CloseWrite() error }); ok {
		tcp.CloseWrite()
	}
}

// hopHeaders are the headers a proxy does not pass on.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, upstream net.Conn) {
	used := false
	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		// The one connection already made to the checked address; there is
		// no second lookup for a name to answer differently.
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used {
				return nil, errors.New("egress: one connection per request")
			}
			used = true
			return upstream, nil
		},
	}
	defer transport.CloseIdleConnections()
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	response, err := transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "trilha-runner egress: "+err.Error()+"\n", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	for _, h := range hopHeaders {
		response.Header.Del(h)
	}
	for key, values := range response.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	io.Copy(w, response.Body)
}

// ParseLog reads the decisions the proxy logged, skipping any line that is
// not one.
func ParseLog(output string) []Decision {
	var out []Decision
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var decision Decision
		if json.Unmarshal([]byte(line), &decision) == nil && decision.Destination != "" {
			out = append(out, decision)
		}
	}
	return out
}
