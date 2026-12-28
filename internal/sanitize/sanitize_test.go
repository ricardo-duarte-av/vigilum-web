package sanitize

import (
	"net/url"
	"strings"
	"testing"
)

func TestClean(t *testing.T) {
	base, _ := url.Parse("https://blog.example.org/posts/1")
	in := `<p onclick="evil()">Hello <b>world</b><script>alert(1)</script></p>
<img src="/img/a.jpg" srcset="/img/a-2x.jpg 2x, b.jpg 3x" alt="A">
<video src="clip.mp4" autoplay poster="/p.jpg"></video>
<iframe src="https://www.youtube.com/embed/abc123"></iframe>
<iframe src="https://evil.example/frame"></iframe>
<a href="javascript:alert(1)">bad</a> <a href="/about">about</a>
<style>body{display:none}</style><span style="color:red">x</span>`
	r := Clean(in, base)
	for _, bad := range []string{"<script", "onclick", "javascript:", "<style", "style=", "autoplay", "evil.example/frame\"></iframe"} {
		if strings.Contains(r.HTML, bad) {
			t.Errorf("output contains %q:\n%s", bad, r.HTML)
		}
	}
	for _, good := range []string{
		`src="https://blog.example.org/img/a.jpg"`,
		`srcset="https://blog.example.org/img/a-2x.jpg 2x, https://blog.example.org/posts/b.jpg 3x"`,
		`loading="lazy"`, `referrerpolicy="no-referrer"`,
		`<video src="https://blog.example.org/posts/clip.mp4"`, `controls`,
		`src="https://www.youtube-nocookie.com/embed/abc123"`, `sandbox="`,
		`href="https://evil.example/frame"`, // non-allow-listed embed became a link
		`href="https://blog.example.org/about"`, `rel="nofollow noreferrer noopener"`,
		`<b>world</b>`,
	} {
		if !strings.Contains(r.HTML, good) {
			t.Errorf("output lacks %q:\n%s", good, r.HTML)
		}
	}
	if r.FirstImage != "https://blog.example.org/img/a.jpg" {
		t.Errorf("first image: %q", r.FirstImage)
	}
	if !strings.HasPrefix(r.Text, "Hello world") || strings.Contains(r.Text, "alert") {
		t.Errorf("text: %q", r.Text)
	}
}

func TestExcerpt(t *testing.T) {
	if got := Excerpt("<p>one two three four</p>", 9); got != "one two…" {
		t.Errorf("excerpt: %q", got)
	}
	if got := Text("a &amp; <b>b</b>\n\n c"); got != "a & b c" {
		t.Errorf("text: %q", got)
	}
}
