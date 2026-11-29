package mdown

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// connectStatus sends CONNECT target through the proxy and returns the status
// line's code plus the open connection.
func connectStatus(t *testing.T, proxy, target string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(proxy, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_, _ = io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
	br := bufio.NewReader(c)
	res, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, c, br
}

func TestEgressRefusesPrivateAndOddPorts(t *testing.T) {
	ts := httptest.NewServer(newEgressProxy(safeDialer.DialContext))
	defer ts.Close()
	for _, target := range []string{"127.0.0.1:443", "169.254.169.254:80", "[::1]:443", "10.0.0.1:443"} {
		if code, _, _ := connectStatus(t, ts.URL, target); code == http.StatusOK {
			t.Errorf("CONNECT %s allowed", target)
		}
	}

	var dials atomic.Int32
	fake := newEgressProxy(func(ctx context.Context, n, a string) (net.Conn, error) {
		dials.Add(1)
		return nil, io.EOF
	})
	ts2 := httptest.NewServer(fake)
	defer ts2.Close()
	if code, _, _ := connectStatus(t, ts2.URL, "example.com:22"); code != http.StatusForbidden {
		t.Errorf("port 22: got %d", code)
	}
	if dials.Load() != 0 {
		t.Error("port 22 was dialed")
	}
}

func TestEgressTunnelsPublicHost(t *testing.T) {
	var dialed string
	p := newEgressProxy(func(ctx context.Context, n, a string) (net.Conn, error) {
		dialed = a
		srv, cli := net.Pipe()
		go func() { // echo server standing in for the public host
			defer srv.Close()
			_, _ = io.Copy(srv, srv)
		}()
		return cli, nil
	})
	ts := httptest.NewServer(p)
	defer ts.Close()
	code, c, br := connectStatus(t, ts.URL, "media.example.com:443")
	if code != http.StatusOK || dialed != "media.example.com:443" {
		t.Fatalf("code %d dialed %q", code, dialed)
	}
	_, _ = io.WriteString(c, "ping")
	got := make([]byte, 4)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "ping" {
		t.Fatalf("echo %q %v", got, err)
	}
}

func TestEgressPlainHTTPToPrivateRefused(t *testing.T) {
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "secret")
	}))
	defer inner.Close()
	ts := httptest.NewServer(newEgressProxy(safeDialer.DialContext))
	defer ts.Close()
	pu, _ := url.Parse(ts.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	for _, target := range []string{"http://169.254.169.254/latest/meta-data/", "http://127.0.0.1:80/", inner.URL + "/"} {
		res, err := client.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == http.StatusOK || strings.Contains(string(body), "secret") {
			t.Errorf("%s: got %d %q", target, res.StatusCode, body)
		}
	}
}

func TestEgressProxyArgs(t *testing.T) {
	cfg := Defaults()
	cfg.YtdlpExtraArgs = "--proxy http://evil.example"
	argv := NewEngine(&cfg).ytdlpBase()
	if len(argv) < 2 || argv[len(argv)-2] != "--proxy" || !strings.HasPrefix(argv[len(argv)-1], "http://127.0.0.1:") {
		t.Fatalf("proxy not last: %v", argv)
	}
	if a := ffmpegProxyArgs(&cfg); len(a) != 2 || a[0] != "-http_proxy" {
		t.Fatalf("ffmpeg args %v", a)
	}
	cfg.EgressProxy = false
	if a := ffmpegProxyArgs(&cfg); a != nil {
		t.Fatalf("disabled but got %v", a)
	}
}
