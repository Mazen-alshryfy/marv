package dashboard

import (
	"sort"
	"sync"
	"time"
)

// revokedSessionsMax bounds the logout denylist so it cannot grow without
// limit; entries only need to outlive the sessions they revoke.
const revokedSessionsMax = 4096

// revokedSessions is an in-memory denylist of logged-out session JTIs. It is
// deliberately not shared between replicas: with the dashboard running on the
// admin listener of a single marv process, logout invalidates the session where
// it was issued; a session cookie copied to a second replica stays valid until
// its own expiry. Rotating dashboard.session_secret revokes everywhere.
type revokedSessions struct {
	mu    sync.Mutex
	byJTI map[string]time.Time
	now   func() time.Time
}

func newRevokedSessions(now func() time.Time) *revokedSessions {
	if now == nil {
		now = time.Now
	}
	return &revokedSessions{
		byJTI: make(map[string]time.Time),
		now:   now,
	}
}

func (r *revokedSessions) add(jti string, expiresAt time.Time) {
	if jti == "" {
		return
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byJTI[jti] = expiresAt
	if len(r.byJTI) <= revokedSessionsMax {
		return
	}
	// Over budget: drop everything already expired, then the soonest to expire.
	for id, exp := range r.byJTI {
		if !exp.After(now) {
			delete(r.byJTI, id)
		}
	}
	if len(r.byJTI) <= revokedSessionsMax {
		return
	}
	type ent struct {
		id  string
		exp time.Time
	}
	all := make([]ent, 0, len(r.byJTI))
	for id, exp := range r.byJTI {
		all = append(all, ent{id: id, exp: exp})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].exp.Before(all[j].exp) })
	for _, e := range all[:len(all)-revokedSessionsMax] {
		delete(r.byJTI, e.id)
	}
}

func (r *revokedSessions) has(jti string) bool {
	if jti == "" {
		return false
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	exp, ok := r.byJTI[jti]
	if !ok {
		return false
	}
	if !exp.After(now) {
		delete(r.byJTI, jti)
		return false
	}
	return true
}
