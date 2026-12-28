package safehttp

import (
	"io"
	"net/http"
	"net/url"
	"testing"
)

func TestServeLocally(t *testing.T) {
	base, _ := url.Parse("https://vigilum.invalid/sample/")
	ServeLocally(base, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "local "+r.URL.Path)
	}))
	defer ServeLocally(nil, nil)

	c := NewClient(false)
	resp, err := c.Get("https://vigilum.invalid/sample/feed.xml")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "local /sample/feed.xml" {
		t.Fatalf("body %q", body)
	}
	// Other paths on the same host still go to the network (and fail here).
	if _, err := c.Get("https://vigilum.invalid/other"); err == nil {
		t.Fatal("other path was served locally")
	}
}
