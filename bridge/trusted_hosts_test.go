package bridge

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestTrustedHostsFollowDNS(t *testing.T) {
	answer := []net.IP{net.ParseIP("192.0.2.10")}
	ttl := 5 * time.Second
	h := newTrustedHosts([]string{"198.51.100.1", "SIP.Example."})
	h.resolve = func(context.Context, string) ([]net.IP, time.Duration, error) { return answer, ttl, nil }
	ctx := context.Background()
	if next := h.update(ctx, "sip.example", nil); next != minRefresh {
		t.Fatal("5s TTL must wait the 20s minimum", next)
	}
	if !h.trusts(net.ParseIP("198.51.100.1")) || !h.trusts(net.ParseIP("192.0.2.10")) || h.trusts(net.ParseIP("203.0.113.9")) {
		t.Fatal("trust set wrong")
	}
	ch := h.changes()
	answer, ttl = []net.IP{net.ParseIP("192.0.2.20")}, time.Minute
	if next := h.update(ctx, "sip.example", nil); next != time.Minute {
		t.Fatal("60s TTL not honoured", next)
	}
	select {
	case <-ch:
	default:
		t.Fatal("move not signalled")
	}
	if h.trusts(net.ParseIP("192.0.2.10")) || !h.trusts(net.ParseIP("192.0.2.20")) {
		t.Fatal("trust did not follow DNS")
	}
	answer = nil // a failed lookup keeps the last addresses
	h.update(ctx, "sip.example", nil)
	if !h.trusts(net.ParseIP("192.0.2.20")) {
		t.Fatal("trust lost on a failed lookup")
	}
}
