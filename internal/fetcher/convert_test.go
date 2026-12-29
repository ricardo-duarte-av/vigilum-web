package fetcher

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
)

// A thumbnail the feed offers is the list image, ahead of a full-size image
// enclosure (wallpaper and photo feeds carry both).
func TestListImagePrefersThumbnail(t *testing.T) {
	const feed = `<?xml version="1.0"?>
<rss version="2.0" xmlns:media="http://search.yahoo.com/mrss/"><channel><title>W</title>
<item><title>a</title><link>https://w.example/w/a</link>
<description>&lt;img src="https://th.example/lg/a.jpg"&gt;</description>
<enclosure url="https://w.example/full/a.jpg" type="image/jpeg" length="1"/>
<media:content url="https://w.example/full/a.jpg" medium="image"><media:thumbnail url="https://th.example/lg/a.jpg"/></media:content>
</item>
<item><title>b</title><link>https://w.example/w/b</link>
<enclosure url="https://w.example/full/b.jpg" type="image/jpeg" length="1"/>
</item></channel></rss>`
	f, err := gofeed.NewParser().Parse(strings.NewReader(feed))
	if err != nil {
		t.Fatal(err)
	}
	base, _ := url.Parse("https://w.example/")
	if got := convertItem(f, f.Items[0], base, time.Now()).ImageURL; got != "https://th.example/lg/a.jpg" {
		t.Errorf("with thumbnail: %s", got)
	}
	if got := convertItem(f, f.Items[1], base, time.Now()).ImageURL; got != "https://w.example/full/b.jpg" {
		t.Errorf("enclosure only: %s", got)
	}
}
