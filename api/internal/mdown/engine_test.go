package mdown

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// alive reports whether the pid in file still runs.
func pidAlive(t *testing.T, path string) bool {
	t.Helper()
	raw, err := exec.Command("cat", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid > 0 && syscall.Kill(pid, 0) == nil
}

// A tool that exits while a child it started still holds stdout used to keep
// run waiting until that child ended, past any timeout.
func TestRunDoesNotWaitForAGrandchildHoldingThePipe(t *testing.T) {
	old := pipeGrace
	pipeGrace = 200 * time.Millisecond
	t.Cleanup(func() { pipeGrace = old })
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	script := writeScript(t, dir, "tool", "sleep 30 &\necho $! > "+pidFile+"\necho done\n")
	start := time.Now()
	code, out, _, err := run(context.Background(), []string{script}, 10*time.Second, nil, 1024)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("run took %v", took)
	}
	if err != nil || code != 0 || strings.TrimSpace(string(out)) != "done" {
		t.Fatalf("code %d out %q err %v", code, out, err)
	}
	time.Sleep(50 * time.Millisecond)
	if pidAlive(t, pidFile) {
		t.Fatal("the grandchild outlived the job")
	}
}

// a timeout kills the whole group, even after the leader already exited
// (asking for the group id of a reaped leader fails)
func TestRunTimeoutKillsTheGroup(t *testing.T) {
	old := pipeGrace
	pipeGrace = time.Minute
	t.Cleanup(func() { pipeGrace = old })
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	script := writeScript(t, dir, "tool", "sleep 30 &\necho $! > "+pidFile+"\n")
	start := time.Now()
	_, _, _, err := run(context.Background(), []string{script}, 300*time.Millisecond, nil, 1024)
	if err != errTimedOut || time.Since(start) > 3*time.Second {
		t.Fatalf("err %v after %v", err, time.Since(start))
	}
	time.Sleep(50 * time.Millisecond)
	if pidAlive(t, pidFile) {
		t.Fatal("the child outlived the timeout")
	}
}

// a caller that hangs up is a cancellation, not a timeout
func TestRunCancelIsNotATimeout(t *testing.T) {
	dir := t.TempDir()
	script := writeScript(t, dir, "tool", "exec sleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, _, _, err := run(ctx, []string{script}, 10*time.Second, nil, 1024)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
}

// a plain refusal from the source is reused for a minute; a transient
// failure is not
func TestProbeRemembersRefusalsOnly(t *testing.T) {
	var calls atomic.Int32
	e := newProbeEngine(t, func(ctx context.Context, link string) (*Info, error) {
		calls.Add(1)
		if strings.HasSuffix(link, "private") {
			return nil, Classify("ERROR: [youtube] x: Private video. Sign in if you've been granted access")
		}
		return nil, &EngineError{Msg: "metadata extraction failed"}
	})
	for i := 0; i < 3; i++ {
		_, err := e.Probe(context.Background(), "https://example.com/private")
		var api *APIError
		if !errors.As(err, &api) || api.Code != "api.content.video.private" {
			t.Fatalf("probe %d: %v", i, err)
		}
		api.Ref = "stamped" // the handler does this; it must not leak into the cache
	}
	if calls.Load() != 1 {
		t.Fatalf("yt-dlp ran %d times for a private video", calls.Load())
	}
	if err := probeRefusals.get("https://example.com/private"); err.(*APIError).Ref != "" {
		t.Fatal("the cached refusal was changed by a caller")
	}
	for i := 0; i < 2; i++ {
		_, _ = e.Probe(context.Background(), "https://example.com/flaky")
	}
	if calls.Load() != 3 {
		t.Fatalf("a transient failure was cached: %d runs", calls.Load())
	}
}

// fakeYtdlp logs each run's arguments and acts by them: a run that loads
// saved JSON fails with the given stderr, a link run with linkErr (or makes
// a file when that is empty).
func fakeYtdlp(t *testing.T, jsonErr, linkErr string) (*Engine, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "runs")
	script := writeScript(t, dir, "yt-dlp", `echo "$*" >> `+logPath+`
case "$*" in *--load-info-json*) [ -n "$JSONERR" ] && { echo "$JSONERR" >&2; exit 1; };; esac
case "$*" in *https://*) [ -n "$LINKERR" ] && { echo "$LINKERR" >&2; exit 1; };; esac
for a in "$@"; do case "$a" in *media.%\(ext\)s) out="${a%%media.*}";; esac; done
printf 'x' > "${out}media.mp4"
`)
	t.Setenv("JSONERR", jsonErr)
	t.Setenv("LINKERR", linkErr)
	cfg := Defaults()
	cfg.WorkDir = t.TempDir()
	cfg.YtdlpBin = script
	cfg.EgressProxy = false
	return NewEngine(&cfg), logPath
}

func runsOf(t *testing.T, path string) []string {
	t.Helper()
	raw, _ := exec.Command("cat", path).Output()
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func TestDownloadLoadsSavedJSON(t *testing.T) {
	e, logPath := fakeYtdlp(t, "", "")
	saved := e.keepInfoJSON("https://example.com/v", []byte(`{"id":"v"}`))
	dest := t.TempDir()
	p, err := e.DownloadToDisk(context.Background(), "https://example.com/v", dest,
		DownloadOptions{Mode: "auto", Height: 720, InfoJSON: saved})
	if err != nil || filepath.Base(p) != "media.mp4" {
		t.Fatalf("%v %v", p, err)
	}
	runs := runsOf(t, logPath)
	if len(runs) != 1 || !strings.Contains(runs[0], "--load-info-json "+saved) || strings.Contains(runs[0], "https://example.com/v") {
		t.Fatalf("runs %q", runs)
	}
}

func TestDownloadFallsBackToTheLinkWhenSavedJSONFails(t *testing.T) {
	e, logPath := fakeYtdlp(t, "ERROR: unable to download video data: HTTP Error 403: Forbidden", "")
	saved := e.keepInfoJSON("https://example.com/v", []byte(`{"id":"v"}`))
	p, err := e.DownloadToDisk(context.Background(), "https://example.com/v", t.TempDir(),
		DownloadOptions{Mode: "audio", AudioFormat: "best", InfoJSON: saved})
	if err != nil || filepath.Base(p) != "media.mp4" {
		t.Fatalf("%v %v", p, err)
	}
	runs := runsOf(t, logPath)
	if len(runs) != 2 || !strings.Contains(runs[1], "https://example.com/v") {
		t.Fatalf("runs %q", runs)
	}
}

// a stated refusal is final: no mkv retry, no second extraction
func TestDownloadStopsAtAStatedRefusal(t *testing.T) {
	e, logPath := fakeYtdlp(t, "", "ERROR: [youtube] v: Private video")
	_, err := e.DownloadToDisk(context.Background(), "https://example.com/v", t.TempDir(),
		DownloadOptions{Mode: "auto", Height: 720})
	var api *APIError
	if !errors.As(err, &api) || api.Code != "api.content.video.private" {
		t.Fatalf("err %v", err)
	}
	if runs := runsOf(t, logPath); len(runs) != 1 {
		t.Fatalf("yt-dlp ran %d times: %q", len(runs), runs)
	}
}

// an unexplained failure still gets the mkv retry
func TestDownloadRetriesMkvOnUnexplainedFailure(t *testing.T) {
	e, logPath := fakeYtdlp(t, "", "ERROR: Postprocessing: could not mux")
	_, _ = e.DownloadToDisk(context.Background(), "https://example.com/v", t.TempDir(),
		DownloadOptions{Mode: "auto", Height: 720})
	runs := runsOf(t, logPath)
	if len(runs) != 2 || !strings.Contains(runs[1], "--merge-output-format mkv") {
		t.Fatalf("runs %q", runs)
	}
}

// the sweep must not wait for a fallback download holding a tunnel's lock
func TestSweepDoesNotWaitForARunningFallback(t *testing.T) {
	j := newTestJobs(t, nil)
	dir := filepath.Join(j.cfg.WorkDir, "disk-token-0123456789")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tun := streamTunnel()
	tun.ReadyAt = time.Now().Add(-48 * time.Hour)
	j.put(tun)
	tun.mu.Lock() // a fallback in progress
	done := make(chan struct{})
	go func() { j.Sweep(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		tun.mu.Unlock()
		t.Fatal("sweep blocked behind the fallback")
	}
	if j.Get(tun.Token) != nil {
		t.Fatal("expired tunnel kept")
	}
	// the fallback finishes: its file is removed then
	tun.Path = filepath.Join(dir, "media.mp4")
	tun.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the finished fallback's files were left behind")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// a single item's probe JSON is kept for the download; a playlist's is not
func TestProbeKeepsJSONForSingleItems(t *testing.T) {
	dir := t.TempDir()
	script := writeScript(t, dir, "yt-dlp", `case "$*" in
*example.com/list*) echo '{"_type":"playlist","entries":[{"url":"https://a/1"},{"url":"https://a/2"}]}';;
*) echo '{"id":"v","title":"T","duration":3,"formats":[{"url":"https://a","vcodec":"avc1","acodec":"mp4a"}]}';;
esac
`)
	cfg := Defaults()
	cfg.WorkDir = t.TempDir()
	cfg.YtdlpBin = script
	cfg.EgressProxy = false
	e := NewEngine(&cfg)
	info, err := e.probe(context.Background(), "https://example.com/v")
	if err != nil || info.RawPath == "" {
		t.Fatalf("%v %v", info, err)
	}
	if raw, _ := os.ReadFile(info.RawPath); !strings.Contains(string(raw), `"id":"v"`) {
		t.Fatalf("saved %q", raw)
	}
	list, err := e.probe(context.Background(), "https://example.com/list")
	if err != nil || list.RawPath != "" || len(list.Entries) != 2 {
		t.Fatalf("%v %v", list, err)
	}
}

// A finished stream is a VOD. yt-dlp sets was_live on every ended broadcast,
// and reading that as "live" refused every Twitch VOD and every ended YouTube
// live stream with "live streams can't be downloaded".
func TestFinishedStreamIsNotLive(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		live bool
	}{
		{"twitch vod", `{"_type":"video","is_live":false,"was_live":true,"live_status":"was_live","duration":33514,"extractor":"twitch:vod"}`, false},
		{"ended youtube live", `{"_type":"video","is_live":false,"was_live":true,"live_status":"was_live","duration":3600}`, false},
		{"actually live", `{"_type":"video","is_live":true,"was_live":false,"live_status":"is_live"}`, true},
		{"finished premiere", `{"_type":"video","is_live":null,"was_live":true,"duration":1200}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := ParseInfo([]byte(tc.raw), "https://link")
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if info.IsLive != tc.live {
				t.Fatalf("IsLive = %v, want %v", info.IsLive, tc.live)
			}
		})
	}
}
