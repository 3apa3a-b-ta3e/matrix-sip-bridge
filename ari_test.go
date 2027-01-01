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
