package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/pion/sdp/v3"
)

// Registration mode (docs/REGISTRATION.md, "Calls in"): the PBX's INVITE and livekit-sip's INVITE
// both arrive with an offer, and the bridge answers each with the other side's media address, so
// RTP flows between the two directly. joinSDP picks one codec both offered (in the PBX's order of
// preference) and telephone-event if both offered it under the same payload number.
//
// SRTP (SDES, RFC 4568; docs/REGISTRATION.md, "SRTP"): with srtp (the PBX's leg came over TLS, so
// the keys in the SDP were encrypted on the way), if both offered a=crypto with a suite in common,
// each side gets the other's key in its answer under its own tag: the PBX sends with its key and
// livekit-sip decrypts with it, and the other way round, so the audio is encrypted end to end
// between them and the bridge never touches it. Otherwise both answers are plain RTP; a PBX that
// requires SRTP (RTP/SAVP) then gets errNoCommonCrypto.

var (
	errNoCommonCodec  = errors.New("no codec both sides offered")
	errNoCommonCrypto = errors.New("the PBX requires SRTP, and there is no crypto suite both sides offered over TLS")
)

// staticCodecs are the RTP payload numbers that need no rtpmap (RFC 3551).
var staticCodecs = map[string]string{"0": "PCMU/8000", "8": "PCMA/8000", "9": "G722/8000", "18": "G729/8000"}

type sdpMedia struct {
	addr   string // connection address
	port   int
	proto  string // RTP/AVP, RTP/SAVP
	ptime  string
	codecs []sdpCodec  // in the offer's order
	crypto []sdpCrypto // a=crypto, in the offer's order
}

// sdpCrypto is an a=crypto line: "<tag> <suite> <key params>[ <session params>]".
type sdpCrypto struct {
	tag, suite, params string
}

type sdpCodec struct {
	pt     string // payload number
	name   string // "PCMU/8000", as in rtpmap, upper-cased
	rtpmap string // the rtpmap value without the payload number ("" for static ones without one)
	fmtp   string
}

func parseOffer(raw []byte) (*sdpMedia, error) {
	var s sdp.SessionDescription
	if err := s.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("parsing SDP: %w", err)
	}
	var md *sdp.MediaDescription
	for _, m := range s.MediaDescriptions {
		if m.MediaName.Media == "audio" && m.MediaName.Port.Value != 0 {
			md = m
			break
		}
	}
	if md == nil {
		return nil, errors.New("no audio in the SDP")
	}
	out := &sdpMedia{port: md.MediaName.Port.Value, proto: strings.Join(md.MediaName.Protos, "/")}
	switch {
	case md.ConnectionInformation != nil && md.ConnectionInformation.Address != nil:
		out.addr = md.ConnectionInformation.Address.Address
	case s.ConnectionInformation != nil && s.ConnectionInformation.Address != nil:
		out.addr = s.ConnectionInformation.Address.Address
	default:
		return nil, errors.New("no connection address in the SDP")
	}
	rtpmap, fmtp := map[string]string{}, map[string]string{}
	for _, a := range md.Attributes {
		pt, rest, _ := strings.Cut(a.Value, " ")
		switch a.Key {
		case "rtpmap":
			rtpmap[pt] = rest
		case "fmtp":
			fmtp[pt] = rest
		case "ptime":
			out.ptime = a.Value
		case "crypto":
			f := strings.Fields(a.Value)
			if len(f) >= 3 && strings.HasPrefix(f[2], "inline:") {
				out.crypto = append(out.crypto, sdpCrypto{tag: f[0], suite: strings.ToUpper(f[1]), params: strings.Join(f[2:], " ")})
			}
		}
	}
	for _, pt := range md.MediaName.Formats {
		c := sdpCodec{pt: pt, rtpmap: rtpmap[pt], fmtp: fmtp[pt]}
		switch {
		case c.rtpmap != "":
			name, _, _ := strings.Cut(c.rtpmap, "/")
			rate := strings.SplitN(c.rtpmap, "/", 3)
			c.name = strings.ToUpper(name)
			if len(rate) > 1 {
				c.name += "/" + rate[1]
			}
		case staticCodecs[pt] != "":
			c.name = staticCodecs[pt]
		default:
			continue // a dynamic payload without rtpmap: unusable
		}
		out.codecs = append(out.codecs, c)
	}
	return out, nil
}

// preferred codecs, best first: wideband G.722 over the 8 kHz G.711 ones whenever both sides offer
// it, whatever order the PBX lists them in; then the PBX's own order.
var preferredCodecs = []string{"G722/8000"}

// joinSDP answers both offers: toPBX answers pbxOffer with livekit's address, toLK answers
// lkOffer with the PBX's address, both with the same codec, and with each other's SRTP key if srtp
// allows it and both offered a suite in common.
func joinSDP(pbxOffer, lkOffer []byte, srtp bool) (toPBX, toLK []byte, err error) {
	p, err := parseOffer(pbxOffer)
	if err != nil {
		return nil, nil, fmt.Errorf("PBX: %w", err)
	}
	l, err := parseOffer(lkOffer)
	if err != nil {
		return nil, nil, fmt.Errorf("LiveKit: %w", err)
	}
	var pc, lc *sdpCodec
	for _, want := range preferredCodecs {
		for i := range p.codecs {
			for j := range l.codecs {
				if pc == nil && p.codecs[i].name == want && l.codecs[j].name == want {
					pc, lc = &p.codecs[i], &l.codecs[j]
				}
			}
		}
	}
	for i := range p.codecs {
		if pc != nil {
			break
		}
		if p.codecs[i].name == "TELEPHONE-EVENT/8000" {
			continue
		}
		for j := range l.codecs {
			if l.codecs[j].name == p.codecs[i].name {
				pc, lc = &p.codecs[i], &l.codecs[j]
				break
			}
		}
		if pc != nil {
			break
		}
	}
	if pc == nil {
		return nil, nil, errNoCommonCodec
	}
	// DTMF only under the same payload number: each side sends with the number the other side's
	// SDP declares, and both of those are the offers' own numbers here
	var pdtmf, ldtmf *sdpCodec
	for i := range p.codecs {
		if p.codecs[i].name == "TELEPHONE-EVENT/8000" {
			for j := range l.codecs {
				if l.codecs[j].name == "TELEPHONE-EVENT/8000" && l.codecs[j].pt == p.codecs[i].pt {
					pdtmf, ldtmf = &p.codecs[i], &l.codecs[j]
				}
			}
		}
	}
	// SRTP: a suite both offered, in the PBX's order
	var pcr, lcr *sdpCrypto
	for i := range p.crypto {
		for j := range l.crypto {
			if srtp && pcr == nil && p.crypto[i].suite == l.crypto[j].suite {
				pcr, lcr = &p.crypto[i], &l.crypto[j]
			}
		}
	}
	if pcr == nil && strings.Contains(p.proto, "SAVP") {
		return nil, nil, errNoCommonCrypto
	}
	ptime := l.ptime
	if ptime == "" {
		ptime = p.ptime
	}
	if pcr == nil {
		toPBX = answerSDP(l.addr, l.port, "RTP/AVP", *pc, pdtmf, ptime, nil)
		toLK = answerSDP(p.addr, p.port, "RTP/AVP", *lc, ldtmf, ptime, nil)
		return toPBX, toLK, nil
	}
	// Each answer carries the other side's key under the tag of the offer it answers
	toPBX = answerSDP(l.addr, l.port, p.proto, *pc, pdtmf, ptime, &sdpCrypto{tag: pcr.tag, suite: pcr.suite, params: lcr.params})
	toLK = answerSDP(p.addr, p.port, l.proto, *lc, ldtmf, ptime, &sdpCrypto{tag: lcr.tag, suite: lcr.suite, params: pcr.params})
	return toPBX, toLK, nil
}

// joinedSRTP: whether an answer joinSDP made carries a key (for the log).
func joinedSRTP(answer []byte) bool { return strings.Contains(string(answer), "a=crypto:") }

// offerToPBX is livekit-sip's offer as a call out sends it to the PBX: over TLS, its SRTP keys are
// offered as optional (RTP/AVP with a=crypto: a PBX that does SRTP takes them, one that doesn't
// ignores them, as Asterisk's media_encryption_optimistic does); otherwise without them, since the
// keys would cross the network in the clear.
func offerToPBX(offer []byte, tls bool) []byte {
	lines := strings.SplitAfter(string(offer), "\n")
	var b strings.Builder
	for _, l := range lines {
		t := strings.TrimRight(l, "\r\n")
		if strings.HasPrefix(t, "m=") {
			l = strings.Replace(l, "RTP/SAVP ", "RTP/AVP ", 1)
		}
		if !tls && strings.HasPrefix(t, "a=crypto:") {
			continue
		}
		b.WriteString(l)
	}
	return []byte(b.String())
}

// answerSDP builds an answer: one audio stream at addr:port with the codec (and DTMF), as the
// offer numbered them, and the SRTP key if crypto is set.
func answerSDP(addr string, port int, proto string, codec sdpCodec, dtmf *sdpCodec, ptime string, crypto *sdpCrypto) []byte {
	ip := "IP4"
	if strings.Contains(addr, ":") {
		ip = "IP6"
	}
	id := strconv.FormatInt(time.Now().UnixNano()/1000, 10)
	formats := []string{codec.pt}
	if dtmf != nil {
		formats = append(formats, dtmf.pt)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "v=0\r\no=- %s %s IN %s %s\r\ns=matrix-sip-bridge\r\nc=IN %s %s\r\nt=0 0\r\n", id, id, ip, addr, ip, addr)
	fmt.Fprintf(&b, "m=audio %d %s %s\r\n", port, proto, strings.Join(formats, " "))
	for _, c := range []*sdpCodec{&codec, dtmf} {
		if c == nil {
			continue
		}
		rtpmap := c.rtpmap
		if rtpmap == "" {
			rtpmap = c.name
		}
		fmt.Fprintf(&b, "a=rtpmap:%s %s\r\n", c.pt, rtpmap)
		if c.fmtp != "" {
			fmt.Fprintf(&b, "a=fmtp:%s %s\r\n", c.pt, c.fmtp)
		}
	}
	if crypto != nil {
		fmt.Fprintf(&b, "a=crypto:%s %s %s\r\n", crypto.tag, crypto.suite, crypto.params)
	}
	if ptime != "" {
		fmt.Fprintf(&b, "a=ptime:%s\r\n", ptime)
	}
	b.WriteString("a=sendrecv\r\n")
	return []byte(b.String())
}
