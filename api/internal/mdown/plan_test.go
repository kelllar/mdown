package mdown

import (
	"strconv"
	"strings"
	"testing"
)

// A source that already ships flac is copied, not re-encoded: the plan must
// say so, and the options must learn it so the row never claims a lossless
// copy it did not get.
func TestAudioPlanCopiesALosslessSource(t *testing.T) {
	info := &Info{Duration: 200, Formats: []Format{
		{URL: "https://x/y.flac", Ext: "flac", ACodec: "flac", VCodec: "none", Protocol: "https", Filesize: 4000000},
	}}
	o := DownloadOptions{Mode: "audio", AudioFormat: "flac"}
	p := BuildPlan(info, &o, 4320)
	if p == nil || p.Ext != "flac" {
		t.Fatalf("plan %+v", p)
	}
	if !o.AudioExact {
		t.Fatal("a lossless source must be reported as a bit-exact copy")
	}
	if !strings.Contains(strings.Join(p.Args, " "), "-c:a copy") {
		t.Fatalf("expected a stream copy, got %v", p.Args)
	}
	if !p.Exact {
		t.Fatal("a stream copy keeps the source's size")
	}
}

// A lossy source asked for flac is a real re-encode: it must not advertise an
// exact size, and it must not claim to be a lossless copy.
func TestAudioPlanReencodesLossySources(t *testing.T) {
	info := &Info{Duration: 200, Formats: []Format{
		{URL: "https://x/y.webm", Ext: "webm", ACodec: "opus", VCodec: "none", Protocol: "https"},
	}}
	o := DownloadOptions{Mode: "audio", AudioFormat: "flac", AudioBitrate: 320}
	p := BuildPlan(info, &o, 4320)
	if p == nil || p.Ext != "flac" {
		t.Fatalf("plan %+v", p)
	}
	if o.AudioExact {
		t.Fatal("an opus source is not a lossless copy")
	}
	if p.Exact {
		t.Fatal("a re-encode cannot promise the source's size")
	}
}

// wav keeps the source's rate and asks for 24-bit: forcing 44.1/16 was a
// silent downgrade for anything mastered above it.
func TestAudioPlanWavKeepsTheSourceRate(t *testing.T) {
	info := &Info{Duration: 60, Formats: []Format{
		{URL: "https://x/y.m4a", Ext: "m4a", ACodec: "mp4a.40.2", VCodec: "none", Protocol: "https"},
	}}
	o := DownloadOptions{Mode: "audio", AudioFormat: "wav"}
	p := BuildPlan(info, &o, 4320)
	args := strings.Join(p.Args, " ")
	if strings.Contains(args, "-ar 44100") {
		t.Fatalf("wav must not resample the source: %s", args)
	}
	if !strings.Contains(args, "pcm_s24le") {
		t.Fatalf("wav should be 24-bit: %s", args)
	}
}

// Only an already-flac stream can be copied into flac. ALAC and PCM are just
// as lossless, but the flac muxer rejects them, so they must be encoded --
// asking for a copy there wrote a zero-byte file.
func TestAudioPlanFlacCopiesOnlyFlacSources(t *testing.T) {
	cases := []struct {
		codec, ext string
		wantCopy   bool
	}{
		{"flac", "flac", true},
		{"alac", "m4a", false},
		{"pcm_s24le", "wav", false},
	}
	for _, c := range cases {
		info := &Info{Duration: 30, Formats: []Format{
			{URL: "https://x/y." + c.ext, Ext: c.ext, ACodec: c.codec, VCodec: "none", Protocol: "https"},
		}}
		o := DownloadOptions{Mode: "audio", AudioFormat: "flac"}
		p := BuildPlan(info, &o, 4320)
		if p == nil || p.Ext != "flac" {
			t.Fatalf("%s: plan %+v", c.codec, p)
		}
		args := strings.Join(p.Args, " ")
		gotCopy := strings.Contains(args, "-c:a copy")
		if gotCopy != c.wantCopy {
			t.Fatalf("%s: copy = %v, want %v (args: %s)", c.codec, gotCopy, c.wantCopy, args)
		}
		if !o.AudioExact {
			t.Fatalf("%s: a lossless source should still be reported lossless", c.codec)
		}
	}
}

// The bitrate is interpolated into an ffmpeg argv string. Only a positive
// number under the ceiling may reach it, whatever the JSON claimed.
func TestAudioPlanBitrateIsBounded(t *testing.T) {
	info := &Info{Duration: 10, Formats: []Format{
		{URL: "https://x/y.webm", Ext: "webm", ACodec: "opus", VCodec: "none", Protocol: "https"},
	}}
	for _, br := range []int{0, -1, 128, 320, 321, 100000} {
		o := DownloadOptions{Mode: "audio", AudioFormat: "mp3", AudioBitrate: br}
		p := BuildPlan(info, &o, 4320)
		if p == nil {
			t.Fatalf("br %d: no plan", br)
		}
		// the value after -b:a is the only one that reaches the encoder
		var got string
		for i, a := range p.Args {
			if a == "-b:a" && i+1 < len(p.Args) {
				got = p.Args[i+1]
			}
		}
		if got == "" {
			t.Fatalf("br %d: no -b:a in %v", br, p.Args)
		}
		n, err := strconv.Atoi(strings.TrimSuffix(got, "k"))
		if err != nil || n < 1 || n > 320 {
			t.Fatalf("br %d produced %q, outside 1..320", br, got)
		}
	}
}

// The lossless verdict is set on the options by BuildPlan and read back out of
// Tunnel.Opts by the response. If anything in that chain copies the struct
// early, "lossless" silently becomes false for a source that was a real copy.
func TestTunnelKeepsTheLosslessVerdict(t *testing.T) {
	info := &Info{Duration: 30, Formats: []Format{
		{URL: "https://x/y.flac", Ext: "flac", ACodec: "flac", VCodec: "none", Protocol: "https", Filesize: 300000},
	}}
	o := DownloadOptions{Mode: "audio", AudioFormat: "flac"}
	plan := BuildPlan(info, &o, 4320)
	if plan == nil {
		t.Fatal("no plan")
	}
	// exactly how jobs.go stores it
	tunnel := &Tunnel{Opts: o, Plan: plan}
	if !tunnel.Opts.AudioExact {
		t.Fatal("the flac source's lossless verdict was lost on the way to the tunnel")
	}
}

// "opus" is no longer advertised, but an older client that still sends it must
// get opus in an ogg, not a silent re-encode to mp3.
func TestAudioPlanLegacyOpusStillMeansOpus(t *testing.T) {
	info := &Info{Duration: 30, Formats: []Format{
		{URL: "https://x/y.webm", Ext: "webm", ACodec: "opus", VCodec: "none", Protocol: "https"},
	}}
	o := DownloadOptions{Mode: "audio", AudioFormat: "opus", AudioBitrate: 320}
	p := BuildPlan(info, &o, 4320)
	if p == nil {
		t.Fatal("no plan for a legacy opus request")
	}
	args := strings.Join(p.Args, " ")
	if strings.Contains(args, "libmp3lame") {
		t.Fatalf("a legacy opus request was silently turned into mp3: %s", args)
	}
	if !strings.Contains(args, "libopus") || p.Ext != "ogg" {
		t.Fatalf("want opus in ogg, got ext=%s args=%s", p.Ext, args)
	}
	if !strings.Contains(args, "256k") {
		t.Fatalf("opus should be capped at 256: %s", args)
	}
}

// The request normaliser is where audioFormat is decided: everything downstream
// reads DownloadOptions.AudioFormat, so a legacy "opus" has to survive here or
// the plan-level handling never runs. This is the bug that shipped in between.
func TestOptionsKeepsLegacyOpusAsOgg(t *testing.T) {
	s := &Server{cfg: &Config{MaxHeight: 4320}}
	o := s.options(map[string]any{"downloadMode": "audio", "audioFormat": "opus"})
	if o.AudioFormat != "ogg" {
		t.Fatalf("legacy opus became %q at the request layer", o.AudioFormat)
	}
	if got := s.options(map[string]any{"audioFormat": "nonsense"}).AudioFormat; got != "mp3" {
		t.Fatalf("an unknown format should fall back to mp3, got %q", got)
	}
	if got := s.options(map[string]any{"audioFormat": "flac"}).AudioFormat; got != "flac" {
		t.Fatalf("flac should pass through, got %q", got)
	}
}
