package bridge

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// minRefresh is the shortest interval between lookups of a trusted domain: it is re-resolved
// when its TTL expires, but never sooner than 20s.
const minRefresh = 20 * time.Second

// trustedHosts is the set of addresses inbound SIP may come from: trusted_sip_hosts entries
// that are IPs stay fixed, domains are re-resolved when their DNS TTL expires, no sooner than every 20s.
type trustedHosts struct {
	mu      sync.Mutex
	static  []net.IP
	domains map[string][]net.IP
	changed chan struct{} // closed and replaced whenever a domain resolves to new addresses
	resolve func(context.Context, string) ([]net.IP, time.Duration, error)
}

func newTrustedHosts(entries []string) *trustedHosts {
	t := &trustedHosts{domains: map[string][]net.IP{}, changed: make(chan struct{}), resolve: lookupA}
	for _, e := range entries {
		if ip := net.ParseIP(e); ip != nil {
			t.static = append(t.static, ip)
		} else {
			t.domains[strings.TrimSuffix(strings.ToLower(e), ".")] = nil
		}
	}
	return t
}

// update resolves one domain and returns how long to wait before the next lookup. A failed
// lookup keeps the last addresses; a change after the first resolution closes changed.
func (t *trustedHosts) update(ctx context.Context, name string, log *slog.Logger) time.Duration {
	ips, ttl, err := t.resolve(ctx, name)
	if err != nil || len(ips) == 0 {
		if log != nil {
			log.Warn("resolving trusted SIP host failed, keeping last addresses", "host", name, "error", err)
		}
		return minRefresh
	}
	slices.SortFunc(ips, func(a, b net.IP) int { return strings.Compare(a.String(), b.String()) })
	t.mu.Lock()
	old := t.domains[name]
	if !slices.EqualFunc(old, ips, net.IP.Equal) {
		t.domains[name] = ips
		if old != nil {
			close(t.changed)
			t.changed = make(chan struct{})
			if log != nil {
				log.Warn("trusted SIP host moved", "host", name, "from", old, "to", ips)
			}
		}
	}
	t.mu.Unlock()
	return max(ttl, minRefresh)
}

// run resolves every domain now, then keeps each one fresh in the background.
func (t *trustedHosts) run(ctx context.Context, log *slog.Logger) {
	for name := range t.domains {
		next := t.update(ctx, name, log)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(next):
					next = t.update(ctx, name, log)
				}
			}
		}()
	}
}

func (t *trustedHosts) trusts(ip net.IP) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if slices.ContainsFunc(t.static, ip.Equal) {
		return true
	}
	for _, ips := range t.domains {
		if slices.ContainsFunc(ips, ip.Equal) {
			return true
		}
	}
	return false
}

func (t *trustedHosts) configured() bool { return len(t.static)+len(t.domains) > 0 }

// changes returns a channel closed at the next change of a domain's addresses.
func (t *trustedHosts) changes() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.changed
}

// lookupA asks the system's nameservers for name's IPv4 addresses and returns the smallest
// TTL along the answer (CNAMEs included), which the standard resolver does not expose.
func lookupA(ctx context.Context, name string) ([]net.IP, time.Duration, error) {
	q, err := dnsmessage.NewName(name + ".")
	if err != nil {
		return nil, 0, err
	}
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: uint16(time.Now().UnixNano()), RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: q, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}},
	}
	req, err := msg.Pack()
	if err != nil {
		return nil, 0, err
	}
	err = errors.New("no nameserver")
	for _, ns := range nameservers() {
		var ips []net.IP
		var ttl time.Duration
		if ips, ttl, err = queryA(ctx, ns, req, msg.Header.ID); err == nil {
			return ips, ttl, nil
		}
	}
	return nil, 0, err
}

func queryA(ctx context.Context, server string, req []byte, id uint16) ([]net.IP, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort(server, "53"))
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	if _, err = conn.Write(req); err != nil {
		return nil, 0, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, 0, err
	}
	var resp dnsmessage.Message
	if err = resp.Unpack(buf[:n]); err != nil {
		return nil, 0, err
	}
	if resp.Header.ID != id || resp.Header.RCode != dnsmessage.RCodeSuccess {
		return nil, 0, errors.New("dns lookup failed: " + resp.Header.RCode.String())
	}
	var ips []net.IP
	ttl := time.Duration(-1)
	for _, a := range resp.Answers {
		if t := time.Duration(a.Header.TTL) * time.Second; ttl < 0 || t < ttl {
			ttl = t
		}
		if r, ok := a.Body.(*dnsmessage.AResource); ok {
			ips = append(ips, net.IP(r.A[:]))
		}
	}
	if len(ips) == 0 {
		return nil, 0, errors.New("no A records")
	}
	return ips, ttl, nil
}

func nameservers() []string {
	b, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return []string{"127.0.0.1"}
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "nameserver" {
			out = append(out, f[1])
		}
	}
	return out
}
