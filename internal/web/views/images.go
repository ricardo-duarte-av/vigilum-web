package views

import (
	"context"
	"strconv"
	"strings"

	"github.com/ricardo-duarte-av/vigilum-web/internal/sanitize"
)

// ImageURLs maps third-party image URLs to proxied ones.
type ImageURLs interface {
	URL(raw string, width int) string
}

type imagesKey struct{}

// WithImages makes templates rendered with ctx show images through p.
func WithImages(ctx context.Context, p ImageURLs) context.Context {
	return context.WithValue(ctx, imagesKey{}, p)
}

// imageURL returns the URL to show for an image at a display width
// (0: original). data: URLs are kept; anything else that is not
// http(s) is dropped.
func imageURL(ctx context.Context, raw string, width int) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "data:image/") {
		return raw
	}
	if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
		return ""
	}
	if p, ok := ctx.Value(imagesKey{}).(ImageURLs); ok && p != nil {
		return p.URL(raw, width)
	}
	return raw
}

// imageSrcset lists the image at several widths.
func imageSrcset(ctx context.Context, raw string, widths ...int) string {
	var parts []string
	for _, w := range widths {
		if u := imageURL(ctx, raw, w); u != "" {
			parts = append(parts, u+" "+strconv.Itoa(w)+"w")
		}
	}
	return strings.Join(parts, ", ")
}

// articleHTML returns sanitized article content with images, audio and
// video proxied.
func articleHTML(ctx context.Context, content string) string {
	c := sanitize.RewriteImages(content, func(raw string, width int) string { return imageURL(ctx, raw, width) })
	return sanitize.RewriteMedia(c, func(raw string) string { return mediaURL(ctx, raw) })
}

// mediaURL is the proxied address of audio or video ("" without a proxy:
// the page's CSP only allows media from this server).
func mediaURL(ctx context.Context, raw string) string {
	if p, ok := ctx.Value(imagesKey{}).(interface{ MediaURL(string) string }); ok && p != nil {
		return p.MediaURL(raw)
	}
	return ""
}

const iconWidth = 64
