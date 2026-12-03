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
