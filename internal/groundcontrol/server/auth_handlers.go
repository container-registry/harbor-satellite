package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/container-registry/harbor-satellite/internal/groundcontrol/auth"
	"github.com/container-registry/harbor-satellite/internal/groundcontrol/database"
	"github.com/container-registry/harbor-satellite/internal/groundcontrol/spiffe"
	auditlog "github.com/container-registry/harbor-satellite/internal/shared/logger"
)

const maxFailedAttempts = 5

type refreshCredentialResponse struct {
	Secret string `json:"secret"`
}

func (s *Server) Login(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Username == "" || req.Password == "" {
		s.auditEvent(r, auditlog.AuditEvent{
			Operation:    auditlog.OpLogin,
			ResourceType: auditlog.ResSession,
			Outcome:      auditlog.OutcomeFailure,
			Actor:        req.Username,
			ActorType:    auditlog.ActorUser,
			Reason:       auditlog.ReasonMissingCredentials,
		})
		WriteJSONError(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}

	// Attempts for one username run one at a time, so a burst of guesses
	// cannot pass the lockout check before any failure is recorded.
	unlock := s.loginGuard.lock(req.Username)
	defer unlock()

	// Check if account is locked
	lockout, err := s.loadLoginLockout(r.Context(), req.Username)
	if err != nil {
		WriteJSONError(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	if lockout.locked(time.Now()) {
		s.auditEvent(r, auditlog.AuditEvent{
			Operation:    auditlog.OpLogin,
			ResourceType: auditlog.ResSession,
			Outcome:      auditlog.OutcomeFailure,
			Actor:        req.Username,
			ActorType:    auditlog.ActorUser,
			Reason:       auditlog.ReasonAccountLocked,
		})
		WriteJSONError(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}

	// Get user
	user, err := s.dbQueries.GetUserByUsername(r.Context(), req.Username)
	if err != nil {
		s.recordFailedAttempt(r, req.Username)
		s.auditEvent(r, auditlog.AuditEvent{
			Operation:    auditlog.OpLogin,
			ResourceType: auditlog.ResSession,
			Outcome:      auditlog.OutcomeFailure,
			Actor:        req.Username,
			ActorType:    auditlog.ActorUser,
			Reason:       auditlog.ReasonUnknownUser,
		})
		WriteJSONError(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}

	// Verify password
	valid := auth.VerifyPassword(req.Password, user.PasswordHash)
	if !valid {
		s.recordFailedAttempt(r, req.Username)
		s.auditEvent(r, auditlog.AuditEvent{
			Operation:    auditlog.OpLogin,
			ResourceType: auditlog.ResSession,
			Outcome:      auditlog.OutcomeFailure,
			Actor:        req.Username,
			ActorType:    auditlog.ActorUser,
			Reason:       auditlog.ReasonBadPassword,
		})
		WriteJSONError(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}

	s.clearFailedAttempts(r.Context(), req.Username, lockout)

	// Generate session token
	token, err := auth.GenerateSessionToken()
	if err != nil {
		WriteJSONError(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	expiresAt := time.Now().Add(s.sessionDuration)
	_, err = s.dbQueries.CreateSession(r.Context(), database.CreateSessionParams{
		UserID:    user.ID,
		Token:     token,
		ExpiresAt: expiresAt,
	})
	if err != nil {
		WriteJSONError(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	s.auditEvent(r, auditlog.AuditEvent{
		Operation:    auditlog.OpLogin,
		ResourceType: auditlog.ResSession,
		Outcome:      auditlog.OutcomeSuccess,
		Actor:        req.Username,
		ActorType:    auditlog.ActorUser,
	})

	WriteJSONResponse(w, http.StatusOK, LoginResponse{
		Token:     token,
		ExpiresAt: expiresAt,
	})
}

func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	token := extractToken(r)
	if token == "" {
		WriteJSONError(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if err := s.dbQueries.DeleteSession(r.Context(), token); err != nil {
		WriteJSONError(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) RefreshSatellite(w http.ResponseWriter, r *http.Request) {
	// Check SPIFFE identity first for dual auth
	var satelliteName string
	if name, ok := spiffe.GetSatelliteName(r.Context()); ok {
		satelliteName = name
	} else {
		HandleAppError(w, &AppError{
			Message: "unknown satellite entity",
			Code:    http.StatusForbidden,
		})
		return
	}

	sat, err := s.dbQueries.GetSatelliteByName(r.Context(), satelliteName)
	if err != nil {
		log.Printf("Unknown satellite: %s", satelliteName)
		HandleAppError(w, &AppError{
			Message: "unknown satellite entity",
			Code:    http.StatusForbidden,
		})
		return
	}

	robotAcc, err := s.dbQueries.GetRobotAccBySatelliteID(r.Context(), sat.ID)
	if err != nil {
		log.Printf("Failed to find robot account for satellite : %s", satelliteName)
		HandleAppError(w, &AppError{
			Message: "Failed to find robot account",
			Code:    http.StatusForbidden,
		})
		return
	}

	newSecret, err := refreshRobotSecret(r, s.dbQueries, robotAcc)
	if err != nil {
		log.Printf("Failed to refresh robot secret for satellite %s: %v", satelliteName, err)
		HandleAppError(w, &AppError{
			Message: "Error: failed to refresh robot secret",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	WriteJSONResponse(w, http.StatusOK, refreshCredentialResponse{
		Secret: newSecret,
	})
}

// failedAttemptWriteTimeout bounds the failed-attempt write, which does not
// end with the request.
const failedAttemptWriteTimeout = 5 * time.Second

// loginLockout is the failed-login state of a username, read before its
// password is checked. Login and user Basic auth both use it, so the two
// paths apply the same lockout rules.
type loginLockout struct {
	attempts database.LoginAttempt
	found    bool
}

// loadLoginLockout reads the failed-login state of username. A username with
// no recorded failures is not an error.
func (s *Server) loadLoginLockout(ctx context.Context, username string) (loginLockout, error) {
	attempts, err := s.dbQueries.GetLoginAttempts(ctx, username)
	if errors.Is(err, sql.ErrNoRows) {
		return loginLockout{}, nil
	}
	if err != nil {
		return loginLockout{}, err
	}
	return loginLockout{attempts: attempts, found: true}, nil
}

// locked reports whether the account is locked at now.
func (l loginLockout) locked(now time.Time) bool {
	return l.found && l.attempts.LockedUntil.Valid && l.attempts.LockedUntil.Time.After(now)
}

// clearFailedAttempts resets the failed-login state after a successful login.
// It skips the write when there is nothing to clear, so a normal authenticated
// request does not write to the database.
func (s *Server) clearFailedAttempts(ctx context.Context, username string, l loginLockout) {
	if !l.found || (l.attempts.FailedCount == 0 && !l.attempts.LockedUntil.Valid) {
		return
	}
	_ = s.dbQueries.ResetLoginAttempts(ctx, username) //nolint:errcheck // a failed reset only leaves earlier failures in place
}

// recordFailedAttempt counts a failed login for username and locks the account
// once it reaches maxFailedAttempts. The writes run on a context that is not
// cancelled with the request: a client that disconnects while its password is
// being checked must not be able to skip the count and so the lockout.
func (s *Server) recordFailedAttempt(r *http.Request, username string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), failedAttemptWriteTimeout)
	defer cancel()

	attempts, err := s.dbQueries.UpsertLoginAttempt(ctx, username)
	if err != nil {
		log.Printf("Failed to record failed login for %s: %v", username, err)
		return
	}

	if attempts.FailedCount >= maxFailedAttempts {
		lockUntil := time.Now().Add(s.lockoutDuration)
		if err := s.dbQueries.LockAccount(ctx, database.LockAccountParams{
			Username:    username,
			LockedUntil: sql.NullTime{Time: lockUntil, Valid: true},
		}); err != nil {
			log.Printf("Failed to lock account %s: %v", username, err)
		}
	}
}
