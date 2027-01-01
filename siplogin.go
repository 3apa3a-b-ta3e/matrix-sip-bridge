package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Logins through the bot (docs/REGISTRATION.md, "Logging in through the bot"): a user's own SIP
// account, registered by the bridge like the configured ones. One per user; a user with an
// account in the config can't add one.

// loginWait is how long a login waits for its first registration's answer.
var loginWait = 25 * time.Second

// loginContact is the user part of a login's Contact: stable for the same user, server and
// username, and unlike any extension, so the PBX's calls find the right account.
func loginContact(user, host, username string) string {
	sum := sha256.Sum256([]byte(user + "\x00" + host + "\x00" + username))
	return "mx" + hex.EncodeToString(sum[:6])
}

// configured: the user has an account from the config.
func (p *sipPBX) configured(user string) (*sipAccount, bool) {
	for _, a := range p.accountsOf(user) {
		if !a.fromLogin {
			return a, true
		}
	}
	return nil, false
}

// loginOf is the user's account made through the bot, if any.
func (p *sipPBX) loginOf(user string) *sipAccount {
	for _, a := range p.accountsOf(user) {
		if a.fromLogin {
			return a
		}
	}
	return nil
}

// HasLogin: the user has an account through the bot.
func (p *sipPBX) HasLogin(user string) bool { return p.loginOf(user) != nil }

// Login registers a user's SIP account with the password. If the server accepts it, the account
// stays registered in place of an earlier login of theirs, and Login returns the credential to
// keep: HA1 for the realm and algorithm the server asked for, not the password. If it doesn't, the
// earlier login goes on untouched: it is only stopped once the new one works.
func (p *sipPBX) Login(ctx context.Context, user, server, transport, username, password string) (SIPCred, error) {
	if _, ok := p.configured(user); ok {
		return SIPCred{}, errors.New("your SIP account is set up by the administrator")
	}
	host, port, err := splitServer(server, transport)
	if err != nil {
		return SIPCred{}, err
	}
	p.mu.Lock()
	running := p.runCtx != nil
	p.mu.Unlock()
	if !running {
		return SIPCred{}, errors.New("the bridge's SIP side isn't running yet; try again in a minute")
	}
	first := make(chan error, 1) // its loop clears a.first once it has answered
	a := &sipAccount{user: user, contact: loginContact(user, host, username), username: username,
		transport: transport, host: host, port: port, srv: wantsSRV(server), fromLogin: true,
		cred: SIPCred{Username: username, Password: password}, first: first}
	p.mu.Lock()
	if p.trials[user] != nil {
		p.mu.Unlock()
		return SIPCred{}, errors.New("a login of yours is being tried already")
	}
	p.trials[user] = a
	p.startLocked(a)
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.trials, user)
		p.mu.Unlock()
	}()
	select {
	case err = <-first:
	case <-time.After(loginWait):
		err = fmt.Errorf("no answer from %s", host)
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil {
		err = a.keepHA1()
	}
	old := p.loginOf(user)
	sameContact := old != nil && old.contact == a.contact && old.transport == a.transport && old.port == a.port
	if err != nil {
		// Unregistering would take the earlier login's registration with it if it has the same
		// contact at the same server
		a.replaced.Store(sameContact)
		p.removeAccount(a)
		return SIPCred{}, err
	}
	p.mu.Lock()
	if old != nil && p.accounts[old.contact] == old {
		delete(p.accounts, old.contact)
	}
	p.accounts[a.contact] = a
	p.mu.Unlock()
	if old != nil {
		old.replaced.Store(sameContact)
		p.removeAccount(old)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cred, nil
}

// keepHA1 replaces the password of an account that has registered by what the server's challenge
// needs from now on.
func (a *sipAccount) keepHA1() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.realm == "" { // the server never asked for credentials: nothing to keep but the username
		a.cred = SIPCred{Username: a.username}
		return nil
	}
	hashed, err := a.cred.withHA1(a.realm, a.algo)
	if err == nil {
		a.cred = hashed
	}
	return err
}

// Restore registers a login kept from an earlier run (its HA1, no password).
func (p *sipPBX) Restore(user, server, transport string, cred SIPCred) error {
	host, port, err := splitServer(server, transport)
	if err != nil {
		return err
	}
	return p.addAccount(&sipAccount{user: user, contact: loginContact(user, host, cred.Username), username: cred.Username,
		transport: transport, host: host, port: port, srv: wantsSRV(server), fromLogin: true, cred: cred})
}

// Logout unregisters the user's login; false if they had none.
func (p *sipPBX) Logout(user string) bool {
	a := p.loginOf(user)
	if a == nil {
		return false
	}
	p.removeAccount(a)
	return true
}

// StatusOf is the user's account's registration (a login, or one from the config).
func (p *sipPBX) StatusOf(user string) (RegStatus, bool, bool) {
	if a := p.loginOf(user); a != nil {
		return a.status(), true, false
	}
	if a, ok := p.configured(user); ok {
		return a.status(), true, true
	}
	p.mu.Lock()
	trial := p.trials[user]
	p.mu.Unlock()
	if trial != nil {
		return trial.status(), true, false
	}
	return RegStatus{}, false, false
}
