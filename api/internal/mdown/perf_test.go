package mdown

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"testing"
	"time"
)

// bigInfoJSON is shaped like a YouTube probe of a few minutes: 48 formats,
// some with fragment lists, and the long automatic_captions table that makes
// up most of the real thing (about 650 KB).
func bigInfoJSON() []byte {
	formats := []map[string]any{}
	for i := 0; i < 48; i++ {
		f := map[string]any{
			"format_id": fmt.Sprint(100 + i), "ext": "mp4", "vcodec": "avc1.64001F", "acodec": "none",
			"height": float64(144 * (1 + i%8)), "width": float64(256 * (1 + i%8)), "tbr": 1234.5, "fps": 30,
			"filesize": float64(1000000 + i), "protocol": "https", "format_note": "720p",
			"url":                fmt.Sprintf("https://rr1---sn-abc.googlevideo.com/videoplayback?expire=1&id=%d&%0200d", i, 0),
			"http_headers":       map[string]any{"User-Agent": "Mozilla/5.0", "Accept": "*/*"},
			"downloader_options": map[string]any{"http_chunk_size": 10485760},
		}
		if i%6 == 0 {
			frags := []map[string]any{}
			for k := 0; k < 60; k++ {
				frags = append(frags, map[string]any{"url": fmt.Sprintf("https://x/%d", k), "duration": 5.0})
			}
			f["fragments"] = frags
			f["protocol"] = "m3u8_native"
		}
		formats = append(formats, f)
	}
	captions := map[string]any{}
	for l := 0; l < 150; l++ {
		list := []map[string]any{}
		for _, ext := range []string{"json3", "srv1", "srv2", "srv3", "ttml", "srt", "vtt"} {
			list = append(list, map[string]any{"ext": ext, "name": "Language",
				"url": fmt.Sprintf("https://www.youtube.com/api/timedtext?v=x&lang=l%d&fmt=%s&%0300d", l, ext, 0)})
		}
		captions[fmt.Sprintf("l%d", l)] = list
	}
	doc := map[string]any{
		"id": "x", "title": "Title", "uploader": "Up", "duration": 212.0, "extractor_key": "Youtube",
		"webpage_url": "https://www.youtube.com/watch?v=x", "thumbnail": "https://i.ytimg.com/x.jpg",
		"formats": formats, "automatic_captions": captions,
		"subtitles":   map[string]any{"en": []map[string]any{{"ext": "vtt", "url": "https://x/en.vtt"}}},
		"description": fmt.Sprintf("%05000d", 0),
	}
	raw, _ := json.Marshal(doc)
	return raw
}

func BenchmarkParseInfo(b *testing.B) {
	raw := bigInfoJSON()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := ParseInfo(raw, "https://www.youtube.com/watch?v=x"); err != nil {
			b.Fatal(err)
		}
	}
}

// the typed parser must read what the map-based one read
func TestParseInfoMatchesReference(t *testing.T) {
	docs := [][]byte{
		bigInfoJSON(),
		[]byte(`{"_type":"playlist","title":"P","entries":[null,"x",{"url":"https://a/1","title":"one","thumbnails":[{"url":"t0"},{"url":"t1"}]},{"webpage_url":"https://a/2","url":"u","thumbnail":"th"},{"title":"no url"}]}`),
		[]byte(`{"id":7,"title":12.50,"channel":"C","duration":"61.5","height":"720","width":-3,"is_live":"true","was_live":true,"extractor":"x",
			"thumbnails":[{"url":"a"},5],
			"formats":[5,{"format_id":1,"height":"480","vcodec":"vp9","acodec":"none","fragments":[],"filesize":"123","http_headers":{"A":1,"B":"b"},"downloader_options":{"http_chunk_size":"77"}},
				{"acodec":"","vcodec":""},{"acodec":"mp4a","fragments":[{"u":1}],"downloader_options":5,"http_headers":[]}],
			"subtitles":{"EN":[{"ext":"vtt","url":"https://s/1"},{"ext":"srt"}],"en":[{"ext":"srt","url":"https://s/2"}],"de":"nope","fr":null}}`),
		[]byte(`{"_type":"playlist","entries":[]}`),
		[]byte(`[1,2]`),
		[]byte(`null`),
	}
	for i, raw := range docs {
		want, werr := parseInfoReference(raw, "https://link")
		got, gerr := ParseInfo(raw, "https://link")
		if (werr == nil) != (gerr == nil) {
			t.Fatalf("doc %d: errors differ: %v vs %v", i, werr, gerr)
		}
		if werr != nil {
			continue
		}
		want.At, got.At = time.Time{}, time.Time{}
		for _, info := range []*Info{want, got} {
			for k := range info.Subtitles {
				sort.Slice(info.Subtitles[k], func(a, b int) bool { return info.Subtitles[k][a].URL < info.Subtitles[k][b].URL })
			}
			if len(info.Formats) == 0 {
				info.Formats = nil
			}
		}
		if !reflect.DeepEqual(want, got) {
			wj, _ := json.MarshalIndent(want, "", " ")
			gj, _ := json.MarshalIndent(got, "", " ")
			t.Fatalf("doc %d differs:\nwant %s\ngot  %s", i, wj, gj)
		}
	}
}

// BenchmarkSourceRead reads 64 MB from a local host through the ranged
// reader, the way a proxy stream does.
func BenchmarkSourceRead(b *testing.B) {
	AllowPrivateDial = true
	b.Cleanup(func() { AllowPrivateDial = false })
	payload := make([]byte, 64*MB)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.bin", time.Time{}, bytes.NewReader(payload))
	}))
	b.Cleanup(ts.Close)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		src := newSource(Input{URL: ts.URL, Size: int64(len(payload))}, 4*MB, 4)
		body, err := src.open(context.Background(), 0, -1)
		if err != nil {
			b.Fatal(err)
		}
		n, err := relay(io.Discard, body)
		body.Close()
		if err != nil || n != int64(len(payload)) {
			b.Fatal(n, err)
		}
	}
}
