package mdown

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------------------------------------------------------------------------
// ranged source: many short range requests in parallel, read in order
// ---------------------------------------------------------------------------

// Some CDNs (YouTube's among them) serve one long request at playback speed
// and short ranged requests at line speed. A source here is read as a run of
// chunk-sized ranges with several in flight, which is what makes a download
// start at once and finish fast.
type source struct {
	url      string
	header   http.Header
	size     int64 // -1 unknown
	chunk    int64
	parallel int
	ranged   bool
	once     sync.Once
	err      error
}

func newSource(in Input, chunk int64, parallel int) *source {
	h := http.Header{}
	headerSet(h, in.Headers)
	if c := cookieHeader(in.Cookies); c != "" {
		h.Set("Cookie", c)
	}
	if h.Get("User-Agent") == "" {
		h.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36")
	}
	// identity, or Go would hand back a decoded body with the wrong length
	h.Set("Accept-Encoding", "identity")
	if in.Chunk > 0 && in.Chunk < chunk {
		chunk = in.Chunk
	}
	size := in.Size
	if size <= 0 {
		size = -1
	}
	return &source{url: in.URL, header: h, size: size, chunk: chunk, parallel: parallel}
}

// cookieHeader turns yt-dlp's per-format cookie string ("a=1; Domain=x;
// Path=/; b=2; ...") into a Cookie header value.
func cookieHeader(raw string) string {
	if raw == "" {
		return ""
	}
	attrs := map[string]bool{"domain": true, "path": true, "expires": true, "max-age": true,
		"secure": true, "httponly": true, "samesite": true, "version": true, "comment": true}
	var out []string
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		name, _, ok := strings.Cut(part, "=")
		if !ok || name == "" || attrs[strings.ToLower(name)] {
			continue
		}
		out = append(out, part)
	}
	return HeaderSafe(strings.Join(out, "; "))
}

func (s *source) request(ctx context.Context, start, end int64) (*http.Response, error) {
	if err := ValidateMediaURL(s.url); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header = s.header.Clone()
	if end >= start && start >= 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	}
	return upstreamClient.Do(req)
}

// discover learns the size and whether ranges work, with one tiny request.
func (s *source) discover(ctx context.Context) error {
	s.once.Do(func() {
		// not the caller's context: a reader that hangs up early must not
		// leave a cancelled discovery behind for the next one to inherit
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// video CDNs refuse a request now and then and accept the same one a
		// moment later; three tries keep that from becoming a slow disk job
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				select {
				case <-time.After(time.Duration(attempt) * 600 * time.Millisecond):
				case <-dctx.Done():
					return
				}
			}
			s.err = s.discoverOnce(dctx)
			if s.err == nil {
				return
			}
		}
		log.Printf("stream: source discovery failed after 3 tries: %s", RedactLog(s.err.Error()))
	})
	return s.err
}

func (s *source) discoverOnce(ctx context.Context) error {
	res, err := s.request(ctx, 0, 0)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64*1024))
	switch res.StatusCode {
	case http.StatusPartialContent:
		s.ranged = true
		if total := totalFromContentRange(res.Header.Get("Content-Range")); total > 0 {
			s.size = total
		}
	case http.StatusOK:
		s.ranged = false
		if res.ContentLength > 0 {
			s.size = res.ContentLength
		}
	default:
		return fmt.Errorf("source answered %d", res.StatusCode)
	}
	return nil
}

func totalFromContentRange(v string) int64 {
	slash := strings.LastIndexByte(v, '/')
	if slash < 0 {
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v[slash+1:]), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// chunkPlan sizes the ranged requests for one read of `total` bytes. The
// first piece is small, so the first bytes reach the browser at once instead
// of after a whole multi-megabyte piece. A small file is cut into about eight
// pieces so they download in parallel; a large one uses full-size pieces.
func chunkPlan(total, max int64) func(n int) int64 {
	const first = 256 * 1024
	const floor = 512 * 1024
	piece := total / 8
	if piece < floor {
		piece = floor
	}
	if piece > max {
		piece = max
	}
	return func(n int) int64 {
		if n == 0 && piece > first {
			return first
		}
		return piece
	}
}

type chunkResult struct {
	data []byte
	err  error
}

// open returns a reader for bytes [start, end] (end -1 = to the end).
func (s *source) open(ctx context.Context, start, end int64) (io.ReadCloser, error) {
	if err := s.discover(ctx); err != nil {
		return nil, err
	}
	if !s.ranged || s.size < 0 {
		// the source cannot do ranges: one plain request, from the top
		if start > 0 {
			return nil, errors.New("source does not support ranges")
		}
		res, err := s.request(ctx, -1, -1)
		if err != nil {
			return nil, err
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			return nil, fmt.Errorf("source answered %d", res.StatusCode)
		}
		return res.Body, nil
	}
	if end < 0 || end >= s.size {
		end = s.size - 1
	}
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	futures := make(chan chan chunkResult, s.parallel)

	go func() { // producer: start chunk fetches, at most `parallel` ahead
		defer close(futures)
		size := chunkPlan(end-start+1, s.chunk)
		for off, n := start, 0; off <= end; n++ {
			last := off + size(n) - 1
			if last > end {
				last = end
			}
			ch := make(chan chunkResult, 1)
			select {
			case futures <- ch:
			case <-ctx.Done():
				return
			}
			go func(a, b int64) { ch <- s.fetchChunk(ctx, a, b) }(off, last)
			off = last + 1
		}
	}()
	go func() { // consumer: write the chunks in order
		defer cancel()
		for ch := range futures {
			var r chunkResult
			select {
			case r = <-ch:
			case <-ctx.Done():
				pw.CloseWithError(ctx.Err())
				return
			}
			if r.err != nil {
				pw.CloseWithError(r.err)
				return
			}
			_, err := pw.Write(r.data)
			// the pipe hands back only once the reader has taken every byte
			putChunk(r.data)
			if err != nil {
				return
			}
		}
		pw.Close()
	}()
	return &cancelReader{PipeReader: pr, cancel: cancel}, nil
}

type cancelReader struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (c *cancelReader) Close() error {
	c.cancel()
	return c.PipeReader.Close()
}

// chunkBufs recycles range buffers: without it every stream allocates its
// whole length again, a few MB at a time, for the collector to chase.
var chunkBufs sync.Pool

func getChunk(n int64) []byte {
	if bp, ok := chunkBufs.Get().(*[]byte); ok && int64(cap(*bp)) >= n {
		return (*bp)[:n]
	}
	return make([]byte, n)
}

func putChunk(b []byte) {
	b = b[:cap(b)]
	chunkBufs.Put(&b)
}

func (s *source) fetchChunk(ctx context.Context, start, end int64) chunkResult {
	want := end - start + 1
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 700 * time.Millisecond):
			case <-ctx.Done():
				return chunkResult{err: ctx.Err()}
			}
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		res, err := s.request(cctx, start, end)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		if res.StatusCode != http.StatusPartialContent {
			res.Body.Close()
			cancel()
			lastErr = fmt.Errorf("source answered %d for a range", res.StatusCode)
			if res.StatusCode == 403 || res.StatusCode == 404 || res.StatusCode == 410 {
				break
			}
			continue
		}
		buf := getChunk(want)
		n, err := io.ReadFull(res.Body, buf)
		res.Body.Close()
		cancel()
		if err != nil {
			putChunk(buf)
			lastErr = err
			continue
		}
		return chunkResult{data: buf[:n]}
	}
	return chunkResult{err: lastErr}
}

// ---------------------------------------------------------------------------
// loopback feed: ffmpeg reads each input from here, seekable, over HTTP
// ---------------------------------------------------------------------------

// feed serves registered sources to ffmpeg on a random loopback port. It is
// never reachable from outside: it listens on 127.0.0.1 only, and each path
// carries a fresh random token.
type feed struct {
	mu      sync.Mutex
	sources map[string]*source
	base    string
}

func startFeed() (*feed, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	f := &feed{sources: map[string]*source{}, base: "http://" + ln.Addr().String() + "/in/"}
	srv := &http.Server{Handler: http.HandlerFunc(f.serve), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return f, nil
}

func (f *feed) add(s *source) (string, func()) {
	id := randomToken(18)
	f.mu.Lock()
	f.sources[id] = s
	f.mu.Unlock()
	return f.base + id, func() {
		f.mu.Lock()
		delete(f.sources, id)
		f.mu.Unlock()
	}
}

func (f *feed) serve(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/in/")
	f.mu.Lock()
	src := f.sources[id]
	f.mu.Unlock()
	if src == nil {
		http.NotFound(w, r)
		return
	}
	if err := src.discover(r.Context()); err != nil {
		http.Error(w, "source failed", http.StatusBadGateway)
		return
	}
	start, end := int64(0), int64(-1)
	partial := false
	if rng := r.Header.Get("Range"); rng != "" && src.ranged && src.size > 0 {
		if a, b, ok := parseRange(rng, src.size); ok {
			start, end, partial = a, b, true
		} else {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", src.size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
	}
	body, err := src.open(r.Context(), start, end)
	if err != nil {
		http.Error(w, "source failed", http.StatusBadGateway)
		return
	}
	defer body.Close()
	if src.ranged && src.size > 0 {
		if end < 0 {
			end = src.size - 1
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		if partial {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, src.size))
			w.WriteHeader(http.StatusPartialContent)
		}
	}
	_, _ = relay(w, body)
}

// parseRange reads one "bytes=a-b" range. ok false means unsatisfiable or
// unreadable; a multi-range header is treated as unreadable.
func parseRange(header string, size int64) (int64, int64, bool) {
	v := strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(v), "bytes=") || size <= 0 {
		return 0, 0, false
	}
	spec := strings.TrimSpace(v[6:])
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	first, last, _ := strings.Cut(spec, "-")
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	a, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	b := size - 1
	if last != "" {
		if b, err = strconv.ParseInt(last, 10, 64); err != nil {
			return 0, 0, false
		}
	}
	if a < 0 || b < a || a >= size {
		return 0, 0, false
	}
	if b >= size {
		b = size - 1
	}
	return a, b, true
}

// ---------------------------------------------------------------------------
// running a plan
// ---------------------------------------------------------------------------

// errBeforeFirstByte means nothing was sent: the caller may try another way.
type errBeforeFirstByte struct{ err error }

func (e *errBeforeFirstByte) Error() string { return e.err.Error() }
func (e *errBeforeFirstByte) Unwrap() error { return e.err }

type streamer struct {
	cfg  *Config
	feed *feed
}

// headerFunc writes the response head once the first bytes exist.
type headerFunc func(status int, length int64, contentRange string)

// proxy relays one source with Range support.
func (st *streamer) proxy(ctx context.Context, p *Plan, rangeHeader string, w io.Writer, head headerFunc) (int64, error) {
	src := newSource(p.Inputs[0], st.cfg.StreamChunk, st.cfg.StreamParallel)
	if err := src.discover(ctx); err != nil {
		return 0, &errBeforeFirstByte{err}
	}
	if src.size > st.cfg.MaxOutputBytes {
		return 0, &errBeforeFirstByte{ErrContentTooLarge()}
	}
	start, end := int64(0), int64(-1)
	status := http.StatusOK
	cr := ""
	if rangeHeader != "" && src.ranged && src.size > 0 {
		if a, b, ok := parseRange(rangeHeader, src.size); ok {
			start, end, status = a, b, http.StatusPartialContent
			cr = fmt.Sprintf("bytes %d-%d/%d", a, b, src.size)
		}
	}
	body, err := src.open(ctx, start, end)
	if err != nil {
		return 0, &errBeforeFirstByte{err}
	}
	defer body.Close()
	first := make([]byte, 64*1024)
	n, err := io.ReadAtLeast(body, first, 1)
	if err != nil && n == 0 {
		return 0, &errBeforeFirstByte{err}
	}
	length := int64(-1)
	if src.size > 0 {
		if end < 0 {
			end = src.size - 1
		}
		length = end - start + 1
		if !src.ranged {
			length = src.size
		}
	}
	head(status, length, cr)
	if _, err := w.Write(first[:n]); err != nil {
		return int64(n), err
	}
	copied, err := relay(w, &capReader{r: body, left: st.cfg.MaxOutputBytes - int64(n)})
	return int64(n) + copied, err
}

// relayBufs are the copy buffers of live streams. io.Copy's 32 KB means a
// write, and a flush, every 32 KB; 256 KB cuts the syscalls eightfold.
var relayBufs = sync.Pool{New: func() any { b := make([]byte, 256*1024); return &b }}

func relay(w io.Writer, r io.Reader) (int64, error) {
	bp := relayBufs.Get().(*[]byte)
	defer relayBufs.Put(bp)
	return io.CopyBuffer(w, r, *bp)
}

type capReader struct {
	r    io.Reader
	left int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, ErrContentTooLarge()
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// capWriter stops a stream the moment it passes the cap: io.CopyBuffer asks
// for 256 KB and then writes all of it, so the reader form above only notices
// one buffer late. Neither is a complete defence against a source that
// inflates after the head is out; both keep the failure close to the cap
// instead of letting it run to the disk size.
type capWriter struct {
	w    io.Writer
	left int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, ErrContentTooLarge()
	}
	if int64(len(p)) > c.left {
		n, err := c.w.Write(p[:c.left])
		if err != nil {
			return n, err
		}
		c.left = 0
		return n, ErrContentTooLarge()
	}
	n, err := c.w.Write(p)
	c.left -= int64(n)
	return n, err
}

// spoolBytes is how much of an unknown-length stream is staged in memory
// before the response head goes out. kind "ffmpeg" cannot be length-capped
// while it runs: it writes to a pipe, so it would outrun MaxOutputBytes until
// the file is complete and the cap only shows up after bytes have already been
// sent. Staging the first chunk lets the handler measure it, kill the process
// and fall back to a disk job that --max-filesize caps properly.
//
// The cap is also enforced while the rest flows (capWriter), so an inflated
// body is stopped within one 256 KB read of the limit instead of never.
//
// A source that inflates past the cap after the head is out is still a
// truncation, not an error: the client has a 200 already.
const spoolBytes = 8 * MB

// spool is the staging buffer behind spoolBytes. It never grows past limit:
// the first byte beyond it ends the copy with errSpoolFull, which is how the
// caller learns the run is too big to try streaming.
type spool struct {
	buf   bytes.Buffer
	limit int64
	over  bool
}

var errSpoolFull = errors.New("spool full")

func (s *spool) Write(p []byte) (int, error) {
	room := s.limit - int64(s.buf.Len())
	if room <= 0 {
		s.over = true
		return 0, errSpoolFull
	}
	if int64(len(p)) > room {
		n, _ := s.buf.Write(p[:room])
		s.over = true
		return n, errSpoolFull
	}
	return s.buf.Write(p)
}

// ffmpeg runs the plan's muxer or encoder and pipes its output to w.
func (st *streamer) ffmpeg(ctx context.Context, p *Plan, w io.Writer, head headerFunc) (int64, error) {
	n, err := st.ffmpegOnce(ctx, p, p.Args, len(p.Inputs), w, head)
	var early *errBeforeFirstByte
	if err != nil && errors.As(err, &early) && p.Optional >= 0 && ctx.Err() == nil {
		// subtitles or a cover that will not mux are not worth failing for
		log.Printf("stream: optional input dropped: %s", RedactLog(early.Error()))
		return st.ffmpegOnce(ctx, p, p.NoOptional, p.Optional, w, head)
	}
	return n, err
}

func (st *streamer) ffmpegOnce(ctx context.Context, p *Plan, args []string, inputs int, w io.Writer, head headerFunc) (int64, error) {
	argv := []string{st.cfg.FFmpegBin, "-nostdin", "-hide_banner", "-loglevel", "error"}
	var cleanups []func()
	defer func() {
		for _, c := range cleanups {
			c()
		}
	}()
	for i := 0; i < inputs; i++ {
		in := p.Inputs[i]
		// the URLs came out of yt-dlp, not from the visitor: re-shape them here
		// or ffmpeg's own parser gets the last word on what to fetch
		if err := ValidateMediaURL(in.URL); err != nil {
			return 0, &errBeforeFirstByte{err}
		}
		if in.Direct {
			src := newSource(in, st.cfg.StreamChunk, st.cfg.StreamParallel)
			u, done := st.feed.add(src)
			cleanups = append(cleanups, done)
			argv = append(argv, "-protocol_whitelist", "http,tcp", "-i", u)
			continue
		}
		// HLS: ffmpeg reads the playlist and its segments itself
		var hdr strings.Builder
		hdr.WriteString(headerLines(in.Headers))
		if c := cookieHeader(in.Cookies); c != "" {
			hdr.WriteString("Cookie: " + c + "\r\n")
		}
		if ua := in.Headers["User-Agent"]; ua != "" {
			argv = append(argv, "-user_agent", SanitizeHeaderValue(ua))
		}
		if hdr.Len() > 0 {
			argv = append(argv, "-headers", hdr.String())
		}
		// segments and key URIs go through the egress proxy; the loopback feed
		// inputs above stay off it, since the proxy refuses loopback by design
		argv = append(argv, ffmpegProxyArgs(st.cfg)...)
		argv = append(argv, "-protocol_whitelist", "https,http,tls,tcp,crypto,hls,httpproxy",
			"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "4",
			"-rw_timeout", "20000000", "-i", in.URL)
	}
	argv = append(argv, args...)
	argv = append(argv, "pipe:1")

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr := &limitedBuffer{buf: &bytes.Buffer{}, max: 32 * 1024}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, &errBeforeFirstByte{err}
	}
	if err := cmd.Start(); err != nil {
		return 0, &errBeforeFirstByte{err}
	}
	stop := make(chan struct{})
	defer close(stop)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		select {
		case <-ctx.Done():
			killGroup(cmd)
		case <-stop:
		}
	}()

	// stage the first chunk, then decide whether this run can be streamed at
	// all: a run that is already over the cap is killed before the head goes
	// out, so the caller can fall back to the disk path instead of handing the
	// client a 200 and a truncated file
	stage := &spool{limit: spoolBytes}
	_, spoolErr := io.Copy(stage, out)
	n := int64(stage.buf.Len())
	full := errors.Is(spoolErr, errSpoolFull)
	if n == 0 || (!full && spoolErr != nil) {
		killGroup(cmd)
		_ = cmd.Wait()
		msg := strings.TrimSpace(stderr.buf.String())
		if spoolErr == nil {
			spoolErr = errors.New("no output")
		}
		if msg != "" {
			spoolErr = fmt.Errorf("ffmpeg: %s", lastLine(msg))
		}
		return 0, &errBeforeFirstByte{spoolErr}
	}
	if n > st.cfg.MaxOutputBytes {
		killGroup(cmd)
		_ = cmd.Wait()
		return 0, &errBeforeFirstByte{ErrContentTooLarge()}
	}
	// the process is still running here: everything staged goes out, then the
	// rest follows straight from the pipe, capped
	head(http.StatusOK, -1, "")
	if _, err := w.Write(stage.buf.Bytes()); err != nil {
		killGroup(cmd)
		return n, err
	}
	left := st.cfg.MaxOutputBytes - n
	if !full {
		// the process already ended inside the spool window
		if werr := cmd.Wait(); werr != nil {
			return n, fmt.Errorf("ffmpeg ended badly: %s", lastLine(stderr.buf.String()))
		}
		return n, nil
	}
	copied, cerr := relay(&capWriter{w: w, left: left}, out)
	written := n + copied
	if cerr != nil {
		killGroup(cmd)
		_ = cmd.Wait()
		return written, cerr
	}
	if werr := cmd.Wait(); werr != nil {
		return written, fmt.Errorf("ffmpeg ended badly: %s", lastLine(stderr.buf.String()))
	}
	return written, nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return RedactLog(s)
}
