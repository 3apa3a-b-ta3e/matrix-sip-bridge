package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
)

// fakeAsterisk is Asterisk's ARI as far as the bridge uses its events and channel list.
type fakeAsterisk struct {
	t    *testing.T
	mu   sync.Mutex
	urls []string
	conn chan *websocket.Conn
}

func (f *fakeAsterisk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.urls = append(f.urls, r.URL.String())
	f.mu.Unlock()
	if user, pass, ok := r.BasicAuth(); !ok || user != "sip-bridge" || pass != "ari-s3cret" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/ari/events":
		if r.URL.Query().Get("app") != "sip-bridge" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			f.t.Error(err)
			return
		}
		f.conn <- c
		<-c.CloseRead(context.Background()).Done()
	case "/ari/applications/sip-bridge":
		_, _ = w.Write([]byte(`{"name":"sip-bridge","channel_ids":["1700000000.1","1700000000.2"],"bridge_ids":["b"],"endpoint_ids":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestARIEvents(t *testing.T) {
	ast := &fakeAsterisk{t: t, conn: make(chan *websocket.Conn, 4)}
	srv := httptest.NewServer(ast)
	defer srv.Close()
	cfg := &Config{ariPassword: "ari-s3cret"}
	cfg.ARI.URL, cfg.ARI.User, cfg.ARI.App = srv.URL+"/", "sip-bridge", "sip-bridge"
	a := newARI(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	there, err := a.Channels(ctx)
	if err != nil || len(there) != 2 || !there["1700000000.2"] {
		t.Fatalf("channels: %v, %v", there, err)
	}

	events, connected := make(chan ARIEvent, 4), make(chan struct{}, 4)
	stopped := make(chan struct{})
	go func() {
		a.Events(ctx, zerolog.Nop(), func(ev ARIEvent) { events <- ev }, func() { connected <- struct{}{} })
		close(stopped)
	}()
	for _, round := range []string{"first", "after a lost connection"} {
		var c *websocket.Conn
		select {
		case c = <-ast.conn:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no connection", round)
		}
		select {
		case <-connected:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: connected not called", round)
		}
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"StasisStart","args":["in","201"],"channel":{"id":"x","caller":{"number":"5551234"}}}`)); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-events:
			if ev.Type != "StasisStart" || ev.Channel.ID != "x" || ev.Channel.Caller.Number != "5551234" {
				t.Fatalf("%s: %+v", round, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no event", round)
		}
		_ = c.CloseNow()
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Events went on after its context ended")
	}
	ast.mu.Lock()
	defer ast.mu.Unlock()
	for _, u := range ast.urls { // URLs end up in logs
		if strings.Contains(u, "s3cret") || strings.Contains(u, "api_key") {
			t.Errorf("the password is in the URL: %s", u)
		}
	}
}

func TestPlainRemote(t *testing.T) {
	for u, want := range map[string]bool{
		"http://pbx:8088": true, "http://192.0.2.1:8088": true,
		"https://pbx:8089": false, "http://localhost:8088": false, "http://127.0.0.1:8088": false, "http://[::1]:8088": false,
	} {
		if got := plainRemote(u); got != want {
			t.Errorf("%s: %v, want %v", u, got, want)
		}
	}
}

// The requests to Asterisk, and what becomes of its refusals.
func TestARIRequests(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = r.ParseForm()
		got = append(got, r.Method+" "+r.URL.EscapedPath()+" "+r.Form.Encode())
		switch {
		case r.URL.Path == "/ari/asterisk/info":
			_, _ = w.Write([]byte(`{"system":{"version":"20.9.3"}}`))
		case r.URL.Path == "/ari/bridges":
			_, _ = w.Write([]byte(`{"id":"br/1"}`))
		case strings.HasPrefix(r.URL.Path, "/ari/channels/gone"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Channel not found"}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	cfg := &Config{ariPassword: "ari-s3cret"}
	cfg.ARI.URL, cfg.ARI.User, cfg.ARI.App = srv.URL, "sip-bridge", "sip-bridge"
	a, ctx := newARI(cfg), context.Background()
	if v, err := a.Info(ctx); err != nil || v != "20.9.3" {
		t.Errorf("version %q, %v", v, err)
	}
	for name, f := range map[string]func(context.Context, string) error{"ring": a.Ring, "answer": a.Answer, "continue": a.Continue, "hang up": a.Hangup} {
		if err := f(ctx, "PJSIP/201-0001"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := f(ctx, "gone"); err == nil || !strings.Contains(err.Error(), "Channel not found") || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s, no such channel: %v", name, err)
		}
	}
	if id, err := a.Bridge(ctx, "a", "b"); err != nil || id != "br/1" {
		t.Errorf("bridge %q, %v", id, err)
	}
	if err := a.DestroyBridge(ctx, "br/1"); err != nil {
		t.Error(err)
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(got, "\n")
	for _, want := range []string{"GET /ari/asterisk/info only=system", "POST /ari/channels/PJSIP%2F201-0001/ring", "POST /ari/channels/PJSIP%2F201-0001/answer",
		"POST /ari/channels/PJSIP%2F201-0001/continue", "DELETE /ari/channels/PJSIP%2F201-0001", "POST /ari/bridges type=mixing",
		"POST /ari/bridges/br%2F1/addChannel channel=a%2Cb", "DELETE /ari/bridges/br%2F1"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %s in:\n%s", want, all)
		}
	}
}
