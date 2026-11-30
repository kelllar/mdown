package mdown

// Egress proxy. yt-dlp and ffmpeg resolve names and follow redirects on their
// own, so validating the first URL is not enough: a redirect, a rebinding DNS
// answer or an HLS segment URL could still point at 127.0.0.1, RFC 1918 or
// 169.254.169.254. Every network fetch those tools make is therefore sent
// through this small loopback proxy, which dials with the same safe dialer the
// Go code uses and only to ports 80 and 443.

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const tunnelIdle = 2 * time.Minute // a tunnel with no bytes either way is closed

type egressProxy struct {
	dial      func(ctx context.Context, network, address string) (net.Conn, error)
	transport *http.Transport
}

func newEgressProxy(dial func(ctx context.Context, network, address string) (net.Conn, error)) *egressProxy {
	return &egressProxy{dial: dial, transport: &http.Transport{
		DialContext:           dial,
		Proxy:                 nil, // never chain to an environment proxy
		DisableCompression:    true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}}
}

// allowedPort reports whether hostport names port 80 or 443.
func allowedPort(hostport string) bool {
	_, port, err := net.SplitHostPort(hostport)
	return err == nil && (port == "80" || port == "443")
}

func (p *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.tunnel(w, r)
		return
	}
	p.forward(w, r)
}

// tunnel handles CONNECT host:port, used for every https fetch.
func (p *egressProxy) tunnel(w http.ResponseWriter, r *http.Request) {
	if !allowedPort(r.Host) {
		http.Error(w, "port not allowed", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	up, err := p.dial(ctx, "tcp", r.Host)
	cancel()
	if err != nil {
		http.Error(w, "upstream refused", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	defer client.Close()
	defer up.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return
	}
	// bytes the client sent right after the CONNECT may sit in the reader
	if n := buf.Reader.Buffered(); n > 0 {
		early, _ := buf.Reader.Peek(n)
		if _, err := up.Write(early); err != nil {
			return
		}
	}
	// one idle deadline for both sides, pushed forward by traffic either way,
	// so a long download with a silent client is not cut off
	// moved at most once a second: two deadline resets per 32 KB read, on
	// both copies, were timer churn on the busiest path of a disk download
	var lastTouch atomic.Int64
	touch := func() {
		now := time.Now()
		if last := lastTouch.Load(); now.UnixNano()-last < int64(time.Second) || !lastTouch.CompareAndSwap(last, now.UnixNano()) {
			return
		}
		d := now.Add(tunnelIdle)
		_ = client.SetDeadline(d)
		_ = up.SetDeadline(d)
	}
	touch()
	pipe := func(dst, src net.Conn) {
		b := make([]byte, 32*1024)
		for {
			n, err := src.Read(b)
			if n > 0 {
				touch()
				if _, werr := dst.Write(b[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	done := make(chan struct{})
	go func() { pipe(up, client); close(done) }()
	pipe(client, up)
	// either side ending ends the tunnel; closing both unblocks the other copy
	client.Close()
	up.Close()
	<-done
}

// hopHeaders are per-connection and never forwarded.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Proxy-Authorization",
	"Proxy-Authenticate", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func stripHop(h http.Header) {
	for _, f := range strings.Split(h.Get("Connection"), ",") {
		if f = strings.TrimSpace(f); f != "" {
			h.Del(f)
		}
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
}

// forward handles an absolute-URI request (plain http through a proxy). The
// transport does not follow redirects; the client asks again through us.
func (p *egressProxy) forward(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() || r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "absolute http URL required", http.StatusBadRequest)
		return
	}
	hostport := r.URL.Host
	if r.URL.Port() == "" {
		hostport = net.JoinHostPort(r.URL.Hostname(), "80")
	}
	if !allowedPort(hostport) {
		http.Error(w, "port not allowed", http.StatusForbidden)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Close = false
	stripHop(out.Header)
	res, err := p.transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "upstream refused", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	stripHop(res.Header)
	// Plain HTTP through the egress proxy is never rewritten to a resolved
	// loopback address, so a redirect can still point at an internal host. The
	// client is about to send a new absolute URI, but this helper reads it and
	// decides now, so yt-dlp and ffmpeg cannot be walked into 127.0.0.1.
	if loc := res.Header.Get("Location"); loc != "" {
		if ok := p.locationAllowed(out.URL, loc); !ok {
			res.StatusCode = http.StatusBadGateway
			res.Status = "502 Bad Gateway"
			res.Header.Del("Location")
		}
	}
	for k, v := range res.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

// locationAllowed resolves a redirect target the way it will be dialled: by
// this process, from the same address space. A name that resolves only to
// private addresses is refused here, before the client follows it. An https
// target is always allowed: it goes through CONNECT, whose dialer already
// refuses a private connect address.
func (p *egressProxy) locationAllowed(base *url.URL, location string) bool {
	u, err := base.Parse(location)
	if err != nil {
		return false
	}
	if u.Scheme != "http" {
		return u.Scheme == "https"
	}
	if !allowedPort(hostportOf(u)) {
		return false
	}
	host := strings.Trim(u.Hostname(), "[]")
	if addr, err := netip.ParseAddr(host); err == nil {
		return !isBlockedAddr(addr)
	}
	// a name that is an address spelling ("127.1", "2130706433") is one to
	// this process only after a lookup; both are checked, since the dialer
	// would refuse either way
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := Resolver(ctx, host)
	if err != nil || len(addrs) == 0 {
		// fail open: the fetch will fail on its own, and for plain http the
		// proxy's dialer still checks the address it actually connects to
		return true
	}
	for _, a := range addrs {
		if IsBlockedIP(a) {
			return false
		}
	}
	return true
}

func hostportOf(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	return net.JoinHostPort(u.Hostname(), "80")
}

// start serves the proxy on a random loopback port for the life of the
// process and returns its URL.
func (p *egressProxy) start() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), nil
}

var egress struct {
	once sync.Once
	url  string
}

// egressProxyURL returns the proxy URL for yt-dlp and ffmpeg, starting the
// proxy on first use, or "" when MDOWN_EGRESS_PROXY=off (local dev only). If
// the proxy cannot start, it fails closed: the URL points at a port nothing
// listens on, so the tools cannot fetch at all rather than fetch unguarded.
func egressProxyURL(cfg *Config) string {
	if !cfg.EgressProxy {
		return ""
	}
	egress.once.Do(func() {
		u, err := newEgressProxy(dialContext).start()
		if err != nil {
			log.Printf("egress proxy: %v; outbound tool fetches will fail", err)
			u = "http://127.0.0.1:0"
		}
		egress.url = u
	})
	return egress.url
}

// ffmpegProxyArgs is the input option that sends one ffmpeg network input
// (http, https via tls, and HLS segments, which inherit it) through the proxy.
// It goes right before that input's -i; "httpproxy" must be whitelisted.
func ffmpegProxyArgs(cfg *Config) []string {
	if p := egressProxyURL(cfg); p != "" {
		return []string{"-http_proxy", p}
	}
	return nil
}
