// matrix-sip-bridge: phone calls in Element through a FreePBX/Asterisk PBX (docs/DESIGN.md).
// Calls out (M1): a user starts a DM with @sip_<number>, starts a call there, and the bridge has
// LiveKit dial the number through FreePBX as that ghost, which Element Call then plays as an
// ordinary call member. Calls in (M2, inbound.go): FreePBX holds a call for a user's extension in
// Stasis; the bridge rings the user in Element and, on answer, joins the call to LiveKit through ARI.
package main

import (
	"context"
	"flag"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func main() {
	cfgPath := flag.String("config", "/config/config.yaml", "config file")
	flag.Parse()
	log := zerolog.New(os.Stdout).With().Timestamp().Logger()

	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		log.Fatal().Err(err).Msg("config")
	}
	reg, err := appservice.LoadRegistration(cfg.AppService.Registration)
	if err != nil {
		log.Fatal().Err(err).Msg("registration")
	}
	as, err := appservice.CreateFull(appservice.CreateOpts{
		Registration:     reg,
		HomeserverDomain: cfg.Homeserver.Domain,
		HomeserverURL:    cfg.Homeserver.URL,
		HostConfig:       appservice.HostConfig{Hostname: "0.0.0.0", Port: listenPort(cfg.AppService.Listen)},
	})
	if err != nil {
		log.Fatal().Err(err).Msg("appservice")
	}
	as.Log = log.With().Str("component", "appservice").Logger()
	as.QueryHandler = queryHandler{as: as}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// LiveKit may still be starting when the stack comes up together: wait for it (2 minutes)
	var lk *lkClient
	for attempt := 1; ; attempt++ {
		lk, err = newLiveKit(ctx, cfg)
		if err == nil {
			break
		}
		if attempt == 24 || ctx.Err() != nil {
			log.Fatal().Err(err).Msg("livekit")
		}
		log.Warn().Err(err).Int("attempt", attempt).Msg("LiveKit not answering yet; retrying in 5 s")
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
		}
	}
	rooms, err := LoadRooms(cfg.StatePath)
	if err != nil {
		log.Fatal().Err(err).Msg("state")
	}
	b := NewBridge(cfg, asMatrix{as: as}, lk, rooms, log)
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
			log.Fatal().Err(err).Msg("logins")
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
			log.Fatal().Err(err).Msg("bot encryption")
		}
	}
	bot := NewBot(as.BotMXID().String(), cfg, botMX{asMatrix: asMatrix{as: as}, c: bc}, nil, logins, blog)
	bot.callTo = b.CallTo
	if bc != nil {
		bot.e2ee = bc.up
	}
	sipDone := make(chan struct{})
	close(sipDone)
	switch {
	case cfg.PBX.Mode == "register":
		slog := log.With().Str("component", "sip").Logger()
		sp, err := newSIPPBX(cfg, slog)
		if err != nil {
			log.Fatal().Err(err).Msg("sip")
		}
		sp.emit = b.OnARI
		b.pbx = sp
		b.hasLogin = sp.HasLogin
		bot.acc = sp
		sp.onStatus = bot.RegistrationChanged
		bot.RestoreLogins() // registered once Run is up
		if logins != nil {
			blog.Info().Int("logins", len(logins.Users())).Strs("logins_allowed", cfg.LoginsAllowed).Strs("servers_allowed", cfg.ServersAllowed).Msg("logins through the bot are on")
		}
		sipDone = make(chan struct{})
		go func() { defer close(sipDone); sp.Run(ctx) }()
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
		go ari.Events(ctx, alog, b.OnARI)
	}

	ep := appservice.NewEventProcessor(as)
	ep.On(event.StateMember, func(ctx context.Context, evt *event.Event) {
		m := evt.Content.AsMember()
		if evt.StateKey == nil {
			return
		}
		if m.Membership == event.MembershipLeave || m.Membership == event.MembershipBan {
			go b.OnUserLeft(context.Background(), evt.RoomID.String(), *evt.StateKey)
			return
		}
		if m.Membership != event.MembershipInvite {
			return
		}
		target := id.UserID(*evt.StateKey)
		if target == as.BotMXID() {
			go bot.OnInvite(context.Background(), evt.RoomID.String(), evt.Sender.String())
			return
		}
		if _, ok := DialString(target.Localpart()); ok && target.Homeserver() == cfg.Homeserver.Domain {
			b.OnInvite(ctx, evt.RoomID.String(), target.String(), evt.Sender.String())
		}
	})
	ep.On(event.EventMessage, func(ctx context.Context, evt *event.Event) {
		if msg := evt.Content.AsMessage(); msg.MsgType == event.MsgText {
			go bot.OnMessage(context.Background(), evt.RoomID.String(), evt.Sender.String(), evt.ID.String(), msg.Body)
			go b.OnMessage(context.Background(), evt.RoomID.String(), evt.Sender.String(), msg.Body) // DTMF in phone rooms
		}
	})
	if bc != nil {
		bc.listen(ep)
		ep.On(event.EventEncrypted, func(ctx context.Context, evt *event.Event) {
			if !bc.up() || !bot.Accepts(evt.Sender.String(), evt.RoomID.String()) {
				return
			}
			go func() {
				ctx := context.Background()
				dec, err := bc.decrypt(ctx, evt)
				if err != nil {
					blog.Warn().Err(err).Str("room", evt.RoomID.String()).Str("user", evt.Sender.String()).Msg("can't decrypt a message to the bot")
					bot.say(ctx, evt.RoomID.String(), "⚠️ I couldn't decrypt your message. Send it again; if this keeps happening, invite me to a new DM.")
					return
				}
				if msg := dec.Content.AsMessage(); dec.Type == event.EventMessage && msg.MsgType == event.MsgText {
					bot.OnMessage(ctx, evt.RoomID.String(), evt.Sender.String(), evt.ID.String(), msg.Body)
				}
			}()
		})
	}
	ep.On(callMemberEventType, func(ctx context.Context, evt *event.Event) {
		b.OnCallMember(ctx, evt.RoomID.String(), evt.Sender.String(), evt.Content.Raw)
	})
	ep.On(declineEventType, func(ctx context.Context, evt *event.Event) {
		rel, _ := evt.Content.Raw["m.relates_to"].(map[string]any)
		ref, _ := rel["event_id"].(string)
		b.OnDecline(evt.RoomID.String(), evt.Sender.String(), ref)
	})
	go ep.Start(ctx)

	// Synapse may still be starting when the stack comes up together: keep trying in the background
	go func() {
		for {
			err := as.BotIntent().EnsureRegistered(ctx)
			if err == nil {
				err = as.BotIntent().SetDisplayName(ctx, "SIP bridge bot")
			}
			if err == nil && bc != nil && !bc.up() {
				err = bc.start(ctx)
			}
			if err == nil {
				blog.Info().Str("bot", as.BotMXID().String()).Bool("encryption", bc != nil).Msg("bot user ready")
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
	log.Info().Str("listen", cfg.AppService.Listen).Int("users", len(cfg.Users)).Msg("sip-bridge started")
	go as.Start()
	<-ctx.Done()
	as.Stop()
	<-sipDone // registration mode: the accounts unregistered
}

func listenPort(hostport string) uint16 {
	_, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		return 0
	}
	return uint16(n)
}
