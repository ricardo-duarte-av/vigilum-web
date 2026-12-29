// Package sanitize turns untrusted feed HTML into safe HTML for display,
// keeping images, video, audio and allow-listed embeds.
package sanitize

import (
	"bytes"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/microcosm-cc/bluemonday"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var (
	policy = newPolicy()
	strip  = bluemonday.StrictPolicy()

	// Embeds allowed after rewriting (YouTube is moved to youtube-nocookie).
	iframeAllowed = regexp.MustCompile(`^https://(www\.youtube-nocookie\.com/embed/|player\.vimeo\.com/video/)[^\s"']*$`)
	spaces        = regexp.MustCompile(`\s+`)
	// blockTags end a line of text: stripping them leaves a space.
	blockTags = regexp.MustCompile(`(?i)</?(p|div|br|li|ul|ol|dt|dd|h[1-6]|tr|td|th|blockquote|pre|figure|figcaption|section|article|hr)\b[^>]*>`)
)

func newPolicy() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.AllowURLSchemes("http", "https", "mailto")
	p.RequireParseableURLs(true)
	p.AddTargetBlankToFullyQualifiedLinks(true)
	p.RequireNoReferrerOnLinks(true)
	p.RequireNoFollowOnLinks(true)

	p.AllowElements("picture", "figure", "figcaption", "video", "audio", "source", "track", "iframe")
	p.AllowAttrs("srcset", "sizes").OnElements("img", "source")
	p.AllowAttrs("loading").Matching(regexp.MustCompile(`^lazy$`)).OnElements("img", "iframe")
	p.AllowAttrs("decoding").Matching(regexp.MustCompile(`^async$`)).OnElements("img")
	p.AllowAttrs("referrerpolicy").Matching(regexp.MustCompile(`^no-referrer$`)).OnElements("img", "iframe", "video", "audio")
	p.AllowAttrs("src", "type", "media").OnElements("source")
	p.AllowAttrs("src", "poster", "controls", "width", "height", "preload", "loop", "muted", "playsinline").OnElements("video")
	p.AllowAttrs("src", "controls", "preload", "loop").OnElements("audio")
	p.AllowAttrs("src", "kind", "srclang", "label", "default").OnElements("track")
	p.AllowAttrs("src").Matching(iframeAllowed).OnElements("iframe")
	p.AllowAttrs("width", "height", "title", "allowfullscreen").OnElements("iframe")
	p.RequireSandboxOnIFrame(bluemonday.SandboxAllowScripts, bluemonday.SandboxAllowSameOrigin,
		bluemonday.SandboxAllowPopups, bluemonday.SandboxAllowPresentation)
	return p
}

// Result is cleaned content plus what lists and cards need.
type Result struct {
	HTML       string // safe HTML
	Text       string // plain-text excerpt
	FirstImage string // absolute URL of the first image, if any
}

// Clean sanitizes raw HTML. base resolves relative URLs (may be nil).
func Clean(raw string, base *url.URL) Result {
	prepared, firstImage := prepare(raw, base)
	safe := policy.Sanitize(prepared)
	return Result{HTML: strings.TrimSpace(safe), Text: Excerpt(safe, 300), FirstImage: firstImage}
}

// Text strips all markup from s and collapses whitespace.
func Text(s string) string {
	s = blockTags.ReplaceAllString(s, " ")
	return strings.TrimSpace(spaces.ReplaceAllString(html.UnescapeString(strip.Sanitize(s)), " "))
}

// Excerpt is Text cut to at most n characters on a word boundary.
func Excerpt(s string, n int) string {
	t := Text(s)
	if utf8.RuneCountInString(t) <= n {
		return t
	}
	r := []rune(t)[:n]
	if i := strings.LastIndexByte(string(r), ' '); i > n/2 {
		return string(r)[:i] + "…"
	}
	return string(r) + "…"
}

// prepare resolves relative URLs, adds lazy loading and no-referrer to
// media, moves YouTube embeds to youtube-nocookie and replaces other embeds
// with a link. It returns the rewritten HTML and the first image URL.
func prepare(raw string, base *url.URL) (string, string) {
	nodes, err := html.ParseFragment(strings.NewReader(raw), &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body})
	if err != nil {
		return raw, ""
	}
	var firstImage string
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode {
				rewrite(c, base)
				switch c.DataAtom {
				case atom.Img:
					if firstImage == "" {
						firstImage = attr(c, "src")
					}
				case atom.Iframe:
					if !iframeAllowed.MatchString(attr(c, "src")) {
						replaceWithLink(c, attr(c, "src"))
					}
				case atom.Script, atom.Style, atom.Noscript:
					n.RemoveChild(c)
					c = next
					continue
				}
				walk(c)
			}
			c = next
		}
	}
	var buf bytes.Buffer
	for _, n := range nodes {
		if n.Type == html.ElementNode {
			wrapper := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
			wrapper.AppendChild(n)
			walk(wrapper)
			for c := wrapper.FirstChild; c != nil; c = c.NextSibling {
				_ = html.Render(&buf, c)
			}
			continue
		}
		_ = html.Render(&buf, n)
	}
	return buf.String(), firstImage
}

var urlAttrs = map[string]bool{"href": true, "src": true, "poster": true}

func rewrite(n *html.Node, base *url.URL) {
	for i, a := range n.Attr {
		switch {
		case urlAttrs[a.Key]:
			n.Attr[i].Val = resolve(base, a.Val)
		case a.Key == "srcset":
			n.Attr[i].Val = resolveSrcset(base, a.Val)
		}
	}
	switch n.DataAtom {
	case atom.Img:
		setAttr(n, "loading", "lazy")
		setAttr(n, "decoding", "async")
		setAttr(n, "referrerpolicy", "no-referrer")
	case atom.Video, atom.Audio:
		delAttr(n, "autoplay")
		setAttr(n, "controls", "")
		setAttr(n, "preload", "metadata")
		setAttr(n, "referrerpolicy", "no-referrer")
	case atom.Iframe:
		if src := attr(n, "src"); strings.HasPrefix(src, "https://www.youtube.com/embed/") || strings.HasPrefix(src, "https://youtube.com/embed/") {
			setAttr(n, "src", "https://www.youtube-nocookie.com/embed/"+src[strings.Index(src, "/embed/")+len("/embed/"):])
		}
		setAttr(n, "loading", "lazy")
		setAttr(n, "referrerpolicy", "no-referrer")
		setAttr(n, "allowfullscreen", "")
	}
}

func replaceWithLink(n *html.Node, href string) {
	a := &html.Node{Type: html.ElementNode, Data: "a", DataAtom: atom.A, Attr: []html.Attribute{{Key: "href", Val: href}}}
	a.AppendChild(&html.Node{Type: html.TextNode, Data: "Embedded content"})
	n.Parent.InsertBefore(a, n)
	n.Parent.RemoveChild(n)
}

func resolve(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if base == nil || ref == "" || strings.HasPrefix(ref, "#") {
		return ref
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return base.ResolveReference(u).String()
}

func resolveSrcset(base *url.URL, srcset string) string {
	parts := strings.Split(srcset, ",")
	for i, p := range parts {
		f := strings.Fields(strings.TrimSpace(p))
		if len(f) == 0 {
			continue
		}
		f[0] = resolve(base, f[0])
		parts[i] = strings.Join(f, " ")
	}
	return strings.Join(parts, ", ")
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func setAttr(n *html.Node, key, val string) {
	for i, a := range n.Attr {
		if a.Key == key {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: val})
}

func delAttr(n *html.Node, key string) {
	for i, a := range n.Attr {
		if a.Key == key {
			n.Attr = append(n.Attr[:i], n.Attr[i+1:]...)
			return
		}
	}
}
