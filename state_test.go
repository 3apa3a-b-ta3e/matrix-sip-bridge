package main

import (
	"path/filepath"
	"testing"
)

func TestRooms(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "rooms.json")
	r, err := LoadRooms(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Set("!a:k", PhoneRoom{Ghost: "@sip_102:k", User: "@u:k"}); err != nil {
		t.Fatal(err)
	}
	r2, err := LoadRooms(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := r2.Get("!a:k"); !ok || got.Ghost != "@sip_102:k" || got.User != "@u:k" {
		t.Fatalf("reloaded %v %v", got, ok)
	}
	_ = r2.Delete("!a:k")
	if _, ok := r2.Get("!a:k"); ok {
		t.Fatal("still there")
	}
}

// Of several rooms for the same number, the newest one is used, always the same one if that isn't known.
func TestRoomsFind(t *testing.T) {
	r, err := LoadRooms(filepath.Join(t.TempDir(), "rooms.json"))
	if err != nil {
		t.Fatal(err)
	}
	pr := PhoneRoom{Ghost: "@sip_102:k", User: "@u:k"}
	find := func(want string) {
		t.Helper()
		for range 20 {
			if got, _ := r.Find(pr.Ghost, pr.User); got != want {
				t.Fatalf("found %q, not %q", got, want)
			}
		}
	}
	find("")
	for _, room := range []string{"!b:k", "!c:k", "!a:k"} { // from before 0.14
		_ = r.Set(room, pr)
	}
	_ = r.Set("!z:k", PhoneRoom{Ghost: "@sip_103:k", User: "@u:k", Since: 9})
	find("!c:k")
	pr.Since = 5
	_ = r.Set("!a:k", pr)
	find("!a:k")
	pr.Since = 4
	_ = r.Set("!d:k", pr)
	find("!a:k")
}
