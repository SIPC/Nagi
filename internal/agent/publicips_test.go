package agent

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"slices"
	"testing"
)

func TestSamplePublicIPs(t *testing.T) {
	var local []net.Addr
	for _, raw := range []string{"10.1.0.2/24", "10.0.0.2/24", "10.0.0.2/28", "9.9.9.7/32", "fd4e:6167::2/64", "fe80::2/64", "2001:4860::9/64", "::1/128"} {
		p := netip.MustParsePrefix(raw)
		local = append(local, &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())})
	}
	type path struct {
		endpoint, family string
		source           netip.Addr
	}
	answers := map[path]string{
		{ipifyURL, "tcp4", netip.Addr{}}:                        "::ffff:8.8.4.4",
		{ipifyURL, "tcp6", netip.Addr{}}:                        "2606:4700:0000::1",
		{cloudflareURL, "tcp4", netip.Addr{}}:                   "8.8.4.4",
		{cloudflareURL, "tcp6", netip.Addr{}}:                   "fd4e:6167::a",
		{ipifyURL, "tcp4", netip.MustParseAddr("10.1.0.2")}:     "1.2.3.4",
		{ipifyURL, "tcp4", netip.MustParseAddr("10.0.0.2")}:     "100.64.1.4",
		{ipifyURL, "tcp4", netip.MustParseAddr("9.9.9.7")}:      "",
		{ipifyURL, "tcp6", netip.MustParseAddr("2001:4860::9")}: "2606:4700::2",
	}
	got := samplePublicIPs(context.Background(), local, func(_ context.Context, endpoint, family string, source netip.Addr) string {
		p := path{endpoint, family, source}
		ip, ok := answers[p]
		if !ok {
			t.Errorf("unexpected or duplicate probe: %+v", p)
		}
		delete(answers, p)
		return ip
	})
	if len(answers) != 0 {
		t.Errorf("did not probe %+v", answers)
	}
	if want := []string{"1.2.3.4", "8.8.4.4", "2606:4700::1", "2606:4700::2"}; !slices.Equal(got, want) {
		t.Fatalf("public IPs = %v, want %v", got, want)
	}
}

func TestReflectPublicIPBindsSource(t *testing.T) {
	// Linux routes all of 127/8 to loopback; a different source from the
	// listener's address distinguishes an actual bind from the default path.
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux loopback routing")
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		source, _, _ := net.SplitHostPort(r.RemoteAddr)
		io.WriteString(w, source+"\n")
	}))
	defer s.Close()
	ctx := context.Background()
	source := netip.MustParseAddr("127.0.0.2")
	if got := reflectPublicIP(ctx, s.URL, "tcp4", source); got != source.String() {
		t.Fatalf("reflector saw %q, want %v", got, source)
	}
	if got := reflectPublicIP(ctx, s.URL+"/redirect", "tcp4", source); got != "" {
		t.Fatalf("followed a redirect: %s", got)
	}
}
