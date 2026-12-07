package server

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/container-registry/harbor-satellite/internal/groundcontrol/auth"
	"github.com/container-registry/harbor-satellite/internal/groundcontrol/spiffe"
	"github.com/container-registry/harbor-satellite/internal/shared/crypto"
	"github.com/stretchr/testify/require"
)

func TestRequestIDMiddleware_GeneratesWhenAbsent(t *testing.T) {
	var s Server
	var seen string
	h := s.RequestIDMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = requestIDFromContext(r.Context())
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))

	require.NotEmpty(t, seen, "a request ID should be generated when none is supplied")
	require.Equal(t, seen, rec.Header().Get("X-Request-ID"), "generated ID should be echoed on the response")
}

func TestRequestIDMiddleware_ReusesInboundHeader(t *testing.T) {
	var s Server
	var seen string
	h := s.RequestIDMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = requestIDFromContext(r.Context())
	}))

	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	req.Header.Set("X-Request-ID", "abc-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	require.Equal(t, "abc-123", seen, "an inbound X-Request-ID should be reused")
	require.Equal(t, "abc-123", rec.Header().Get("X-Request-ID"))
}

func TestRequestIDMiddleware_RejectsMalformedHeader(t *testing.T) {
	var s Server
	var seen string
	h := s.RequestIDMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = requestIDFromContext(r.Context())
	}))

	for name, bad := range map[string]string{
		"too long":          strings.Repeat("a", maxRequestIDLen+1),
		"control chars":     "abc\ndef",
		"disallowed symbol": "id;rm -rf",
		"spaces":            "id with spaces",
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/login", nil)
			req.Header.Set("X-Request-ID", bad)
			h.ServeHTTP(httptest.NewRecorder(), req)

			require.NotEqual(t, bad, seen, "malformed header must be rejected")
			require.True(t, validRequestID(seen), "fallback ID must itself be valid")
		})
	}
}

func TestRequestIDFromContext_DefaultsToEmpty(t *testing.T) {
	require.Empty(t, requestIDFromContext(httptest.NewRequest(http.MethodGet, "/", nil).Context()))
}

func TestSatelliteAuthMiddleware_NoCredentials(t *testing.T) {
	server, _ := newMockServer(t)

	h := server.SatelliteAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/satellites/sync", nil))

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), "Unauthorized")
}

func TestSatelliteAuthMiddleware_ValidBasicAuth(t *testing.T) {
	server, mock := newMockServer(t)
	t.Cleanup(func() { require.NoError(t, mock.ExpectationsWereMet()) })

	hashed, err := crypto.HashSecret("robot-secret")
	require.NoError(t, err)

	// Mock GetRobotAccByRobotName
	robotRows := sqlmock.NewRows([]string{"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at"}).
		AddRow(1, "robot$satellite-edge-01", hashed, "100", 10, nil, time.Now(), time.Now())
	mock.ExpectQuery("SELECT id, robot_name, robot_secret_hash, robot_id, satellite_id, robot_expiry, created_at, updated_at FROM robot_accounts WHERE robot_name = \\$1").
		WithArgs("robot$satellite-edge-01").
		WillReturnRows(robotRows)

	// Mock GetSatellite
	satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
		AddRow(10, "edge-01", time.Now(), time.Now(), sql.NullTime{}, sql.NullString{})
	mock.ExpectQuery("SELECT id, name, created_at, updated_at, last_seen, heartbeat_interval FROM satellites WHERE id = \\$1").
		WithArgs(int32(10)).
		WillReturnRows(satRows)

	var nextCalled bool
	var seenName string
	h := server.SatelliteAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		if name, ok := spiffe.GetSatelliteName(r.Context()); ok {
			seenName = name
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", nil)
	req.SetBasicAuth("robot$satellite-edge-01", "robot-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	require.True(t, nextCalled)
	require.Equal(t, "edge-01", seenName)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestSatelliteAuthMiddleware_ValidSPIFFE(t *testing.T) {
	server, mock := newMockServer(t)
	t.Cleanup(func() { require.NoError(t, mock.ExpectationsWereMet()) })

	// Mock GetSatelliteByName
	satRows := sqlmock.NewRows([]string{"id", "name", "created_at", "updated_at", "last_seen", "heartbeat_interval"}).
		AddRow(10, "edge-01", time.Now(), time.Now(), sql.NullTime{}, sql.NullString{})
	mock.ExpectQuery("SELECT id, name, created_at, updated_at, last_seen, heartbeat_interval FROM satellites WHERE name = \\$1").
		WithArgs("edge-01").
		WillReturnRows(satRows)

	var nextCalled bool
	var seenName string
	h := server.SatelliteAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		if name, ok := spiffe.GetSatelliteName(r.Context()); ok {
			seenName = name
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", nil)
	ctx := spiffe.ContextWithSatelliteName(req.Context(), "edge-01")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req.WithContext(ctx))

	require.True(t, nextCalled)
	require.Equal(t, "edge-01", seenName)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestSatelliteAuthMiddleware_UnknownRobotBasicAuth(t *testing.T) {
	server, mock := newMockServer(t)
	t.Cleanup(func() { require.NoError(t, mock.ExpectationsWereMet()) })

	mock.ExpectQuery("SELECT id, robot_name, robot_secret_hash, robot_id, satellite_id, robot_expiry, created_at, updated_at FROM robot_accounts WHERE robot_name = \\$1").
		WithArgs("robot$satellite-unknown").
		WillReturnError(sql.ErrNoRows)

	h := server.SatelliteAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", nil)
	req.SetBasicAuth("robot$satellite-unknown", "any-password")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), "Invalid credentials")
}

func TestSatelliteAuthMiddleware_InvalidBasicAuth(t *testing.T) {
	server, mock := newMockServer(t)
	t.Cleanup(func() { require.NoError(t, mock.ExpectationsWereMet()) })

	hashed, err := crypto.HashSecret("robot-secret")
	require.NoError(t, err)

	// Mock GetRobotAccByRobotName
	robotRows := sqlmock.NewRows([]string{"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at"}).
		AddRow(1, "robot$satellite-edge-01", hashed, "100", 10, nil, time.Now(), time.Now())
	mock.ExpectQuery("SELECT id, robot_name, robot_secret_hash, robot_id, satellite_id, robot_expiry, created_at, updated_at FROM robot_accounts WHERE robot_name = \\$1").
		WithArgs("robot$satellite-edge-01").
		WillReturnRows(robotRows)

	h := server.SatelliteAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", nil)
	req.SetBasicAuth("robot$satellite-edge-01", "wrong-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), "Invalid credentials")
}

func TestSatelliteAuthMiddleware_ExpiredBasicAuth(t *testing.T) {
	server, mock := newMockServer(t)
	t.Cleanup(func() { require.NoError(t, mock.ExpectationsWereMet()) })

	hashed, err := crypto.HashSecret("robot-secret")
	require.NoError(t, err)

	// Mock GetRobotAccByRobotName with expired time (1 hour ago)
	expiredTime := time.Now().Add(-1 * time.Hour)
	robotRows := sqlmock.NewRows([]string{"id", "robot_name", "robot_secret_hash", "robot_id", "satellite_id", "robot_expiry", "created_at", "updated_at"}).
		AddRow(1, "robot$satellite-edge-01", hashed, "100", 10, expiredTime, time.Now(), time.Now())
	mock.ExpectQuery("SELECT id, robot_name, robot_secret_hash, robot_id, satellite_id, robot_expiry, created_at, updated_at FROM robot_accounts WHERE robot_name = \\$1").
		WithArgs("robot$satellite-edge-01").
		WillReturnRows(robotRows)

	h := server.SatelliteAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/satellites/sync", nil)
	req.SetBasicAuth("robot$satellite-edge-01", "robot-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), "Unauthorized")
}

func userBasicAuthRequest(username, password string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	req.SetBasicAuth(username, password)
	return req
}

func serveAuthMiddleware(server *Server, req *http.Request) (*httptest.ResponseRecorder, bool) {
	var nextCalled bool
	h := server.AuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, nextCalled
}

func loginAttemptRows(failedCount int32, lockedUntil sql.NullTime) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "username", "failed_count", "locked_until", "last_attempt"}).
		AddRow(1, "testuser", failedCount, lockedUntil, time.Now())
}

func TestAuthMiddleware_BasicAuthLockedAccount(t *testing.T) {
	server, mock := newMockServerWithAuth(t)

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(5, sql.NullTime{Time: time.Now().Add(10 * time.Minute), Valid: true}))

	rec, nextCalled := serveAuthMiddleware(server, userBasicAuthRequest("testuser", "SecurePass1"))

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.False(t, nextCalled, "a locked account must not authenticate with Basic auth")
	require.NoError(t, mock.ExpectationsWereMet(), "the password must not be checked while the account is locked")
}

func TestAuthMiddleware_BasicAuthWrongPasswordRecordsFailedAttempt(t *testing.T) {
	server, mock := newMockServerWithAuth(t)
	now := time.Now().UTC().Truncate(time.Second)

	hash, err := auth.HashPassword("SecurePass1")
	require.NoError(t, err)

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(4, sql.NullTime{}))
	mock.ExpectQuery("SELECT .+ FROM users WHERE username").
		WithArgs("testuser").
		WillReturnRows(sqlmock.NewRows([]string{"id", "username", "password_hash", "role", "created_at", "updated_at"}).
			AddRow(1, "testuser", hash, "admin", now, now))
	mock.ExpectQuery("INSERT INTO login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(5, sql.NullTime{}))
	mock.ExpectExec("UPDATE login_attempts").
		WithArgs("testuser", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))

	rec, nextCalled := serveAuthMiddleware(server, userBasicAuthRequest("testuser", "WrongPass1"))

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.False(t, nextCalled)
	require.NoError(t, mock.ExpectationsWereMet(), "the fifth failed attempt must be recorded and lock the account")
}

func TestAuthMiddleware_BasicAuthUnknownUserRecordsFailedAttempt(t *testing.T) {
	server, mock := newMockServerWithAuth(t)

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("nobody").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("SELECT .+ FROM users WHERE username").
		WithArgs("nobody").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("INSERT INTO login_attempts").
		WithArgs("nobody").
		WillReturnRows(loginAttemptRows(1, sql.NullTime{}))

	rec, nextCalled := serveAuthMiddleware(server, userBasicAuthRequest("nobody", "WrongPass1"))

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.False(t, nextCalled)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAuthMiddleware_BasicAuthSuccessResetsFailedAttempts(t *testing.T) {
	server, mock := newMockServerWithAuth(t)
	now := time.Now().UTC().Truncate(time.Second)

	hash, err := auth.HashPassword("SecurePass1")
	require.NoError(t, err)

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(2, sql.NullTime{}))
	mock.ExpectQuery("SELECT .+ FROM users WHERE username").
		WithArgs("testuser").
		WillReturnRows(sqlmock.NewRows([]string{"id", "username", "password_hash", "role", "created_at", "updated_at"}).
			AddRow(1, "testuser", hash, "admin", now, now))
	mock.ExpectExec("UPDATE login_attempts").
		WithArgs("testuser").
		WillReturnResult(sqlmock.NewResult(0, 1))

	rec, nextCalled := serveAuthMiddleware(server, userBasicAuthRequest("testuser", "SecurePass1"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, nextCalled)
	require.NoError(t, mock.ExpectationsWereMet(), "a successful Basic auth login must clear earlier failed attempts")
}

func TestAuthMiddleware_BasicAuthSuccessWithoutFailedAttempts(t *testing.T) {
	server, mock := newMockServerWithAuth(t)
	now := time.Now().UTC().Truncate(time.Second)

	hash, err := auth.HashPassword("SecurePass1")
	require.NoError(t, err)

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("testuser").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("SELECT .+ FROM users WHERE username").
		WithArgs("testuser").
		WillReturnRows(sqlmock.NewRows([]string{"id", "username", "password_hash", "role", "created_at", "updated_at"}).
			AddRow(1, "testuser", hash, "admin", now, now))

	rec, nextCalled := serveAuthMiddleware(server, userBasicAuthRequest("testuser", "SecurePass1"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, nextCalled)
	require.NoError(t, mock.ExpectationsWereMet())
}
