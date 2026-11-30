package mdown

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// urls that come from yt-dlp rather than from the visitor
// ---------------------------------------------------------------------------

func TestValidateMediaURL(t *testing.T) {
	bad := []string{
		"",
		"ftp://x/",
		"data:text/plain,x",
		"https://x/a b",                       // a space ffmpeg would split on
		"https://x/a\tb",                      // a control character
		"https://u:p@x/a",                     // credentials two parsers read differently
		"https://evil.example/\\@127.0.0.1/a", // a backslash: one URL here, two to ffmpeg
		"https://",
	}
	for _, in := range bad {
		if err := ValidateMediaURL(in); err == nil {
			t.Errorf("%q was accepted", in)
		}
	}
	good := []string{
		"https://cdn.example.com/v/248?range=1",
		"http://10.0.0.1/x.m3u8", // private is allowed for an upstream input
		"https://x/a#frag",
	}
	for _, in := range good {
		if err := ValidateMediaURL(in); err != nil {
			t.Errorf("%q was refused: %v", in, err)
		}
	}
	if err := ValidateMediaURL("https://x/y"); err != nil &&
		strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("unexpected shape: %v", err)
	}
}

// ---------------------------------------------------------------------------
// upstream header bags
// ---------------------------------------------------------------------------

func TestHeaderSetSanitises(t *testing.T) {
	dst := http.Header{}
	headerSet(dst, map[string]string{
		"User-Agent":      "ok",
		"Referer":         "https://x/\r\nX-Injected: yes",
		"Accept-Encoding": "gzip",              // skipped: the fetch layer sets identity
		"Range":           "bytes=0-",          // skipped for the same reason
		"Bad Name":        "space in the name", // not a token
		"Host":            "elsewhere",
	})
	if got := dst.Get("Referer"); strings.ContainsAny(got, "\r\n") {
		t.Errorf("referer kept a newline: %q", got)
	}
	if dst.Get("Accept-Encoding") != "" || dst.Get("Range") != "" {
		t.Error("accept-encoding or range was copied")
	}
	if dst.Get("Bad Name") != "" {
		t.Error("a name with a space was kept")
	}
	if dst.Get("Host") != "" {
		t.Error("host was copied")
	}
}

func TestHeaderLinesAreCRLFSeparatedAndStable(t *testing.T) {
	got := headerLines(map[string]string{
		"Referer":    "https://x/",
		"User-Agent": "ua", // ffmpeg gets this from -user_agent instead
		"Cookie":     "a=1",
	})
	want := "Cookie: a=1\r\nReferer: https://x/\r\n"
	if got != want {
		t.Fatalf("headerLines = %q, want %q", got, want)
	}
}

func TestSanitizeHeaderValueCaps(t *testing.T) {
	long := strings.Repeat("a", maxHeaderValue+50)
	if n := len(SanitizeHeaderValue(long)); n != maxHeaderValue {
		t.Fatalf("value not capped: %d", n)
	}
}

func TestSafeLogFieldQuotes(t *testing.T) {
	got := SafeLogField("https://evil.example\nf=1")
	if strings.ContainsAny(got, "\n\t") {
		t.Fatalf("log field carries a break: %q", got)
	}
}

// ---------------------------------------------------------------------------
// the client bucket
// ---------------------------------------------------------------------------

func TestClientIPPrefersCloudflareHeader(t *testing.T) {
	s := &Server{cfg: &Config{TrustProxy: true}}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("CF-Connecting-IP", "198.51.100.9")
	r.Header.Set("X-Forwarded-For", "203.0.113.1, 203.0.113.2")
	if got := s.clientIP(r); got != "198.51.100.9" {
		t.Fatalf("clientIP = %q, want the Cloudflare address", got)
	}
	// a public peer can still not name its own bucket through the header
	r.RemoteAddr = "203.0.113.9:1234"
	r.Header.Set("CF-Connecting-IP", "10.0.0.1")
	if got := s.clientIP(r); got != "203.0.113.9" {
		t.Fatalf("clientIP = %q, want the socket peer", got)
	}
}

// ---------------------------------------------------------------------------
// redirects through the egress proxy
// ---------------------------------------------------------------------------

func TestEgressRefusesPrivateRedirectTarget(t *testing.T) {
	p := newEgressProxy(safeDialer.DialContext)
	base, _ := url.Parse("http://public.example/a")
	cases := []struct {
		location string
		want     bool
	}{
		{"/elsewhere", true},
		{"http://example.com/x", true},
		{"http://127.0.0.1/here", false},
		{"http://169.254.169.254/latest/meta-data/", false},
		{"http://10.1.2.3:80/x", false},
		{"http://example.com:8080/x", false}, // port outside 80/443
		{"https://127.0.0.1/x", true},        // CONNECT guards this one
		{"ftp://example.com/x", false},
	}
	for _, tc := range cases {
		if got := p.locationAllowed(base, tc.location); got != tc.want {
			t.Errorf("locationAllowed(%q) = %v, want %v", tc.location, got, tc.want)
		}
	}
}

func TestEgressMarksADisallowedRedirect(t *testing.T) {
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:9/x", http.StatusFound)
	}))
	defer inner.Close()
	// the transport is replaced, so the dialer is never reached here: only the
	// redirect decision matters
	p := newEgressProxy(safeDialer.DialContext)
	p.transport = &http.Transport{}
	srv := httptest.NewServer(p)
	defer srv.Close()
	pu, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	res, err := client.Get(inner.URL + "/a")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusFound {
		t.Fatalf("a private redirect target was not refused: %d", res.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// output caps
// ---------------------------------------------------------------------------

func TestSpoolStopsAtItsLimit(t *testing.T) {
	s := &spool{limit: 10}
	n, err := s.Write([]byte("123456"))
	if err != nil || n != 6 {
		t.Fatalf("first write: %d %v", n, err)
	}
	n, err = s.Write([]byte("abcdefghij"))
	if !errors.Is(err, errSpoolFull) {
		t.Fatalf("expected a full spool, got %v", err)
	}
	if n != 4 || s.buf.Len() != 10 {
		t.Fatalf("kept %d bytes with n=%d", s.buf.Len(), n)
	}
	if _, err = s.Write([]byte("z")); !errors.Is(err, errSpoolFull) {
		t.Fatal("a write past the limit did not say so")
	}
}

func TestCapWriterStopsAtTheCap(t *testing.T) {
	var sink strings.Builder
	c := &capWriter{w: &sink, left: 5}
	n, err := c.Write([]byte("1234567890"))
	if err == nil || n != 5 {
		t.Fatalf("capWriter = %d %v", n, err)
	}
	if sink.String() != "12345" {
		t.Fatalf("wrote %q", sink.String())
	}
	if _, err := c.Write([]byte("x")); err == nil {
		t.Fatal("a write past the cap did not say so")
	}
}
