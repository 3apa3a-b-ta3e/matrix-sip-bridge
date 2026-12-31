package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
)

// ARIEvent is the part of an Asterisk REST Interface event the bridge uses.
type ARIEvent struct {
	Type    string   `json:"type"`
	Args    []string `json:"args"`
	Channel struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Caller struct {
			Name   string `json:"name"`
			Number string `json:"number"`
		} `json:"caller"`
	} `json:"channel"`
}

// ariClient talks to Asterisk's ARI: REST for actions, a websocket for the events of the Stasis
// application.
type ariClient struct {
	base, app, user, pass string
	http                  *http.Client
}

func newARI(cfg *Config) *ariClient {
	return &ariClient{base: strings.TrimSuffix(cfg.ARI.URL, "/") + "/ari", app: cfg.ARI.App,
		user: cfg.ARI.User, pass: cfg.ariPassword, http: &http.Client{Timeout: 10 * time.Second}}
}

func (a *ariClient) do(ctx context.Context, method, path string, q url.Values) ([]byte, error) {
	u := a.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(a.user, a.pass)
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ARI %s %s: %s %s", method, path, resp.Status, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// Info asks Asterisk for its version: a check that ARI answers and the login works.
func (a *ariClient) Info(ctx context.Context) (string, error) {
	body, err := a.do(ctx, http.MethodGet, "/asterisk/info", url.Values{"only": {"system"}})
	if err != nil {
		return "", err
	}
	var info struct {
		System struct {
			Version string `json:"version"`
		} `json:"system"`
	}
	_ = json.Unmarshal(body, &info)
	return info.System.Version, nil
}

func (a *ariClient) Ring(ctx context.Context, ch string) error {
	_, err := a.do(ctx, http.MethodPost, "/channels/"+url.PathEscape(ch)+"/ring", nil)
	return err
}

func (a *ariClient) Answer(ctx context.Context, ch string) error {
	_, err := a.do(ctx, http.MethodPost, "/channels/"+url.PathEscape(ch)+"/answer", nil)
	return err
}

func (a *ariClient) Hangup(ctx context.Context, ch string) error {
	_, err := a.do(ctx, http.MethodDelete, "/channels/"+url.PathEscape(ch), nil)
	return err
}

// Continue hands a channel back to the dialplan, at the priority after Stasis().
func (a *ariClient) Continue(ctx context.Context, ch string) error {
	_, err := a.do(ctx, http.MethodPost, "/channels/"+url.PathEscape(ch)+"/continue", nil)
	return err
}

// Bridge puts channels in a new mixing bridge and returns its ID.
func (a *ariClient) Bridge(ctx context.Context, channels ...string) (string, error) {
	body, err := a.do(ctx, http.MethodPost, "/bridges", url.Values{"type": {"mixing"}})
	if err != nil {
		return "", err
	}
	var br struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &br); err != nil || br.ID == "" {
		return "", fmt.Errorf("ARI: no bridge ID in %s", body)
	}
	_, err = a.do(ctx, http.MethodPost, "/bridges/"+url.PathEscape(br.ID)+"/addChannel",
		url.Values{"channel": {strings.Join(channels, ",")}})
	return br.ID, err
}

func (a *ariClient) DestroyBridge(ctx context.Context, id string) error {
	_, err := a.do(ctx, http.MethodDelete, "/bridges/"+url.PathEscape(id), nil)
	return err
}

// ariPingEvery is how often the event websocket is checked.
var ariPingEvery = 30 * time.Second

// Events connects to the application's event websocket and calls handle for each event until
// ctx ends, reconnecting after errors. Asterisk drops channels from a Stasis app whose websocket
// is gone, so a call in progress may be lost across a reconnect; new calls work again at once.
func (a *ariClient) Events(ctx context.Context, log zerolog.Logger, handle func(ARIEvent)) {
	ws := strings.Replace(a.base, "http", "ws", 1) + "/events?" + url.Values{
		"app": {a.app}, "api_key": {a.user + ":" + a.pass}}.Encode()
	for wait := time.Second; ctx.Err() == nil; {
		conn, _, err := websocket.Dial(ctx, ws, nil)
		if err != nil {
			log.Warn().Err(redact(err, a.pass)).Dur("retry_in", wait).Msg("ARI events: can't connect")
		} else {
			log.Info().Str("app", a.app).Msg("ARI events: connected")
			wait = time.Second
			conn.SetReadLimit(1 << 20)
			// A connection that died silently (a NAT or VPN restarted in between) would block
			// Read forever while Asterisk has dropped the app: a ping every 30 s finds out, and the
			// connection is closed so Read returns and the loop reconnects
			pctx, stopPing := context.WithCancel(ctx)
			go func() {
				t := time.NewTicker(ariPingEvery)
				defer t.Stop()
				for {
					select {
					case <-pctx.Done():
						return
					case <-t.C:
					}
					tctx, cancel := context.WithTimeout(pctx, ariPingEvery/2)
					err := conn.Ping(tctx)
					cancel()
					if err != nil && pctx.Err() == nil {
						log.Warn().Err(redact(err, a.pass)).Msg("ARI events: no answer to ping; reconnecting")
						_ = conn.CloseNow()
						return
					}
				}
			}()
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					log.Warn().Err(redact(err, a.pass)).Msg("ARI events: disconnected")
					break
				}
				var ev ARIEvent
				if err := json.Unmarshal(data, &ev); err != nil {
					log.Warn().Err(err).Msg("ARI events: bad event")
					continue
				}
				handle(ev)
			}
			stopPing()
			_ = conn.CloseNow()
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		if wait < 30*time.Second {
			wait *= 2
		}
	}
}

// redact keeps the ARI password out of logged errors (the websocket URL carries it).
func redact(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), url.QueryEscape(secret), "***"))
}
