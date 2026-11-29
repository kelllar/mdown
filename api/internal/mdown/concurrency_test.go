package mdown

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// the disk fallback
// ---------------------------------------------------------------------------

func newTestJobs(t *testing.T, mutate func(*Config)) *Jobs {
	t.Helper()
	cfg := Defaults()
	cfg.WorkDir = t.TempDir()
	cfg.MinFreeBytes = 1
	if mutate != nil {
		mutate(&cfg)
	}
	j, err := NewJobs(&cfg, NewEngine(&cfg))
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func streamTunnel() *Tunnel {
	old := time.Now().Add(-time.Hour)
	return &Tunnel{Token: "orig-token-0123456789", Link: "https://example.com/v", Title: "Clip",
		Plan: &Plan{Kind: "proxy", MIME: "video/mp4"}, Filename: "Clip.mp4", Created: old, ReadyAt: old}
}

func fakeDisk(dir string) *Tunnel {
	return &Tunnel{Token: "disk-token-0123456789", Path: filepath.Join(dir, "a.mp4"), Size: 10, Filename: "Clip.webm"}
}

func TestFallbackRunsOnceForConcurrentCallers(t *testing.T) {
	j := newTestJobs(t, nil)
	var calls atomic.Int32
	j.diskFn = func(ctx context.Context, link, title string, o DownloadOptions) (*Tunnel, error) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return fakeDisk(j.cfg.WorkDir), nil
	}
	tun := streamTunnel()
	before := tun.ReadyAt
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- j.Fallback(context.Background(), tun)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("fallback: %v", err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("toDisk ran %d times, want 1", n)
	}
	plan, path, name := tun.snapshot()
	if plan != nil || path == "" || name != "Clip.webm" {
		t.Fatalf("tunnel not switched to disk: plan %v path %q name %q", plan, path, name)
	}
	j.mu.Lock()
	ready := tun.ReadyAt
	j.mu.Unlock()
	if !ready.After(before) {
		t.Fatal("ReadyAt was not reset, the sweeper would delete the new file")
	}
	j.put(tun)
	j.Sweep()
	if j.Get(tun.Token) == nil {
		t.Fatal("a freshly fetched fallback file was swept")
	}
}

func TestFallbackRemembersOnlyPermanentFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		remember bool
	}{
		{"cancelled", context.Canceled, false},
		{"deadline", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), false},
		{"toolchain timeout", errTimedOut, false},
		{"low disk", errWith("api.instance.not_ready", 503, nil, "disk"), false},
		{"busy", ErrBusy(), false},
		{"internal", ErrInternal("boom"), false},
		{"unavailable", ErrUnavailable("gone"), true},
		{"too large", ErrContentTooLarge(), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := newTestJobs(t, nil)
			var calls atomic.Int32
			j.diskFn = func(ctx context.Context, link, title string, o DownloadOptions) (*Tunnel, error) {
				calls.Add(1)
				return nil, tc.err
			}
			tun := streamTunnel()
			if err := j.Fallback(context.Background(), tun); !errors.Is(err, tc.err) {
				t.Fatalf("first call: got %v, want %v", err, tc.err)
			}
			tun.mu.Lock()
			stored := tun.failErr
			tun.mu.Unlock()
			if (stored != nil) != tc.remember {
				t.Fatalf("failErr = %v, remember %v", stored, tc.remember)
			}
			_ = j.Fallback(context.Background(), tun)
			want := int32(2)
			if tc.remember {
				want = 1
			}
			if n := calls.Load(); n != want {
				t.Fatalf("toDisk ran %d times, want %d", n, want)
			}
		})
	}
}

func TestFallbackSurvivesTheClientLeaving(t *testing.T) {
	j := newTestJobs(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	j.diskFn = func(dctx context.Context, link, title string, o DownloadOptions) (*Tunnel, error) {
		cancel() // the client that started the fallback drops mid-download
		if dctx.Err() != nil {
			return nil, dctx.Err()
		}
		return fakeDisk(j.cfg.WorkDir), nil
	}
	tun := streamTunnel()
	if err := j.Fallback(ctx, tun); err != nil {
		t.Fatalf("fallback died with the client: %v", err)
	}
	tun.mu.Lock()
	defer tun.mu.Unlock()
	if tun.failErr != nil || tun.Path == "" {
		t.Fatalf("failErr %v path %q", tun.failErr, tun.Path)
	}
}

func TestFallbackCancelledWaitDoesNotClaimADailyJob(t *testing.T) {
	j := newTestJobs(t, func(c *Config) { c.MaxConcurrent, c.MaxQueue, c.MaxDailyJobs = 1, 1, 1 })
	j.diskFn = func(ctx context.Context, link, title string, o DownloadOptions) (*Tunnel, error) {
		return fakeDisk(j.cfg.WorkDir), nil
	}
	release, err := j.acquire(context.Background()) // every slot taken
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := j.Fallback(ctx, streamTunnel()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want the wait to time out", err)
	}
	release()
	j.cmu.Lock()
	used := j.dayCount
	j.cmu.Unlock()
	if used != 0 {
		t.Fatalf("a cancelled wait used %d daily jobs", used)
	}
	if err := j.Fallback(context.Background(), streamTunnel()); err != nil {
		t.Fatalf("the daily job should still be free: %v", err)
	}
}

// ---------------------------------------------------------------------------
// client addresses and the tunnel budget
// ---------------------------------------------------------------------------

func TestClientIP(t *testing.T) {
	cases := []struct {
		name   string
		trust  bool
		remote string
		xff    string
		want   string
	}{
		{"public peer cannot name its bucket", true, "203.0.113.9:4000", "198.51.100.1", "203.0.113.9"},
		{"loopback proxy is believed", true, "127.0.0.1:4000", "10.0.0.1, 198.51.100.1", "198.51.100.1"},
		{"private proxy is believed", true, "10.1.2.3:4000", "198.51.100.7", "198.51.100.7"},
		{"loopback ignored without trust", false, "127.0.0.1:4000", "198.51.100.1", "127.0.0.1"},
		{"garbage forwarded value", true, "127.0.0.1:4000", "not-an-ip", "127.0.0.1"},
		{"ipv6 grouped by /64", true, "[2001:db8:1:2:aaaa:bbbb:cccc:dddd]:443", "", "2001:db8:1:2::/64"},
		{"ipv6 neighbours share a bucket", true, "[2001:db8:1:2::1]:443", "", "2001:db8:1:2::/64"},
		{"mapped ipv4 peer unmapped", true, "[::ffff:203.0.113.9]:443", "", "203.0.113.9"},
		{"mapped ipv4 forwarded unmapped", true, "[::1]:443", "::ffff:198.51.100.4", "198.51.100.4"},
		{"forwarded ipv6 grouped", true, "127.0.0.1:1", "2001:db8:9:9::5", "2001:db8:9:9::/64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: &Config{TrustProxy: tc.trust}}
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			if got := s.clientIP(r); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTunnelLimiterAnswers429(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.TunnelRateMax = 2 })
	dir := filepath.Join(h.srv.cfg.WorkDir, "limit-token-0123456789")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "a.mp4")
	if err := os.WriteFile(path, []byte("bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.srv.jobs.put(&Tunnel{Token: "limit-token-0123456789", Path: path, Size: 5, Filename: "a.mp4",
		Created: time.Now(), ReadyAt: time.Now()})
	for i, want := range []int{200, 200, 429, 429} {
		res, err := http.Get(h.api.URL + "/tunnel/limit-token-0123456789")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("request %d: status %d, want %d", i+1, res.StatusCode, want)
		}
	}
}

// ---------------------------------------------------------------------------
// probes
// ---------------------------------------------------------------------------

func newProbeEngine(t *testing.T, fn func(ctx context.Context, link string) (*Info, error)) *Engine {
	t.Helper()
	InfoCache.Reset()
	t.Cleanup(InfoCache.Reset)
	cfg := Defaults()
	cfg.WorkDir = t.TempDir()
	e := NewEngine(&cfg)
	e.probeFn = fn
	return e
}

func TestProbeConcurrencyIsCapped(t *testing.T) {
	var running, peak atomic.Int32
	e := newProbeEngine(t, func(ctx context.Context, link string) (*Info, error) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		return &Info{Title: link}, nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			link := fmt.Sprintf("https://example.com/cap/%d", i)
			if info, err := e.Probe(context.Background(), link); err != nil || info.Title != link {
				t.Errorf("probe %d: %v %v", i, info, err)
			}
		}(i)
	}
	wg.Wait()
	if p := peak.Load(); p > int32(cap(probeSlots)) || p < 2 {
		t.Fatalf("peak concurrent probes %d, want 2..%d", p, cap(probeSlots))
	}
}

// fillProbeSlots occupies every probe slot until the returned func is called.
func fillProbeSlots(t *testing.T, e *Engine, gate chan struct{}) {
	t.Helper()
	for i := 0; i < cap(probeSlots); i++ {
		go func(i int) { _, _ = e.Probe(context.Background(), fmt.Sprintf("https://example.com/hold/%d", i)) }(i)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(probeSlots) < cap(probeSlots) {
		if time.Now().After(deadline) {
			t.Fatal("probe slots never filled")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestProbeCancelledFirstCallerDoesNotFailOthers(t *testing.T) {
	gate := make(chan struct{})
	const link = "https://example.com/shared"
	e := newProbeEngine(t, func(ctx context.Context, l string) (*Info, error) {
		if l != link {
			<-gate
		}
		return &Info{Title: l}, nil
	})
	fillProbeSlots(t, e, gate)

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := e.Probe(ctx, link); first <- err }()
	for {
		if _, ok := e.flight.Load(link); ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	second := make(chan error, 1)
	go func() {
		info, err := e.Probe(context.Background(), link)
		if err == nil && info.Title != link {
			err = fmt.Errorf("wrong info %v", info)
		}
		second <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel() // the first caller's client leaves while the probe waits for a slot
	time.Sleep(20 * time.Millisecond)
	close(gate)
	if err := <-second; err != nil {
		t.Fatalf("second caller failed with the first caller's cancellation: %v", err)
	}
	if err := <-first; err != nil {
		t.Fatalf("shared probe result: %v", err)
	}
}

func TestProbeSlotWaitAnswersBusy(t *testing.T) {
	old := probeSlotWait
	probeSlotWait = 30 * time.Millisecond
	t.Cleanup(func() { probeSlotWait = old })
	gate := make(chan struct{})
	e := newProbeEngine(t, func(ctx context.Context, l string) (*Info, error) {
		<-gate
		return &Info{}, nil
	})
	fillProbeSlots(t, e, gate)
	defer close(gate)
	_, err := e.Probe(context.Background(), "https://example.com/late")
	var api *APIError
	if !errors.As(err, &api) || api.Status != 429 {
		t.Fatalf("got %v, want busy", err)
	}
}
