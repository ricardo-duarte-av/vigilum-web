package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLiveUpdates(t *testing.T) {
	env := newEnv(t, nil)
	c := env.client(false)
	env.setup(c)
	feeds := feedServer(t)
	r, _ := env.do(c, "POST", "/feeds/subscribe", url.Values{"url": {feeds.URL + "/"}, "folder": {"0"}})
	expect(t, r, http.StatusSeeOther)

	_, page := env.do(c, "GET", "/", nil)
	links := itemLink.FindAllStringSubmatch(page, -1)
	if len(links) < 2 {
		t.Fatalf("expected two articles:\n%s", page)
	}
	first, second := links[0][1], links[1][1]
	for _, want := range []string{`data-live`, `data-scope="all"`, `data-total="unread"`, `data-entry="` + first + `" data-toggle="star"`, `data-feed="`} {
		if !strings.Contains(page, want) {
			t.Fatalf("reader page lacks %s", want)
		}
	}

	// Signed out: no stream and no state.
	r, _ = env.do(env.client(false), "GET", "/events", nil)
	expect(t, r, http.StatusUnauthorized)
	r, _ = env.do(env.client(false), "GET", "/live/state", nil)
	expect(t, r, http.StatusUnauthorized)

	req, _ := http.NewRequestWithContext(t.Context(), "GET", env.srv.URL+"/events", nil)
	lines := openStream(t, c, req)
	waitLine := func(want string) { t.Helper(); waitForLine(t, lines, want) }
	waitLine(": connected")

	// A change made anywhere (here: the web's star button) reaches the stream.
	r, _ = env.do(c, "POST", "/items/"+first+"/star", url.Values{"value": {"1"}})
	expect(t, r, http.StatusSeeOther)
	waitLine("event: changed")

	// The page then asks for its rows and counts.
	r, body := env.do(c, "GET", "/live/state?ids="+first+","+second+",999999,bogus&scope=all&id=0&up_to=1", nil)
	expect(t, r, 200)
	var st struct {
		Entries map[string]struct{ Read, Starred bool } `json:"entries"`
		Counts  struct {
			Unread, Starred int
			Feeds           map[string]int
		} `json:"counts"`
		Newer int `json:"newer"`
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err, body)
	}
	if len(st.Entries) != 2 || !st.Entries[first].Starred || st.Entries[second].Starred || st.Entries[first].Read {
		t.Fatalf("entries: %s", body)
	}
	if st.Counts.Unread != 2 || st.Counts.Starred != 1 || len(st.Counts.Feeds) != 1 {
		t.Fatalf("counts: %s", body)
	}
	if st.Newer != 2 {
		t.Fatalf("newer: %s", body)
	}
	// Nothing fetched after "now" is new; starred scope never counts.
	_, body = env.do(c, "GET", "/live/state?scope=all&up_to="+itoa(int(time.Now().Add(time.Minute).UnixMilli())), nil)
	if !strings.Contains(body, `"newer":0`) {
		t.Fatalf("newer after now: %s", body)
	}
	_, body = env.do(c, "GET", "/live/state?scope=starred&up_to=1", nil)
	if !strings.Contains(body, `"newer":0`) {
		t.Fatalf("starred newer: %s", body)
	}

	// Mark all as read also reaches the stream.
	r, _ = env.do(c, "POST", "/entries/mark-all-read", url.Values{"scope": {"all"}, "id": {"0"}, "back": {"/"}})
	expect(t, r, http.StatusSeeOther)
	waitLine("event: changed")

	// Shutting down ends open streams.
	env.live.Close()
	select {
	case _, ok := <-lines:
		for ok {
			_, ok = <-lines
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream still open after shutdown")
	}
}

// openStream starts an event stream and returns its lines.
func openStream(t *testing.T, c *http.Client, req *http.Request) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(req.Context())
	t.Cleanup(cancel)
	resp, err := c.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	lines := make(chan string, 32)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	return lines
}

// waitForLine reads lines until want, failing after 5 seconds.
func waitForLine(t *testing.T, lines <-chan string, want string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stream ended before %q", want)
			}
			if l == want {
				return
			}
		case <-deadline:
			t.Fatalf("no %q on the stream", want)
		}
	}
}
