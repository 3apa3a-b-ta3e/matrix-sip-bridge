package main

import (
	"runtime/debug"
	"sync"

	"github.com/rs/zerolog"
)

// queues runs functions one after another per key, in the order they were added, and different
// keys' at the same time. Events of one room are handled through it: a join and a leave, or a
// username and a password, mustn't overtake each other.
type queues struct {
	log zerolog.Logger
	mu  sync.Mutex
	m   map[string][]func() // waiting, by key; a key is there while its worker runs
}

func newQueues(log zerolog.Logger) *queues { return &queues{log: log, m: map[string][]func(){}} }

func (q *queues) add(key string, f func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	waiting, running := q.m[key]
	q.m[key] = append(waiting, f)
	if !running {
		go q.work(key)
	}
}

func (q *queues) work(key string) {
	for {
		q.mu.Lock()
		waiting := q.m[key]
		if len(waiting) == 0 {
			delete(q.m, key)
			q.mu.Unlock()
			return
		}
		f := waiting[0]
		q.m[key] = waiting[1:]
		q.mu.Unlock()
		q.run(f)
	}
}

func (q *queues) run(f func()) {
	defer func() {
		if r := recover(); r != nil {
			q.log.Error().Interface("panic", r).Str("stack", string(debug.Stack())).Msg("handling an event failed")
		}
	}()
	f()
}
