package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Logins keeps what the bot's logins need across restarts (docs/REGISTRATION.md, "Credentials"):
// per user the server, transport, username, realm, algorithm and HA1, HA1 encrypted with a key
// derived from SIPBRIDGE_CREDENTIALS_KEY (AES-GCM, the user ID as additional data, so a record
// can't be moved to another user); and each user's room with the bot. A JSON file, 0600.
type Logins struct {
	path string
	aead cipher.AEAD

	mu sync.Mutex
	f  loginFile
}

type loginFile struct {
	Logins map[string]LoginRecord `json:"logins"`
	Rooms  map[string]string      `json:"rooms"` // user -> their room with the bot
	// Asked: user -> the room where the bot asked for their password and hasn't had it yet. Kept,
	// so that a password sent after a restart, or much later, is still taken for one and deleted.
	Asked map[string]string `json:"asked,omitempty"`
}

// LoginRecord is a login as stored. HA1 is encrypted: base64(nonce | AES-GCM ciphertext).
type LoginRecord struct {
	Server    string `json:"server"`
	Transport string `json:"transport"`
	Username  string `json:"username"`
	Realm     string `json:"realm,omitempty"`
	Algorithm string `json:"algorithm,omitempty"`
	HA1       string `json:"ha1,omitempty"`
}

// LoadLogins opens (or starts) the logins file. secret is SIPBRIDGE_CREDENTIALS_KEY: any long
// random string; the AES key is its SHA-256.
func LoadLogins(path, secret string) (*Logins, error) {
	if len(secret) < 16 {
		return nil, errors.New("SIPBRIDGE_CREDENTIALS_KEY must be a random string of at least 16 characters")
	}
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	l := &Logins{path: path, aead: aead, f: loginFile{Logins: map[string]LoginRecord{}, Rooms: map[string]string{}, Asked: map[string]string{}}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	} else if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &l.f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if l.f.Logins == nil {
		l.f.Logins = map[string]LoginRecord{}
	}
	if l.f.Rooms == nil {
		l.f.Rooms = map[string]string{}
	}
	if l.f.Asked == nil {
		l.f.Asked = map[string]string{}
	}
	return l, nil
}

func (l *Logins) seal(user, plain string) (string, error) {
	nonce := make([]byte, l.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(l.aead.Seal(nonce, nonce, []byte(plain), []byte(user))), nil
}

func (l *Logins) open(user, sealed string) (string, error) {
	data, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(data) < l.aead.NonceSize() {
		return "", errors.New("stored credential unreadable")
	}
	n := l.aead.NonceSize()
	plain, err := l.aead.Open(nil, data[:n], data[n:], []byte(user))
	if err != nil {
		return "", errors.New("stored credential can't be decrypted (was SIPBRIDGE_CREDENTIALS_KEY changed?)")
	}
	return string(plain), nil
}

// Put keeps a user's login: where, and the credential (HA1, never a password).
func (l *Logins) Put(user, server, transport string, cred SIPCred) error {
	if cred.Password != "" {
		return errors.New("logins keep HA1, not passwords")
	}
	rec := LoginRecord{Server: server, Transport: transport, Username: cred.Username, Realm: cred.Realm, Algorithm: cred.Algorithm}
	if cred.HA1 != "" {
		var err error
		if rec.HA1, err = l.seal(user, cred.HA1); err != nil {
			return err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.f.Logins[user] = rec
	return l.saveLocked()
}

// Get is a user's login with its credential decrypted.
func (l *Logins) Get(user string) (LoginRecord, SIPCred, bool, error) {
	l.mu.Lock()
	rec, ok := l.f.Logins[user]
	l.mu.Unlock()
	if !ok {
		return LoginRecord{}, SIPCred{}, false, nil
	}
	cred := SIPCred{Username: rec.Username, Realm: rec.Realm, Algorithm: rec.Algorithm}
	if rec.HA1 != "" {
		ha1, err := l.open(user, rec.HA1)
		if err != nil {
			return rec, SIPCred{}, true, err
		}
		cred.HA1 = ha1
	}
	return rec, cred, true, nil
}

// Users lists the users with a login.
func (l *Logins) Users() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for u := range l.f.Logins {
		out = append(out, u)
	}
	return out
}

func (l *Logins) Delete(user string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.f.Logins, user)
	return l.saveLocked()
}

// Room is the user's room with the bot ("" if none).
func (l *Logins) Room(user string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Rooms[user]
}

func (l *Logins) SetRoom(user, room string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.f.Rooms[user] = room
	return l.saveLocked()
}

// Asked is the room where the user was asked for a password that hasn't come yet ("" if none).
func (l *Logins) Asked(user string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Asked[user]
}

// SetAsked notes that room (room "": no longer).
func (l *Logins) SetAsked(user, room string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f.Asked[user] == room {
		return nil
	}
	if room == "" {
		delete(l.f.Asked, user)
	} else {
		l.f.Asked[user] = room
	}
	return l.saveLocked()
}

func (l *Logins) saveLocked() error {
	data, err := json.MarshalIndent(l.f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	tmp := l.path + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}
