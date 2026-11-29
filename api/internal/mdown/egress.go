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
	for k, v := range res.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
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
