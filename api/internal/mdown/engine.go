package mdown

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// EngineError is a toolchain failure that is not the visitor's fault.
type EngineError struct {
	Msg    string
	Stderr string
}

func (e *EngineError) Error() string { return e.Msg }

var errTimedOut = &EngineError{Msg: "timed out"}

// run executes argv (never a shell) in its own process group, so a timeout
// kills yt-dlp and the ffmpeg it spawned, not only the parent.
func run(parent context.Context, argv []string, timeout time.Duration, env []string, limit int) (int, []byte, string, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(baseEnv(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// a grandchild that outlives the tool keeps its stdout open; do not wait
	// on that pipe forever
	cmd.WaitDelay = pipeGrace
	var out, errb bytes.Buffer
	cmd.Stdout = &limitedBuffer{buf: &out, max: limit}
	cmd.Stderr = &limitedBuffer{buf: &errb, max: 256 * 1024}
	if err := cmd.Start(); err != nil {
		return -1, nil, "", &EngineError{Msg: "could not start " + filepath.Base(argv[0]), Stderr: err.Error()}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		code := 0
		if errors.Is(err, exec.ErrWaitDelay) {
			// the tool is done but something it started still holds the pipe:
			// that process belongs to the job, and the job is over
			killGroup(cmd)
			code = cmd.ProcessState.ExitCode()
		} else if err != nil {
			code = -1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			}
		}
		return code, out.Bytes(), errb.String(), nil
	case <-ctx.Done():
		killGroup(cmd)
		<-done
		// a caller that went away is not a timeout: it must not read as a 504
		// or be remembered as a failed download
		if errors.Is(parent.Err(), context.Canceled) {
			return -1, nil, errb.String(), context.Canceled
		}
		return -1, nil, errb.String(), errTimedOut
	}
}

// killGroup kills the process and everything it started. The child leads its
// own group (Setpgid), so the group id is its pid; asking the kernel for it
// fails once the leader has exited, which would leave its children running.
// pipeGrace is how long run waits for output pipes after the tool exits.
var pipeGrace = 5 * time.Second

func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}

func baseEnv() []string {
	env := os.Environ()
	has := func(k string) bool {
		for _, e := range env {
			if strings.HasPrefix(e, k+"=") {
				return true
			}
		}
		return false
	}
	if !has("LC_ALL") {
		env = append(env, "LC_ALL=C.UTF-8")
	}
	env = append(env, "PYTHONUNBUFFERED=1")
	return env
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

// ---------------------------------------------------------------------------
// error classification
// ---------------------------------------------------------------------------

type errorPattern struct {
	re     *regexp.Regexp
	code   string
	detail string
}

var errorPatterns = []errorPattern{
	{regexp.MustCompile(`(?i)Unsupported URL|no suitable InfoExtractor`), "api.url.unsupported", "unsupported url"},
	// the source wants an account from this server; retrying cannot help
	{regexp.MustCompile(`(?i)only works when logged-in|authentication is required|login required|log in to|use --cookies|cookies-from-browser for the authentication`), "api.content.login", "the source requires a login"},
	// encrypted media (SoundCloud's major-label releases, like Spotify's): it
	// cannot be downloaded, and no retry or update will change that
	{regexp.MustCompile(`(?i)DRM protected|is DRM|drm-protected`), "api.content.drm", "encrypted by the source"},
	{regexp.MustCompile(`(?i)attempting impersonation, but no impersonate target|client challenge|challenge webpage`), "api.service.unavailable", "the source is refusing this server"},
	{regexp.MustCompile(`(?i)This (video|content) is (private|only available)`), "api.content.video.private", "private"},
	{regexp.MustCompile(`(?i)Private (video|content)`), "api.content.video.private", "private"},
	{regexp.MustCompile(`(?i)Sign in to confirm your age|age[- ]restricted|inappropriate for some users`), "api.content.video.age", "age restricted"},
	{regexp.MustCompile(`(?i)members[- ]only|Join this channel|paid|premium`), "api.content.video.payment", "paywalled"},
	{regexp.MustCompile(`(?i)not available in your country|geo[- ]restrict`), "api.content.video.region", "region locked"},
	{regexp.MustCompile(`(?i)is live|live event will begin|premieres in|stream is offline`), "api.content.video.live", "live"},
	{regexp.MustCompile(`(?i)Requested format is not available`), "api.content.video.unavailable", "format not available"},
	{regexp.MustCompile(`(?i)larger than max-filesize|File is larger`), "api.content.too_large", "output exceeds the size cap"},
	{regexp.MustCompile(`(?i)HTTP Error 429|Too Many Requests`), "api.content.video.unavailable", "source rate limited"},
	{regexp.MustCompile(`(?i)Video unavailable|video is unavailable|has been removed|does not exist|404|\] [^\n:]+: not found`), "api.content.video.unavailable", "unavailable"},
}

// Classify maps toolchain stderr to a cobalt error code, or nil.
// botWallRE is YouTube's intermittent "prove you are human" page. It names
// cookies too, but one retry usually gets through, so it is never final.
var botWallRE = regexp.MustCompile(`(?i)confirm you.?re not a bot`)

func Classify(stderr string) *APIError {
	if botWallRE.MatchString(stderr) {
		return nil
	}
	for _, p := range errorPatterns {
		if p.re.MatchString(stderr) {
			return newErr(p.code, 422, p.detail)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// metadata
// ---------------------------------------------------------------------------

// Format is one entry of yt-dlp's formats list, with what streaming needs.
type Format struct {
	FormatID       string            `json:"format_id"`
	Ext            string            `json:"ext"`
	Height         float64           `json:"height"`
	Width          float64           `json:"width"`
	VCodec         string            `json:"vcodec"`
	ACodec         string            `json:"acodec"`
	Filesize       float64           `json:"filesize"`
	FilesizeApprox float64           `json:"filesize_approx"`
	TBR            float64           `json:"tbr"`
	ABR            float64           `json:"abr"`
	VBR            float64           `json:"vbr"`
	FPS            float64           `json:"fps"`
	URL            string            `json:"url"`
	Protocol       string            `json:"protocol"`
	HTTPHeaders    map[string]string `json:"http_headers"`
	Cookies        string            `json:"cookies"`
	Language       string            `json:"language"`
	FormatNote     string            `json:"format_note"`
	HasFragments   bool              `json:"-"`
	Container      string            `json:"container"`
	ChunkSize      int64             `json:"-"`
}

type Entry struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Thumb string `json:"thumb"`
}

type Subtitle struct {
	Ext string `json:"ext"`
	URL string `json:"url"`
}

// Info is the slim, cached result of one extraction.
type Info struct {
	ID         string
	Title      string
	Uploader   string
	Thumbnail  string
	Formats    []Format
	Entries    []Entry
	Duration   float64
	Height     float64
	Width      float64
	IsLive     bool
	Ext        string
	Extractor  string
	WebpageURL string
	// RawPath is yt-dlp's full JSON on disk, for a single item; "" if none
	RawPath   string
	Subtitles map[string][]Subtitle
	At        time.Time
}

type infoCache struct {
	mu   sync.Mutex
	ttl  time.Duration
	size int
	data map[string]*Info
}

var InfoCache = &infoCache{ttl: 300 * time.Second, size: 128, data: map[string]*Info{}}

func (c *infoCache) get(key string) *Info {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.data[key]; ok {
		if time.Since(v.At) <= c.ttl {
			return v
		}
		delete(c.data, key)
	}
	return nil
}

func (c *infoCache) put(key string, v *Info) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.data) >= c.size {
		var oldest string
		for k, x := range c.data {
			if oldest == "" || x.At.Before(c.data[oldest].At) {
				oldest = k
			}
		}
		delete(c.data, oldest)
	}
	c.data[key] = v
}

// Reset empties the cache and the refusals beside it (tests).
func (c *infoCache) Reset() {
	c.mu.Lock()
	c.data = map[string]*Info{}
	c.mu.Unlock()
	probeRefusals.Reset()
}

type Engine struct {
	cfg *Config
	// probes for the same link share one yt-dlp process
	flight sync.Map
	// probeFn replaces the yt-dlp probe in tests; nil means e.probe
	probeFn func(ctx context.Context, link string) (*Info, error)
}

func NewEngine(cfg *Config) *Engine { return &Engine{cfg: cfg} }

func (e *Engine) cacheDir() string { return filepath.Join(e.cfg.WorkDir, ".cache") }

func (e *Engine) ytdlpBase() []string {
	argv := []string{e.cfg.YtdlpBin, "--cache-dir", e.cacheDir()}
	if e.cfg.YtdlpCookies != "" {
		if st, err := os.Stat(e.cfg.YtdlpCookies); err == nil && !st.IsDir() {
			argv = append(argv, "--cookies", e.cfg.YtdlpCookies)
		}
	}
	if e.cfg.YtdlpExtraArgs != "" {
		argv = append(argv, shellSplit(e.cfg.YtdlpExtraArgs)...)
	}
	// after the extra args on purpose: the last --proxy wins, so config cannot
	// switch the SSRF guard off. yt-dlp hands it on to the ffmpeg it spawns.
	if p := egressProxyURL(e.cfg); p != "" {
		argv = append(argv, "--proxy", p)
	}
	return argv
}

type flightCall struct {
	done chan struct{}
	info *Info
	err  error
}

// Probe extracts metadata once. Concurrent calls for one link share a single
// yt-dlp process, and a result is reused for five minutes, so the probe the
// page runs while a link is typed makes the later download instant to start.
// A refusal the source states plainly (private, removed, login) is reused
// for a minute, so a page that probes again does not start yt-dlp again.
// probeSlots caps concurrent probe processes across all callers.
var probeSlots = make(chan struct{}, 4)

// probeSlotWait is how long a probe waits for a slot before answering busy.
var probeSlotWait = 60 * time.Second

func (e *Engine) Probe(ctx context.Context, link string) (*Info, error) {
	if v := InfoCache.get(link); v != nil {
		return v, nil
	}
	if err := probeRefusals.get(link); err != nil {
		return nil, err
	}
	call := &flightCall{done: make(chan struct{})}
	if existing, loaded := e.flight.LoadOrStore(link, call); loaded {
		c := existing.(*flightCall)
		select {
		case <-c.done:
			return c.info, c.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer func() {
		e.flight.Delete(link)
		close(call.done)
	}()
	// a probe is shared, so it must not die with the first caller's connection,
	// and only a few run at once (each can hold tens of MB of yt-dlp output);
	// the wait for a slot is shared too, so it has its own clock
	wctx, wcancel := context.WithTimeout(context.WithoutCancel(ctx), probeSlotWait)
	defer wcancel()
	select {
	case probeSlots <- struct{}{}:
		defer func() { <-probeSlots }()
	case <-wctx.Done():
		call.err = ErrBusy()
		return nil, call.err
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(e.cfg.ProbeTimeout*2+5)*time.Second)
	defer cancel()
	probe := e.probe
	if e.probeFn != nil {
		probe = e.probeFn
	}
	call.info, call.err = probe(pctx, link)
	if call.err == nil {
		InfoCache.put(link, call.info)
	} else {
		probeRefusals.put(link, call.err)
	}
	return call.info, call.err
}

// refusalCache remembers a classified probe failure for a short while.
type refusalCache struct {
	mu   sync.Mutex
	ttl  time.Duration
	data map[string]refusal
}

type refusal struct {
	err *APIError
	at  time.Time
}

var probeRefusals = &refusalCache{ttl: time.Minute, data: map[string]refusal{}}

func (c *refusalCache) get(link string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.data[link]
	if !ok {
		return nil
	}
	if time.Since(r.at) > c.ttl {
		delete(c.data, link)
		return nil
	}
	// a copy: the handler stamps a fresh ref on what it sends
	cp := *r.err
	return &cp
}

// put keeps only what the source said about the link itself; timeouts, a
// busy server and the bot wall are worth another try at once.
func (c *refusalCache) put(link string, err error) {
	var api *APIError
	if !errors.As(err, &api) || api.Status != 422 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.data) >= 512 {
		for k, r := range c.data {
			if time.Since(r.at) > c.ttl {
				delete(c.data, k)
			}
		}
		if len(c.data) >= 512 {
			c.data = map[string]refusal{}
		}
	}
	cp := *api
	c.data[link] = refusal{err: &cp, at: time.Now()}
}

// Reset empties the cache (tests).
func (c *refusalCache) Reset() {
	c.mu.Lock()
	c.data = map[string]refusal{}
	c.mu.Unlock()
}

func (e *Engine) probe(ctx context.Context, link string) (*Info, error) {
	argv := append(e.ytdlpBase(),
		"--dump-single-json", "--skip-download", "--flat-playlist",
		"--playlist-end", strconv.Itoa(MaxPlaylistEntries),
		"--no-warnings", "--socket-timeout", "20", "--retries", "2", link)
	timeout := time.Duration(e.cfg.ProbeTimeout) * time.Second
	env := []string{"XDG_CACHE_HOME=" + e.cacheDir()}
	code, out, stderr, err := run(ctx, argv, timeout, env, 16*MB)
	if err != nil {
		return nil, err
	}
	if code != 0 || len(bytes.TrimSpace(out)) == 0 {
		if f := Classify(stderr); f != nil {
			if f.Code == "api.content.drm" {
				if alt := e.Alternative(ctx, link); alt != nil {
					f.Context = map[string]any{"alt": alt}
				}
			}
			return nil, f
		}
		// the bot wall is intermittent: one retry turns a failure into a file
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		code, out, stderr, err = run(ctx, argv, timeout, env, 64*MB)
		if err != nil {
			return nil, err
		}
		if code != 0 || len(bytes.TrimSpace(out)) == 0 {
			return nil, &EngineError{Msg: "metadata extraction failed", Stderr: stderr}
		}
	}
	info, perr := ParseInfo(out, link)
	if perr != nil {
		return nil, perr
	}
	if len(info.Entries) == 0 {
		info.RawPath = e.keepInfoJSON(link, out)
	}
	return info, nil
}

// infoJSONTTL is how long a probe's raw JSON may stand in for a fresh
// extraction; signed media URLs in it outlive this by hours.
const infoJSONTTL = 10 * time.Minute

// keepInfoJSON writes a probe's raw output where a disk download can load
// it (--load-info-json) instead of extracting the same link a second time.
func (e *Engine) keepInfoJSON(link string, raw []byte) string {
	dir := filepath.Join(e.cacheDir(), "info")
	if os.MkdirAll(dir, 0o700) != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(link))
	path := filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
	if writeAtomic(path, raw) != nil {
		return ""
	}
	return path
}

// writeAtomic writes a whole file or nothing: a reader never sees half.
func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(f.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(f.Name())
	}
	return werr
}

// MaxPlaylistEntries caps how many entries of a playlist or channel the
// picker offers. The page queues them and paces itself against the job rate
// limit, so a long list costs the server no more than the same links pasted.
const MaxPlaylistEntries = 200

// yt-dlp's JSON is loosely typed: a number can come as a string, a list as
// null. These readers take what they can and skip the rest, and a typed
// decode skips the large parts nobody reads (automatic_captions, chapters,
// fragment lists) without building maps for them.

// jstr is a string, or a number or bool as its text.
type jstr string

func (v *jstr) UnmarshalJSON(b []byte) error {
	*v = ""
	switch {
	case len(b) == 0 || b[0] == 'n' || b[0] == '{' || b[0] == '[':
	case b[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*v = jstr(s)
	case b[0] == 't' || b[0] == 'f':
		*v = jstr(b)
	default:
		if f, err := strconv.ParseFloat(string(b), 64); err == nil {
			*v = jstr(strconv.FormatFloat(f, 'f', -1, 64))
		}
	}
	return nil
}

// jnum is a positive number, from a number or a numeric string; else 0.
type jnum float64

func (v *jnum) UnmarshalJSON(b []byte) error {
	*v = 0
	text := string(b)
	if len(b) > 0 && b[0] == '"' {
		if json.Unmarshal(b, &text) != nil {
			return nil
		}
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil && f > 0 {
		*v = jnum(f)
	}
	return nil
}

// jbool is true only for a literal true.
type jbool bool

func (v *jbool) UnmarshalJSON(b []byte) error {
	*v = string(b) == "true"
	return nil
}

// jobj is an object of type T, or nothing when the value is not an object.
type jobj[T any] struct {
	V  T
	OK bool
}

func (o *jobj[T]) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '{' {
		return nil
	}
	if err := json.Unmarshal(b, &o.V); err != nil {
		return err
	}
	o.OK = true
	return nil
}

// jlist is a list, or empty when the value is not one.
type jlist[T any] []T

func (l *jlist[T]) UnmarshalJSON(b []byte) error {
	*l = nil
	if len(b) == 0 || b[0] != '[' {
		return nil
	}
	var out []T
	if err := json.Unmarshal(b, &out); err != nil {
		return err
	}
	*l = out
	return nil
}

// nonEmpty is true for a list with at least one element, read without
// decoding it (fragment lists run to thousands of entries).
type nonEmpty bool

func (v *nonEmpty) UnmarshalJSON(b []byte) error {
	rest := bytes.TrimSpace(b[min(1, len(b)):])
	*v = len(b) > 0 && b[0] == '[' && len(rest) > 0 && rest[0] != ']'
	return nil
}

type rawThumb struct {
	URL jstr `json:"url"`
}

type rawThumbs struct {
	Thumbnail  jstr                  `json:"thumbnail"`
	Thumbnails jlist[jobj[rawThumb]] `json:"thumbnails"`
}

func (t rawThumbs) best() string {
	if t.Thumbnail != "" {
		return string(t.Thumbnail)
	}
	if n := len(t.Thumbnails); n > 0 && t.Thumbnails[n-1].OK {
		return string(t.Thumbnails[n-1].V.URL)
	}
	return ""
}

type rawEntry struct {
	rawThumbs
	WebpageURL jstr `json:"webpage_url"`
	URL        jstr `json:"url"`
	Title      jstr `json:"title"`
}

type rawFormat struct {
	FormatID       jstr                      `json:"format_id"`
	Ext            jstr                      `json:"ext"`
	Height         jnum                      `json:"height"`
	Width          jnum                      `json:"width"`
	VCodec         jstr                      `json:"vcodec"`
	ACodec         jstr                      `json:"acodec"`
	Filesize       jnum                      `json:"filesize"`
	FilesizeApprox jnum                      `json:"filesize_approx"`
	TBR            jnum                      `json:"tbr"`
	ABR            jnum                      `json:"abr"`
	VBR            jnum                      `json:"vbr"`
	FPS            jnum                      `json:"fps"`
	URL            jstr                      `json:"url"`
	Protocol       jstr                      `json:"protocol"`
	Cookies        jstr                      `json:"cookies"`
	Language       jstr                      `json:"language"`
	FormatNote     jstr                      `json:"format_note"`
	Container      jstr                      `json:"container"`
	HTTPHeaders    jobj[map[string]jstr]     `json:"http_headers"`
	Fragments      nonEmpty                  `json:"fragments"`
	Downloader     jobj[rawDownloaderOption] `json:"downloader_options"`
}

type rawDownloaderOption struct {
	ChunkSize jnum `json:"http_chunk_size"`
}

type rawSubtitle struct {
	Ext jstr `json:"ext"`
	URL jstr `json:"url"`
}

type rawInfo struct {
	rawThumbs
	Type         jstr                                      `json:"_type"`
	ID           jstr                                      `json:"id"`
	Title        jstr                                      `json:"title"`
	Uploader     jstr                                      `json:"uploader"`
	Channel      jstr                                      `json:"channel"`
	Duration     jnum                                      `json:"duration"`
	Height       jnum                                      `json:"height"`
	Width        jnum                                      `json:"width"`
	IsLive       jbool                                     `json:"is_live"`
	WasLive      jbool                                     `json:"was_live"`
	Ext          jstr                                      `json:"ext"`
	ExtractorKey jstr                                      `json:"extractor_key"`
	Extractor    jstr                                      `json:"extractor"`
	WebpageURL   jstr                                      `json:"webpage_url"`
	Entries      jlist[jobj[rawEntry]]                     `json:"entries"`
	Formats      jlist[jobj[rawFormat]]                    `json:"formats"`
	Subtitles    jobj[map[string]jlist[jobj[rawSubtitle]]] `json:"subtitles"`
}

// ParseInfo turns yt-dlp's JSON into Info. Exported for tests.
func ParseInfo(raw []byte, link string) (*Info, error) {
	var doc rawInfo
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, &EngineError{Msg: "metadata was not valid json"}
	}
	if doc.Type == "playlist" && len(doc.Entries) == 0 {
		return nil, &EngineError{Msg: "playlist came back empty"}
	}
	info := &Info{
		ID:        string(doc.ID),
		Title:     string(doc.Title),
		Uploader:  firstNonEmpty(string(doc.Uploader), string(doc.Channel)),
		Thumbnail: doc.best(),
		Duration:  float64(doc.Duration),
		Height:    float64(doc.Height),
		Width:     float64(doc.Width),
		// is_live only. was_live is set on every *finished* stream, so using it
		// here made every Twitch VOD and every ended YouTube live stream answer
		// "live streams can't be downloaded" - the one thing a VOD is not.
		IsLive:     bool(doc.IsLive),
		Ext:        string(doc.Ext),
		Extractor:  firstNonEmpty(string(doc.ExtractorKey), string(doc.Extractor)),
		WebpageURL: firstNonEmpty(string(doc.WebpageURL), link),
		Subtitles:  map[string][]Subtitle{},
		At:         time.Now(),
	}
	for _, e := range doc.Entries {
		if !e.OK {
			continue
		}
		u := firstNonEmpty(string(e.V.WebpageURL), string(e.V.URL))
		if u == "" {
			continue
		}
		info.Entries = append(info.Entries, Entry{URL: u, Title: string(e.V.Title), Thumb: e.V.best()})
		if len(info.Entries) >= MaxPlaylistEntries {
			break
		}
	}
	if len(doc.Formats) > 0 {
		info.Formats = make([]Format, 0, len(doc.Formats))
	}
	for _, item := range doc.Formats {
		if !item.OK {
			continue
		}
		m := &item.V
		f := Format{
			FormatID: string(m.FormatID), Ext: string(m.Ext),
			Height: float64(m.Height), Width: float64(m.Width),
			VCodec: string(m.VCodec), ACodec: string(m.ACodec),
			Filesize: float64(m.Filesize), FilesizeApprox: float64(m.FilesizeApprox),
			TBR: float64(m.TBR), ABR: float64(m.ABR), VBR: float64(m.VBR), FPS: float64(m.FPS),
			URL: string(m.URL), Protocol: string(m.Protocol), Cookies: string(m.Cookies),
			Language: string(m.Language), FormatNote: string(m.FormatNote), Container: string(m.Container),
			HasFragments: bool(m.Fragments),
		}
		if f.Height == 0 && f.ACodec == "" && f.VCodec == "" {
			continue
		}
		if m.HTTPHeaders.OK {
			f.HTTPHeaders = make(map[string]string, len(m.HTTPHeaders.V))
			for k, v := range m.HTTPHeaders.V {
				f.HTTPHeaders[k] = string(v)
			}
		}
		if m.Downloader.OK {
			f.ChunkSize = int64(m.Downloader.V.ChunkSize)
		}
		info.Formats = append(info.Formats, f)
	}
	for lang, list := range doc.Subtitles.V {
		key := strings.ToLower(lang)
		for _, item := range list {
			if !item.OK || item.V.URL == "" {
				continue
			}
			info.Subtitles[key] = append(info.Subtitles[key], Subtitle{Ext: string(item.V.Ext), URL: string(item.V.URL)})
		}
	}
	return info, nil
}

func num(v any) float64 {
	switch t := v.(type) {
	case float64:
		if t > 0 {
			return t
		}
	case string:
		if f, err := strconv.ParseFloat(t, 64); err == nil && f > 0 {
			return f
		}
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func has(codec string) bool { return codec != "" && codec != "none" }

// ---------------------------------------------------------------------------
// estimate
// ---------------------------------------------------------------------------

func sizeOf(f Format, duration float64) float64 {
	if f.Filesize > 0 {
		return f.Filesize
	}
	if f.FilesizeApprox > 0 {
		return f.FilesizeApprox
	}
	rate := f.TBR
	if rate == 0 {
		rate = f.VBR + f.ABR
	}
	if rate > 0 && duration > 0 {
		return rate * 1000 / 8 * duration
	}
	return 0
}

type Estimate struct {
	Bytes  int64 `json:"bytes"`
	Height any   `json:"height"`
	Exact  bool  `json:"exact"`
}

// EstimateSize guesses the output size before a byte is fetched.
func EstimateSize(info *Info, mode string, height int, audioFormat string, bitrate int) Estimate {
	d := info.Duration
	if d == 0 || len(info.Formats) == 0 {
		return Estimate{0, nil, false}
	}
	if mode == "audio" {
		switch audioFormat {
		case "wav":
			return Estimate{int64(176400 * d), nil, false}
		case "flac":
			return Estimate{int64(106000 * d), nil, false}
		case "mp3", "ogg", "opus":
			return Estimate{int64(float64(bitrate) * 125 * d), nil, false}
		}
		pick, ok := bestAudio(info.Formats)
		if !ok {
			return Estimate{0, nil, false}
		}
		return Estimate{int64(sizeOf(pick, d)), nil, pick.Filesize > 0 && isHTTP(pick)}
	}
	var pool []Format
	for _, f := range info.Formats {
		if has(f.VCodec) && f.Height > 0 && int(f.Height) <= height {
			pool = append(pool, f)
		}
	}
	if len(pool) == 0 {
		for _, f := range info.Formats {
			if has(f.VCodec) {
				pool = append(pool, f)
			}
		}
	}
	if len(pool) == 0 {
		return Estimate{0, nil, false}
	}
	top := 0.0
	for _, f := range pool {
		if f.Height > top {
			top = f.Height
		}
	}
	var same []Format
	for _, f := range pool {
		if f.Height == top {
			same = append(same, f)
		}
	}
	var h any
	if top > 0 {
		h = int(top)
	}
	biggest := func(list []Format) Format {
		best := list[0]
		for _, f := range list[1:] {
			if sizeOf(f, d) > sizeOf(best, d) {
				best = f
			}
		}
		return best
	}
	if mode == "mute" {
		p := biggest(same)
		return Estimate{int64(sizeOf(p, d)), h, p.Filesize > 0 && videoOnly(p) && isHTTP(p)}
	}
	var progressive []Format
	for _, f := range same {
		if has(f.ACodec) {
			progressive = append(progressive, f)
		}
	}
	if len(progressive) > 0 {
		p := biggest(progressive)
		return Estimate{int64(sizeOf(p, d)), h, p.Filesize > 0 && isHTTP(p)}
	}
	video := sizeOf(biggest(same), d)
	audio := 0.0
	for _, f := range info.Formats {
		if has(f.ACodec) && !has(f.VCodec) {
			if v := sizeOf(f, d); v > audio {
				audio = v
			}
		}
	}
	// a merge writes a new container, so its size is never byte exact
	return Estimate{int64(video + audio), h, false}
}

func bestAudio(list []Format) (Format, bool) {
	var pool []Format
	for _, f := range list {
		if has(f.ACodec) && !has(f.VCodec) {
			pool = append(pool, f)
		}
	}
	if len(pool) == 0 {
		for _, f := range list {
			if has(f.ACodec) {
				pool = append(pool, f)
			}
		}
	}
	if len(pool) == 0 {
		return Format{}, false
	}
	sort.SliceStable(pool, func(i, j int) bool {
		a, b := pool[i], pool[j]
		if a.Height != b.Height {
			return a.Height < b.Height
		}
		if a.TBR != b.TBR {
			return a.TBR < b.TBR
		}
		return a.Filesize < b.Filesize
	})
	return pool[len(pool)-1], true
}

// ---------------------------------------------------------------------------
// thumbnail
// ---------------------------------------------------------------------------

// ThumbDataURL fetches a thumbnail once, scales it with ffmpeg, and returns it
// inline so the page never talks to the source's CDN. Failure returns "".
func (e *Engine) ThumbDataURL(ctx context.Context, link string) string {
	if !strings.HasPrefix(strings.ToLower(link), "http://") && !strings.HasPrefix(strings.ToLower(link), "https://") {
		return ""
	}
	sum := sha256.Sum256([]byte(link))
	dir := filepath.Join(e.cacheDir(), "thumbs")
	_ = os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, hex.EncodeToString(sum[:16])+".jpg")
	if data, err := os.ReadFile(path); err == nil && len(data) > 2 && data[0] == 0xff && data[1] == 0xd8 {
		return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)
	}
	argv := []string{e.cfg.FFmpegBin, "-nostdin", "-loglevel", "error", "-y",
		"-protocol_whitelist", "http,https,tls,tcp,httpproxy"}
	argv = append(argv, ffmpegProxyArgs(e.cfg)...)
	// image2pipe sniffs the bytes (jpeg, png, webp): the default reader picks
	// image2 from a ".jpg" URL and then fails on SoundCloud's artwork
	argv = append(argv, "-rw_timeout", "8000000", "-f", "image2pipe", "-i", link,
		"-frames:v", "1", "-vf", "scale=160:-2:flags=lanczos",
		"-f", "mjpeg", "-q:v", "6", "pipe:1")
	code, data, _, err := run(ctx, argv, 10*time.Second, nil, 2*MB)
	if err != nil || code != 0 || len(data) < 400 || len(data) > 400000 || data[0] != 0xff || data[1] != 0xd8 {
		return ""
	}
	// whole or not at all: a concurrent probe of the same link reads this file
	_ = writeAtomic(path, data)
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)
}

// ---------------------------------------------------------------------------
// disk download: the slow, always-works path
// ---------------------------------------------------------------------------

type DownloadOptions struct {
	Mode         string
	Height       int
	AudioFormat  string
	AudioBitrate int
	AudioCovers  bool
	SubtitleLang string
	// AudioExact is the server's verdict on a lossless request: the source
	// ships a bit-exact copy, so a failed copy falls back to a re-encode
	// rather than handing over nothing at all.
	AudioExact bool
	// InfoJSON is a probe's raw JSON to download from instead of extracting
	// the link again; on a failure that names no cause, the link is used
	InfoJSON string
}

var subtitleExts = []string{".srt", ".vtt", ".ass", ".ssa", ".lrc"}

// DownloadToDisk runs yt-dlp into dest and returns the produced file.
func (e *Engine) DownloadToDisk(ctx context.Context, link, dest string, o DownloadOptions) (string, error) {
	if o.InfoJSON != "" {
		if st, err := os.Stat(o.InfoJSON); err == nil && time.Since(st.ModTime()) < infoJSONTTL {
			path, err := e.download(ctx, []string{"--load-info-json", o.InfoJSON}, dest, o)
			if err == nil || !unexplained(err) {
				return path, err
			}
			// stale URLs or anything else odd: extract afresh
			log.Printf("download: saved metadata failed, extracting again: %s", RedactLog(err.Error()))
		}
	}
	return e.download(ctx, []string{link}, dest, o)
}

// unexplained is a download failure yt-dlp gave no known reason for.
func unexplained(err error) bool {
	var api *APIError
	if errors.As(err, &api) {
		return !api.Expose
	}
	var ee *EngineError
	return errors.As(err, &ee) && err != errTimedOut
}

// download runs yt-dlp on target: the link, or --load-info-json and a file.
func (e *Engine) download(ctx context.Context, target []string, dest string, o DownloadOptions) (string, error) {
	template := filepath.Join(dest, "media.%(ext)s")
	base := append(e.ytdlpBase(),
		"--no-playlist", "--no-warnings", "--no-mtime",
		"--socket-timeout", "30", "--retries", "10", "--fragment-retries", "10",
		"--retry-sleep", "2", "--concurrent-fragments", strconv.Itoa(e.cfg.Fragments),
		"--max-filesize", fmt.Sprintf("%dM", max64(1, e.cfg.MaxOutputBytes/MB)))
	timeout := time.Duration(e.cfg.JobTimeout) * time.Second
	env := []string{"XDG_CACHE_HOME=" + e.cacheDir()}
	exec := func(argv []string) (int, string, error) {
		code, _, stderr, err := run(ctx, argv, timeout, env, 64*1024)
		return code, stderr, err
	}

	if o.Mode == "audio" {
		f := o.AudioFormat
		switch f {
		case "best", "mp3", "ogg", "opus", "wav", "flac":
		default:
			f = "mp3"
		}
		if f == "best" {
			code, stderr, err := exec(append(append(base, "-f", "bestaudio/best", "-o", template), target...))
			if err != nil {
				return "", err
			}
			if code != 0 {
				return "", downloadError(stderr)
			}
			return singleFile(dest, nil)
		}
		ytFormat := f
		if f == "ogg" {
			ytFormat = "opus" // the same choice the tunnel plan makes: an .ogg file, opus inside
		}
		argv := append(base, "-f", "bestaudio/best", "-x", "--audio-format", ytFormat, "-o", template)
		br := o.AudioBitrate
		if br <= 0 || br > MaxAudioBitrate {
			br = MaxAudioBitrate
		}
		if f == "ogg" && br > 256 {
			br = 256 // opus is transparent well before 320
		}
		if f != "wav" && f != "flac" {
			argv = append(argv, "--audio-quality", fmt.Sprintf("%dK", br))
		}
		if o.AudioCovers && (f == "mp3" || f == "ogg" || f == "opus") {
			argv = append(argv, "--embed-thumbnail", "--convert-thumbnails", "jpg")
		}
		code, stderr, err := exec(append(argv, target...))
		if err != nil {
			return "", err
		}
		if code != 0 {
			return "", downloadError(stderr)
		}
		if p, err := singleFile(dest, []string{"." + f}); err == nil {
			return p, nil
		}
		return singleFile(dest, nil)
	}

	subs := []string{}
	if o.SubtitleLang != "" {
		subs = []string{"--write-subs", "--sub-langs", o.SubtitleLang, "--embed-subs", "--convert-subs", "srt"}
	}
	build := func(container string, withSubs bool) []string {
		h := o.Height
		var selector string
		if o.Mode == "mute" {
			selector = fmt.Sprintf("bv*[height<=%d]/b[height<=%d]/b", h, h)
		} else {
			selector = fmt.Sprintf("bv*[height<=%d][vcodec^=avc1]+ba[acodec^=mp4a]/bv*[height<=%d]+ba/b[height<=%d]/b", h, h, h)
		}
		argv := append([]string{}, base...)
		if withSubs {
			argv = append(argv, subs...)
		}
		argv = append(argv, "-f", selector, "--merge-output-format", container, "-o", template)
		return append(argv, target...)
	}
	code, stderr, err := exec(build("mp4", len(subs) > 0))
	if err != nil {
		return "", err
	}
	if code != 0 {
		// a stated refusal (private, removed, no such format) will not mux
		// any better into mkv: do not run yt-dlp twice more to hear it again
		if f := Classify(stderr); f != nil {
			return "", f
		}
		code, stderr, err = exec(build("mkv", len(subs) > 0))
		if err == nil && code != 0 && len(subs) > 0 {
			code, stderr, err = exec(build("mkv", false))
		}
		if err != nil {
			return "", err
		}
		if code != 0 {
			return "", downloadError(stderr)
		}
	}
	return singleFile(dest, nil)
}

func downloadError(stderr string) error {
	if f := Classify(stderr); f != nil {
		return f
	}
	if len(stderr) > 400 {
		stderr = stderr[len(stderr)-400:]
	}
	// the toolchain's own words stay in the log: they can name paths and hosts
	e := ErrUnavailable(RedactLog(stderr))
	e.Expose = false
	return e
}

// singleFile picks the media file, never a subtitle sidecar or a partial.
func singleFile(dir string, exts []string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", &EngineError{Msg: "downloader finished without producing a file"}
	}
	best, bestSize := "", int64(-1)
	for _, ent := range entries {
		name := ent.Name()
		lower := strings.ToLower(name)
		if !strings.HasPrefix(name, "media.") || ent.IsDir() {
			continue
		}
		if strings.HasSuffix(lower, ".part") || strings.HasSuffix(lower, ".ytdl") || strings.HasSuffix(lower, ".tmp") {
			continue
		}
		skip := false
		for _, e := range subtitleExts {
			if strings.HasSuffix(lower, e) {
				skip = true
			}
		}
		if skip {
			continue
		}
		if len(exts) > 0 {
			match := false
			for _, e := range exts {
				if strings.ToLower(filepath.Ext(name)) == e {
					match = true
				}
			}
			if !match {
				continue
			}
		}
		if st, err := ent.Info(); err == nil && st.Size() > bestSize {
			best, bestSize = filepath.Join(dir, name), st.Size()
		}
	}
	if best == "" {
		return "", &EngineError{Msg: "downloader finished without producing a file"}
	}
	return best, nil
}

// MediaFacts is what ffprobe says about a finished file.
type MediaFacts struct {
	Height   int
	Width    int
	Duration float64
	HasVideo bool
	HasAudio bool
	Size     int64
}

func (e *Engine) ProbeFile(ctx context.Context, path string) (MediaFacts, error) {
	argv := []string{e.cfg.FFprobeBin, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", path}
	code, out, stderr, err := run(ctx, argv, 30*time.Second, nil, 4*MB)
	if err != nil {
		return MediaFacts{}, err
	}
	if code != 0 || len(bytes.TrimSpace(out)) == 0 {
		return MediaFacts{}, &EngineError{Msg: "ffprobe rejected the output", Stderr: stderr}
	}
	var doc struct {
		Streams []struct {
			CodecType   string `json:"codec_type"`
			Height      int    `json:"height"`
			Width       int    `json:"width"`
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
			Size     string `json:"size"`
		} `json:"format"`
	}
	if json.Unmarshal(out, &doc) != nil {
		return MediaFacts{}, &EngineError{Msg: "ffprobe output was not json"}
	}
	var m MediaFacts
	for _, st := range doc.Streams {
		switch st.CodecType {
		case "video":
			// cover art in an audio file is a picture, not a video
			if st.Disposition.AttachedPic == 1 {
				continue
			}
			if !m.HasVideo {
				m.HasVideo, m.Height, m.Width = true, st.Height, st.Width
			}
		case "audio":
			m.HasAudio = true
		}
	}
	m.Duration, _ = strconv.ParseFloat(doc.Format.Duration, 64)
	m.Size, _ = strconv.ParseInt(doc.Format.Size, 10, 64)
	return m, nil
}

// ToolsAvailable checks each binary with the flag it supports.
func (e *Engine) ToolsAvailable() map[string]bool {
	found := map[string]bool{}
	for _, t := range [][3]string{{"yt-dlp", e.cfg.YtdlpBin, "--version"}, {"ffmpeg", e.cfg.FFmpegBin, "-version"}, {"ffprobe", e.cfg.FFprobeBin, "-version"}} {
		code, out, _, err := run(context.Background(), []string{t[1], t[2]}, 15*time.Second, nil, 64*1024)
		found[t[0]] = err == nil && code == 0 && len(bytes.TrimSpace(out)) > 0
	}
	return found
}

// YtdlpVersion is cached for an hour by the caller.
func (e *Engine) YtdlpVersion() string {
	code, out, _, err := run(context.Background(), []string{e.cfg.YtdlpBin, "--version"}, 10*time.Second, nil, 4096)
	if err != nil || code != 0 {
		return ""
	}
	line := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if len(line) > 24 {
		line = line[:24]
	}
	return line
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// shellSplit splits an operator-supplied argument string the way a POSIX
// shell would, without ever running one.
func shellSplit(in string) []string {
	var out []string
	var cur strings.Builder
	inWord, quote := false, rune(0)
	for _, r := range in {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}
