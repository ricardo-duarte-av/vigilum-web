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

// articleHTML returns sanitized article content with images proxied.
func articleHTML(ctx context.Context, content string) string {
	return sanitize.RewriteImages(content, func(raw string, width int) string { return imageURL(ctx, raw, width) })
}

const iconWidth = 64
