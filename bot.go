package main

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// The bridge bot (docs/REGISTRATION.md, "Logging in through the bot"): in a DM, a user logs in
// with their own SIP account (server, username, password), and the bridge registers it like the
// configured ones. Commands: help, call-to, login, status, logout, relogin, cancel.

// BotMatrix is what the bot asks of Matrix.
type BotMatrix interface {
	Join(ctx context.Context, as, room string) error
	Leave(ctx context.Context, as, room string) error
	Decline(ctx context.Context, as, room, reason string) error
	Encrypted(ctx context.Context, as, room string) (bool, error)
	Members(ctx context.Context, as, room string) (int, error)
	CreateDM(ctx context.Context, creator, user, topic string, closed bool) (string, error)
	Notice(ctx context.Context, as, room, text string) error
	Redact(ctx context.Context, as, room, eventID string) error
}

// SIPAccounts is what the bot asks of registration mode (sipPBX).
type SIPAccounts interface {
	Login(ctx context.Context, user, server, transport, username, password string) (SIPCred, error)
	Restore(user, server, transport string, cred SIPCred) error
	Logout(user string) bool
	StatusOf(user string) (RegStatus, bool, bool)
}

// loginFlowAge: a login left half-way is forgotten after this long.
const loginFlowAge = 10 * time.Minute

// loginFlow: its fields don't change any more once it is registering.
type loginFlow struct {
	step                        int // 1: server, 2: username, 3: password, 4: registering
	server, transport, username string
	started                     time.Time
}

type Bot struct {
	id     string // the bot's user ID
	cfg    *Config
	mx     BotMatrix
	acc    SIPAccounts // nil: not in registration mode
	logins *Logins     // nil: logins are off (no SIPBRIDGE_CREDENTIALS_KEY)
	log    zerolog.Logger
	lookup func(ctx context.Context, host string) ([]string, error)
	e2ee   func() bool // the bot can talk in end-to-end encrypted rooms
	// callTo finds or makes the user's phone room for a number; returns the reply (Bridge.CallTo)
	callTo func(ctx context.Context, user, number string) string

	mu     sync.Mutex
	flows  map[string]*loginFlow
	failed map[string]bool // users told that their registration failed
	// refused: when a user's last login failed. An unknown message soon after may be another try
	// at the password.
	refused map[string]time.Time
}

func NewBot(id string, cfg *Config, mx BotMatrix, acc SIPAccounts, logins *Logins, log zerolog.Logger) *Bot {
	return &Bot{id: id, cfg: cfg, mx: mx, acc: acc, logins: logins, log: log,
		lookup: net.DefaultResolver.LookupHost, e2ee: func() bool { return false }, flows: map[string]*loginFlow{}, failed: map[string]bool{},
		refused: map[string]time.Time{}}
}

// enabled: logins through the bot work here.
func (b *Bot) enabled() bool { return b.acc != nil && b.logins != nil }

const botTopic = "SIP login for phone calls. Not end-to-end encrypted: the bot deletes your password message once read."

const botHelp = `Commands:
• call-to <number> — get a room for calling a number (e.g. call-to +1 555 123-4567)
• login — log in with your SIP account (server, username, password); an earlier login stays until the new one works
• status — your registration
• relogin — register again with what's stored
• logout — unregister and forget your credentials
• cancel — stop a login half-way`

func (b *Bot) say(ctx context.Context, room, text string) {
	if err := b.mx.Notice(ctx, b.id, room, text); err != nil {
		b.log.Warn().Err(err).Str("room", room).Msg("bot: sending a notice failed")
	}
}

// OnInvite: a user invited the bot. It talks only in a room with just the two of them and no
// end-to-end encryption (it can't read encrypted messages); otherwise it makes such a room.
func (b *Bot) OnInvite(ctx context.Context, room, user string) {
	log := b.log.With().Str("room", room).Str("user", user).Logger()
	why := ""
	switch {
	case !b.enabled():
		why = "Logging in with your own SIP account isn't enabled on this bridge."
	case !loginAllowed(b.cfg.LoginsAllowed, user):
		why = "You aren't allowed to log in on this bridge; ask the administrator."
	}
	if why != "" {
		log.Info().Str("why", why).Msg("bot: invitation declined")
		if err := b.mx.Decline(ctx, b.id, room, why); err != nil {
			log.Warn().Err(err).Msg("bot: declining the invitation failed")
		}
		return
	}
	if err := b.mx.Join(ctx, b.id, room); err != nil {
		log.Err(err).Msg("bot: join failed")
		return
	}
	enc, err := b.mx.Encrypted(ctx, b.id, room)
	if err != nil {
		log.Err(err).Msg("bot: can't tell whether the room is encrypted")
		return
	}
	n, err := b.mx.Members(ctx, b.id, room)
	if err != nil {
		log.Err(err).Msg("bot: can't count the room's members")
		return
	}
	if (enc && !b.e2ee()) || n > 2 {
		topic := botTopic
		if b.e2ee() {
			topic = "SIP login for phone calls."
		}
		dm, err := b.mx.CreateDM(ctx, b.id, user, topic, true)
		if err != nil {
			log.Err(err).Msg("bot: creating a DM failed")
			b.say(ctx, room, "I can only talk in a room with just the two of us, and making one failed. Ask the administrator.")
			return
		}
		b.setRoom(user, dm)
		why := "I can't read end-to-end encrypted messages here"
		if n > 2 {
			why = "logins need a room with just the two of us"
		}
		b.say(ctx, room, "Hi! "+why+", so I've invited you to a separate room: let's talk there.")
		_ = b.mx.Leave(ctx, b.id, room)
		log.Info().Str("dm", dm).Msg("bot: made a DM")
		return
	}
	b.setRoom(user, room)
	privacy := "This room isn't end-to-end encrypted: I delete your password message as soon as I've read it."
	if enc {
		privacy = "This room is end-to-end encrypted; I still delete your password message as soon as I've read it."
	}
	b.say(ctx, room, "Hi! I connect your SIP (phone) account to Matrix, so calls to it ring here and you can call out from Element.\n\n"+botHelp+"\n\n"+privacy)
	log.Info().Msg("bot: DM ready")
}

func (b *Bot) setRoom(user, room string) {
	if err := b.logins.SetRoom(user, room); err != nil {
		b.log.Err(err).Str("user", user).Msg("bot: saving the logins file failed: I won't know this room after a restart")
	}
}

// Accepts: room is user's room with the bot (where their encrypted messages are worth decrypting).
func (b *Bot) Accepts(user, room string) bool {
	return user != b.id && b.enabled() && (b.logins.Room(user) == room || b.logins.Asked(user) == room)
}

// isCommand: a message that is one of the bot's commands, and so not a password.
func (b *Bot) isCommand(cmd string) bool {
	switch cmd {
	case "help", "!help", "?", "cancel", "login", "status", "logout", "relogin", "call", "call-to":
		return true
	}
	word, number, _ := strings.Cut(cmd, " ")
	_, err := GhostLocalpart(cleanNumber(number))
	return err == nil && (word == "call-to" || word == "call")
}

// deletePassword deletes a message that is, or may be, a password.
func (b *Bot) deletePassword(ctx context.Context, room, user, eventID string) {
	if err := b.mx.Redact(ctx, b.id, room, eventID); err != nil {
		b.log.Warn().Err(err).Str("user", user).Msg("bot: redacting the password failed")
		b.say(ctx, room, "⚠️ I couldn't delete your password message; delete it yourself, please.")
	}
}

// OnMessage: a text message in a room the bot is in.
func (b *Bot) OnMessage(ctx context.Context, room, sender, eventID, text string) {
	if !b.Accepts(sender, room) {
		return // only the user's own room with the bot (or where it asked for their password)
	}
	text = strings.TrimSpace(text)
	cmd := strings.ToLower(text)
	b.mu.Lock()
	f := b.flows[sender]
	if f != nil && f.step < 4 && time.Since(f.started) > loginFlowAge {
		delete(b.flows, sender)
		f = nil
	}
	step := 0
	if f != nil {
		step = f.step
	}
	justFailed := time.Since(b.refused[sender]) < loginFlowAge
	b.mu.Unlock()

	// A password goes first of all, before anything can keep the bot from getting to it. It may
	// also come when the login it was for is gone (it expired, or the bridge restarted), or while
	// or after another one was tried
	asked := b.logins.Asked(sender) == room
	password := step == 3
	stray := !password && !b.isCommand(cmd) && (asked || step == 4 || (step == 0 && justFailed))
	if password || stray {
		b.deletePassword(ctx, room, sender, eventID)
	}
	if password || (asked && (stray || cmd == "cancel" || cmd == "logout")) {
		if err := b.logins.SetAsked(sender, ""); err != nil {
			b.log.Warn().Err(err).Msg("bot: saving the logins file failed")
		}
	}
	if !loginAllowed(b.cfg.LoginsAllowed, sender) {
		b.endFlow(sender)
		b.say(ctx, room, "You aren't allowed to log in on this bridge (any more); ask the administrator.")
		return
	}
	switch {
	case password && cmd == "cancel":
		b.endFlow(sender)
		b.say(ctx, room, "Login cancelled.")
		return
	case password:
		b.mu.Lock()
		f.step = 4
		b.mu.Unlock()
		go b.register(sender, room, f, text)
		return
	case stray && step == 4:
		b.say(ctx, room, "Registering; wait for the result. (I've deleted your message in case it was a password.)")
		return
	case stray && asked:
		b.say(ctx, room, "That login has expired, so I've only deleted your message in case it was the password. Send login to start again.")
		return
	case stray:
		b.say(ctx, room, "I've deleted your message in case it was a password. To try again, send login.")
		return
	case step == 4 && (cmd == "logout" || cmd == "relogin"):
		b.say(ctx, room, "A login is registering; wait for the result.")
		return
	}
	if word, number, _ := strings.Cut(cmd, " "); (word == "call-to" || word == "call") && b.callTo != nil {
		if strings.TrimSpace(number) == "" {
			b.say(ctx, room, "Which number? For example: call-to +1 555 123-4567, call-to 201, or call-to *43")
			return
		}
		b.say(ctx, room, b.callTo(ctx, sender, number))
		return
	}
	switch cmd {
	case "help", "!help", "?":
		b.say(ctx, room, botHelp)
		return
	case "cancel":
		if step == 4 {
			b.say(ctx, room, "The login is already registering; wait for the result.")
		} else if f != nil || asked {
			b.endFlow(sender)
			b.say(ctx, room, "Login cancelled.")
		} else {
			b.say(ctx, room, "Nothing to cancel.")
		}
		return
	case "login":
		if step == 4 {
			b.say(ctx, room, "A login is registering already; wait for the result.")
			return
		}
		if _, ok, fromConfig := b.acc.StatusOf(sender); ok && fromConfig {
			b.say(ctx, room, "Your SIP account is set up by the administrator; you don't need to log in.")
			return
		}
		if n, err := b.mx.Members(ctx, b.id, room); err != nil || n != 2 {
			b.say(ctx, room, "Logins need a room with just the two of us; invite me to a new DM.")
			return
		}
		b.mu.Lock()
		b.flows[sender] = &loginFlow{step: 1, started: time.Now()}
		delete(b.refused, sender)
		b.mu.Unlock()
		if err := b.logins.SetAsked(sender, ""); err != nil {
			b.log.Warn().Err(err).Msg("bot: saving the logins file failed")
		}
		b.say(ctx, room, "SIP server? For example:\n• pbx.example.com (port 5060, UDP)\n• pbx.example.com:5080 (another port)\n• pbx.example.com;transport=tcp (TCP, port 5060)\n• pbx.example.com;transport=tls (TLS, encrypted, port 5061)")
		return
	case "status":
		b.say(ctx, room, b.statusText(sender))
		return
	case "logout":
		b.endFlow(sender)
		had := b.acc.Logout(sender)
		_, _, stored, _ := b.logins.Get(sender)
		err := b.logins.Delete(sender)
		b.clearFailed(sender)
		if err != nil {
			b.log.Err(err).Str("user", sender).Msg("bot: saving the logins file failed: a login that was logged out is still in it")
			b.say(ctx, room, "⚠️ Your account is unregistered, but I couldn't delete your credentials from the disk. Ask the administrator.")
		} else if had || stored {
			b.say(ctx, room, "Logged out: unregistered, and your credentials are forgotten.")
		} else {
			b.say(ctx, room, "You aren't logged in.")
		}
		return
	case "relogin":
		b.relogin(ctx, room, sender)
		return
	}
	if f == nil {
		b.say(ctx, room, "I don't know that command.\n\n"+botHelp)
		return
	}
	switch step {
	case 1:
		server, transport, err := parseServer(text)
		if err == nil {
			err = b.checkServer(ctx, server)
		}
		if err != nil {
			b.say(ctx, room, "❌ "+err.Error()+"\nSIP server? (or cancel)")
			return
		}
		b.mu.Lock()
		f.server, f.transport, f.step = server, transport, 2
		b.mu.Unlock()
		b.say(ctx, room, "Username (usually the extension)?")
	case 2:
		if text == "" || strings.ContainsAny(text, " \t@:;<>\"") {
			b.deletePassword(ctx, room, sender, eventID) // it may be the password, sent too early
			b.say(ctx, room, "❌ That doesn't look like a SIP username. (I've deleted it in case it was your password.)\nUsername? (or cancel)")
			return
		}
		// Noted before the question is out: whatever happens to this login, the answer is a password
		if err := b.logins.SetAsked(sender, room); err != nil {
			b.log.Err(err).Str("user", sender).Msg("bot: saving the logins file failed")
			b.endFlow(sender)
			b.say(ctx, room, "❌ The bridge can't store logins right now. Ask the administrator.")
			return
		}
		b.mu.Lock()
		f.username, f.step = text, 3
		b.mu.Unlock()
		b.say(ctx, room, "Password? (I delete your message as soon as I've read it)")
	}
}

func (b *Bot) endFlow(user string) {
	b.mu.Lock()
	delete(b.flows, user)
	b.mu.Unlock()
}

func (b *Bot) clearFailed(user string) {
	b.mu.Lock()
	delete(b.failed, user)
	b.mu.Unlock()
}

// parseServer reads "host[:port][;transport=udp|tcp|tls]" ("sips:" means TLS).
func parseServer(s string) (server, transport string, err error) {
	s = strings.TrimSpace(s)
	transport = "udp"
	if strings.HasPrefix(strings.ToLower(s), "sips:") {
		s, transport = s[5:], "tls"
	} else if strings.HasPrefix(strings.ToLower(s), "sip:") {
		s = s[4:]
	}
	if hostport, params, ok := strings.Cut(s, ";"); ok {
		s = hostport
		for _, p := range strings.Split(params, ";") {
			k, v, _ := strings.Cut(p, "=")
			if strings.EqualFold(strings.TrimSpace(k), "transport") {
				transport = strings.ToLower(strings.TrimSpace(v))
			}
		}
	}
	switch transport {
	case "udp", "tcp", "tls":
	default:
		return "", "", fmt.Errorf("unknown transport %q (udp, tcp or tls)", transport)
	}
	if _, _, err := splitServer(s, transport); err != nil {
		return "", "", err
	}
	return s, transport, nil
}

func (b *Bot) checkServer(ctx context.Context, server string) error {
	host, _, err := splitServer(server, "udp")
	if err != nil {
		return err
	}
	if h := strings.Trim(host, "[]"); net.ParseIP(h) != nil {
		host = h
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return serverAllowed(cctx, b.cfg.ServersAllowed, host, b.lookup)
}

// register runs a login's first registration and reports it; the password is dropped after.
func (b *Bot) register(user, room string, f *loginFlow, password string) {
	defer b.endFlow(user)
	ctx := context.Background()
	b.say(ctx, room, fmt.Sprintf("Registering %s@%s…", f.username, f.server))
	cred, err := b.acc.Login(ctx, user, f.server, f.transport, f.username, password)
	if err != nil {
		b.log.Info().Str("user", user).Str("server", f.server).Err(err).Msg("bot: login failed")
		b.mu.Lock()
		b.refused[user] = time.Now()
		b.mu.Unlock()
		stays := "Nothing was stored."
		if _, _, stored, _ := b.logins.Get(user); stored {
			stays = "Your earlier login stays as it was."
		}
		b.say(ctx, room, "❌ Login failed: "+err.Error()+"\n"+stays+" Send login to try again.")
		return
	}
	if err := b.logins.Put(user, f.server, f.transport, cred); err != nil {
		b.log.Err(err).Str("user", user).Msg("bot: storing the login failed")
		b.say(ctx, room, "⚠️ Registered, but storing the login failed, so it won't survive a restart of the bridge. Ask the administrator.")
	}
	b.clearFailed(user)
	b.log.Info().Str("user", user).Str("server", f.server).Msg("bot: logged in")
	b.say(ctx, room, fmt.Sprintf("✅ Registered as %s@%s over %s. Calls to it ring here; to call out, send call-to <number>, or start a DM with @sip_<number>:%s.",
		f.username, f.server, strings.ToUpper(f.transport), b.cfg.Homeserver.Domain))
}

func (b *Bot) relogin(ctx context.Context, room, user string) {
	rec, cred, ok, err := b.logins.Get(user)
	switch {
	case !ok:
		b.say(ctx, room, "You aren't logged in; send login.")
		return
	case err != nil:
		b.say(ctx, room, "❌ Your stored login can't be read ("+err.Error()+"); send login again.")
		return
	}
	if err := b.checkServer(ctx, rec.Server); err != nil {
		b.say(ctx, room, "❌ "+err.Error())
		return
	}
	b.acc.Logout(user)
	b.clearFailed(user)
	if err := b.acc.Restore(user, rec.Server, rec.Transport, cred); err != nil {
		b.say(ctx, room, "❌ "+err.Error())
		return
	}
	b.say(ctx, room, "Registering again; send status in a few seconds to see the result.")
}

func (b *Bot) statusText(user string) string {
	st, ok, fromConfig := b.acc.StatusOf(user)
	if !ok {
		if _, _, stored, _ := b.logins.Get(user); stored {
			return "Your login is stored but not registering; send relogin."
		}
		return "You aren't logged in; send login."
	}
	who := st.Account
	if fromConfig {
		who += " (set up by the administrator)"
	}
	switch {
	case st.Registered:
		return fmt.Sprintf("✅ Registered: %s, until %s.", who, st.Until.UTC().Format("15:04 UTC"))
	case st.Error != "":
		return fmt.Sprintf("❌ Not registered: %s: %s. Retrying.", who, st.Error)
	default:
		return fmt.Sprintf("⏳ Registering: %s.", who)
	}
}

// RegistrationChanged: an account's registration started or stopped working (after the first
// answer). The user hears of a failure, and of the recovery after one.
func (b *Bot) RegistrationChanged(user string, ok bool, why string) {
	if !b.enabled() {
		return
	}
	room := b.logins.Room(user)
	if room == "" {
		return
	}
	b.mu.Lock()
	told := b.failed[user]
	switch {
	case !ok && !told:
		b.failed[user] = true
	case ok && told:
		delete(b.failed, user)
	default:
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	text := "✅ Your SIP account is registered again."
	if !ok {
		text = "⚠️ Your SIP account's registration failed: " + why + ". I keep retrying; if your password changed, send login again."
	}
	go b.say(context.Background(), room, text) // not holding up the registration loop
}

// CallRefused tells a user that a call for their login wasn't taken, because of where it came from.
func (b *Bot) CallRefused(user, from string) {
	if !b.enabled() {
		return
	}
	if room := b.logins.Room(user); room != "" {
		go b.say(context.Background(), room, "⚠️ Calls for your SIP account come from "+from+", which isn't an address of your SIP server, so they are refused. If it belongs to your provider, ask the administrator to allow it (sip.calls_from).")
	}
}

// RestoreLogins registers the stored logins at startup.
func (b *Bot) RestoreLogins() {
	if !b.enabled() {
		return
	}
	for _, user := range b.logins.Users() {
		log := b.log.With().Str("user", user).Logger()
		rec, cred, _, err := b.logins.Get(user)
		switch {
		case err != nil:
			log.Warn().Err(err).Msg("stored login unreadable: skipped")
			continue
		case !loginAllowed(b.cfg.LoginsAllowed, user):
			log.Warn().Msg("stored login of a user no longer in logins_allowed: skipped")
			continue
		}
		if _, ok, fromConfig := b.acc.StatusOf(user); ok && fromConfig {
			log.Warn().Msg("stored login of a user with an account in the config: skipped")
			continue
		}
		if err := b.acc.Restore(user, rec.Server, rec.Transport, cred); err != nil {
			log.Warn().Err(err).Msg("restoring a login failed")
			continue
		}
		log.Info().Str("server", rec.Server).Msg("login restored")
	}
}
