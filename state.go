package main

import (
	"maps"
	"sync"
)

// PhoneRoom is a room where a Matrix user calls one number: the ghost is that number.
type PhoneRoom struct {
	Ghost string `json:"ghost"`
	User  string `json:"user"`
	// Since is when it became their phone room (unix time; 0: before the bridge kept that)
	Since int64 `json:"since,omitempty"`
}

// Rooms are the phone rooms, kept in a small JSON file (statefile.go).
type Rooms struct {
	path string
	// Damaged: the file couldn't be read, and its backup was used (nil: all was well)
	Damaged error
	mu      sync.Mutex
	m       map[string]PhoneRoom
}

func LoadRooms(path string) (*Rooms, error) {
	m, damaged, err := readStateFile[map[string]PhoneRoom](path)
	if err != nil {
		return nil, err
	}
	r := &Rooms{path: path, Damaged: damaged, m: m}
	if r.m == nil { // no file, or one that says null
		r.m = map[string]PhoneRoom{}
	}
	return r, nil
}

func (r *Rooms) Get(roomID string) (PhoneRoom, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.m[roomID]
	return p, ok
}

// Find is the phone room between a ghost and a user, if there is one: the newest, if there are several.
func (r *Rooms) Find(ghost, user string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	newest, found := "", false
	for room, p := range r.m {
		if p.Ghost != ghost || p.User != user {
			continue
		}
		if best := r.m[newest]; !found || p.Since > best.Since || p.Since == best.Since && room > newest {
			newest, found = room, true
		}
	}
	return newest, found
}

// Count is how many phone rooms a user has.
func (r *Rooms) Count(user string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.m {
		if p.User == user {
			n++
		}
	}
	return n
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

func (r *Rooms) saveLocked() error { return writeStateFile(r.path, r.m, true) }
