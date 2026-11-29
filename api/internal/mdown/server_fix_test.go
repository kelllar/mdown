package mdown

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestContentDisposition(t *testing.T) {
	cases := map[string]string{
		"My - Clip.mp4":      `attachment; filename="My - Clip.mp4"; filename*=UTF-8''My%20-%20Clip.mp4`,
		`a'b=c@d"e\f;g.mp3`:  `attachment; filename="a'b=c@d_e_f;g.mp3"; filename*=UTF-8''a%27b%3Dc%40d%22e%5Cf%3Bg.mp3`,
		"Café 東京.mp4":        `attachment; filename="Caf_ __.mp4"; filename*=UTF-8''Caf%C3%A9%20%E6%9D%B1%E4%BA%AC.mp4`,
		"x\r\nSet-Cookie: a": `attachment; filename="x__Set-Cookie: a"; filename*=UTF-8''x%0D%0ASet-Cookie%3A%20a`,
	}
	for in, want := range cases {
		if got := contentDisposition(in); got != want {
			t.Errorf("%q:\n got %s\nwant %s", in, got, want)
		}
	}
}

func TestCancelledRequestIsNotA500(t *testing.T) {
	if e := asAPIError(fmt.Errorf("wait: %w", context.Canceled)); e.Status != 499 {
		t.Fatalf("status %d", e.Status)
	}
	if e := asAPIError(fmt.Errorf("boom")); e.Status != 500 {
		t.Fatalf("status %d", e.Status)
	}
}

// A client that stops reading but stays connected must not hold a stream
// slot (and the source fetches behind it) forever.
func TestStalledClientReleasesTheStream(t *testing.T) {
	old := streamWriteIdle
	streamWriteIdle = 300 * time.Millisecond
	t.Cleanup(func() { streamWriteIdle = old })
	h := newHarness(t, nil)
	res, out := h.post(t, "/", map[string]any{"url": "https://www.youtube.com/watch?v=x"}, "https://mdown.cc")
	if res.StatusCode != 200 {
		t.Fatalf("create %d %v", res.StatusCode, out)
	}
	path := tunnelPath(t, out)
	conn, err := net.Dial("tcp", strings.TrimPrefix(h.api.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
	// wait for the stream to start, then for it to give up on us
	deadline := time.Now().Add(5 * time.Second)
	for len(h.srv.jobs.streams) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	deadline = time.Now().Add(10 * time.Second)
	for len(h.srv.jobs.streams) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("a client that never reads still holds the stream slot")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
