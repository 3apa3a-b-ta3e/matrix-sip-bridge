package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
	"maunium.net/go/mautrix/sqlstatestore"
	_ "modernc.org/sqlite" // pure Go: the image is built without cgo
)

// The bot's end-to-end encryption (docs/REGISTRATION.md, "Encryption"), like mautrix bridges in
// appservice mode: the bot has its own device (MSC4190), its to-device messages, device list
// changes and one-time key counts come in the appservice transactions (MSC2409, MSC3202), and its
// keys live in an SQLite database, pickled with a key derived from SIPBRIDGE_CREDENTIALS_KEY.
// The device cross-signs itself, so Element shows the bot's messages as verified. Calls stay in
// unencrypted rooms: livekit-sip can't take part in Element Call's encryption.

type botCrypto struct {
	as      *appservice.AppService
	client  *mautrix.Client
	mach    *crypto.OlmMachine
	store   *crypto.SQLCryptoStore
	state   *sqlstatestore.SQLStateStore
	db      *dbutil.Database
	log     zerolog.Logger
	keyFile string // the self-signing recovery key

	ready atomic.Pointer[crypto.OlmMachine] // set once start has worked
}

// pickleKey: derived from SIPBRIDGE_CREDENTIALS_KEY, for the olm account and sessions at rest.
func pickleKey(secret string) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("matrix-sip-bridge olm pickle key"))
	return m.Sum(nil)
}

// openBotCrypto opens (or starts) the crypto database at path, and makes the appservice keep
// room state in it (the crypto needs encryption settings and members). Call it before the
// appservice starts; start sets the device up once the homeserver answers.
func openBotCrypto(ctx context.Context, as *appservice.AppService, path, secret string, log zerolog.Logger) (*botCrypto, error) {
	// The bot's keys are in it (encrypted, but still nobody else's business). SQLite gives the files
	// next to it the same permissions
	if f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600); err != nil {
		return nil, err
	} else {
		_ = f.Close()
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(path+suffix, 0o600) // older versions of the bridge let everyone read them
	}
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	db, err := dbutil.NewWithDB(raw, "sqlite3")
	if err != nil {
		return nil, err
	}
	dblog := dbutil.ZeroLogger(log.With().Str("db", "crypto").Logger())
	c := &botCrypto{as: as, db: db, log: log, keyFile: path + ".recovery-key"}
	c.state = sqlstatestore.NewSQLStateStore(db, dblog, false)
	if err := c.state.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("state store: %w", err)
	}
	as.StateStore = c.state
	c.store = crypto.NewSQLCryptoStore(db, dblog, "sip-bridge-bot", "", pickleKey(secret))
	if err := c.store.DB.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("crypto store: %w", err)
	}
	return c, nil
}

func (c *botCrypto) start(ctx context.Context) error {
	deviceID, err := c.store.FindDeviceID(ctx)
	if err != nil {
		return err
	}
	c.client = c.as.NewMautrixClient(c.as.BotMXID())
	if err := c.client.CreateDeviceMSC4190(ctx, deviceID, "SIP bridge"); err != nil {
		return fmt.Errorf("creating the bot's device: %w", err)
	}
	c.store.DeviceID = c.client.DeviceID
	c.mach = crypto.NewOlmMachine(c.client, &c.log, c.store, c.state)
	c.mach.DisableSharedGroupSessionTracking = true
	if err := c.mach.Load(ctx); err != nil {
		return err
	}
	if deviceID != "" {
		// The device is known here: are its keys still on the server?
		resp, err := c.client.QueryKeys(ctx, &mautrix.ReqQueryKeys{DeviceKeys: map[id.UserID]mautrix.DeviceIDList{
			c.client.UserID: {c.client.DeviceID}}})
		if err != nil {
			return fmt.Errorf("checking the bot's device keys: %w", err)
		}
		if dev, ok := resp.DeviceKeys[c.client.UserID][c.client.DeviceID]; !ok || len(dev.Keys) == 0 {
			c.log.Warn().Msg("the bot's device keys are gone from the server: starting a new device")
			for _, table := range []string{"crypto_account", "crypto_olm_session", "crypto_megolm_outbound_session"} {
				if _, err := c.db.Exec(ctx, "DELETE FROM "+table); err != nil {
					return err
				}
			}
			return c.start(ctx)
		}
	} else if err := c.mach.ShareKeys(ctx, -1); err != nil {
		return fmt.Errorf("uploading the bot's device keys: %w", err)
	}
	c.selfSign(ctx)
	c.ready.Store(c.mach)
	c.log.Info().Str("device", c.client.DeviceID.String()).Msg("bot encryption ready")
	return nil
}

// selfSign cross-signs the bot's device (Element then shows its messages as verified). The
// recovery key is kept next to the database; without it, the device stays unverified.
func (c *botCrypto) selfSign(ctx context.Context) {
	hasKeys, verified, err := c.mach.GetOwnVerificationStatus(ctx)
	switch {
	case err != nil:
		c.log.Warn().Err(err).Msg("checking the bot's cross-signing")
	case !hasKeys:
		key, err := c.mach.GenerateAndVerifyWithRecoveryKey(ctx)
		if key != "" {
			if werr := os.WriteFile(c.keyFile, []byte(key), 0o600); werr != nil {
				c.log.Warn().Err(werr).Msg("storing the bot's recovery key")
			}
		}
		if err != nil {
			c.log.Warn().Err(err).Msg("cross-signing the bot's device")
		}
	case !verified:
		key, err := os.ReadFile(c.keyFile)
		if err != nil {
			c.log.Warn().Err(err).Msg("the bot has cross-signing keys but no recovery key here: its device stays unverified")
			return
		}
		if err := c.mach.VerifyWithRecoveryKey(ctx, strings.TrimSpace(string(key))); err != nil {
			c.log.Warn().Err(err).Msg("verifying the bot's device with its recovery key")
		}
	}
}

// listen hooks the crypto into the appservice's events (before they start; until start has
// worked, they're dropped): to-device messages, device lists and key counts, and member changes
// in encrypted rooms. Like OlmMachine.AddAppserviceListener.
func (c *botCrypto) listen(ep *appservice.EventProcessor) {
	c.as.Registration.EphemeralEvents = true
	toDevice := func(ctx context.Context, evt *event.Event) {
		if m := c.ready.Load(); m != nil {
			m.HandleToDeviceEvent(ctx, evt)
		}
	}
	for _, t := range []event.Type{event.ToDeviceEncrypted, event.ToDeviceRoomKeyRequest, event.ToDeviceRoomKeyWithheld,
		event.ToDeviceOrgMatrixRoomKeyWithheld, event.ToDeviceVerificationRequest, event.ToDeviceVerificationStart,
		event.ToDeviceVerificationAccept, event.ToDeviceVerificationKey, event.ToDeviceVerificationMAC,
		event.ToDeviceVerificationCancel} {
		ep.On(t, toDevice)
	}
	ep.OnOTK(func(ctx context.Context, otk *mautrix.OTKCount) {
		if m := c.ready.Load(); m != nil {
			m.HandleOTKCounts(ctx, otk)
		}
	})
	ep.OnDeviceList(func(ctx context.Context, dl *mautrix.DeviceLists, since string) {
		if m := c.ready.Load(); m != nil {
			m.HandleDeviceLists(ctx, dl, since)
		}
	})
	ep.On(event.StateMember, func(ctx context.Context, evt *event.Event) {
		if m := c.ready.Load(); m != nil {
			m.HandleMemberEvent(ctx, evt)
		}
	})
}

// up: the bot's device is set up.
func (c *botCrypto) up() bool { return c.ready.Load() != nil }

// track makes sure the state store knows an encrypted room the bot is in: its encryption
// settings and members (a room joined by invitation has sent the bot none of that).
func (c *botCrypto) track(ctx context.Context, room id.RoomID) error {
	var enc event.EncryptionEventContent
	if err := c.client.StateEvent(ctx, room, event.StateEncryption, "", &enc); err != nil {
		return err
	}
	if err := c.state.SetEncryptionEvent(ctx, room, &enc); err != nil {
		return err
	}
	members, err := c.client.JoinedMembers(ctx, room)
	if err != nil {
		return err
	}
	for u := range members.Joined {
		if err := c.state.SetMembership(ctx, room, u, event.MembershipJoin); err != nil {
			return err
		}
	}
	return nil
}

// encrypted: the room is end-to-end encrypted (from the state store).
func (c *botCrypto) encrypted(ctx context.Context, room id.RoomID) bool {
	enc, _ := c.state.IsEncrypted(ctx, room)
	return enc
}

// send encrypts content for the room and sends it as the bot.
func (c *botCrypto) send(ctx context.Context, room id.RoomID, typ event.Type, content any) error {
	enc, err := c.mach.EncryptMegolmEvent(ctx, room, typ, content)
	if errors.Is(err, crypto.ErrSessionExpired) || errors.Is(err, crypto.ErrSessionNotShared) || errors.Is(err, crypto.ErrNoGroupSession) {
		var users []id.UserID
		if users, err = c.state.GetRoomJoinedOrInvitedMembers(ctx, room); err == nil {
			if err = c.mach.ShareGroupSession(ctx, room, users); err == nil {
				enc, err = c.mach.EncryptMegolmEvent(ctx, room, typ, content)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("encrypting: %w", err)
	}
	_, err = c.client.SendMessageEvent(ctx, room, event.EventEncrypted, enc)
	return err
}

// decrypt decrypts an event sent to the bot, waiting a little for its session's key (the key
// and the message can arrive in either order).
func (c *botCrypto) decrypt(ctx context.Context, evt *event.Event) (*event.Event, error) {
	dec, err := c.mach.DecryptMegolmEvent(ctx, evt)
	if errors.Is(err, crypto.ErrNoSessionFound) {
		content := evt.Content.AsEncrypted()
		if c.mach.WaitForSession(ctx, evt.RoomID, content.SenderKey, content.SessionID, 10*time.Second) {
			dec, err = c.mach.DecryptMegolmEvent(ctx, evt)
		}
	}
	return dec, err
}
