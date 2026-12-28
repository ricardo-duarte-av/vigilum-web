package sanitize

import (
	"bytes"
	"strings"

	"golang.org/x/net/html"
)

// RewriteMedia rewrites audio and video sources in already-sanitized HTML
// (audio/video src and their source elements) with fn, so players fetch
// them through Vigilum. A source fn refuses ("") is removed. Unchanged
// markup is copied byte for byte.
func RewriteMedia(content string, fn func(raw string) string) string {
	if fn == nil || content == "" {
		return content
	}
	var out bytes.Buffer
	out.Grow(len(content) + len(content)/8)
	z := html.NewTokenizer(strings.NewReader(content))
	depth := 0 // inside audio or video
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return out.String()
		}
		raw := z.Raw()
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken && tt != html.EndTagToken {
			out.Write(raw)
			continue
		}
		tok := z.Token()
		media := tok.Data == "audio" || tok.Data == "video"
		if tt == html.EndTagToken {
			if media && depth > 0 {
				depth--
			}
			out.Write(raw)
			continue
		}
		if media && tt == html.StartTagToken {
			depth++
		}
		if !media && (tok.Data != "source" || depth == 0) {
			out.Write(raw)
			continue
		}
		changed := false
		attrs := tok.Attr[:0]
		for _, a := range tok.Attr {
			if a.Key == "src" && a.Namespace == "" {
				changed = true
				if a.Val = fn(a.Val); a.Val == "" {
					continue
				}
			}
			attrs = append(attrs, a)
		}
		tok.Attr = attrs
		if changed {
			out.WriteString(tok.String())
		} else {
			out.Write(raw)
		}
	}
}
