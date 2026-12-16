package server

import "sync"

// loginGuard serializes the lockout check, the password check and the failure
// record for one username. Without it, concurrent attempts for the same
// account could all pass the lockout check while Argon2 runs, before any of
// them records a failure, and so get more guesses than maxFailedAttempts.
// Attempts for different usernames do not wait on each other. The zero value
// is ready to use.
type loginGuard struct {
	mu    sync.Mutex
	users map[string]*loginGuardEntry
}

type loginGuardEntry struct {
	mu      sync.Mutex
	holders int
}

// lock blocks until no other attempt for username holds the guard and
// returns the function that releases it.
func (g *loginGuard) lock(username string) (unlock func()) {
	g.mu.Lock()
	if g.users == nil {
		g.users = make(map[string]*loginGuardEntry)
	}
	entry := g.users[username]
	if entry == nil {
		entry = &loginGuardEntry{}
		g.users[username] = entry
	}
	entry.holders++
	g.mu.Unlock()

	entry.mu.Lock()

	return func() {
		entry.mu.Unlock()

		g.mu.Lock()
		entry.holders--
		if entry.holders == 0 {
			delete(g.users, username)
		}
		g.mu.Unlock()
	}
}
