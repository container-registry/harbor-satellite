package state

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/rs/zerolog"
)

const (
	minRefreshBackoff = time.Minute
	maxRefreshBackoff = time.Hour
)

// credentialRefresh asks for a new robot secret when the source registry
// rejects the current one, waiting longer after each attempt that didn't help.
type credentialRefresh struct {
	trigger func()
	backoff time.Duration
	next    time.Time
}

// SetCredentialRefresh sets what runs when the source registry rejects the robot credentials.
func (f *FetchAndReplicateStateProcess) SetCredentialRefresh(trigger func()) {
	f.credentialRefresh.trigger = trigger
}

func (c *credentialRefresh) observe(err error, now time.Time, log *zerolog.Logger) {
	if err == nil {
		c.backoff, c.next = 0, time.Time{}
		return
	}
	if c.trigger == nil || !isRegistryAuthError(err) || now.Before(c.next) {
		return
	}
	c.backoff = min(max(2*c.backoff, minRefreshBackoff), maxRefreshBackoff)
	c.next = now.Add(c.backoff)
	log.Warn().Err(err).Msg("Source registry rejected the credentials, requesting a refresh")
	c.trigger()
}

func isRegistryAuthError(err error) bool {
	var terr *transport.Error
	return errors.As(err, &terr) &&
		(terr.StatusCode == http.StatusUnauthorized || terr.StatusCode == http.StatusForbidden)
}
