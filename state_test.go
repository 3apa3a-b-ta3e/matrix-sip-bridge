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
