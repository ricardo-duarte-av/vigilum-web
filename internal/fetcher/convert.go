package fetcher

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mmcdole/gofeed"
	ext "github.com/mmcdole/gofeed/extensions"

	"github.com/ricardo-duarte-av/vigilum-web/internal/sanitize"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// feedMeta extracts the feed's own details.
func feedMeta(f *gofeed.Feed, base *url.URL) (title, site, desc, icon string) {
	title = sanitize.Text(f.Title)
	site = resolve(base, f.Link)
	desc = sanitize.Excerpt(f.Description, 300)
	if f.Image != nil {
		icon = resolve(base, f.Image.URL)
	}
	return
}

// convertItem turns a parsed feed item into a stored item.
func convertItem(f *gofeed.Feed, it *gofeed.Item, base *url.URL, now time.Time) *store.Item {
	link := resolve(base, it.Link)
	itemBase := base
	if u, err := url.Parse(link); err == nil && u.IsAbs() {
		itemBase = u
	}

	raw := it.Content
	if strings.TrimSpace(raw) == "" {
		raw = it.Description
	}
	clean := sanitize.Clean(raw, itemBase)
	summary := clean.Text
	if it.Content != "" && it.Description != "" {
		summary = sanitize.Excerpt(it.Description, 300)
	}
	if summary == "" && it.ITunesExt != nil {
		summary = sanitize.Excerpt(it.ITunesExt.Summary, 300)
	}

	title := sanitize.Text(it.Title)
	if title == "" {
		title = sanitize.Excerpt(summary, 80)
	}

	published := now
	switch {
	case it.PublishedParsed != nil:
		published = *it.PublishedParsed
	case it.UpdatedParsed != nil:
		published = *it.UpdatedParsed
	}
	if published.After(now) || published.Year() < 1995 {
		published = now
	}

	var author string
	if len(it.Authors) > 0 && it.Authors[0] != nil {
		author = it.Authors[0].Name
		if author == "" {
			author = it.Authors[0].Email
		}
	} else if it.DublinCoreExt != nil && len(it.DublinCoreExt.Creator) > 0 {
		author = it.DublinCoreExt.Creator[0]
	}

	// The list image: a thumbnail the feed offers comes before a full-size
	// image enclosure; the reader shows the full one from the article.
	var enclosures []store.Enclosure
	// (gofeed fills it.Image from an image enclosure too, so after.)
	image := resolve(itemBase, mediaThumbnail(it.Extensions))
	if image == "" && it.Image != nil {
		image = resolve(itemBase, it.Image.URL)
	}
	for _, e := range it.Enclosures {
		if e == nil || e.URL == "" {
			continue
		}
		u := resolve(itemBase, e.URL)
		if strings.HasPrefix(e.Type, "image/") {
			if image == "" {
				image = u
			}
			continue
		}
		length, _ := strconv.ParseInt(e.Length, 10, 64)
		enclosures = append(enclosures, store.Enclosure{URL: u, Type: e.Type, Length: length})
	}
	if image == "" {
		image = resolve(itemBase, mediaImage(it.Extensions))
	}
	if image == "" && it.ITunesExt != nil {
		image = resolve(itemBase, it.ITunesExt.Image)
	}
	if image == "" {
		image = clean.FirstImage
	}
	if !strings.HasPrefix(image, "http://") && !strings.HasPrefix(image, "https://") {
		image = ""
	}

	guid := strings.TrimSpace(it.GUID)
	if guid == "" {
		guid = link
	}
	if guid == "" {
		sum := sha256.Sum256([]byte(title + "\x00" + it.Published + "\x00" + raw))
		guid = "sha256:" + hex.EncodeToString(sum[:])
	}

	encJSON, _ := json.Marshal(enclosures)
	if enclosures == nil {
		encJSON = []byte("[]")
	}
	hash := sha256.Sum256([]byte(strings.Join([]string{title, link, author, clean.HTML, image, string(encJSON)}, "\x00")))
	return &store.Item{
		GUID: guid, URL: link, Title: title, Author: author, Content: clean.HTML, Summary: summary,
		ImageURL: image, Enclosures: string(encJSON), PublishedAt: published, FetchedAt: now, ContentHash: hash[:],
	}
}

// mediaThumbnail finds a media:thumbnail, at the item's level or inside a
// media:content or media:group.
func mediaThumbnail(exts ext.Extensions) string {
	media := exts["media"]
	if media == nil {
		return ""
	}
	var find func(m map[string][]ext.Extension) string
	find = func(m map[string][]ext.Extension) string {
		for _, t := range m["thumbnail"] {
			if u := t.Attrs["url"]; u != "" {
				return u
			}
		}
		for _, k := range []string{"content", "group"} {
			for _, c := range m[k] {
				if u := find(c.Children); u != "" {
					return u
				}
			}
		}
		return ""
	}
	return find(media)
}

// mediaImage finds an image in Media RSS extensions (media:thumbnail,
// media:content, also inside media:group).
func mediaImage(exts ext.Extensions) string {
	media := exts["media"]
	if media == nil {
		return ""
	}
	var find func(m map[string][]ext.Extension) string
	find = func(m map[string][]ext.Extension) string {
		for _, t := range m["thumbnail"] {
			if u := t.Attrs["url"]; u != "" {
				return u
			}
		}
		for _, c := range m["content"] {
			if u := c.Attrs["url"]; u != "" && (c.Attrs["medium"] == "image" || strings.HasPrefix(c.Attrs["type"], "image/")) {
				return u
			}
			if u := find(c.Children); u != "" {
				return u
			}
		}
		for _, g := range m["group"] {
			if u := find(g.Children); u != "" {
				return u
			}
		}
		return ""
	}
	return find(media)
}

func resolve(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	return u.String()
}
