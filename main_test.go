package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/xtwirp"
	"github.com/rs/zerolog"
	"github.com/twitchtv/twirp"
)

// fakeHomeserver is Synapse's client-server API as far as the bridge uses it: it keeps the rooms'
// state and the requests.
type fakeHomeserver struct {
	t     *testing.T
	mu    sync.Mutex
	down  bool
	log   []string                  // "@user METHOD path body"
	state map[string]map[string]any // by "room type key"
}

func (f *fakeHomeserver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path := strings.TrimPrefix(r.URL.Path, "/_matrix/client/")
	path = strings.TrimPrefix(strings.TrimPrefix(path, "v3/"), "r0/")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, strings.TrimSpace(r.URL.Query().Get("user_id")+" "+r.Method+" "+path+" "+string(body)))
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch p := strings.Split(path, "/"); {
	case f.down:
		reply(http.StatusServiceUnavailable, map[string]any{"errcode": "M_UNKNOWN", "error": "down"})
	case r.Header.Get("Authorization") != "Bearer as-token" && path != "versions":
		f.t.Errorf("no token: %s %s", r.Method, r.URL)
		reply(http.StatusUnauthorized, map[string]any{"errcode": "M_UNKNOWN_TOKEN"})
	case path == "versions":
		reply(http.StatusOK, map[string]any{"versions": []string{"v1.11"}})
	case path == "account/whoami":
		reply(http.StatusOK, map[string]any{"user_id": "@sipbot:example.com"})
	case path == "createRoom":
		reply(http.StatusOK, map[string]any{"room_id": "!new:example.com"})
	case len(p) > 4 && p[0] == "rooms" && p[2] == "state":
		key := p[1] + " " + p[3] + " " + strings.Join(p[4:], "/")
		if r.Method == http.MethodGet {
			if c := f.state[key]; c != nil {
				reply(http.StatusOK, c)
			} else {
				reply(http.StatusNotFound, map[string]any{"errcode": "M_NOT_FOUND", "error": "no such state"})
			}
			return
		}
		var c map[string]any
		_ = json.Unmarshal(body, &c)
		f.state[key] = c
		reply(http.StatusOK, map[string]any{"event_id": "$" + strconv.Itoa(len(f.log))})
	case len(p) > 2 && p[0] == "rooms" && p[2] == "send", len(p) > 2 && p[0] == "rooms" && p[2] == "redact":
		reply(http.StatusOK, map[string]any{"event_id": "$" + strconv.Itoa(len(f.log))})
	case len(p) > 1 && p[0] == "join":
		reply(http.StatusOK, map[string]any{"room_id": p[1]})
	default:
		reply(http.StatusOK, map[string]any{})
	}
}

// saw: a request whose line contains all of parts.
func (f *fakeHomeserver) saw(parts ...string) func() bool {
	return func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
	next:
		for _, l := range f.log {
			for _, p := range parts {
				if !strings.Contains(l, p) {
					continue next
				}
			}
			return true
		}
		return false
	}
}

func (f *fakeHomeserver) set(fn func()) { f.mu.Lock(); fn(); f.mu.Unlock() }

// fakeLKServer is LiveKit's API: one trunk, and the participants of its rooms.
type fakeLKServer struct {
	livekit.SIP
	livekit.RoomService
	mu      sync.Mutex
	rooms   map[string]map[string]bool // identities by room
	dials   []*livekit.CreateSIPParticipantRequest
	failing []error // the next dials' answers
}

func (f *fakeLKServer) ListSIPOutboundTrunk(context.Context, *livekit.ListSIPOutboundTrunkRequest) (*livekit.ListSIPOutboundTrunkResponse, error) {
	return &livekit.ListSIPOutboundTrunkResponse{Items: []*livekit.SIPOutboundTrunkInfo{{SipTrunkId: "ST_other", Name: "other"}, {SipTrunkId: "ST_pbx", Name: "pbx"}, {SipTrunkId: "ST_bridge", Name: "bridge"}}}, nil
}

func (f *fakeLKServer) CreateSIPParticipant(_ context.Context, r *livekit.CreateSIPParticipantRequest) (*livekit.SIPParticipantInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials = append(f.dials, r)
	if len(f.failing) > 0 {
		err := f.failing[0]
		f.failing = f.failing[1:]
		return nil, err
	}
	if f.rooms[r.RoomName] == nil {
		f.rooms[r.RoomName] = map[string]bool{}
	}
	f.rooms[r.RoomName][r.ParticipantIdentity] = true
	return &livekit.SIPParticipantInfo{ParticipantIdentity: r.ParticipantIdentity, RoomName: r.RoomName}, nil
}

func (f *fakeLKServer) ListRooms(context.Context, *livekit.ListRoomsRequest) (*livekit.ListRoomsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &livekit.ListRoomsResponse{}
	for name := range f.rooms {
		out.Rooms = append(out.Rooms, &livekit.Room{Name: name})
	}
	return out, nil
}

func (f *fakeLKServer) ListParticipants(_ context.Context, r *livekit.ListParticipantsRequest) (*livekit.ListParticipantsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rooms[r.Room] == nil {
		return nil, twirp.NotFoundError("no such room")
	}
	out := &livekit.ListParticipantsResponse{}
	for id := range f.rooms[r.Room] {
		out.Participants = append(out.Participants, &livekit.ParticipantInfo{Identity: id})
	}
	return out, nil
}

func (f *fakeLKServer) RemoveParticipant(_ context.Context, r *livekit.RoomParticipantIdentity) (*livekit.RemoveParticipantResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rooms[r.Room], r.Identity)
	return &livekit.RemoveParticipantResponse{}, nil
}

// serve starts it and returns its URL.
func (f *fakeLKServer) serve(t *testing.T) string {
	if f.rooms == nil {
		f.rooms = map[string]map[string]bool{}
	}
	mux := http.NewServeMux()
	for _, s := range []livekit.TwirpServer{livekit.NewSIPServer(f), livekit.NewRoomServiceServer(f)} {
		mux.Handle(s.PathPrefix(), s)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// The whole bridge against a homeserver and a LiveKit that speak HTTP: it gets ready, makes a call
// from the events Synapse sends, ends it, notices an outage, and stops in order.
func TestRun(t *testing.T) {
	old := checkEvery
	checkEvery = 50 * time.Millisecond
	defer func() { checkEvery = old }()
	hs := &fakeHomeserver{t: t, state: map[string]map[string]any{}}
	hsrv := httptest.NewServer(hs)
	defer hsrv.Close()
	lk := &fakeLKServer{}
	dir := t.TempDir()
	reg := filepath.Join(dir, "registration.yaml")
	if err := os.WriteFile(reg, []byte(`
id: sip-bridge
url: http://bridge
as_token: as-token
hs_token: hs-token
sender_localpart: sipbot
namespaces: { users: [{ exclusive: true, regex: '@sip_.*:example\.com' }] }
`), 0o600); err != nil {
		t.Fatal(err)
	}
	listen, metrics := "127.0.0.1:"+strconv.Itoa(freePort(t)), "127.0.0.1:"+strconv.Itoa(freePort(t))
	t.Setenv("SIPBRIDGE_LIVEKIT_SECRET", "a-secret-of-at-least-32-characters")
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
homeserver: { url: "`+hsrv.URL+`", domain: example.com }
appservice: { listen: "`+listen+`", registration: "`+reg+`" }
livekit: { url: "`+lk.serve(t)+`", api_key: k, service_url: "https://rtc.example.com", outbound_trunk: pbx }
metrics: { listen: "`+metrics+`" }
state_path: "`+filepath.Join(dir, "rooms.json")+`"
users: { "@ann:example.com": { extension: "201", outside: true } }
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- run(ctx, cfg, zerolog.New(testLogOut)) }()

	eventually(t, "ready", func() bool { return askReady(listen) == nil })
	if !hs.saw("PUT profile/@sipbot:example.com/displayname")() {
		t.Error("the bot has no name")
	}

	txn := 0
	send := func(events ...map[string]any) {
		t.Helper()
		txn++
		for i, e := range events {
			e["event_id"], e["room_id"], e["sender"], e["origin_server_ts"] = "$in"+strconv.Itoa(txn*10+i), "!r:example.com", "@ann:example.com", time.Now().UnixMilli()
		}
		body, _ := json.Marshal(map[string]any{"events": events})
		req, _ := http.NewRequest(http.MethodPut, "http://"+listen+"/_matrix/app/v1/transactions/"+strconv.Itoa(txn), bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer hs-token")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("transaction: %s", res.Status)
		}
	}
	const ghost, device = "@sip_15551234567:example.com", "_@ann:example.com_DEV_m.call"
	join := map[string]any{"application": "m.call", "call_id": "", "device_id": "DEV", "expires": 14400000,
		"focus_active": map[string]any{"type": "livekit", "focus_selection": "oldest_membership"}}

	send(map[string]any{"type": "m.room.member", "state_key": ghost, "content": map[string]any{"membership": "invite"}})
	eventually(t, "the ghost joins", hs.saw(ghost+" POST", "join"))
	eventually(t, "the ghost explains", hs.saw(ghost+" PUT rooms/!r:example.com/send/m.room.message"))
	send(map[string]any{"type": callMemberType, "state_key": device, "content": join})
	eventually(t, "the phone is a member of the call", hs.saw(ghost+" PUT rooms/!r:example.com/state/"+callMemberType, `"application"`))
	lk.mu.Lock()
	dial := lk.dials[0]
	lk.mu.Unlock()
	if dial.SipTrunkId != "ST_pbx" || dial.SipCallTo != "15551234567" || dial.RoomName != LiveKitRoom("!r:example.com") || dial.Headers["X-Matrix-Extension"] != "201" || !dial.WaitUntilAnswered {
		t.Errorf("dialled: %+v", dial)
	}
	if n := scrape(t, metrics, "sipbridge_calls_active"); n != "1" {
		t.Errorf("active calls: %s", n)
	}
	send(map[string]any{"type": callMemberType, "state_key": device, "content": map[string]any{}})
	eventually(t, "the call's end is told", hs.saw(ghost, "send/m.room.message", "ended after"))
	lk.mu.Lock()
	if left := len(lk.rooms[dial.RoomName]); left != 0 {
		t.Errorf("%d still in LiveKit's room", left)
	}
	lk.mu.Unlock()
	if n := scrape(t, metrics, `sipbridge_calls_total{direction="out",result="answered"}`); n != "1" {
		t.Errorf("answered calls: %s", n)
	}

	hs.set(func() { hs.down = true })
	eventually(t, "not ready", func() bool {
		err := askReady(listen)
		return err != nil && strings.Contains(err.Error(), "the homeserver doesn't answer")
	})
	hs.set(func() { hs.down = false })
	eventually(t, "ready again", func() bool { return askReady(listen) == nil })

	// A call going on when the bridge is stopped is ended first
	send(map[string]any{"type": callMemberType, "state_key": device, "content": join})
	eventually(t, "a second call", func() bool {
		return scrape(t, metrics, "sipbridge_calls_active") == "1" && len(lk.room(dial.RoomName)) == 1
	})
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("stopped: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("doesn't stop")
	}
	if len(lk.room(dial.RoomName)) != 0 || !hs.saw(ghost, "send/m.room.message", "restarting")() {
		t.Error("stopped without ending the call")
	}
	if askReady(listen) == nil {
		t.Error("still listening")
	}
}

func (f *fakeLKServer) room(name string) map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for id := range f.rooms[name] {
		out[id] = true
	}
	return out
}

// scrape returns one metric's value, as Prometheus would read it.
func scrape(t *testing.T, addr, name string) string {
	t.Helper()
	res, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	for l := range strings.Lines(string(body)) {
		if v, ok := strings.CutPrefix(l, name+" "); ok {
			return strings.TrimSpace(v)
		}
	}
	return "missing"
}

func TestRunRefuses(t *testing.T) {
	cfg := &Config{}
	cfg.AppService.Registration = filepath.Join(t.TempDir(), "none.yaml")
	if err := run(context.Background(), cfg, zerolog.Nop()); err == nil || !strings.Contains(err.Error(), "registration") {
		t.Fatalf("without a registration: %v", err)
	}
}

func TestLiveKitClient(t *testing.T) {
	old := dialRetryAfter
	dialRetryAfter = time.Millisecond
	defer func() { dialRetryAfter = old }()
	ctx := context.Background()
	lk := &fakeLKServer{}
	cfg := &Config{livekitSecret: "a-secret-of-at-least-32-characters"}
	cfg.LiveKit.URL, cfg.LiveKit.APIKey, cfg.LiveKit.OutboundTrunk, cfg.LiveKit.PickupTrunk = lk.serve(t), "k", "pbx", "nobody"
	if _, err := newLiveKit(ctx, cfg); err == nil || !strings.Contains(err.Error(), `"nobody"`) {
		t.Fatalf("a trunk that doesn't exist: %v", err)
	}
	cfg.LiveKit.PickupTrunk = "bridge"
	c, err := newLiveKit(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if phone, others, err := c.Present(ctx, "room", "ghost"); phone || others || err != nil {
		t.Fatalf("a room that's gone: %v %v %v", phone, others, err)
	}
	noServer := twirp.NewError(twirp.Unavailable, "no response from servers")
	lk.failing = []error{noServer, noServer}
	if err := c.Dial(ctx, DialRequest{Room: "room", Identity: "ghost", To: "pickup-1", Pickup: true, CallID: "x", User: "@u:k", Ring: time.Second, MaxLength: time.Minute}); err != nil {
		t.Fatalf("tried again: %v", err)
	}
	last := lk.dials[len(lk.dials)-1]
	if len(lk.dials) != 3 || last.SipTrunkId != "ST_bridge" || last.Headers[callIDHeader] != "x" || last.Headers["X-Matrix-User"] != "" || last.MaxCallDuration.AsDuration() != time.Minute {
		t.Fatalf("%d dials, the last %+v", len(lk.dials), last)
	}
	lk.failing = []error{twirp.NewError(twirp.Unavailable, "sip status: 486: Busy Here")}
	if err := c.Dial(ctx, DialRequest{Room: "room", Identity: "ghost2", To: "1"}); err == nil || len(lk.dials) != 4 || sipStatus(err) != 486 {
		t.Fatalf("busy isn't tried again: %v, %d dials", err, len(lk.dials))
	}
	// As LiveKit answers now: with the status on its own
	lk.failing = []error{xtwirp.ToError((&livekit.SIPStatus{Code: 603, Status: "Decline"}).GRPCStatus().Err())}
	if err := c.Dial(ctx, DialRequest{Room: "room", Identity: "ghost2", To: "1"}); err == nil || sipStatus(err) != 603 {
		t.Fatalf("declined: %v", err)
	}
	if phone, others, err := c.Present(ctx, "room", "ghost"); !phone || others || err != nil {
		t.Fatalf("%v %v %v", phone, others, err)
	}
	if phone, others, _ := c.Present(ctx, "room", "someone"); phone || !others {
		t.Fatalf("%v %v", phone, others)
	}
	if rooms, err := c.ActiveRooms(ctx); err != nil || !rooms["room"] {
		t.Fatalf("%v %v", rooms, err)
	}
	if err := c.Remove(ctx, "room", "ghost"); err != nil || len(lk.room("room")) != 0 {
		t.Fatalf("%v", err)
	}
}
