package modelreport

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/pkg/logstore"
)

func TestGenerate(t *testing.T) {
	for _, outcome := range []string{"ok", "failure", "timeout", "oversize", "incomplete"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			logs, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "logs.db"), 8<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer logs.Close()
			var calls atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				b, _ := io.ReadAll(req.Body)
				if strings.Contains(string(b), "super-secret") || strings.Contains(string(b), "raw-log-body") || !strings.Contains(string(b), "[已隐藏]") {
					t.Errorf("unsafe request: %s", b)
				}
				if req.Header.Get("Authorization") != "Bearer super-secret" {
					t.Error("authorization missing")
				}
				switch outcome {
				case "failure":
					w.WriteHeader(401)
					io.WriteString(w, "super-secret raw-log-body")
				case "timeout":
					<-req.Context().Done()
				case "oversize":
					io.WriteString(w, strings.Repeat("x", 65<<10))
				case "incomplete":
					io.WriteString(w, `{"choices":[{"finish_reason":"length","message":{"content":"partial"}}]}`)
				default:
					io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"Check A1; password=hidden-value; super-secret","reasoning_content":"PRIVATE-REASONING"}}]}`)
				}
			}))
			defer fake.Close()
			e := &Engine{Logs: logs, client: fake.Client(), timeout: 100 * time.Millisecond}
			cfg := Config{Endpoint: fake.URL, Model: "local-fixture", APIKey: "super-secret"}
			in := Input{From: time.Now().Add(-30 * time.Minute), To: time.Now(), Alerts: []Alert{{Ref: "A1", Rule: "cpu"}}, Missing: []string{"token=super-secret"}}
			if _, err = e.Generate(ctx, cfg, 1, in); err == nil || calls.Load() != 0 {
				t.Fatal("disabled sent request")
			}
			cfg.Enabled = true
			r, err := e.Generate(ctx, cfg, 1, in)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"ok": "succeeded", "failure": "failed", "timeout": "timeout", "oversize": "failed", "incomplete": "failed"}[outcome]
			if r.Status != want {
				t.Fatalf("status=%s, want=%s; failure=%s", r.Status, want, r.Failure)
			}
			if outcome == "ok" && (!strings.Contains(r.Content, "Check A1") || strings.Contains(r.Content, "hidden-value")) {
				t.Fatalf("bad content: %s", r.Content)
			}
			// Recreate the engine: restart must not reset persisted cooldown.
			e = &Engine{Logs: logs, client: fake.Client()}
			if _, err = e.Generate(ctx, cfg, 1, in); err == nil || err.Error() != "cooldown" || calls.Load() != 1 {
				t.Fatalf("cooldown: %v, calls=%d", err, calls.Load())
			}
			list, err := e.List(ctx)
			if err != nil || len(list) != 1 || list[0].Status != want {
				t.Fatalf("list=%+v err=%v", list, err)
			}
			events, _ := logs.Query(ctx, logstore.Filter{Limit: 1000})
			data, _ := json.Marshal(events)
			for _, secret := range []string{"super-secret", "hidden-value", "PRIVATE-REASONING", "raw-log-body"} {
				if strings.Contains(string(data), secret) {
					t.Errorf("persisted secret %s", secret)
				}
			}
		})
	}
}

func TestCancellationIsPersistedAndConcurrentRequestIsRejected(t *testing.T) {
	logs, err := logstore.Open(t.Context(), filepath.Join(t.TempDir(), "logs.db"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	started := make(chan struct{})
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		close(started)
		<-req.Context().Done()
	}))
	defer fake.Close()
	e := &Engine{Logs: logs, client: fake.Client()}
	cfg := Config{Enabled: true, Endpoint: fake.URL, Model: "local-fixture", APIKey: "local-key"}
	in := Input{Alerts: []Alert{{Ref: "A1", Rule: "cpu"}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan *Report, 1)
	go func() {
		r, err := e.Generate(ctx, cfg, 1, in)
		if err != nil {
			t.Errorf("generate: %v", err)
		}
		done <- r
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("local request did not start")
	}
	if _, err := e.Generate(t.Context(), cfg, 1, in); err == nil || err.Error() != "busy" {
		t.Fatalf("concurrent generation was not rejected: %v", err)
	}
	cancel()
	select {
	case r := <-done:
		if r == nil || r.Status != "canceled" || r.Failure != "canceled" {
			t.Fatalf("canceled result: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled request did not finish")
	}
	reports, err := e.List(t.Context())
	if err != nil || len(reports) != 1 || reports[0].Status != "canceled" {
		t.Fatalf("terminal result was not persisted after cancellation: %+v %v", reports, err)
	}
}

// A failed connection must say why, without keeping the error text.
func TestTransportFailureIsClassified(t *testing.T) {
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer tlsServer.Close()
	closed := httptest.NewServer(nil)
	closedURL := closed.URL
	closed.Close()
	for _, c := range []struct {
		endpoint string
		client   *http.Client // nil uses the production safehttp client
		want     string
	}{
		{tlsServer.URL, nil, "address_blocked"},
		{tlsServer.URL, &http.Client{}, "tls_failed"},
		{closedURL, &http.Client{}, "connect_failed"},
		{"https://model.invalid/v1/chat/completions", &http.Client{}, "dns_failed"},
	} {
		e := &Engine{client: c.client}
		_, got := e.complete(t.Context(), Config{Endpoint: c.endpoint, Model: "m", APIKey: "k"}, []byte("{}"))
		if got != c.want {
			t.Errorf("%s: failure=%q, want %q", c.endpoint, got, c.want)
		}
	}
}

// A relay on the panel's own machine is reached through one of its interface
// addresses, which counts as private: blocked by default, reachable with
// AllowPrivate. Loopback stays blocked either way.
func TestAllowPrivateReachesOwnInterfaceAddress(t *testing.T) {
	var ip net.IP
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			ip = n.IP
			break
		}
	}
	if ip == nil {
		t.Skip("no non-loopback IPv4 interface address")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Skip(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Listener = ln
	srv.StartTLS()
	defer srv.Close()
	loopback := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer loopback.Close()
	for _, c := range []struct {
		endpoint     string
		allowPrivate bool
		want         string
	}{
		{srv.URL, false, "address_blocked"},
		// The address check passed; the self-signed test certificate then fails.
		{srv.URL, true, "tls_failed"},
		{loopback.URL, true, "address_blocked"},
	} {
		_, got := (&Engine{}).complete(t.Context(), Config{Endpoint: c.endpoint, Model: "m", APIKey: "k", AllowPrivate: c.allowPrivate}, []byte("{}"))
		if got != c.want {
			t.Errorf("%s allowPrivate=%v: failure=%q, want %q", c.endpoint, c.allowPrivate, got, c.want)
		}
	}
}

func TestQuotaAndInputLimits(t *testing.T) {
	ctx := context.Background()
	logs, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "logs.db"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	e := &Engine{Logs: logs}
	cfg := Config{Enabled: true}
	in := Input{Alerts: []Alert{{Ref: "A1"}}}
	lim := limiter{}
	for i := 0; i < 12; i++ {
		lim.Attempts = append(lim.Attempts, time.Now().Add(-time.Duration(i+1)*time.Hour))
	}
	if err := logs.RecordCheckpoint(ctx, logstore.Event{Category: logstore.Task, Kind: "quota", Object: Object, Data: map[string]any{}}, Object, lim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Generate(ctx, cfg, 1, in); err == nil || err.Error() != "daily_limit" {
		t.Fatalf("daily limit: %v", err)
	}
	in.Missing = []string{strings.Repeat("x", MaxInput)}
	if _, err := e.Generate(ctx, cfg, 1, in); err == nil || err.Error() != "material_too_large" {
		t.Fatalf("input limit: %v", err)
	}
	if err := logs.Close(); err != nil {
		t.Fatal(err)
	}
	in.Missing = nil
	if _, err := e.Generate(ctx, cfg, 1, in); err == nil {
		t.Fatal("sent without storage")
	}
}

func TestConfigRejectsCredentialURLs(t *testing.T) {
	for _, u := range []string{"http://example.com/v1/chat/completions", "https://user:pass@example.com/v1", "https://example.com/v1?k=secret", "https://example.com/v1#secret"} {
		if (Config{Endpoint: u, Model: "model", APIKey: "key"}).Validate() == nil {
			t.Errorf("accepted %s", u)
		}
	}
	if err := (Config{Endpoint: "https://example.com/v1/chat/completions", Model: "model", APIKey: "key"}).Validate(); err != nil {
		t.Fatal(err)
	}
}

// A busy shared log store must end the request with a reason, not hang it.
func TestBusyStorageEndsGeneration(t *testing.T) {
	logs, err := logstore.Open(t.Context(), filepath.Join(t.TempDir(), "logs.db"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer fake.Close()
	held, release := make(chan struct{}), make(chan struct{})
	go logs.WriteArchive(context.Background(), 0, 0, func() error { close(held); <-release; return nil })
	<-held
	defer close(release)
	e := &Engine{Logs: logs, client: fake.Client(), storageWait: 100 * time.Millisecond}
	cfg := Config{Enabled: true, Endpoint: fake.URL, Model: "local-fixture", APIKey: "local-key"}
	done := make(chan error, 1)
	go func() {
		_, err := e.Generate(t.Context(), cfg, 1, Input{Alerts: []Alert{{Ref: "A1", Rule: "cpu"}}})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || err.Error() != "storage_busy" || calls.Load() != 0 {
			t.Fatalf("err=%v calls=%d", err, calls.Load())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("generation kept waiting for a busy log store")
	}
}
