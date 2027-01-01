package main

import (
	"errors"
	"strings"
	"testing"
)

// As Asterisk (FreePBX) offers: alaw first, ulaw, G.722, telephone-event 101
const pbxOffer = "v=0\r\no=- 1 1 IN IP4 192.0.2.10\r\ns=Asterisk\r\nc=IN IP4 192.0.2.10\r\nt=0 0\r\n" +
	"m=audio 14000 RTP/AVP 8 0 9 101\r\na=rtpmap:8 PCMA/8000\r\na=rtpmap:0 PCMU/8000\r\na=rtpmap:9 G722/8000\r\n" +
	"a=rtpmap:101 telephone-event/8000\r\na=fmtp:101 0-16\r\na=ptime:20\r\na=sendrecv\r\n"

// As livekit-sip offers: G.722, ulaw, alaw (static, no rtpmap for some), telephone-event 101
const lkOffer = "v=0\r\no=LiveKit 2 2 IN IP4 198.51.100.7\r\ns=LiveKit\r\nt=0 0\r\n" +
	"m=audio 10042 RTP/AVP 9 0 8 101\r\nc=IN IP4 198.51.100.7\r\na=rtpmap:9 G722/8000\r\n" +
	"a=rtpmap:101 telephone-event/8000\r\na=fmtp:101 0-16\r\na=sendrecv\r\n"

func TestJoinSDP(t *testing.T) {
	toPBX, toLK, err := joinSDP([]byte(pbxOffer), []byte(lkOffer), false)
	if err != nil {
		t.Fatal(err)
	}
	// G.722 (9), offered by both, wins over the PBX's first choice PCMA. The PBX gets livekit's
	// address, livekit the PBX's
	for _, want := range []string{"c=IN IP4 198.51.100.7", "m=audio 10042 RTP/AVP 9 101", "a=rtpmap:9 G722/8000", "a=fmtp:101 0-16", "a=ptime:20"} {
		if !strings.Contains(string(toPBX), want) {
			t.Errorf("answer to the PBX lacks %q:\n%s", want, toPBX)
		}
	}
	for _, want := range []string{"c=IN IP4 192.0.2.10", "m=audio 14000 RTP/AVP 9 101", "a=rtpmap:9 G722/8000"} {
		if !strings.Contains(string(toLK), want) {
			t.Errorf("answer to LiveKit lacks %q:\n%s", want, toLK)
		}
	}
	// Both answers parse as offers do (well-formed)
	for _, a := range [][]byte{toPBX, toLK} {
		if _, err := parseOffer(a); err != nil {
			t.Errorf("answer doesn't parse: %v\n%s", err, a)
		}
	}
}

func TestJoinSDPDTMFNumbersDiffer(t *testing.T) {
	lk := strings.ReplaceAll(lkOffer, "101", "96")
	toPBX, toLK, err := joinSDP([]byte(pbxOffer), []byte(lk), false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(toPBX), "telephone-event") || strings.Contains(string(toLK), "telephone-event") {
		t.Errorf("DTMF kept although the numbers differ:\n%s\n%s", toPBX, toLK)
	}
}

func TestJoinSDPNoCommonCodec(t *testing.T) {
	pbx := strings.NewReplacer("RTP/AVP 8 0 9 101", "RTP/AVP 18 101", "a=rtpmap:8 PCMA/8000\r\na=rtpmap:0 PCMU/8000\r\na=rtpmap:9 G722/8000\r\n", "a=rtpmap:18 G729/8000\r\n").Replace(pbxOffer)
	if _, _, err := joinSDP([]byte(pbx), []byte(lkOffer), false); !errors.Is(err, errNoCommonCodec) {
		t.Fatalf("want errNoCommonCodec, got %v", err)
	}
	if _, _, err := joinSDP([]byte("garbage"), []byte(lkOffer), false); err == nil {
		t.Fatal("garbage SDP accepted")
	}
}

func TestJoinSDPWithoutG722(t *testing.T) {
	// Without G.722 on one side: the PBX's order (PCMA first, as FreePBX lists it)
	pbx := strings.NewReplacer("RTP/AVP 8 0 9 101", "RTP/AVP 8 0 101", "a=rtpmap:9 G722/8000\r\n", "").Replace(pbxOffer)
	toPBX, _, err := joinSDP([]byte(pbx), []byte(lkOffer), false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(toPBX), "m=audio 10042 RTP/AVP 8 101") {
		t.Errorf("want PCMA:\n%s", toPBX)
	}
}

// SRTP (SDES). As Asterisk offers with media_encryption=sdes and media_encryption_optimistic=yes:
// RTP/AVP with a=crypto; as livekit-sip offers with media_encryption ALLOW: RTP/SAVP, four suites.
const (
	pbxKey80 = "inline:UEJYa2V5ODBQQlhrZXk4MFBCWGtleTgwUEJYaw==|2^31|1:1"
	pbxKey32 = "inline:UEJYa2V5MzJQQlhrZXkzMlBCWGtleTMyUEJYaw=="
	lkKey80  = "inline:TEtrZXk4MExLa2V5ODBMS2tleTgwTEtrZXk4MExL"
	lkKey32  = "inline:TEtrZXkzMkxLa2V5MzJMS2tleTMyTEtrZXkzMkxL"
)

var (
	pbxOfferSRTP = strings.Replace(pbxOffer, "a=ptime:20\r\n",
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 "+pbxKey80+"\r\na=crypto:2 AES_CM_128_HMAC_SHA1_32 "+pbxKey32+"\r\na=ptime:20\r\n", 1)
	lkOfferSRTP = strings.NewReplacer("RTP/AVP", "RTP/SAVP", "a=sendrecv\r\n",
		"a=crypto:1 AES_CM_128_HMAC_SHA1_32 "+lkKey32+"\r\na=crypto:2 AES_CM_128_HMAC_SHA1_80 "+lkKey80+
			"\r\na=crypto:3 AES_256_CM_HMAC_SHA1_80 inline:QUVTMjU2a2V5QUVTMjU2a2V5QUVTMjU2a2V5QUVTMjU2a2V5QUVTMjU2a2V5\r\na=sendrecv\r\n").Replace(lkOffer)
)

func TestJoinSDPSRTP(t *testing.T) {
	toPBX, toLK, err := joinSDP([]byte(pbxOfferSRTP), []byte(lkOfferSRTP), true)
	if err != nil {
		t.Fatal(err)
	}
	// The PBX's first suite both have (SHA1_80): the PBX gets livekit's key under its own tag 1,
	// in its own profile (RTP/AVP); livekit gets the PBX's key under livekit's tag 2, in RTP/SAVP
	for _, want := range []string{"m=audio 10042 RTP/AVP 9 101", "a=crypto:1 AES_CM_128_HMAC_SHA1_80 " + lkKey80 + "\r\n"} {
		if !strings.Contains(string(toPBX), want) {
			t.Errorf("answer to the PBX lacks %q:\n%s", want, toPBX)
		}
	}
	for _, want := range []string{"m=audio 14000 RTP/SAVP 9 101", "a=crypto:2 AES_CM_128_HMAC_SHA1_80 " + pbxKey80 + "\r\n"} {
		if !strings.Contains(string(toLK), want) {
			t.Errorf("answer to LiveKit lacks %q:\n%s", want, toLK)
		}
	}
	if strings.Count(string(toPBX), "a=crypto:") != 1 || strings.Count(string(toLK), "a=crypto:") != 1 || !joinedSRTP(toPBX) {
		t.Errorf("one key per answer:\n%s\n%s", toPBX, toLK)
	}
	for _, a := range [][]byte{toPBX, toLK} {
		if _, err := parseOffer(a); err != nil {
			t.Errorf("answer doesn't parse: %v\n%s", err, a)
		}
	}
}

func TestJoinSDPSRTPNotOverTLS(t *testing.T) {
	// Keys offered, but the PBX's leg wasn't over TLS: plain RTP both ways, no keys passed on
	toPBX, toLK, err := joinSDP([]byte(pbxOfferSRTP), []byte(lkOfferSRTP), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{string(toPBX), string(toLK)} {
		if strings.Contains(a, "a=crypto") || !strings.Contains(a, "RTP/AVP ") {
			t.Errorf("want plain RTP:\n%s", a)
		}
	}
	// livekit-sip offers SRTP, the PBX doesn't: plain RTP (livekit-sip allows that)
	toPBX, toLK, err = joinSDP([]byte(pbxOffer), []byte(lkOfferSRTP), true)
	if err != nil || joinedSRTP(toPBX) || joinedSRTP(toLK) {
		t.Errorf("PBX without SRTP: %v\n%s\n%s", err, toPBX, toLK)
	}
}

func TestJoinSDPSRTPRequired(t *testing.T) {
	savp := strings.Replace(pbxOfferSRTP, "RTP/AVP", "RTP/SAVP", 1)
	// Over TLS with a suite in common: SRTP, the PBX's answer in its RTP/SAVP
	toPBX, _, err := joinSDP([]byte(savp), []byte(lkOfferSRTP), true)
	if err != nil || !strings.Contains(string(toPBX), "RTP/SAVP 9 101") {
		t.Fatalf("%v\n%s", err, toPBX)
	}
	// Not over TLS, or livekit-sip without SRTP, or no suite in common: refused
	only32 := strings.Replace(savp, "a=crypto:1 AES_CM_128_HMAC_SHA1_80 "+pbxKey80+"\r\n", "", 1)
	lkOnly80 := strings.NewReplacer("a=crypto:1 AES_CM_128_HMAC_SHA1_32 "+lkKey32+"\r\n", "").Replace(lkOfferSRTP)
	for name, c := range map[string][2]string{"not TLS": {savp, lkOfferSRTP}, "livekit plain": {savp, lkOffer}, "no common suite": {only32, lkOnly80}} {
		tls := name != "not TLS"
		if _, _, err := joinSDP([]byte(c[0]), []byte(c[1]), tls); !errors.Is(err, errNoCommonCrypto) {
			t.Errorf("%s: want errNoCommonCrypto, got %v", name, err)
		}
	}
}

func TestOfferToPBX(t *testing.T) {
	// Over TLS: SRTP offered as optional (RTP/AVP, the keys kept)
	o := string(offerToPBX([]byte(lkOfferSRTP), true))
	if !strings.Contains(o, "m=audio 10042 RTP/AVP 9 0 8 101\r\n") || strings.Count(o, "a=crypto:") != 3 {
		t.Errorf("over TLS:\n%s", o)
	}
	// Otherwise: no keys in the clear
	o = string(offerToPBX([]byte(lkOfferSRTP), false))
	if !strings.Contains(o, "m=audio 10042 RTP/AVP 9 0 8 101\r\n") || strings.Contains(o, "crypto") || !strings.HasSuffix(o, "a=sendrecv\r\n") {
		t.Errorf("not over TLS:\n%s", o)
	}
	// An offer without SRTP goes as is either way
	for _, tls := range []bool{true, false} {
		if string(offerToPBX([]byte(lkOffer), tls)) != lkOffer {
			t.Errorf("plain offer changed (tls %v)", tls)
		}
	}
}

func mLines(sdp []byte) string {
	var out []string
	for l := range strings.Lines(string(sdp)) {
		if strings.HasPrefix(l, "m=") {
			out = append(out, strings.TrimSpace(l))
		}
	}
	return strings.Join(out, "|")
}

// An answer has a line for each of the offer's, in the same order.
func TestAnswerHasAllMedia(t *testing.T) {
	const video = "m=video 15000 RTP/AVP 99\r\na=rtpmap:99 H264/90000\r\n"
	head, audio, _ := strings.Cut(pbxOffer, "m=audio")
	audio = "m=audio" + audio
	secure := strings.NewReplacer("m=audio 14000 RTP/AVP", "m=audio 14002 RTP/SAVP", "a=ptime:20\r\n",
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:cGJ4cGJ4cGJ4cGJ4cGJ4cGJ4cGJ4cGJ4cGJ4cGJ4\r\na=ptime:20\r\n").Replace(audio)
	for _, c := range []struct{ name, offer, want string }{
		{"audio", pbxOffer, "m=audio 10042 RTP/AVP 9 101"},
		{"audio and video", pbxOffer + video, "m=audio 10042 RTP/AVP 9 101|m=video 0 RTP/AVP 99"},
		{"video first", head + video + audio, "m=video 0 RTP/AVP 99|m=audio 10042 RTP/AVP 9 101"},
		{"with and without SRTP", head + secure + audio, "m=audio 0 RTP/SAVP 8 0 9 101|m=audio 10042 RTP/AVP 9 101"},
		{"a second audio", pbxOffer + "m=audio 14010 RTP/AVP 0\r\n", "m=audio 10042 RTP/AVP 9 101|m=audio 0 RTP/AVP 0"},
		{"audio not used before", head + "m=audio 0 RTP/AVP 0\r\n" + audio, "m=audio 0 RTP/AVP 0|m=audio 10042 RTP/AVP 9 101"},
	} {
		offer := usableAudio([]byte(c.offer), false)
		if err := checkOffer(offer, false); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		toPBX, toLK, err := joinSDP(offer, []byte(lkOffer), false)
		if err != nil || mLines(toPBX) != c.want || mLines(toLK) != "m=audio 14000 RTP/AVP 9 101" {
			t.Errorf("%s: %v\n%s\n%s", c.name, err, mLines(toPBX), mLines(toLK))
			continue
		}
		// What is sent later keeps the lines, and the audio's direction and address are the audio's
		next := nextSDP(toPBX, withDirection(moveSDP(toPBX, "203.0.113.5", 20000), "sendonly"))
		if m, err := parseOffer(next); err != nil || m.addr != "203.0.113.5" || m.port != 20000 || m.direction != "sendonly" ||
			mLines(next) != strings.Replace(c.want, "10042", "20000", 1) {
			t.Errorf("%s, moved: %v\n%s", c.name, err, next)
		}
	}
	// Over TLS, the line with SRTP stays
	if got := usableAudio([]byte(head+secure+audio), true); string(got) != head+secure+audio {
		t.Errorf("changed:\n%s", got)
	}
}

// Calls that can't get audio are told from those that may.
func TestCheckOffer(t *testing.T) {
	savp := strings.Replace(pbxOffer, "RTP/AVP", "RTP/SAVP", 1)
	for _, c := range []struct {
		name, offer string
		srtp        bool
		want        error
	}{
		{"fine", pbxOffer, false, nil},
		{"SRTP over TLS", savp, true, nil},
		{"SRTP otherwise", savp, false, errNoCommonCrypto},
		{"only DTMF", strings.Replace(pbxOffer, "RTP/AVP 8 0 9 101", "RTP/AVP 101", 1), false, errNoCommonCodec},
	} {
		if err := checkOffer([]byte(c.offer), c.srtp); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	for name, offer := range map[string]string{"nothing": "", "no SDP": "garbage", "no audio": strings.Replace(pbxOffer, "m=audio", "m=video", 1)} {
		if checkOffer([]byte(offer), false) == nil {
			t.Errorf("%s: taken", name)
		}
	}
}
