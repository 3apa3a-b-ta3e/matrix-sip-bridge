package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// readyPath answers 200 while the bridge can do its work, and 503 with the reason while it can't
// (README.md, "Monitoring"). The path is the one mautrix's bridges use.
const readyPath = "/_matrix/mau/ready"

// checkEvery: how often the homeserver and LiveKit are asked whether they answer.
var checkEvery = 30 * time.Second

// health knows whether the bridge can do its work: the bot is set up, and the homeserver and LiveKit
// answer. Registrations at the PBX don't count: one user's wrong password isn't the bridge's state.
type health struct {
	homeserver, livekit func(context.Context) error

	mu      sync.Mutex
	started bool // the bot's user is ready
	wrong   []string
}

// answers asks for url once; mautrix's client would try again for a while, and hide an outage.
func answers(url string) func(context.Context) error {
	return func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return errors.New(res.Status)
		}
		return nil
	}
}

// watch checks until ctx ends.
func (h *health) watch(ctx context.Context, log zerolog.Logger) {
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	before := ""
	for {
		var wrong []string
		for _, c := range []struct {
			name string
			ask  func(context.Context) error
		}{{"the homeserver", h.homeserver}, {"LiveKit", h.livekit}} {
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := c.ask(cctx); err != nil {
				wrong = append(wrong, c.name+" doesn't answer")
				log.Debug().Err(err).Str("asked", c.name).Msg("health check")
			}
			cancel()
		}
		if ctx.Err() != nil {
			return
		}
		h.mu.Lock()
		h.started, h.wrong = true, wrong
		h.mu.Unlock()
		if now := strings.Join(wrong, "; "); now != before {
			if before = now; now != "" {
				log.Warn().Str("why", now).Msg("not ready")
			} else {
				log.Info().Msg("ready again")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (h *health) why() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.started {
		return "starting: waiting for the homeserver"
	}
	return strings.Join(h.wrong, "; ")
}

// handle answers readyPath and leaves everything else to next.
func (h *health) handle(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != readyPath {
			next.ServeHTTP(w, r)
			return
		}
		why := h.why()
		w.Header().Set("Content-Type", "application/json")
		if why != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ready": why == "", "why": why})
	})
}

// askReady is -healthcheck: it asks the bridge that listens on appservice.listen.
func askReady(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "localhost"
	}
	c := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}} // not through a proxy
	res, err := c.Get("http://" + net.JoinHostPort(host, port) + readyPath)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var body struct{ Why string }
	_ = json.NewDecoder(res.Body).Decode(&body)
	if res.StatusCode != http.StatusOK {
		return errors.New("not ready: " + cmp.Or(body.Why, fmt.Sprint(res.StatusCode)))
	}
	return nil
}
