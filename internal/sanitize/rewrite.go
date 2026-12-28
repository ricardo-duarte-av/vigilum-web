package sanitize

import (
	"bytes"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// ImageURLFunc maps an image URL to the one to show, for a display width in
// pixels (0: original size).
type ImageURLFunc func(raw string, width int) string

// contentWidth is the width article images are requested at.
const contentWidth = 1280

// RewriteImages rewrites image references in already-sanitized HTML: img
// src/srcset, picture source srcset and video posters. Video and audio
// sources are left alone. Unchanged markup is copied byte for byte.
func RewriteImages(content string, fn ImageURLFunc) string {
	if fn == nil || content == "" {
		return content
	}
	var out bytes.Buffer
	out.Grow(len(content) + len(content)/4)
	z := html.NewTokenizer(strings.NewReader(content))
	pictureDepth := 0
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
		if tt == html.EndTagToken {
			if tok.Data == "picture" && pictureDepth > 0 {
				pictureDepth--
			}
			out.Write(raw)
			continue
		}
		changed := false
		switch tok.Data {
		case "picture":
			if tt == html.StartTagToken {
				pictureDepth++
			}
		case "img":
			changed = rewriteAttrs(tok.Attr, fn, "src", "srcset")
		case "source":
			if pictureDepth > 0 {
				changed = rewriteAttrs(tok.Attr, fn, "src", "srcset")
			}
		case "video":
			changed = rewriteAttrs(tok.Attr, fn, "poster")
		}
		if changed {
			out.WriteString(tok.String())
		} else {
			out.Write(raw)
		}
	}
}

func rewriteAttrs(attrs []html.Attribute, fn ImageURLFunc, names ...string) bool {
	changed := false
	for i, a := range attrs {
		for _, n := range names {
			if a.Key != n || a.Namespace != "" {
				continue
			}
			var v string
			if n == "srcset" {
				v = rewriteSrcset(a.Val, fn)
			} else {
				v = fn(a.Val, contentWidth)
			}
			if v != a.Val {
				attrs[i].Val = v
				changed = true
			}
		}
	}
	return changed
}

// rewriteSrcset rewrites each candidate; "800w" descriptors pick the width.
// Candidates fn refuses are dropped.
func rewriteSrcset(srcset string, fn ImageURLFunc) string {
	var out []string
	for _, p := range strings.Split(srcset, ",") {
		fields := strings.Fields(p)
		if len(fields) == 0 {
			continue
		}
		width := contentWidth
		if len(fields) > 1 && strings.HasSuffix(fields[1], "w") {
			if n, err := strconv.Atoi(strings.TrimSuffix(fields[1], "w")); err == nil && n > 0 {
				width = n
			}
		}
		u := fn(fields[0], width)
		if u == "" {
			continue
		}
		fields[0] = u
		out = append(out, strings.Join(fields, " "))
	}
	return strings.Join(out, ", ")
}

// ImageSources returns up to limit distinct img src URLs in content.
func ImageSources(content string, limit int) []string {
	var out []string
	seen := map[string]bool{}
	z := html.NewTokenizer(strings.NewReader(content))
	for len(out) < limit {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		name, hasAttr := z.TagName()
		if string(name) != "img" || !hasAttr {
			continue
		}
		for {
			k, v, more := z.TagAttr()
			if string(k) == "src" && len(v) > 0 && !seen[string(v)] {
				seen[string(v)] = true
				out = append(out, string(v))
			}
			if !more {
				break
			}
		}
	}
	return out
}
