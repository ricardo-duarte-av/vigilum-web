package push

import (
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

type fixture struct {
	st     *store.Store
	user   *store.User
	grant  *store.Grant
	feedID int64
	recv   *ecdh.PrivateKey
	auth   []byte
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(dbutil.Config{PoolConfig: dbutil.PoolConfig{
		Type: "sqlite3-fk-wal", URI: "file:" + filepath.Join(t.TempDir(), "t.db") + "?_txlock=immediate", MaxOpenConns: 1,
	}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	f := &fixture{st: st, user: &store.User{Email: "u@example.org"}, auth: []byte("0123456789abcdef")}
	if err := st.CreateUser(ctx, f.user); err != nil {
		t.Fatal(err)
	}
	feed, _, err := st.GetOrCreateFeed(ctx, "https://example.org/feed")
	if err != nil {
		t.Fatal(err)
	}
	f.feedID = feed.ID
	if err := st.RecordFetch(ctx, store.FetchResult{FeedID: feed.ID, Success: true, FetchedAt: time.Now(), NextFetchAt: time.Now().Add(time.Hour), Title: "Example"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Subscribe(ctx, &store.Subscription{UserID: f.user.ID, FeedID: feed.ID, PushEnabled: true}); err != nil {
		t.Fatal(err)
	}
	f.grant = &store.Grant{UserID: f.user.ID, ClientID: "vigilum-android", DeviceName: "Pixel"}
	if err := st.CreateGrant(ctx, f.grant); err != nil {
		t.Fatal(err)
	}
	f.recv, _ = ecdh.P256().GenerateKey(nil)
	return f
}

func (f *fixture) addItems(t *testing.T, titles ...string) map[int64][]int64 {
	t.Helper()
	var items []*store.Item
	for i, title := range titles {
		sum := sha256.Sum256([]byte(title))
		items = append(items, &store.Item{GUID: title, Title: title, URL: "https://example.org/" + title,
			PublishedAt: time.Now().Add(time.Duration(i) * time.Minute), FetchedAt: time.Now(), ContentHash: sum[:]})
	}
	got, err := f.st.StoreItems(context.Background(), f.feedID, items)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *fixture) device(t *testing.T, kind, endpoint string) *store.PushDevice {
	t.Helper()
	d := &store.PushDevice{GrantID: f.grant.ID, UserID: f.user.ID, Kind: kind, Endpoint: endpoint, P256dh: f.recv.PublicKey().Bytes(), Auth: f.auth}
	if err := f.st.SetPushDevice(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	return d
}

type upServer struct {
	*httptest.Server
	mu       sync.Mutex
	bodies   [][]byte
	headers  []http.Header
	status   int
	received chan struct{}
}

func newUPServer(t *testing.T) *upServer {
	u := &upServer{status: http.StatusCreated, received: make(chan struct{}, 10)}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, body)
		u.headers = append(u.headers, r.Header.Clone())
		status := u.status
		u.mu.Unlock()
		w.WriteHeader(status)
		u.received <- struct{}{}
	}))
	t.Cleanup(u.Close)
	return u
}

func (f *fixture) decrypt(t *testing.T, body []byte) Payload {
	t.Helper()
	plain, err := Decrypt(body, f.recv, f.auth)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	var p Payload
	if err := json.Unmarshal(plain, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUnifiedPushBatching(t *testing.T) {
	f := newFixture(t)
	srv := newUPServer(t)
	key, _ := NewVAPIDKey()
	vapid, _ := NewVAPID(key, "https://vigilum.example")
	n := NewNotifier(f.st, nil, NewUnifiedPush(vapid, true, "Vigilum/test"), nil, zerolog.Nop())
	n.Window = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)
	time.Sleep(10 * time.Millisecond)
	f.device(t, store.PushUnifiedPush, srv.URL+"/up/abc")

	// Two fetches within the window: one push.
	n.NewEntries(ctx, f.addItems(t, "one", "two"))
	n.NewEntries(ctx, f.addItems(t, "three", "four"))
	select {
	case <-srv.received:
	case <-time.After(3 * time.Second):
		t.Fatal("no push")
	}
	time.Sleep(200 * time.Millisecond)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.bodies) != 1 {
		t.Fatalf("pushes: %d, want 1", len(srv.bodies))
	}
	h := srv.headers[0]
	if h.Get("Content-Encoding") != "aes128gcm" || h.Get("Urgency") != "high" || h.Get("TTL") == "" ||
		!strings.HasPrefix(h.Get("Authorization"), "vapid t=") {
		t.Errorf("headers: %v", h)
	}
	if strings.Contains(string(srv.bodies[0]), "three") {
		t.Error("payload is not encrypted")
	}
	p := f.decrypt(t, srv.bodies[0])
	if p.Type != "entries" || p.Total != 4 || len(p.Entries) != 3 || p.Entries[0].Title != "four" ||
		p.Entries[0].URL != "https://example.org/four" || p.Entries[0].Feed != "Example" {
		t.Errorf("payload: %+v", p)
	}
}

func TestReadAndMutedEntriesAreNotPushed(t *testing.T) {
	f := newFixture(t)
	srv := newUPServer(t)
	n := NewNotifier(f.st, nil, NewUnifiedPush(nil, true, "Vigilum/test"), nil, zerolog.Nop())
	n.Window = 50 * time.Millisecond
	go n.Run(t.Context())
	time.Sleep(10 * time.Millisecond)
	f.device(t, store.PushUnifiedPush, srv.URL+"/up")

	ids := f.addItems(t, "read-already")
	_ = f.st.SetRead(context.Background(), f.user.ID, ids[f.user.ID], true)
	n.NewEntries(t.Context(), ids)
	select {
	case <-srv.received:
		t.Fatal("read entry pushed")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestGoneDeviceIsRemoved(t *testing.T) {
	f := newFixture(t)
	srv := newUPServer(t)
	srv.status = http.StatusGone
	n := NewNotifier(f.st, nil, NewUnifiedPush(nil, true, "Vigilum/test"), nil, zerolog.Nop())
	d := f.device(t, store.PushUnifiedPush, srv.URL+"/up")
	if err := n.SendTest(context.Background(), d); err == nil {
		t.Fatal("expected error")
	}
	if devs, _ := f.st.UserPushDevices(context.Background(), f.user.ID); len(devs) != 0 {
		t.Error("gone device kept")
	}
}

func TestPrivateEndpointRefused(t *testing.T) {
	f := newFixture(t)
	srv := newUPServer(t)
	n := NewNotifier(f.st, nil, NewUnifiedPush(nil, false, "Vigilum/test"), nil, zerolog.Nop())
	d := f.device(t, store.PushUnifiedPush, srv.URL+"/up")
	if err := n.SendTest(context.Background(), d); err == nil {
		t.Fatal("private endpoint accepted")
	}
	if len(srv.bodies) != 0 {
		t.Error("request reached the private endpoint")
	}
}

func TestFCM(t *testing.T) {
	f := newFixture(t)
	var mu sync.Mutex
	var got []fcmRequest
	unregistered := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/vigilum-test/messages:send" {
			t.Errorf("path %s", r.URL.Path)
		}
		var req fcmRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		got = append(got, req)
		gone := unregistered
		mu.Unlock()
		if gone {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":404,"status":"NOT_FOUND","message":"Requested entity was not found.",
				"details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"name":"projects/vigilum-test/messages/1"}`)
	}))
	defer srv.Close()
	n := NewNotifier(f.st, newFCM("vigilum-test", srv.URL, srv.Client()), nil, nil, zerolog.Nop())
	d := f.device(t, store.PushFCM, "fcm-token-1")
	if err := n.SendTest(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	m := got[0].Message
	if m.Token != "fcm-token-1" || m.Android.Priority != "HIGH" || m.Data["v"] != "1" || len(m.Data) != 2 {
		t.Fatalf("message: %+v", m)
	}
	body, err := base64.RawURLEncoding.DecodeString(m.Data["p"])
	if err != nil {
		t.Fatal(err)
	}
	if p := f.decrypt(t, body); p.Type != "test" {
		t.Errorf("payload %+v", p)
	}
	if len(m.Data["p"])+20 > 4096 {
		t.Error("FCM data too large")
	}

	unregistered = true
	if err := n.SendTest(context.Background(), d); err == nil {
		t.Fatal("expected ErrGone")
	}
	if devs, _ := f.st.UserPushDevices(context.Background(), f.user.ID); len(devs) != 0 {
		t.Error("unregistered FCM token kept")
	}
}

type fakeImages map[string]string

func (f fakeImages) CachedURL(raw string, _ int) (string, bool) { u, ok := f[raw]; return u, ok }

func TestPayloadFitsFCM(t *testing.T) {
	n := NewNotifier(nil, nil, nil, fakeImages{"https://img/1.jpg": "/img/sig/abc?w=640"}, zerolog.Nop())
	long := strings.Repeat("https://example.org/very/long/path?utm_source=x&", 40)
	var entries []*store.Entry
	for i := range 5 {
		e := &store.Entry{FeedTitle: "Feed", Item: store.Item{ID: int64(i + 1), Title: strings.Repeat("Títle ", 60), URL: long, ImageURL: "https://img/1.jpg"}}
		entries = append(entries, e)
	}
	body := n.BuildPayload(entries)
	if len(body) > maxPayload {
		t.Fatalf("payload %d bytes", len(body))
	}
	var p Payload
	_ = json.Unmarshal(body, &p)
	if p.Total != 5 || len(p.Entries) == 0 || p.Entries[0].Image != "/img/sig/abc?w=640" {
		t.Errorf("payload %+v", p)
	}
	// The encrypted, encoded FCM data value stays under 4 KB.
	ua, _ := ecdh.P256().GenerateKey(nil)
	enc, _ := Encrypt(body, ua.PublicKey().Bytes(), []byte("0123456789abcdef"))
	if l := len(base64.RawURLEncoding.EncodeToString(enc)); l > 4000 {
		t.Errorf("FCM data %d bytes", l)
	}
}

func TestReadPushedArticlesAreDismissed(t *testing.T) {
	f := newFixture(t)
	srv := newUPServer(t)
	n := NewNotifier(f.st, nil, NewUnifiedPush(nil, true, "Vigilum/test"), nil, zerolog.Nop())
	n.Window = 50 * time.Millisecond
	go n.Run(t.Context())
	time.Sleep(10 * time.Millisecond)
	f.device(t, store.PushUnifiedPush, srv.URL+"/up")
	wait := func() {
		t.Helper()
		select {
		case <-srv.received:
		case <-time.After(3 * time.Second):
			t.Fatal("no push")
		}
	}

	ids := f.addItems(t, "a", "b")[f.user.ID]
	n.NewEntries(t.Context(), map[int64][]int64{f.user.ID: ids})
	wait()

	// One is read elsewhere: its notification goes, at normal urgency.
	if err := f.st.SetRead(context.Background(), f.user.ID, ids[:1], true); err != nil {
		t.Fatal(err)
	}
	n.ReadChanged(f.user.ID)
	n.ReadChanged(f.user.ID) // reads within the window: one dismissal
	wait()
	time.Sleep(150 * time.Millisecond)
	srv.mu.Lock()
	if len(srv.bodies) != 2 {
		t.Fatalf("pushes: %d, want 2", len(srv.bodies))
	}
	p, h := f.decrypt(t, srv.bodies[1]), srv.headers[1]
	srv.mu.Unlock()
	if p.Type != "dismiss" || len(p.IDs) != 1 || p.IDs[0] != ids[0] || h.Get("Urgency") != "normal" {
		t.Errorf("dismiss: %+v, urgency %q", p, h.Get("Urgency"))
	}

	// Dismissed once only; nothing else read, nothing sent.
	n.ReadChanged(f.user.ID)
	select {
	case <-srv.received:
		t.Fatal("dismissed again")
	case <-time.After(300 * time.Millisecond):
	}
}
