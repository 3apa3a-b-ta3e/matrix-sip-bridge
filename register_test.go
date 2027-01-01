package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

type statuses struct {
	mu   sync.Mutex
	told []bool
}

func (s *statuses) hear(_ string, ok bool, _ string) {
	s.mu.Lock()
	s.told = append(s.told, ok)
	s.mu.Unlock()
}
func (s *statuses) are(want ...bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Equal(s.told, want)
}

// startRegistered runs a bridge with one account at a fake PBX, and waits for its first REGISTER.
func startRegistered(t *testing.T, reg *fakeRegistrar, transport string, before func(*sipPBX)) (*sipPBX, *sipPeer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pbx := newPeerOn(t, ctx, "pbx", transport, func(p *sipPeer) { reg.serve(p, "201", "s3cret") })
	cfg := &Config{Users: map[string]UserConfig{"@u:k": {Extension: "201", Register: &RegisterConfig{
		Server: "127.0.0.1:" + strconv.Itoa(pbx.port), Transport: transport, Username: "201", password: "s3cret"}}}}
	cfg.SIP.Advertise = "127.0.0.1:" + strconv.Itoa(freePort(t))
	cfg.SIP.Listen, cfg.SIP.TrunkFrom, cfg.SIP.Expires = cfg.SIP.Advertise, []string{"127.0.0.1"}, 60
	cfg.PBX.Mode = "register"
	p, _ := startTestSIPPBX(t, ctx, cfg, func(p *sipPBX) {
		// Retried, checked and reported within a test
		p.retryFirst, p.retryMost, p.alarmAfter, p.every = 20*time.Millisecond, 50*time.Millisecond, 400*time.Millisecond, 100*time.Millisecond
		if before != nil {
			before(p)
		}
	})
	return p, pbx
}

func TestRegistrationAlarm(t *testing.T) {
	t.Parallel()
	var heard statuses
	reg := &fakeRegistrar{refuse: 503} // from the start: a restart of the bridge while the PBX is down
	p, _ := startRegistered(t, reg, "udp", func(p *sipPBX) { p.onStatus = heard.hear })
	time.Sleep(200 * time.Millisecond)
	if !heard.are() {
		t.Fatalf("alarmed at once: %v", heard.told)
	}
	eventually(t, "told that it's failing", func() bool { return heard.are(false) })
	time.Sleep(200 * time.Millisecond)
	reg.set(func() { reg.refuse = 0 })
	eventually(t, "told that it works again", func() bool { return heard.are(false, true) })

	// A short failure: nobody is told
	reg.set(func() { reg.refuse = 503 })
	accounts := p.accountsOf("@u:k")
	accounts[0].registerAgain("test")
	eventually(t, "failing", func() bool { return !p.Status()[0].Registered })
	reg.set(func() { reg.refuse = 0 })
	waitRegistered(t, p)
	time.Sleep(50 * time.Millisecond)
	if !heard.are(false, true) {
		t.Fatalf("told of a short failure: %v", heard.told)
	}
}

func TestRegistersAgainAfterLostConnection(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistrar{}
	p, pbx := startRegistered(t, reg, "tcp", nil)
	waitRegistered(t, p)
	time.Sleep(300 * time.Millisecond)
	if n := reg.registrations(); n != 1 {
		t.Fatalf("%d registrations while all is well", n)
	}
	// The PBX closes the connection (its pool's Clear leaves those open that nothing uses at the moment)
	reg.mu.Lock()
	source := reg.sources[0]
	if slices.ContainsFunc(reg.keepalives, func(from string) bool { return from != source }) {
		t.Errorf("registered from %s, keepalives from %v", source, reg.keepalives)
	}
	kept := len(reg.keepalives)
	reg.silent = true // and a keepalive is waiting for its answer
	reg.mu.Unlock()
	eventually(t, "another keepalive", func() bool { reg.mu.Lock(); defer reg.mu.Unlock(); return len(reg.keepalives) > kept })
	reg.set(func() { reg.silent = false })
	conn, err := pbx.ua.TransportLayer().GetConnection("tcp", source)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "registered over a new connection", func() bool { return reg.registrations() == 2 })
	time.Sleep(300 * time.Millisecond)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if len(reg.contacts) != 2 || reg.sources[0] == reg.sources[1] {
		t.Fatalf("registered from %v", reg.sources)
	}
	if !slices.Contains(reg.optionsBy, "201") || slices.ContainsFunc(reg.optionsBy, func(u string) bool { return u != "201" }) {
		t.Fatalf("keepalives from %v", reg.optionsBy)
	}
}

func TestRegistersWhenServerAnswersAgain(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistrar{}
	p, _ := startRegistered(t, reg, "udp", func(p *sipPBX) {
		p.retryFirst, p.retryMost = time.Hour, time.Hour // only the keepalive can tell
	})
	waitRegistered(t, p)
	eventually(t, "a keepalive answered", func() bool { reg.mu.Lock(); defer reg.mu.Unlock(); return len(reg.keepalives) > 1 })
	a := p.accountsOf("@u:k")[0]
	reg.set(func() { reg.refuse, reg.silent = 503, true })
	a.registerAgain("test")
	deadline := time.Now().Add(40 * time.Second)
	for p.Status()[0].Error == "" { // an unanswered request takes its time
		if time.Now().After(deadline) {
			t.Fatal("still registered at a silent server")
		}
		time.Sleep(20 * time.Millisecond)
	}
	before := reg.registrations()
	reg.set(func() { reg.refuse, reg.silent = 0, false })
	for reg.registrations() == before {
		if time.Now().After(deadline) {
			t.Fatal("didn't register again")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRegisterKeepsAddresses(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var broken error
	reg := &fakeRegistrar{}
	p, _ := startRegistered(t, reg, "udp", func(p *sipPBX) {
		p.resolve = func(context.Context, string) ([]string, error) {
			mu.Lock()
			defer mu.Unlock()
			return []string{"127.0.0.1"}, broken
		}
	})
	a := &sipAccount{host: "pbx.test", transport: "udp", port: 5060}
	if err := p.refreshServer(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	broken = errors.New("no such host")
	mu.Unlock()
	a.resolved = time.Now().Add(-time.Hour)
	if err := p.refreshServer(context.Background(), a); err != nil {
		t.Fatalf("the last addresses would do: %v", err)
	}
	if err := p.refreshServer(context.Background(), &sipAccount{host: "pbx.test"}); err == nil {
		t.Fatal("a name that was never found")
	}
}

func TestRegisterExpiry(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistrar{minExpires: 90, grant: 12}
	p, _ := startRegistered(t, reg, "udp", nil)
	waitRegistered(t, p)
	reg.mu.Lock()
	asked := reg.expires[0]
	reg.mu.Unlock()
	if left := time.Until(p.Status()[0].Until); asked != "90" || left > 12*time.Second || left < 5*time.Second {
		t.Fatalf("asked for %s s, granted 12 s, counted on %v", asked, left)
	}
	reg.set(func() { reg.minExpires = maxMinExpires + 1 })
	p.accountsOf("@u:k")[0].registerAgain("test")
	eventually(t, "refused", func() bool { return p.Status()[0].Error != "" })
}
