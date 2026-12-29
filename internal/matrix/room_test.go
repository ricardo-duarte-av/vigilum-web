package matrix

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/commands"

	"github.com/ricardo-duarte-av/vigilum-web/internal/config"
	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

func testSources() *sources {
	feed := func(id, folder int64, title string) *store.Subscription {
		return &store.Subscription{FeedID: id, FolderID: folder, Feed: &store.Feed{ID: id, Title: title}}
	}
	return &sources{
		subs: []*store.Subscription{
			feed(12, 1, "Orbital Weekly"), feed(13, 1, "Orbital Notes"), feed(20, 0, "Tidewater Journal"), feed(21, 0, "Tech"),
		},
		folders: []*store.Folder{{ID: 1, Name: "Tech"}},
	}
}

func TestSourcesMatch(t *testing.T) {
	s := testSources()
	for token, want := range map[string]int64{"12": 12, "#20": 20, "tidewater": 20, "Orbital Weekly": 12} {
		if sub, _, err := s.match(token, true); err != nil || sub == nil || sub.FeedID != want {
			t.Errorf("match(%q) = %v, %v; want feed %d", token, sub, err, want)
		}
	}
	// A folder's exact name wins over a feed of the same name, unless only
	// feeds are wanted.
	if _, folder, err := s.match("tech", true); err != nil || folder == nil || folder.ID != 1 {
		t.Errorf("folder: %v %v", folder, err)
	}
	if sub, _, err := s.match("tech", false); err != nil || sub == nil || sub.FeedID != 21 {
		t.Errorf("feed named like a folder: %v %v", sub, err)
	}
	for _, token := range []string{"orbital", "99", "nothing", ""} {
		if _, _, err := s.match(token, true); err == nil {
			t.Errorf("match(%q) should fail", token)
		}
	}
	if _, _, err := s.match("orbital", true); !strings.Contains(err.Error(), "several") {
		t.Errorf("ambiguous: %v", err)
	}
}

func TestFilterEntries(t *testing.T) {
	entries := []*store.Entry{entry(1, "a", "", ""), entry(2, "b", "", ""), entry(3, "c", "", "")}
	entries[0].FeedID, entries[1].FeedID, entries[2].FeedID = 12, 13, 20
	folderOf := map[int64]int64{12: 1, 13: 1, 20: 0}
	ids := func(es []*store.Entry) (out []int64) {
		for _, e := range es {
			out = append(out, e.ID)
		}
		return out
	}
	if got := ids(filterEntries(entries, nil, nil, []int64{13}, folderOf)); len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Errorf("all minus a mute: %v", got)
	}
	if got := ids(filterEntries(entries, []int64{20}, nil, nil, folderOf)); len(got) != 1 || got[0] != 3 {
		t.Errorf("one feed: %v", got)
	}
	if got := ids(filterEntries(entries, nil, []int64{1}, []int64{12}, folderOf)); len(got) != 1 || got[0] != 2 {
		t.Errorf("a folder minus a mute: %v", got)
	}
}

// The typed forms parse into the same arguments as structured invocations.
func TestCommandArguments(t *testing.T) {
	b := New(config.MatrixConfig{}, "https://vigilum.example.org", nil, nil, zerolog.Nop())
	b.proc = commands.NewProcessor[*Bot](nil)
	b.registerCommands()
	specs := map[string]*command{}
	for i := range b.cmds {
		c := &b.cmds[i]
		if err := c.handler.Spec().Validate(); err != nil {
			t.Errorf("%s: invalid description: %v", c.handler.Name, err)
		}
		specs[c.handler.Name] = c
	}
	for _, c := range []struct{ cmd, input, want string }{
		{"only", `12 "Tide water" Tech`, `{"sources":["12","Tide water","Tech"]}`},
		{"mute", ``, `{"feed":""}`},
		{"mute", `Orbital Weekly`, `{"feed":"Orbital Weekly"}`},
		{"unmute", `12`, `{"feed":"12"}`},
		{"digest", `20`, `{"limit":20}`},
		{"digest", `never`, `{"limit":"never"}`},
		{"digest", ``, `{"limit":null}`},
		{"quiet", `on`, `{"mode":"on"}`},
		{"reactions", ``, `{"mode":null}`},
		{"add", `https://example.org/feed.xml`, `{"url":"https://example.org/feed.xml"}`},
		{"read", ``, `{}`},
	} {
		got, err := specs[c.cmd].handler.Spec().ParseArguments(c.input)
		if err != nil {
			t.Errorf("%s %q: %v", c.cmd, c.input, err)
			continue
		}
		var gotV, wantV any
		_ = json.Unmarshal(got, &gotV)
		_ = json.Unmarshal([]byte(c.want), &wantV)
		g, _ := json.Marshal(gotV, json.Deterministic(true))
		w, _ := json.Marshal(wantV, json.Deterministic(true))
		if string(g) != string(w) {
			t.Errorf("%s %q = %s, want %s", c.cmd, c.input, g, w)
		}
	}
	help := b.helpText()
	for name := range specs {
		if !strings.Contains(help, "`!"+name) {
			t.Errorf("help lacks %s", name)
		}
	}
}
