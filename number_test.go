package main

import "testing"

func TestDialString(t *testing.T) {
	for _, c := range []struct {
		local, dial string
		ok          bool
	}{
		{"sip_102", "102", true},
		{"sip_74951234567", "74951234567", true},
		{"sip_star43", "*43", true},
		{"sip_star77190001", "*77190001", true},
		{"sip_1", "", false},
		{"sip_12a", "", false},
		{"sip_", "", false},
		{"sipx_121", "", false},
		{"sip_star", "", false},
	} {
		dial, ok := DialString(c.local)
		if dial != c.dial || ok != c.ok {
			t.Errorf("DialString(%q) = %q, %v; want %q, %v", c.local, dial, ok, c.dial, c.ok)
		}
		if ok {
			back, err := GhostLocalpart(dial)
			if err != nil || back != c.local {
				t.Errorf("GhostLocalpart(%q) = %q, %v; want %q", dial, back, err, c.local)
			}
		}
	}
	if l, err := GhostLocalpart("+74951234567"); err != nil || l != "sip_74951234567" {
		t.Errorf("GhostLocalpart(+7...) = %q, %v", l, err)
	}
	if _, err := GhostLocalpart("12-34"); err == nil {
		t.Error("GhostLocalpart(12-34) should fail")
	}
}

func TestIsExternal(t *testing.T) {
	for dial, want := range map[string]bool{"102": false, "*43": false, "*77190001": false, "123456": false, "1234567": true, "74951234567": true} {
		if got := IsExternal(dial); got != want {
			t.Errorf("IsExternal(%q) = %v, want %v", dial, got, want)
		}
	}
}

func TestCleanNumber(t *testing.T) {
	for in, want := range map[string]string{
		"+1 (555) 123-45-67":            "sip_15551234567",
		"tel:+1.555.123.4567":           "sip_15551234567",
		"1\u00a0555\u2011123\u20134567": "sip_15551234567", // no-break space and hyphen, en dash
		" *43 ":                         "sip_star43",
		"201":                           "sip_201",
		"alice":                         "",
		"555x1":                         "",
	} {
		if got, _ := GhostLocalpart(cleanNumber(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
