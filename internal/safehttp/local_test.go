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
	get := func(u string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return c.Do(req)
	}
	resp, err := get("https://vigilum.invalid/sample/feed.xml")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "local /sample/feed.xml" {
		t.Fatalf("body %q", body)
	}
	// Other paths on the same host still go to the network (and fail here).
	if resp, err := get("https://vigilum.invalid/other"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("other path was served locally")
	}
}
