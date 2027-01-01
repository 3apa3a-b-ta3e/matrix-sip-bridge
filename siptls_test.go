package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/rs/zerolog"
)

// testCA makes a CA (its PEM file) and, for each name, a server certificate it signed.
func testCA(t *testing.T, names ...string) (caFile string, certs []tls.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ = x509.ParseCertificate(caDER)
	for i, name := range names {
		key, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		leaf := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 2)), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			DNSNames: []string{name}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		certs = append(certs, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key})
	}
	caFile = filepath.Join(t.TempDir(), "ca.pem")
	_ = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)
	return caFile, certs
}

// tlsBridge: a bridge with no accounts of its own, trusting caFile.
func tlsBridge(t *testing.T, ctx context.Context, caFile string) (*sipPBX, chan ARIEvent) {
	t.Helper()
	cfg := &Config{}
	port := freePort(t)
	cfg.SIP.Advertise = "127.0.0.1:" + strconv.Itoa(port)
	cfg.SIP.Listen = cfg.SIP.Advertise
	cfg.SIP.TrunkFrom = []string{"127.0.0.1"}
	cfg.SIP.PickupPrefix = "pickup-"
	cfg.SIP.Expires = 60
	cfg.SIP.TLSCA = caFile
	cfg.PBX.Mode = "register"
	cfg.ServersAllowed = []string{"127.0.0.1", "::1"}
	p, events := startTestSIPPBX(t, ctx, cfg, func(p *sipPBX) {
		p.resolve = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	})
	eventually(t, "listening", func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.runCtx != nil })
	return p, events
}

// What a server negotiates is logged once, and nothing is refused for it.
func TestTLSReport(t *testing.T) {
	caFile, certs := testCA(t, "pbx.test")
	for _, c := range []struct {
		name   string
		server *tls.Config
		want   string
	}{
		{"today's", &tls.Config{}, `"tls":"TLS 1.3","key_exchange":"X25519MLKEM768","post_quantum":true,"certificate_keys":"P-384"`},
		{"without post-quantum", &tls.Config{CurvePreferences: []tls.CurveID{tls.CurveP384, tls.CurveP256}}, `"key_exchange":"CurveP384","post_quantum":false`},
		{"P-256 only", &tls.Config{CurvePreferences: []tls.CurveID{tls.CurveP256}}, `"key_exchange":"CurveP256","post_quantum":false`},
		{"TLS 1.2", &tls.Config{MaxVersion: tls.VersionTLS12}, `"tls":"TLS 1.2","key_exchange":"unknown","post_quantum":false`},
	} {
		t.Run(c.name, func(t *testing.T) {
			conf, err := sipTLSConfig(caFile, false)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			conf.ServerName, conf.VerifyConnection = "pbx.test", tlsReport(zerolog.New(&out))
			c.server.Certificates = certs
			l, err := tls.Listen("tcp", "127.0.0.1:0", c.server)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			go func() {
				for {
					conn, err := l.Accept()
					if err != nil {
						return
					}
					go func() { _, _ = io.Copy(io.Discard, conn); _ = conn.Close() }()
				}
			}()
			for range 2 {
				conn, err := tls.Dial("tcp", l.Addr().String(), conf)
				if err != nil {
					t.Fatal(err)
				}
				_ = conn.Close()
			}
			if s := out.String(); strings.Count(s, "\n") != 1 || !strings.Contains(s, `"server":"pbx.test",`) || !strings.Contains(s, c.want) {
				t.Fatalf("log:\n%s", s)
			}
		})
	}
}

func TestSIPLoginOverTLS(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	caFile, certs := testCA(t, "localhost", "pbx.test")
	reg := &fakeRegistrar{}
	dialled := make(chan *sip.Request, 2)
	pbx := newPeerOn(t, ctx, "pbx", "tls", func(p *sipPeer) {
		p.tlsConf = &tls.Config{Certificates: certs[:1]}
		reg.serve(p, "301", "v3ry")
		fakePBXCalls(p, "301", "v3ry", dialled, make(chan struct{}, 1))
	})
	// Another PBX whose certificate (from the same CA) is for another name
	other := newPeerOn(t, ctx, "other", "tls", func(p *sipPeer) {
		p.tlsConf = &tls.Config{Certificates: certs[1:]}
		(&fakeRegistrar{}).serve(p, "301", "v3ry")
	})
	lk := newPeer(t, ctx, "livekit")
	p, events := tlsBridge(t, ctx, caFile)

	if _, err := p.Login(ctx, "@w:k", "localhost:"+strconv.Itoa(other.port), "tls", "301", "v3ry"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("login to a server whose certificate is for another name: %v", err)
	}

	if _, err := p.Login(ctx, "@v:k", "localhost:"+strconv.Itoa(pbx.port), "tls", "301", "v3ry"); err != nil {
		t.Fatal(err)
	}
	reg.mu.Lock()
	contact, source := reg.contacts[len(reg.contacts)-1], reg.sources[len(reg.sources)-1]
	reg.mu.Unlock()
	if !strings.Contains(contact, "transport=tls") {
		t.Fatalf("contact %q", contact)
	}

	// A call in comes back over the same TLS connection (where the REGISTER came from)
	host, port, _ := net.SplitHostPort(source)
	n, _ := strconv.Atoi(port)
	to := sip.Uri{Scheme: "sip", User: loginContact("@v:k", "localhost", "301"), Host: host, Port: n, UriParams: sip.NewParams()}
	to.UriParams.Add("transport", "tls")
	in, err := pbx.dc.Invite(ctx, to, []byte(pbxOfferSRTP), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	ev := waitEvent(t, events, "StasisStart")
	if strings.Join(ev.Args, ",") != "in,@v:k" {
		t.Fatalf("call in event %+v", ev)
	}
	_ = in
	// It came over TLS: its SRTP keys may be passed on when it's joined (sdpjoin.go)
	p.mu.Lock()
	leg := p.legs[ev.Channel.ID]
	p.mu.Unlock()
	if leg == nil || !leg.secure {
		t.Fatalf("call in leg %+v: want secure", leg)
	}

	// A call out goes over TLS too
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOfferSRTP), asked(p, "@v:k", "5551234"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = out.Ack(ctx)
	req := <-dialled
	if req.Transport() != "TLS" || req.Recipient.User != "5551234" {
		t.Fatalf("PBX got %s over %s", req.Recipient.String(), req.Transport())
	}
	// Over TLS, livekit-sip's keys are offered to the PBX as optional SRTP
	if string(req.Body()) != string(offerToPBX([]byte(lkOfferSRTP), true)) || !strings.Contains(string(req.Body()), "a=crypto:") {
		t.Fatalf("PBX got the offer:\n%s", req.Body())
	}

	// A PBX requiring SRTP refuses the optional offer (488): the call goes again as RTP/SAVP
	sv, err := lk.dc.Invite(ctx, bridgeURI(p, "savp"), []byte(lkOfferSRTP), asked(p, "@v:k", "savp"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sv.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatalf("SRTP-only PBX: %v", err)
	}
	_ = sv.Ack(ctx)
	first, second := <-dialled, <-dialled
	if !strings.Contains(string(first.Body()), "RTP/AVP ") || string(second.Body()) != lkOfferSRTP {
		t.Fatalf("tries:\n%s\n---\n%s", first.Body(), second.Body())
	}
}
