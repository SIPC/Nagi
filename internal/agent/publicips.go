package agent

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/pkg/mesh"
	"github.com/SIPC/nagi/internal/pkg/publicip"
)

const (
	ipifyURL      = "https://api64.ipify.org/"
	cloudflareURL = "https://www.cloudflare.com/cdn-cgi/trace"
)

// watchPublicIPs runs once per agent, even when it reports to multiple panels.
// A slow or unreachable reflector never delays the control connection.
func (a *agent) watchPublicIPs(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		addrs, _ := net.InterfaceAddrs()
		ips := samplePublicIPs(ctx, addrs, reflectPublicIP)
		a.mu.Lock()
		changed := !slices.Equal(a.publicIPs, ips)
		a.publicIPs = ips // immutable after publishing
		a.mu.Unlock()
		if changed && ctx.Err() == nil {
			a.notifyReport()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Try both families and two destinations on the default paths, then a bounded
// number of explicitly bound source addresses to sample source-policy routes.
// Local addresses only select routes; none are added to the result directly.
func samplePublicIPs(ctx context.Context, addrs []net.Addr, probe func(context.Context, string, string, netip.Addr) string) []string {
	var observed []string
	for _, endpoint := range []string{ipifyURL, cloudflareURL} {
		for _, family := range []string{"tcp4", "tcp6"} {
			observed = append(observed, probe(ctx, endpoint, family, netip.Addr{}))
		}
	}
	var sources []netip.Addr
	for _, addr := range addrs {
		p, err := netip.ParsePrefix(addr.String())
		if err == nil {
			if ip := p.Addr().Unmap(); ip.IsGlobalUnicast() && !mesh.Prefix.Contains(ip) {
				sources = append(sources, ip)
			}
		}
	}
	// Prefer public source addresses before private ones (which can still work through NAT).
	slices.SortFunc(sources, func(a, b netip.Addr) int {
		if pa, pb := publicip.Valid(a), publicip.Valid(b); pa != pb {
			if pa {
				return -1
			}
			return 1
		}
		return a.Compare(b)
	})
	counts := map[string]int{}
	for _, ip := range slices.Compact(sources) {
		family := "tcp6"
		if ip.Is4() {
			family = "tcp4"
		}
		if counts[family] < 4 && ctx.Err() == nil {
			counts[family]++
			observed = append(observed, probe(ctx, ipifyURL, family, ip))
		}
	}
	return publicip.List(observed...)
}

func reflectPublicIP(ctx context.Context, endpoint, family string, source netip.Addr) string {
	dialer := net.Dialer{}
	if source.IsValid() {
		dialer.LocalAddr = &net.TCPAddr{IP: source.AsSlice()}
	}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, family, addr)
	}}
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	const limit = 4096
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return ""
	}
	if endpoint == cloudflareURL {
		for line := range strings.SplitSeq(string(body), "\n") {
			if ip, ok := strings.CutPrefix(line, "ip="); ok {
				return strings.TrimSpace(ip)
			}
		}
		return ""
	}
	return strings.TrimSpace(string(body))
}
