package main

import (
	"strings"
	"testing"

	"github.com/emiago/sipgo/sip"
)

func TestCallerID(t *testing.T) {
	for _, tc := range []struct{ from, headers, want string }{
		{`"Ann" <sip:201@pbx>`, "", "201|Ann"},
		{`"Anonymous" <sip:anonymous@anonymous.invalid>`, "", "anonymous|Anonymous"},
		{`"Main" <sip:100@pbx>`, `P-Asserted-Identity: "Bob \"B\", Ltd" <sip:+15551234@host;user=phone>`, `+15551234|Bob "B", Ltd`},
		{`"Ann" <sip:trunk@pbx>`, `P-Asserted-Identity: <tel:+1-555-1234;ext=3>`, "+1-555-1234|Ann"},
		{`<sip:trunk@pbx>`, `P-Asserted-Identity: <sip:bob@host>, <tel:+15551234>`, "+15551234|"},
		{`<sip:100@pbx>`, `P-Asserted-Identity: sip:+15551234@host`, "+15551234|"},
		{`<sip:100@pbx>`, `P-Asserted-Identity: <sip:bob@host>`, "100|"},
		{`<sip:100@pbx>`, `Remote-Party-ID: "Ann" <sip:5551234@host>;party=calling;screen=yes;privacy=off`, "5551234|Ann"},
		{`<sip:100@pbx>`, `Remote-Party-ID: <sip:999@host>;party=called`, "100|"},
		{`<sip:100@pbx>`, `Remote-Party-ID: "Ann" <sip:5551234@host>;party=calling;privacy=full`, "|"},
		{`<sip:100@pbx>`, "Remote-Party-ID: <sip:111@host>\nP-Asserted-Identity: <sip:222@host>", "222|"},
		{`"Anonymous" <sip:anonymous@anonymous.invalid>`, "P-Asserted-Identity: <sip:+15551234@host>\nPrivacy: id; critical", "|"},
		{`<sip:100@pbx>`, "P-Asserted-Identity: <sip:+15551234@host>\nPrivacy: none", "+15551234|"},
		{`<sip:100@pbx>`, `P-Asserted-Identity: "broken <sip:`, "100|"},
	} {
		raw := "INVITE sip:201@192.0.2.5 SIP/2.0\r\nVia: SIP/2.0/UDP 192.0.2.1;branch=z9hG4bKx\r\nFrom: " + tc.from + ";tag=1\r\nTo: <sip:201@192.0.2.5>\r\n" +
			"Call-ID: x\r\nCSeq: 1 INVITE\r\n"
		if tc.headers != "" {
			raw += strings.ReplaceAll(tc.headers, "\n", "\r\n") + "\r\n"
		}
		msg, err := sip.ParseMessage([]byte(raw + "Content-Length: 0\r\n\r\n"))
		if err != nil {
			t.Fatalf("%s %s: %v", tc.from, tc.headers, err)
		}
		number, name := callerID(msg.(*sip.Request))
		if got := number + "|" + name; got != tc.want {
			t.Errorf("%s, %s: %s, want %s", tc.from, tc.headers, got, tc.want)
		}
	}
}

func TestNumberRules(t *testing.T) {
	c := &Config{NumberRules: []NumberRule{{From: `\+49(\d+)`, To: "0$1"}, {From: `00(\d{8,})`, To: "$1"}, {From: `\+?7(\d{10})`, To: "8${1}"}, {From: "666", To: "the devil"}}}
	for i := range c.NumberRules {
		if err := c.NumberRules[i].compile(); err != nil {
			t.Fatal(err)
		}
	}
	for in, want := range map[string]string{"+49 (30) 1234-567": "0301234567", "0015551234567": "15551234567", "7 912 345-67-89": "89123456789",
		"+1 555 1234": "+15551234", "201": "201", "*43": "*43", "666": "666", "anonymous": "anonymous"} {
		if got := c.number(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	for _, bad := range []NumberRule{{From: "("}, {From: "(", To: "1"}, {From: "1"}, {To: "1"}} {
		if bad.compile() == nil {
			t.Errorf("accepted: %+v", bad)
		}
	}
}
