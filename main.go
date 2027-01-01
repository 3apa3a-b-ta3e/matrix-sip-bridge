// matrix-sip-bridge: phone calls in Element through a FreePBX/Asterisk PBX (docs/DESIGN.md).
// Calls out (M1): a user starts a DM with @sip_<number>, starts a call there, and the bridge has
// LiveKit dial the number through FreePBX as that ghost, which Element Call then plays as an
// ordinary call member. Calls in (M2, inbound.go): FreePBX holds a call for a user's extension in
// Stasis; the bridge rings the user in Element and, on answer, joins the call to LiveKit through ARI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func main() {
	cfgPath := flag.String("config", "/config/config.yaml", "config file")
	healthcheck := flag.Bool("healthcheck", false, "ask the bridge running with this config file whether it is ready, and exit: 0 if it is")
	showVersion := flag.Bool("version", false, "print the version and exit")
	check := flag.Bool("check-config", false, "check the config file and exit: 1 if anything in it is wrong; secrets missing in the environment are only mentioned")
	flag.Parse()
	if *showVersion {
		fmt.Println("sip-bridge", version)
		return
	}
	log := zerolog.New(os.Stdout).With().Timestamp().Logger()

	cfg, err := LoadConfig(*cfgPath)
	if *check {
		os.Exit(reportConfig(os.Stdout, *cfgPath, err))
	}
	var wrong *ConfigError
	if errors.As(err, &wrong) {
		log.Fatal().Strs("problems", append(wrong.Problems, wrong.Missing...)).Str("file", *cfgPath).Msg("config")
	} else if err != nil {
		log.Fatal().Err(err).Msg("config")
	}
	if *healthcheck {
		if err := askReady(cfg.AppService.Listen); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, log); err != nil {
		log.Fatal().Err(err).Msg("sip-bridge stopped")
	}
}

// version is set when the image is built (Dockerfile).
var version = "dev"

// run is the bridge, until ctx ends (nil) or something it can't do without fails.
func run(ctx context.Context, cfg *Config, log zerolog.Logger) error {
	reg, err := appservice.LoadRegistration(cfg.AppService.Registration)
	if err != nil {
		return fmt.Errorf("registration: %w", err)
	}
	as, err := appservice.CreateFull(appservice.CreateOpts{
		Registration:     reg,
		HomeserverDomain: cfg.Homeserver.Domain,
		HomeserverURL:    cfg.Homeserver.URL,
	})
	if err != nil {
		return fmt.Errorf("appservice: %w", err)
	}
	as.Log = log.With().Str("component", "appservice").Logger()
	as.QueryHandler = queryHandler{as: as}

	// The connection to the PBX outlives ctx: the calls are ended over it first
	pbxCtx, stopPBX := context.WithCancel(context.Background())
	defer stopPBX()

	// LiveKit may still be starting when the stack comes up together: wait for it (2 minutes)
	var lk *lkClient
	for attempt := 1; ; attempt++ {
		lk, err = newLiveKit(ctx, cfg)
		if err == nil {
			break
		}
		if attempt == 24 || ctx.Err() != nil {
			return fmt.Errorf("livekit: %w", err)
		}
		log.Warn().Err(err).Int("attempt", attempt).Msg("LiveKit not answering yet; retrying in 5 s")
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
		}
	}
	rooms, err := LoadRooms(cfg.StatePath)
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if rooms.Damaged != nil {
		log.Error().Err(rooms.Damaged).Msg("the phone rooms' file is damaged: using its backup, which may lack the last change")
	}
	mx := asMatrix{as: as}
	if cfg.puppetToken != "" {
		mx.puppet = &puppet{as: as, token: cfg.puppetToken, domain: cfg.Homeserver.Domain}
		log.Info().Msg("double puppeting is on: first calls from new numbers ring")
	}
	b := NewBridge(cfg, mx, lk, rooms, log)
	blog := log.With().Str("component", "bot").Logger()
	var logins *Logins
	switch {
	case cfg.credentialsKey == "":
		if cfg.PBX.Mode == "register" {
			blog.Info().Msg("no SIPBRIDGE_CREDENTIALS_KEY: logins through the bot are off")
		}
	case cfg.PBX.Mode != "register":
		blog.Warn().Msg("SIPBRIDGE_CREDENTIALS_KEY set, but logins need pbx.mode: register; they are off")
	default:
		if logins, err = LoadLogins(cfg.LoginsPath, cfg.credentialsKey); err != nil {
			return fmt.Errorf("logins: %w", err)
		}
		if logins.Damaged != nil {
			blog.Error().Err(logins.Damaged).Msg("the logins' file is damaged: using its backup, which may lack the last change")
		}
	}
	// The bot's end-to-end encryption (botcrypto.go): its database now, its device once Synapse answers
	var bc *botCrypto
	switch {
	case !cfg.BotEncryption:
	case logins == nil:
		blog.Warn().Msg("bot_encryption is on, but logins are off: no encryption")
	default:
		if bc, err = openBotCrypto(ctx, as, cfg.CryptoPath, cfg.credentialsKey, log.With().Str("component", "crypto").Logger()); err != nil {
			return fmt.Errorf("bot encryption: %w", err)
		}
	}
	bot := NewBot(as.BotMXID().String(), cfg, botMX{asMatrix: asMatrix{as: as}, c: bc}, nil, logins, blog)
	bot.callTo = b.CallTo
	if bc != nil {
		bot.e2ee = bc.up
	}
	// Before anything is registered at a PBX: without this port the bridge would hear nothing from
	// Matrix. Events wait until their processor runs
	h := &health{homeserver: answers(strings.TrimRight(cfg.Homeserver.URL, "/") + "/_matrix/client/versions"), livekit: lk.Ping}
	failed, stopListening, err := listen(h.handle(as.Router), as.Middleware, cfg.AppService.Listen)
	if err != nil {
		return fmt.Errorf("can't listen for the homeserver on %s: %w", cfg.AppService.Listen, err)
	}
	defer stopListening()
	if cfg.Metrics.Listen != "" {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", b.metrics.handler())
		_, stopMetrics, err := listen(mux, nil, cfg.Metrics.Listen)
		if err != nil {
			return fmt.Errorf("can't listen for metrics on %s: %w", cfg.Metrics.Listen, err)
		}
		defer stopMetrics()
	}
	sipDone := make(chan struct{})
	close(sipDone)
	switch {
	case cfg.PBX.Mode == "register":
		slog := log.With().Str("component", "sip").Logger()
		sp, err := newSIPPBX(cfg, slog)
		if err != nil {
			return fmt.Errorf("sip: %w", err)
		}
		sp.emit = b.OnARI
		b.pbx = sp
		b.metrics.registrations = sp.Status
		b.hasLogin = sp.HasLogin
		bot.acc = sp
		sp.onStatus, sp.onRefused = bot.RegistrationChanged, bot.CallRefused
		bot.RestoreLogins() // registered once Run is up
		if logins != nil {
			blog.Info().Int("logins", len(logins.Users())).Strs("logins_allowed", cfg.LoginsAllowed).Strs("servers_allowed", cfg.ServersAllowed).Msg("logins through the bot are on")
		}
		sipDone = make(chan struct{})
		go func() { defer close(sipDone); sp.Run(pbxCtx) }()
		slog.Info().Str("listen", cfg.SIP.Listen).Str("advertise", cfg.SIP.Advertise).Int("accounts", len(sp.accounts)).Msg("registration mode")
	case cfg.ARIOff != "":
		log.Warn().Str("why", cfg.ARIOff).Msg("calls in are off")
	case cfg.ARI.URL != "":
		ari := newARI(cfg)
		b.pbx = ari
		alog := log.With().Str("component", "ari").Logger()
		if v, err := ari.Info(ctx); err != nil {
			alog.Warn().Err(err).Msg("ARI not answering yet (calls in work once it does)")
		} else {
			alog.Info().Str("asterisk", v).Msg("ARI reachable")
		}
		if plainRemote(cfg.ARI.URL) {
			alog.Warn().Msg("ari.url is plain http to another host: the ARI password can be read on the way unless the network is private (a VPN, a Docker network)")
		}
		go ari.Events(pbxCtx, alog, b.OnARI, func() { b.SyncChannels(pbxCtx, ari) })
	}

	b.CleanUpLiveKit(ctx)

	// Each room's events are handled in the order they came: the processor calls the handlers one
	// after another (its default is a goroutine each), and they only queue the work
	ep := appservice.NewEventProcessor(as)
	ep.ExecMode = appservice.Sync
	q := newQueues(log)
	bg := context.Background()
	ep.On(event.StateMember, func(_ context.Context, evt *event.Event) {
		m := evt.Content.AsMember()
		if evt.StateKey == nil {
			return
		}
		room, target := evt.RoomID.String(), id.UserID(*evt.StateKey)
		switch m.Membership {
		case event.MembershipLeave, event.MembershipBan:
			q.add(room, func() { b.OnUserLeft(bg, room, target.String()) })
		case event.MembershipInvite:
			if target == as.BotMXID() {
				q.add(room, func() { bot.OnInvite(bg, room, evt.Sender.String()) })
			} else if _, ok := DialString(target.Localpart()); ok && target.Homeserver() == cfg.Homeserver.Domain {
				q.add(room, func() { b.OnInvite(bg, room, target.String(), evt.Sender.String()) })
			}
		}
	})
	ep.On(event.EventMessage, func(_ context.Context, evt *event.Event) {
		if msg := evt.Content.AsMessage(); msg.MsgType == event.MsgText {
			room := evt.RoomID.String()
			q.add(room, func() { bot.OnMessage(bg, room, evt.Sender.String(), evt.ID.String(), msg.Body) })
			// DTMF in phone rooms: a queue of its own, so that hanging up doesn't wait for the digits
			if msg.RelatesTo.GetReplaceID() == "" { // an edit repeats the message, with a * in front
				q.add("digits "+room, func() { b.OnMessage(bg, room, evt.Sender.String(), evt.ID.String(), msg.Body) })
			}
		}
	})
	ep.On(event.StateEncryption, func(_ context.Context, evt *event.Event) {
		room := evt.RoomID.String()
		q.add(room, func() { b.OnEncrypted(bg, room) })
	})
	if bc != nil {
		bc.listen(ep)
		ep.On(event.EventEncrypted, func(_ context.Context, evt *event.Event) {
			if !bc.up() || !bot.Accepts(evt.Sender.String(), evt.RoomID.String()) {
				return
			}
			q.add(evt.RoomID.String(), func() {
				dec, err := bc.decrypt(bg, evt)
				if err != nil {
					blog.Warn().Err(err).Str("room", evt.RoomID.String()).Str("user", evt.Sender.String()).Msg("can't decrypt a message to the bot")
					bot.say(bg, evt.RoomID.String(), "⚠️ I couldn't decrypt your message. Send it again; if this keeps happening, invite me to a new DM.")
					return
				}
				if msg := dec.Content.AsMessage(); dec.Type == event.EventMessage && msg.MsgType == event.MsgText {
					bot.OnMessage(bg, evt.RoomID.String(), evt.Sender.String(), evt.ID.String(), msg.Body)
				}
			})
		})
	}
	ep.On(callMemberEventType, func(_ context.Context, evt *event.Event) {
		room, received := evt.RoomID.String(), time.Now()
		m := CallMember{StateKey: evt.GetStateKey(), Content: evt.Content.Raw, Timestamp: evt.Timestamp}
		if evt.Unsigned.Age > 0 { // by the homeserver's clock alone
			m.Age = time.Duration(evt.Unsigned.Age) * time.Millisecond
		} else {
			m.Age = max(0, received.Sub(time.UnixMilli(evt.Timestamp)))
		}
		q.add(room, func() {
			m.Age += time.Since(received)
			b.OnCallMember(bg, room, evt.Sender.String(), m)
		})
	})
	ep.On(declineEventType, func(_ context.Context, evt *event.Event) {
		rel, _ := evt.Content.Raw["m.relates_to"].(map[string]any)
		ref, _ := rel["event_id"].(string)
		room := evt.RoomID.String()
		q.add(room, func() { b.OnDecline(room, evt.Sender.String(), ref) })
	})
	go ep.Start(ctx)

	// Synapse may still be starting when the stack comes up together: keep trying in the background
	go func() {
		cleaned := false
		for {
			err := as.BotIntent().EnsureRegistered(ctx)
			if err == nil && !cleaned {
				// Asked for itself: EnsureRegistered may know from crypto.db that the bot is registered
				if _, err = as.BotIntent().Whoami(ctx); err == nil { // Synapse answers
					cleaned = true
					go b.CleanUpMemberships(ctx)
				}
			}
			if err == nil {
				err = as.BotIntent().SetDisplayName(ctx, "SIP bridge bot")
			}
			if err == nil && bc != nil && !bc.up() {
				err = bc.start(ctx)
			}
			if err == nil {
				blog.Info().Str("bot", as.BotMXID().String()).Bool("encryption", bc != nil).Msg("bot user ready")
				h.watch(ctx, log)
				return
			}
			blog.Warn().Err(err).Msg("registering the bot user failed; retrying in 30 s")
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
		}
	}()
	log.Info().Str("version", version).Str("listen", cfg.AppService.Listen).Int("users", len(cfg.Users)).Msg("sip-bridge started")
	var broken error
	select {
	case <-ctx.Done():
	case err := <-failed:
		log.Error().Err(err).Msg("the listener for the homeserver failed: stopping")
		broken = fmt.Errorf("the listener for the homeserver failed: %w", err)
	}
	// Docker kills a container 10 s after asking it to stop; unregistering takes up to 3 s of that
	sctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	b.Shutdown(sctx)
	cancel()
	stopPBX()
	stopListening()
	<-sipDone // registration mode: the accounts unregistered
	return broken
}

// reportConfig is -check-config: it says what LoadConfig found, and returns the exit code.
func reportConfig(w io.Writer, path string, err error) int {
	var wrong *ConfigError
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(w, "%s: fine\n", path)
		return 0
	case !errors.As(err, &wrong):
		_, _ = fmt.Fprintln(w, err)
		return 1
	}
	for _, p := range wrong.Problems {
		_, _ = fmt.Fprintf(w, "%s: %s\n", path, p)
	}
	for _, m := range wrong.Missing {
		_, _ = fmt.Fprintf(w, "not checked: %s\n", m)
	}
	if len(wrong.Problems) > 0 {
		return 1
	}
	_, _ = fmt.Fprintf(w, "%s: fine\n", path)
	return 0
}

// plainRemote: an http URL to another host than this one.
func plainRemote(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Hostname() == "localhost" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip == nil || !ip.IsLoopback()
}

// listen opens a port (the one that Synapse sends events to, and that for metrics). It serves it until
// stop is called, or sends on failed why it can't any more.
func listen(h http.Handler, middleware []exhttp.Middleware, addr string) (failed <-chan error, stop func(), err error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	srv := &http.Server{Handler: exhttp.ApplyMiddleware(h, middleware...), ReadHeaderTimeout: 30 * time.Second, Protocols: &http.Protocols{}}
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	ch := make(chan error, 1)
	go func() {
		if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			ch <- err
		}
	}()
	return ch, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}, nil
}
