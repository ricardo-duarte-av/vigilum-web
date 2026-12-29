package sanitize

import (
	"fmt"
	"strings"
	"testing"
)

func TestRewriteImages(t *testing.T) {
	fn := func(raw string, w int) string {
		if !strings.HasPrefix(raw, "https://") {
			return ""
		}
		return fmt.Sprintf("/img/%s?w=%d", strings.TrimPrefix(raw, "https://"), w)
	}
	in := `<p>Hi &amp; bye</p><img src="https://a.example/x.jpg" alt="a &quot;q&quot;" srcset="https://a.example/s.jpg 320w, https://a.example/l.jpg 2x">` +
		`<picture><source srcset="https://a.example/p.webp"><img src="https://a.example/p.jpg"></picture>` +
		`<video poster="https://a.example/poster.jpg"><source src="https://a.example/v.mp4"></video>` +
		`<audio><source src="https://a.example/a.mp3"></audio>`
	got := RewriteImages(in, fn)
	for _, want := range []string{
		`<p>Hi &amp; bye</p>`,
		`src="/img/a.example/x.jpg?w=1280"`,
		`alt="a &#34;q&#34;"`,
		`srcset="/img/a.example/s.jpg?w=320 320w, /img/a.example/l.jpg?w=1280 2x"`,
		`<source srcset="/img/a.example/p.webp?w=1280">`,
		`src="/img/a.example/p.jpg?w=1280"`,
		`poster="/img/a.example/poster.jpg?w=1280"`,
		`<source src="https://a.example/v.mp4">`,
		`<source src="https://a.example/a.mp3">`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	// URLs the function refuses become empty rather than staying external.
	if got := RewriteImages(`<img src="ftp://x/a.png" srcset="ftp://x/b.png 2x, https://a.example/c.png 3x">`, fn); !strings.Contains(got, `src=""`) ||
		!strings.Contains(got, `srcset="/img/a.example/c.png?w=1280 3x"`) {
		t.Errorf("refused URL: %s", got)
	}
}

func TestImageSources(t *testing.T) {
	got := ImageSources(`<p><img src="https://a/1.png"><img src="https://a/1.png"><img alt="x"><img src="https://a/2.png"><img src="https://a/3.png"></p>`, 2)
	if len(got) != 2 || got[0] != "https://a/1.png" || got[1] != "https://a/2.png" {
		t.Errorf("got %v", got)
	}
}

func TestRewriteImageLinks(t *testing.T) {
	fn := func(raw string, w int) string {
		if !strings.HasPrefix(raw, "https://") {
			return ""
		}
		return fmt.Sprintf("/img/%s?w=%d", strings.TrimPrefix(raw, "https://"), w)
	}
	got := RewriteImages(`<a href="https://w.example/full/a.JPG?x=1" data-image="https://evil.example/">full</a>`+
		`<a href="https://w.example/page">page</a><a href="ftp://x/a.png">ftp</a>`, fn)
	if !strings.Contains(got, `<a href="https://w.example/full/a.JPG?x=1" data-image="/img/w.example/full/a.JPG?x=1?w=0">`) {
		t.Errorf("image link: %s", got)
	}
	if strings.Contains(got, "evil") || strings.Count(got, "data-image") != 1 {
		t.Errorf("other links: %s", got)
	}
}

func TestFullImage(t *testing.T) {
	for content, want := range map[string]string{
		`<p><a href="https://w.example/full/a.jpg"><img src="https://th.example/a.jpg"></a></p>`: "https://w.example/full/a.jpg",
		`<a href="https://example.org/page"><img src="https://th.example/b.jpg"></a>`:            "https://th.example/b.jpg",
		`<a href="https://w.example/x.png">link</a><img src="https://th.example/c.jpg">`:         "https://th.example/c.jpg",
		`<p>No images</p>`: "",
	} {
		if got := FullImage(content); got != want {
			t.Errorf("FullImage(%s) = %q, want %q", content, got, want)
		}
	}
}

func TestTextSpacesBlocks(t *testing.T) {
	if got := Text(`<p>views 4</p><p><a href="#">Full image</a> · page</p><br>end`); got != "views 4 Full image · page end" {
		t.Errorf("Text = %q", got)
	}
}
