package mdown

import (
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
