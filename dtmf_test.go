package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

func TestParseDTMF(t *testing.T) {
	for in, want := range map[string]string{"1234#": "1234#", " 12 34 ": "1234", "*43": "*43", "1,,2": "1,,2", "abcd": "ABCD"} {
		if got, ok := parseDTMF(in); !ok || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "  ", ",,", "hello", "12 ok", "1e", strings.Repeat("1", maxDTMF+1)} {
		if got, ok := parseDTMF(in); ok {
			t.Errorf("%q read as digits %q", in, got)
		}
	}
}

type fakeDTMF struct {
	fakeARI
	mu   sync.Mutex
	sent []string
	err  error
}

func (f *fakeDTMF) SendDTMF(_ context.Context, channel, callID, digits string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, channel+" "+callID+" "+digits)
	return f.err
}

func TestBridgeDTMF(t *testing.T) {
	b, mx, _, _ := newInboundBridge(t)
	d := &fakeDTMF{}
	b.pbx = d
	ctx := context.Background()
	_ = b.rooms.Set("!r:k", PhoneRoom{Ghost: "@sip_4343:k", User: "@u:k"})

	// No call: an ordinary message
	b.OnMessage(ctx, "!r:k", "@u:k", "$1", "123")
	if len(d.sent) != 0 || mx.has("notice") {
		t.Fatalf("sent %v, matrix %v", d.sent, mx.log)
	}
	// Right after one: not sent, and said so
	now := time.Now()
	b.now = func() time.Time { return now }
	old := &call{room: "!r:k", cancel: func() {}}
	b.mu.Lock()
	b.calls["!r:k"] = old
	b.dropLocked(old)
	b.mu.Unlock()
	b.OnMessage(ctx, "!r:k", "@u:k", "$1", "123")
	if len(d.sent) != 0 || !mx.has("notice !r:k Not sent: the call is over.") {
		t.Fatalf("sent %v, matrix %v", d.sent, mx.log)
	}
	mx.log = nil
	now = now.Add(lateDigits)
	b.OnMessage(ctx, "!r:k", "@u:k", "$1", "123")
	if mx.has("notice") {
		t.Fatalf("a minute later: %v", mx.log)
	}
	// Still ringing
	b.mu.Lock()
	b.calls["!r:k"] = &call{room: "!r:k", user: "@u:k", state: dialing}
	b.mu.Unlock()
	b.OnMessage(ctx, "!r:k", "@u:k", "$1", "123")
	if len(d.sent) != 0 || !mx.has("notice !r:k Not sent: the call isn't answered yet.") {
		t.Fatalf("sent %v, matrix %v", d.sent, mx.log)
	}
	// A call in, connected: by its channel
	b.mu.Lock()
	b.calls["!r:k"] = &call{room: "!r:k", user: "@u:k", state: connected, inbound: true, channel: "ch1"}
	b.mu.Unlock()
	b.OnMessage(ctx, "!r:k", "@u:k", "$1", "1 2, #")
	b.OnMessage(ctx, "!r:k", "@u:k", "$1", "hello")      // a message, not digits
	b.OnMessage(ctx, "!r:k", "@sip_4343:k", "$1", "999") // the ghost
	b.OnMessage(ctx, "!other:k", "@u:k", "$1", "999")    // not a phone room
	if strings.Join(d.sent, ";") != "ch1  12,#" || !mx.has("notice !r:k Sent 3 tones.") || mx.has("redact") {
		t.Fatalf("sent %v, matrix %v", d.sent, mx.log)
	}
	// A call out: by its ID. The digits are deleted if the config says so
	b.cfg.RedactDigits = true
	b.mu.Lock()
	b.calls["!r:k"] = &call{id: "c1", room: "!r:k", user: "@u:k", state: connected}
	b.mu.Unlock()
	b.OnMessage(ctx, "!r:k", "@u:k", "$2", "9")
	if d.sent[len(d.sent)-1] != " c1 9" || !mx.has("redact !r:k $2") || !mx.has("notice !r:k Sent 1 tone.") {
		t.Fatalf("sent %v, matrix %v", d.sent, mx.log)
	}
	mx.redactErr = errors.New("no power")
	b.OnMessage(ctx, "!r:k", "@u:k", "$3", "98")
	if !mx.has("notice !r:k Sent 2 tones. I couldn't delete your message") {
		t.Fatalf("matrix %v", mx.log)
	}
}

func TestSIPDTMFCallOut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gap, pause := dtmfGap, dtmfPause
	dtmfGap, dtmfPause = time.Millisecond, time.Millisecond
	defer func() { dtmfGap, dtmfPause = gap, pause }()
	reg := &fakeRegistrar{}
	dialled, cancelled := make(chan *sip.Request, 4), make(chan struct{}, 1)
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		reg.serve(p, "201", "s3cret")
		fakePBXCalls(p, "201", "s3cret", dialled, cancelled)
	})
	lk := newPeer(t, ctx, "livekit")
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)

	if err := p.SendDTMF(ctx, "", "", "1"); err != errNoCall {
		t.Fatalf("no call: %v", err)
	}
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), asked(p, "@u:k", "5551234"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = out.Ack(ctx)
	<-dialled
	eventually(t, "the call registered", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		oc := p.outs[out.ID]
		return oc != nil && oc.pbx != nil
	})
	p.mu.Lock()
	callID := p.outs[out.ID].callID
	p.mu.Unlock()
	if err := p.SendDTMF(ctx, "", callID+"x", "1"); err != errNoCall || callID == "" {
		t.Fatalf("another call of the user: %q %v", callID, err)
	}
	if err := p.SendDTMF(ctx, "", callID, "1,#"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Signal=1\r\nDuration=250\r\n", "Signal=#\r\nDuration=250\r\n"} {
		select {
		case got := <-pbx.infos:
			if got != want {
				t.Fatalf("INFO %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no INFO %q", want)
		}
	}
	_ = out.Bye(ctx)
}
