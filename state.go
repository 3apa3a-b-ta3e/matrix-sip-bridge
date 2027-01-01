package main

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

// PhoneRoom is a room where a Matrix user calls one number: the ghost is that number.
type PhoneRoom struct {
	Ghost string `json:"ghost"`
	User  string `json:"user"`
}

// Rooms are the phone rooms, kept in a small JSON file (a database comes in a later milestone).
type Rooms struct {
	path string
	mu   sync.Mutex
	m    map[string]PhoneRoom
}

func LoadRooms(path string) (*Rooms, error) {
	r := &Rooms{path: path, m: map[string]PhoneRoom{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	} else if err != nil {
		return nil, err
	}
	return r, json.Unmarshal(data, &r.m)
}

func (r *Rooms) Get(roomID string) (PhoneRoom, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.m[roomID]
	return p, ok
}

// Find is the phone room between a ghost and a user, if there is one.
func (r *Rooms) Find(ghost, user string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for room, p := range r.m {
		if p.Ghost == ghost && p.User == user {
			return room, true
		}
	}
	return "", false
}

// All is a copy of the phone rooms.
func (r *Rooms) All() map[string]PhoneRoom {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.m)
}

func (r *Rooms) Set(roomID string, p PhoneRoom) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[roomID] = p
	return r.saveLocked()
}

func (r *Rooms) Delete(roomID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, roomID)
	return r.saveLocked()
}

func (r *Rooms) saveLocked() error {
	data, err := json.MarshalIndent(r.m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return err
	}
	tmp := r.path + ".new"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}
