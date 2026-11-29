package mdown

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// parseInfoReference is the map-based parser ParseInfo replaced. It stays
// here so a test can hold the typed one to the same answers.
func parseInfoReference(raw []byte, link string) (*Info, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, &EngineError{Msg: "metadata was not valid json"}
	}
	if refS(doc["_type"]) == "playlist" {
		if list, _ := doc["entries"].([]any); len(list) == 0 {
			return nil, &EngineError{Msg: "playlist came back empty"}
		}
	}
	info := &Info{
		ID:         refS(doc["id"]),
		Title:      refS(doc["title"]),
		Uploader:   firstNonEmpty(refS(doc["uploader"]), refS(doc["channel"])),
		Thumbnail:  refThumbOf(doc),
		Duration:   refNum(doc["duration"]),
		Height:     refNum(doc["height"]),
		Width:      refNum(doc["width"]),
		IsLive:     refTruthy(doc["is_live"]) || refTruthy(doc["was_live"]),
		Ext:        refS(doc["ext"]),
		Extractor:  firstNonEmpty(refS(doc["extractor_key"]), refS(doc["extractor"])),
		WebpageURL: firstNonEmpty(refS(doc["webpage_url"]), link),
		Subtitles:  map[string][]Subtitle{},
		At:         time.Now(),
	}
	if list, ok := doc["entries"].([]any); ok {
		for _, raw := range list {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			u := firstNonEmpty(refS(entry["webpage_url"]), refS(entry["url"]))
			if u == "" {
				continue
			}
			info.Entries = append(info.Entries, Entry{URL: u, Title: refS(entry["title"]), Thumb: refThumbOf(entry)})
			if len(info.Entries) >= MaxPlaylistEntries {
				break
			}
		}
	}
	if list, ok := doc["formats"].([]any); ok {
		for _, raw := range list {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			f := Format{
				FormatID: refS(m["format_id"]), Ext: refS(m["ext"]),
				Height: refNum(m["height"]), Width: refNum(m["width"]),
				VCodec: refS(m["vcodec"]), ACodec: refS(m["acodec"]),
				Filesize: refNum(m["filesize"]), FilesizeApprox: refNum(m["filesize_approx"]),
				TBR: refNum(m["tbr"]), ABR: refNum(m["abr"]), VBR: refNum(m["vbr"]), FPS: refNum(m["fps"]),
				URL: refS(m["url"]), Protocol: refS(m["protocol"]), Cookies: refS(m["cookies"]),
				Language: refS(m["language"]), FormatNote: refS(m["format_note"]), Container: refS(m["container"]),
			}
			if f.Height == 0 && f.ACodec == "" && f.VCodec == "" {
				continue
			}
			if h, ok := m["http_headers"].(map[string]any); ok {
				f.HTTPHeaders = map[string]string{}
				for k, v := range h {
					f.HTTPHeaders[k] = refS(v)
				}
			}
			if fr, ok := m["fragments"].([]any); ok && len(fr) > 0 {
				f.HasFragments = true
			}
			if d, ok := m["downloader_options"].(map[string]any); ok {
				f.ChunkSize = int64(refNum(d["http_chunk_size"]))
			}
			info.Formats = append(info.Formats, f)
		}
	}
	if subs, ok := doc["subtitles"].(map[string]any); ok {
		for lang, raw := range subs {
			list, _ := raw.([]any)
			for _, item := range list {
				m, _ := item.(map[string]any)
				if m == nil || refS(m["url"]) == "" {
					continue
				}
				info.Subtitles[strings.ToLower(lang)] = append(info.Subtitles[strings.ToLower(lang)],
					Subtitle{Ext: refS(m["ext"]), URL: refS(m["url"])})
			}
		}
	}
	return info, nil
}

func refThumbOf(m map[string]any) string {
	if t := refS(m["thumbnail"]); t != "" {
		return t
	}
	if list, ok := m["thumbnails"].([]any); ok && len(list) > 0 {
		if last, ok := list[len(list)-1].(map[string]any); ok {
			return refS(last["url"])
		}
	}
	return ""
}
func refS(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func refNum(v any) float64 {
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

func refTruthy(v any) bool {
	b, ok := v.(bool)
	return ok && b
}
