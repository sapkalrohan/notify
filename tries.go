package main

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

// Tries limits wrong passwords, on the vote pages and in the panel. A try counts from the moment it begins, before
// Jellyfin is asked, so many at once can't slip past the limit. If it wasn't a wrong one, it is taken back.
// All of this is only in memory.
type Tries struct {
	mu   sync.Mutex
	last int64
	made map[string][]try // by name, by address
}

type try struct {
	id int64
	at time.Time
}

type limit struct {
	key  string
	most int
}

const (
	tryWindow = 15 * time.Minute
	maxKeys   = 5000 // keeps the memory small. A list with a limit for everybody together never gets near it
)

// begin counts a try under each key. If one of them is used up, it counts nothing and says no.
func (t *Tries) begin(limits ...limit) (takeBack func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, made := range t.made {
		if made = slices.DeleteFunc(made, func(x try) bool { return time.Since(x.at) >= tryWindow }); len(made) > 0 {
			t.made[k] = made
		} else {
			delete(t.made, k)
		}
	}
	for _, l := range limits {
		if len(t.made[l.key]) >= l.most {
			return nil, false
		}
	}
	if t.made == nil || len(t.made) > maxKeys {
		t.made = map[string][]try{}
	}
	t.last++
	id := t.last
	for _, l := range limits {
		t.made[l.key] = append(t.made[l.key], try{id, time.Now()})
	}
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		for _, l := range limits {
			t.made[l.key] = slices.DeleteFunc(t.made[l.key], func(x try) bool { return x.id == id })
		}
	}, true
}

// sameName is equal for every spelling that Jellyfin takes for the same account: it compares capital letters, so
// even an old long s (ſ) is an s there.
func sameName(s string) string { return strings.ToLower(strings.ToUpper(s)) }

// wrongPassword tells a refused password from a Jellyfin that isn't answering.
func wrongPassword(err error) bool {
	var he httpError
	return errors.As(err, &he) && (he.Code == 400 || he.Code == 401 || he.Code == 403)
}
