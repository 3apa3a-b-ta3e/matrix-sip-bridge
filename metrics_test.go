package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetricsResults(t *testing.T) {
	for msg, want := range map[string]string{"sip status: 486: Busy Here": resultBusy, "sip status: 480": resultNoAnswer, "sip status: 404": resultNotFound,
		"sip status: 403": resultRefused, "twirp error": resultFailed} {
		if _, got := whyNot(errors.New(msg)); got != want {
			t.Errorf("%s: %s, want %s", msg, got, want)
		}
	}
	for why, want := range map[string]string{"no answer": resultNoAnswer, "declined": resultDeclined, "they hung up": resultCancelled,
		"you were in a call": resultBusy, "the bridge is restarting": resultFailed} {
		if got := resultOfMissed(why); got != want {
			t.Errorf("%s: %s, want %s", why, got, want)
		}
	}
}

// Every call that ends is counted once, and its result doesn't say who called whom.
func TestMetricsOfCalls(t *testing.T) {
	m := newMetrics(func() int { return 3 })
	m.registrations = func() []RegStatus { return []RegStatus{{Registered: true}, {Error: "x"}} }
	m.finished(false, connected, 90*time.Second)
	m.finished(false, dialing, 0)
	m.finished(true, answering, 0)
	m.ended(in, resultDeclined)
	m.answered(in, 7*time.Second)
	srv := httptest.NewServer(http.NewServeMux())
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.handler().ServeHTTP(w, r) })
	defer srv.Close()
	for name, want := range map[string]string{
		`sipbridge_calls_total{direction="out",result="answered"}`:  "1",
		`sipbridge_calls_total{direction="out",result="cancelled"}`: "1",
		`sipbridge_calls_total{direction="in",result="failed"}`:     "1",
		`sipbridge_calls_total{direction="in",result="declined"}`:   "1",
		`sipbridge_calls_total{direction="in",result="answered"}`:   "0",
		`sipbridge_call_seconds_total{direction="out"}`:             "90",
		`sipbridge_answer_seconds_bucket{direction="in",le="10"}`:   "1",
		"sipbridge_calls_active":                                    "3",
		"sipbridge_accounts":                                        "2",
		"sipbridge_accounts_registered":                             "1",
	} {
		if got := scrape(t, strings.TrimPrefix(srv.URL, "http://"), name); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

func TestAskReady(t *testing.T) {
	h := &health{}
	srv := httptest.NewServer(h.handle(http.NotFoundHandler()))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	if err := askReady(addr); err == nil || !strings.Contains(err.Error(), "starting") {
		t.Fatalf("at the start: %v", err)
	}
	h.started, h.wrong = true, []string{"LiveKit doesn't answer"}
	if err := askReady(addr); err == nil || err.Error() != "not ready: LiveKit doesn't answer" {
		t.Fatalf("without LiveKit: %v", err)
	}
	h.wrong = nil
	if err := askReady(strings.Replace(addr, "127.0.0.1", "0.0.0.0", 1)); err != nil {
		t.Fatalf("ready: %v", err)
	}
	srv.Close()
	if askReady(addr) == nil {
		t.Fatal("nobody there")
	}
}
