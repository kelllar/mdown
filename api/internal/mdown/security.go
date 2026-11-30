package mdown

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

const maxURLLength = 2048

var blockedSuffixes = []string{
	".local", ".localdomain", ".localhost", ".internal", ".intranet",
	".lan", ".home", ".corp", ".test", ".example", ".invalid",
}

var blockedPrefixes = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
	"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
	"224.0.0.0/4", "240.0.0.0/4",
	"::/128", "::1/128", "fc00::/7", "fe80::/10", "ff00::/8", "2001:db8::/32",
	"64:ff9b::/96", "2002::/16",
)

func mustPrefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// IsBlockedIP is true for any address that must never be dialled: private,
// loopback, link-local (the cloud metadata address), multicast, reserved.
func IsBlockedIP(raw string) bool {
	addr, err := netip.ParseAddr(strings.Trim(raw, "[]"))
	if err != nil {
		return true
	}
	return isBlockedAddr(addr)
}

func isBlockedAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// Resolver is swapped out by tests.
var Resolver = func(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}

var allDigits = regexp.MustCompile(`^[0-9]+$`)

// ValidateURL returns a normalised http(s) URL on a public host, or an error.
func ValidateURL(raw string, checkDNS bool) (string, error) {
	candidate := strings.TrimSpace(raw)
	if candidate == "" {
		return "", ErrURLMissing()
	}
	if len(candidate) > maxURLLength {
		return "", ErrURLInvalid("url too long")
	}
	for _, r := range candidate {
		if r < 0x20 || r == 0x7f {
			return "", ErrURLInvalid("control character in url")
		}
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return "", ErrURLInvalid("unparseable url")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", ErrURLInvalid("scheme must be http or https")
	}
	if u.User != nil {
		return "", ErrURLInvalid("credentials in url")
	}
	hostname := u.Hostname()
	if hostname == "" {
		return "", ErrURLInvalid("missing hostname")
	}
	host := strings.ToLower(strings.TrimRight(strings.TrimSpace(hostname), "."))
	if host == "" {
		return "", ErrURLInvalid("empty hostname")
	}
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	} else if _, ipErr := netip.ParseAddr(host); ipErr != nil {
		return "", ErrURLInvalid("invalid hostname")
	}
	if len(host) > 253 {
		return "", ErrURLInvalid("hostname too long")
	}
	for _, suffix := range blockedSuffixes {
		if strings.HasSuffix(host, suffix) || host == strings.TrimPrefix(suffix, ".") {
			return "", ErrURLInvalid("hostname is not public")
		}
	}
	if host == "localhost" {
		return "", ErrURLInvalid("hostname is not public")
	}
	port := 0
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return "", ErrURLInvalid("invalid port")
		}
		port = n
	}
	if port != 0 && port != 80 && port != 443 {
		return "", ErrURLInvalid("port not allowed")
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if isBlockedAddr(addr) {
			return "", ErrURLInvalid("address is not public")
		}
	} else {
		labels := strings.Split(host, ".")
		numeric := true
		for _, l := range labels {
			if !allDigits.MatchString(l) {
				numeric = false
				break
			}
		}
		// "127.1", "017700000001": an address spelling, never a domain
		if numeric {
			return "", ErrURLInvalid("address is not public")
		}
		if checkDNS {
			if !strings.Contains(host, ".") {
				return "", ErrURLInvalid("hostname is not public")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			addrs, err := Resolver(ctx, host)
			cancel()
			if err != nil || len(addrs) == 0 {
				return "", ErrURLInvalid("hostname does not resolve")
			}
			for _, a := range addrs {
				if IsBlockedIP(a) {
					return "", ErrURLInvalid("address is not public")
				}
			}
		}
	}

	netloc := host
	if strings.Contains(host, ":") {
		netloc = "[" + host + "]"
	}
	if port != 0 && !((scheme == "http" && port == 80) || (scheme == "https" && port == 443)) {
		netloc += ":" + strconv.Itoa(port)
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	out := scheme + "://" + netloc + path
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out, nil
}

// safeDialer refuses to connect to a non-public address at connect time, which
// also closes DNS rebinding for every request this process makes itself.
var safeDialer = &net.Dialer{
	Timeout:   10 * time.Second,
	KeepAlive: 30 * time.Second,
	Control: func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if IsBlockedIP(host) {
			return errors.New("refusing to dial a non-public address")
		}
		return nil
	},
}

// AllowPrivateDial is for tests that serve media from 127.0.0.1.
var AllowPrivateDial = false

func dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if AllowPrivateDial {
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, address)
	}
	return safeDialer.DialContext(ctx, network, address)
}

// dialTLSContext is dialContext plus the TLS handshake, for the transport's
// own TLS path.
func dialTLSContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := dialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		conn.Close()
		return nil, err
	}
	tlsConn := tls.Client(conn, &tls.Config{ServerName: host, NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12})
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := tlsConn.HandshakeContext(hctx); err != nil {
		conn.Close()
		return nil, err
	}
	return tlsConn, nil
}

// upstreamClient fetches from sources. No redirect limit beyond Go's ten; the
// dialer re-checks every hop. DialTLSContext is set as well: HTTP/2 with a
// TLS client hello sends the name in the handshake, so a transport that dials
// TLS on its own would otherwise skip the address check for every https CDN.
var upstreamClient = &http.Client{
	Transport: &http.Transport{
		DialContext:           dialContext,
		DialTLSContext:        dialTLSContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		ExpectContinueTimeout: time.Second,
	},
}

var shorteners = map[string]bool{
	"on.soundcloud.com": true, "soundcloud.app.goo.gl": true, "bit.ly": true,
	"t.co": true, "tinyurl.com": true, "goo.gl": true, "snd.sc": true, "fb.me": true,
}

// ResolveShortener follows a share link one HEAD request deep. Any failure
// returns the input unchanged.
func ResolveShortener(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !shorteners[strings.ToLower(u.Hostname())] {
		return raw
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, raw, nil)
	if err != nil {
		return raw
	}
	req.Header.Set("User-Agent", "mdown/2.0 (+https://mdown.cc)")
	req.Header.Set("Accept", "*/*")
	res, err := upstreamClient.Do(req)
	if err != nil {
		return raw
	}
	res.Body.Close()
	if final := res.Request.URL.String(); final != "" && final != raw {
		return final
	}
	return raw
}

var (
	controlRE   = regexp.MustCompile(`[\x00-\x1f\x7f]`)
	reservedRE  = regexp.MustCompile(`[\\/:*?"<>|]`)
	spaceRE     = regexp.MustCompile(`\s+`)
	extRE       = regexp.MustCompile(`^[a-z0-9]{1,8}$`)
	tunnelLogRE = regexp.MustCompile(`/tunnel/[A-Za-z0-9_\-]{4,}`)
	urlLogRE    = regexp.MustCompile(`https?://[^\s"'<>]+`)
	queryLogRE  = regexp.MustCompile(`\?[^ "]+`)
)

// SafeFilename builds a display file name: no separators, no control
// characters, at most 110 characters before the extension.
func SafeFilename(title, extension string) string {
	ext := strings.ToLower(strings.TrimPrefix(extension, "."))
	if !extRE.MatchString(ext) {
		ext = "bin"
	}
	name := controlRE.ReplaceAllString(title, "")
	name = norm.NFC.String(name)
	name = reservedRE.ReplaceAllString(name, "-")
	name = spaceRE.ReplaceAllString(name, " ")
	name = strings.Trim(name, " .-")
	if name == "" {
		name = "download"
	}
	if r := []rune(name); len(r) > 110 {
		name = strings.TrimRight(string(r[:110]), " .-")
	}
	return name + "." + ext
}

// HeaderSafe strips anything that could end a response header.
func HeaderSafe(v string) string {
	return controlRE.ReplaceAllString(v, "")
}

// RedactLog removes tunnel tokens, query strings and links from a log line.
func RedactLog(v string) string {
	v = queryLogRE.ReplaceAllString(v, "")
	v = tunnelLogRE.ReplaceAllString(v, "/tunnel/[redacted]")
	return urlLogRE.ReplaceAllString(v, "[url]")
}

// ErrBadMediaURL labels a URL that reached the fetch layer unsanitised.
func ErrBadMediaURL(reason string) error {
	return ErrURLInvalid("media url " + reason)
}

// ValidateMediaURL is the cheap re-check for a URL that arrives from yt-dlp
// rather than from a visitor: formats, thumbnails, subtitle tracks and every
// redirect hop. It does not resolve DNS (the dialer does that at connect
// time), but it does insist on the shapes the fetch paths depend on: an
// http(s) scheme, a host, no whitespace, no backslash, no credentials. A
// backslash matters because ffmpeg's own URL parser treats it as a separator,
// so "https://evil.example/\@127.0.0.1/" is one URL to Go and another to the
// protocols it hands to ffmpeg.
func ValidateMediaURL(raw string) error {
	if raw == "" {
		return ErrBadMediaURL("is empty")
	}
	if len(raw) > maxURLLength {
		return ErrBadMediaURL("is too long")
	}
	for _, r := range raw {
		if r <= 0x20 || r >= 0x7f {
			return ErrBadMediaURL("has whitespace or a control character")
		}
	}
	if strings.ContainsRune(raw, '\\') {
		return ErrBadMediaURL("contains a backslash")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ErrBadMediaURL("cannot be parsed")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ErrBadMediaURL("is not http or https")
	}
	if u.Hostname() == "" {
		return ErrBadMediaURL("has no host")
	}
	if u.User != nil {
		// Go keeps "u:p@" and sends it as basic auth; ffmpeg's own parser
		// splits on '@' differently and can end up fetching another host
		return ErrBadMediaURL("carries credentials")
	}
	// a fragment is never sent to the server, and yt-dlp URLs that carry one
	// only confuse the range arithmetic
	if u.Fragment != "" {
		u.Fragment = ""
		if u.String() == "" {
			return ErrBadMediaURL("cannot be parsed")
		}
	}
	return nil
}

// maxHeaderValue is the longest upstream header value this process will keep
// from yt-dlp. Real ones (a Referer, a signed query, a session cookie) are far
// below it; a hostile bag is not.
const maxHeaderValue = 4096

// SanitizeHeaderValue makes one header value safe to put on a request and safe
// to paste into ffmpeg's -headers string, which is CRLF separated: a value
// carrying a newline would otherwise inject a header of its own.
func SanitizeHeaderValue(v string) string {
	v = controlRE.ReplaceAllString(v, "")
	if len(v) > maxHeaderValue {
		v = v[:maxHeaderValue]
	}
	return v
}

// validHeaderName reports whether k is an RFC 7230 token, so a hostile map
// cannot smuggle a separator into a header name.
func validHeaderName(k string) bool {
	if k == "" || len(k) > 64 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// headerSet copies an upstream header bag onto a request with each value made
// safe, skipping names ffmpeg and net/http would misread.
func headerSet(dst http.Header, src map[string]string) {
	for k, v := range src {
		if !validHeaderName(k) {
			continue
		}
		switch strings.ToLower(k) {
		case "accept-encoding", "range", "connection", "content-length", "host", "transfer-encoding":
			continue
		}
		dst.Set(k, SanitizeHeaderValue(v))
	}
}

// headerLines renders a header bag as the CRLF lines ffmpeg's -headers takes.
// User-Agent and Accept-Encoding are left out: ffmpeg sets the first itself
// and must not be told to stop decoding the second.
func headerLines(src map[string]string) string {
	var b strings.Builder
	for _, k := range sortedHeaderNames(src) {
		switch strings.ToLower(k) {
		case "user-agent", "accept-encoding", "host", "content-length":
			continue
		}
		b.WriteString(SanitizeHeaderValue(k))
		b.WriteString(": ")
		b.WriteString(SanitizeHeaderValue(src[k]))
		b.WriteString("\r\n")
	}
	return b.String()
}

func sortedHeaderNames(src map[string]string) []string {
	names := make([]string, 0, len(src))
	for k := range src {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// SafeLogField is a log value with the line breaks and quoting taken out, so a
// crafted Origin header cannot start a fake log line.
func SafeLogField(v string) string {
	v = controlRE.ReplaceAllString(v, " ")
	if len(v) > 120 {
		v = v[:120]
	}
	return strconv.Quote(v)
}

// normalizeBoardText makes one line of printable text.
func normalizeBoardText(raw string, max int) (string, error) {
	var b strings.Builder
	for _, r := range raw {
		if unicode.IsPrint(r) || r == ' ' {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	text := strings.TrimSpace(spaceRE.ReplaceAllString(b.String(), " "))
	if len([]rune(text)) < 3 {
		return "", errors.New("a few words, please")
	}
	if r := []rune(text); len(r) > max {
		text = strings.TrimRight(string(r[:max]), " ")
	}
	return text, nil
}
