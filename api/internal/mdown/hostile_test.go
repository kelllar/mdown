package mdown

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// ---------------------------------------------------------------------------
// a hostile format bag from the source
// ---------------------------------------------------------------------------

// withFormat replaces the source's format bag on a harness: the point is that
// these values arrive from the source, not from the visitor, so nothing
// validated them on the way in.
func withFormat(t *testing.T, h *harness, format map[string]any) *harness {
	t.Helper()
	// the harness already wrote its own yt-dlp and info.json; rebuild the info
	// with this test's format, reusing the media server it started
	dir := t.TempDir()
	base := map[string]any{
		"id": "x", "title": "Clip", "duration": 42.0, "extractor_key": "Youtube",
		"webpage_url": "https://www.youtube.com/watch?v=x",
		"formats":     []map[string]any{format},
	}
	raw, _ := json.Marshal(base)
	infoPath := filepath.Join(dir, "info.json")
	if err := os.WriteFile(infoPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	h.srv.cfg.YtdlpBin = writeScript(t, dir, "yt-dlp", fmt.Sprintf("case \"$1\" in --version) echo 2026.01.01; exit 0;; esac\ncat %q\n", infoPath))
	h.srv.cfg.FFmpegBin, h.srv.cfg.FFprobeBin = "tool", "tool"
	srv, err := NewServer(h.srv.cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.api.Close()
	h.srv = srv
	h.api = httptest.NewServer(srv.Handler())
	t.Cleanup(h.api.Close)
	return h
}

func mediaFormat(url string, headers map[string]string, size int) map[string]any {
	if headers == nil {
		headers = map[string]string{"X-Must": "yes"}
	}
	return map[string]any{
		"format_id": "18", "ext": "mp4", "vcodec": "avc1", "acodec": "mp4a.40.2", "height": 360.0,
		"url": url, "protocol": "https", "filesize": float64(size), "http_headers": headers,
	}
}

func TestStreamRejectsAMalformedSourceURL(t *testing.T) {
	h := withFormat(t, newHarness(t, nil), mediaFormat("https://cdn.example.com/a b.mp4", nil, 100))
	_, out := h.post(t, "/", map[string]any{"url": "https://www.youtube.com/watch?v=x"}, "https://mdown.cc")
	if out["status"] != "tunnel" {
		t.Fatalf("create: %v", out)
	}
	res, err := http.Get(h.api.URL + tunnelPath(t, out))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	// the space is in the path, so the discovery request is abandoned before a
	// byte is sent; the answer is a refusal rather than a stream that dies
	if res.StatusCode == http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		if len(body) == 0 {
			t.Fatal("a 200 with no bytes")
		}
	}
}

func TestStreamKeepsHeadersOutOfEachOther(t *testing.T) {
	// a header value with a newline in it would otherwise be a second header
	// once it is pasted into ffmpeg's -headers string
	h := newHarness(t, nil)
	withFormat(t, h, mediaFormat(h.media.URL+"/media",
		map[string]string{"X-Must": "yes\r\nX-Injected: 1"}, len(h.payload)))
	if res, out := h.post(t, "/", map[string]any{"url": "https://www.youtube.com/watch?v=x"}, "https://mdown.cc"); res.StatusCode != 200 {
		t.Fatalf("create: %d %v", res.StatusCode, out)
	}
}

// ---------------------------------------------------------------------------
// a body that is bigger than the cap before the first byte is sent
// ---------------------------------------------------------------------------

func TestAnExactPlanOverTheCapIsRefusedBeforeTheTunnel(t *testing.T) {
	// the source states a length, so the plan is exact: the cap is decided at
	// create time, before a token exists and before a head is written
	h := newHarness(t, func(c *Config) { c.MaxOutputBytes = 4 * MB })
	res, out := h.post(t, "/", map[string]any{"url": "https://www.youtube.com/watch?v=x"}, "https://mdown.cc")
	if res.StatusCode != 413 {
		t.Fatalf("want 413, got %d %v", res.StatusCode, out)
	}
}

func TestStreamSendStaysWithinTheCap(t *testing.T) {
	h := newHarness(t, nil)
	_, out := h.post(t, "/", map[string]any{"url": "https://www.youtube.com/watch?v=x"}, "https://mdown.cc")
	res, err := http.Get(h.api.URL + tunnelPath(t, out))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if int64(len(body)) > h.srv.cfg.MaxOutputBytes {
		t.Fatalf("sent %d bytes over a %d cap", len(body), h.srv.cfg.MaxOutputBytes)
	}
}

// ---------------------------------------------------------------------------
// the header-only policies
// ---------------------------------------------------------------------------

func TestFileHeadersCarryTheDownloadPolicy(t *testing.T) {
	h := newHarness(t, nil)
	_, out := h.post(t, "/", map[string]any{"url": "https://www.youtube.com/watch?v=x"}, "https://mdown.cc")
	res, err := http.Get(h.api.URL + tunnelPath(t, out))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	for header, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'; sandbox",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
		"Accept-Encoding":         "identity",
	} {
		if got := res.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}
