package main

import (
	"context"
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

func (f *fakeDTMF) SendDTMF(_ context.Context, user, channel, digits string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, user+" "+channel+" "+digits)
	return f.err
}

func TestBridgeDTMF(t *testing.T) {
	b, mx, _, _ := newInboundBridge(t)
	d := &fakeDTMF{}
	b.pbx = d
	ctx := context.Background()
	_ = b.rooms.Set("!r:k", PhoneRoom{Ghost: "@sip_4343:k", User: "@u:k"})

	// No call up: not sent, and said so
	b.OnMessage(ctx, "!r:k", "@u:k", "123")
	if len(d.sent) != 0 || !mx.has("notice !r:k Not sent (no call is up in this room): 123") {
		t.Fatalf("sent %v, matrix %v", d.sent, mx.log)
	}
	// A call in, connected: by its channel
	b.mu.Lock()
	b.calls["!r:k"] = &call{room: "!r:k", user: "@u:k", state: connected, inbound: true, channel: "ch1"}
	b.mu.Unlock()
	b.OnMessage(ctx, "!r:k", "@u:k", "1 2 #")
	b.OnMessage(ctx, "!r:k", "@u:k", "hello")      // a message, not digits
	b.OnMessage(ctx, "!r:k", "@sip_4343:k", "999") // the ghost
	b.OnMessage(ctx, "!other:k", "@u:k", "999")    // not a phone room
	if strings.Join(d.sent, ";") != "@u:k ch1 12#" || !mx.has("notice !r:k Sent: 12#") {
		t.Fatalf("sent %v, matrix %v", d.sent, mx.log)
	}
	// A call out: by the user, no channel
	b.mu.Lock()
	b.calls["!r:k"] = &call{room: "!r:k", user: "@u:k", state: connected}
	b.mu.Unlock()
	b.OnMessage(ctx, "!r:k", "@u:k", "*9")
	if d.sent[len(d.sent)-1] != "@u:k  *9" {
		t.Fatalf("sent %v", d.sent)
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

	if err := p.SendDTMF(ctx, "@u:k", "", "1"); err != errNoCall {
		t.Fatalf("no call: %v", err)
	}
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), sip.NewHeader("X-Matrix-User", "@u:k"), sip.NewHeader("Content-Type", "application/sdp"))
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
	if err := p.SendDTMF(ctx, "@u:k", "", "1,#"); err != nil {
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
