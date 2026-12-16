package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/container-registry/harbor-satellite/internal/groundcontrol/auth"
	"github.com/container-registry/harbor-satellite/internal/groundcontrol/database"
	"github.com/container-registry/harbor-satellite/internal/groundcontrol/spiffe"
	"github.com/container-registry/harbor-satellite/internal/shared/crypto"
	auditlog "github.com/container-registry/harbor-satellite/internal/shared/logger"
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

func TestAuthMiddleware_BasicAuthUnknownUserIsNotRecorded(t *testing.T) {
	server, mock := newMockServerWithAuth(t)
	spy := spyOnDB(server)

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("nobody").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("SELECT .+ FROM users WHERE username").
		WithArgs("nobody").
		WillReturnError(sql.ErrNoRows)

	rec, nextCalled := serveAuthMiddleware(server, userBasicAuthRequest("nobody", "WrongPass1"))

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.False(t, nextCalled)
	require.NoError(t, mock.ExpectationsWereMet())
	require.Empty(t, spy.writes, "an unknown username must not add login_attempts rows on un-rate-limited /api/* routes")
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
	spy := spyOnDB(server)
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
	require.Empty(t, spy.writes, "a normal Basic auth request must not write to the database")
}

// dbSpy wraps the mock database and records every statement that writes,
// because sqlmock answers an unexpected statement with an error that the
// lockout code ignores, so a stray write would otherwise go unnoticed.
// beforeQuery, when set, runs before each statement reaches the database.
type dbSpy struct {
	database.DBTX
	writes      []string
	beforeQuery func(query string)
}

var writeStatement = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE)\b`)

func (d *dbSpy) observe(query string) {
	if d.beforeQuery != nil {
		d.beforeQuery(query)
	}
	if writeStatement.MatchString(query) {
		d.writes = append(d.writes, query)
	}
}

func (d *dbSpy) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	d.observe(query)
	return d.DBTX.ExecContext(ctx, query, args...)
}

func (d *dbSpy) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	d.observe(query)
	return d.DBTX.QueryContext(ctx, query, args...)
}

func (d *dbSpy) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	d.observe(query)
	return d.DBTX.QueryRowContext(ctx, query, args...)
}

func spyOnDB(server *Server) *dbSpy {
	spy := &dbSpy{DBTX: server.db}
	server.dbQueries = database.New(spy)
	return spy
}

// withFileAudit attaches an audit logger that writes to a temporary file and
// returns a function that reads back the events logged so far.
func withFileAudit(t *testing.T, server *Server) func() []map[string]any {
	t.Helper()

	path := filepath.Join(t.TempDir(), "audit.log")
	logger, err := auditlog.NewAuditLogger(auditlog.AuditConfig{
		Enabled: true,
		Syslog: auditlog.SyslogConfig{
			Enabled: true,
			Target:  auditlog.SyslogTargetFile,
			File:    auditlog.SyslogFileConfig{Path: path},
		},
	}, auditlog.ComponentGroundControl)
	require.NoError(t, err)
	server.audit = logger

	return func() []map[string]any {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var events []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			brace := strings.IndexByte(line, '{')
			if brace < 0 {
				continue
			}
			var event map[string]any
			require.NoError(t, json.Unmarshal([]byte(line[brace:]), &event))
			events = append(events, event)
		}
		return events
	}
}

func userRow(t *testing.T, password string) *sqlmock.Rows {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	hash, err := auth.HashPassword(password)
	require.NoError(t, err)
	return sqlmock.NewRows([]string{"id", "username", "password_hash", "role", "created_at", "updated_at"}).
		AddRow(1, "testuser", hash, "admin", now, now)
}

func TestAuthMiddleware_BasicAuthFailuresAreAudited(t *testing.T) {
	tests := []struct {
		name     string
		username string
		expect   func(mock sqlmock.Sqlmock)
		reason   auditlog.Reason
	}{
		{
			name:     "locked account",
			username: "testuser",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("SELECT .+ FROM login_attempts").
					WithArgs("testuser").
					WillReturnRows(loginAttemptRows(5, sql.NullTime{Time: time.Now().Add(10 * time.Minute), Valid: true}))
			},
			reason: auditlog.ReasonAccountLocked,
		},
		{
			name:     "unknown user",
			username: "nobody",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("SELECT .+ FROM login_attempts").
					WithArgs("nobody").
					WillReturnError(sql.ErrNoRows)
				mock.ExpectQuery("SELECT .+ FROM users WHERE username").
					WithArgs("nobody").
					WillReturnError(sql.ErrNoRows)
			},
			reason: auditlog.ReasonUnknownUser,
		},
		{
			name:     "bad password",
			username: "testuser",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("SELECT .+ FROM login_attempts").
					WithArgs("testuser").
					WillReturnError(sql.ErrNoRows)
				mock.ExpectQuery("SELECT .+ FROM users WHERE username").
					WithArgs("testuser").
					WillReturnRows(userRow(t, "SecurePass1"))
				mock.ExpectQuery("INSERT INTO login_attempts").
					WithArgs("testuser").
					WillReturnRows(loginAttemptRows(1, sql.NullTime{}))
			},
			reason: auditlog.ReasonBadPassword,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server, mock := newMockServerWithAuth(t)
			events := withFileAudit(t, server)
			tc.expect(mock)

			rec, nextCalled := serveAuthMiddleware(server, userBasicAuthRequest(tc.username, "WrongPass1"))

			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.False(t, nextCalled)
			require.NoError(t, mock.ExpectationsWereMet())

			logged := events()
			require.Len(t, logged, 1)
			require.Equal(t, string(auditlog.OpAuth), logged[0]["operation"])
			require.Equal(t, string(auditlog.ResUser), logged[0]["resource_type"])
			require.Equal(t, string(auditlog.OutcomeFailure), logged[0]["outcome"])
			require.Equal(t, tc.username, logged[0]["actor"])
			require.Equal(t, string(auditlog.ActorUser), logged[0]["actor_type"])
			require.Equal(t, string(tc.reason), logged[0]["reason"])
		})
	}
}

// A client that disconnects while its password is being checked must still
// have the failed attempt counted, or it could guess without ever being locked.
func TestAuthMiddleware_BasicAuthFailedAttemptSurvivesClientDisconnect(t *testing.T) {
	server, mock := newMockServerWithAuth(t)
	spy := spyOnDB(server)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spy.beforeQuery = func(query string) {
		if strings.Contains(query, "INSERT INTO login_attempts") {
			cancel()
		}
	}

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(4, sql.NullTime{}))
	mock.ExpectQuery("SELECT .+ FROM users WHERE username").
		WithArgs("testuser").
		WillReturnRows(userRow(t, "SecurePass1"))
	mock.ExpectQuery("INSERT INTO login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(5, sql.NullTime{}))
	mock.ExpectExec("UPDATE login_attempts").
		WithArgs("testuser", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))

	req := userBasicAuthRequest("testuser", "WrongPass1").WithContext(ctx)
	rec, nextCalled := serveAuthMiddleware(server, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.False(t, nextCalled)
	require.NoError(t, mock.ExpectationsWereMet(), "the failed attempt must be recorded and lock the account after the client is gone")
}

func TestAuthMiddleware_BasicAuthUserLookupErrorIsNotUnknownUser(t *testing.T) {
	server, mock := newMockServerWithAuth(t)
	spy := spyOnDB(server)
	auditEvents := withFileAudit(t, server)

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("testuser").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("SELECT .+ FROM users WHERE username").
		WithArgs("testuser").
		WillReturnError(errors.New("connection reset by peer"))

	rec, nextCalled := serveAuthMiddleware(server, userBasicAuthRequest("testuser", "SecurePass1"))

	require.Equal(t, http.StatusInternalServerError, rec.Code, "a failed user lookup is a server error, not an unknown username")
	require.False(t, nextCalled)
	require.NoError(t, mock.ExpectationsWereMet())
	require.Empty(t, spy.writes)
	for _, event := range auditEvents() {
		require.NotEqual(t, string(auditlog.ReasonUnknownUser), event["reason"], "a failed user lookup must not be audited as an unknown username")
	}
}

// expectFifthFailureThenLocked sets up two attempts for testuser in order: the
// first fails the password check with four failures already recorded, so it
// records the fifth and locks the account; the second then finds the account
// locked. sqlmock checks the order, so two attempts whose queries interleave
// fail the expectations.
func expectFifthFailureThenLocked(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()

	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(4, sql.NullTime{}))
	mock.ExpectQuery("SELECT .+ FROM users WHERE username").
		WithArgs("testuser").
		WillReturnRows(userRow(t, "SecurePass1"))
	mock.ExpectQuery("INSERT INTO login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(5, sql.NullTime{}))
	mock.ExpectExec("UPDATE login_attempts").
		WithArgs("testuser", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT .+ FROM login_attempts").
		WithArgs("testuser").
		WillReturnRows(loginAttemptRows(5, sql.NullTime{Time: time.Now().Add(10 * time.Minute), Valid: true}))
}

// runConcurrently starts every attempt at the same moment and waits for all.
func runConcurrently(attempts ...func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, attempt := range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			attempt()
		}()
	}
	close(start)
	wg.Wait()
}

func TestAuthMiddleware_BasicAuthConcurrentAttemptsCannotPassLockout(t *testing.T) {
	server, mock := newMockServerWithAuth(t)
	expectFifthFailureThenLocked(t, mock)

	var codes [2]int
	runConcurrently(
		func() {
			rec, _ := serveAuthMiddleware(server, userBasicAuthRequest("testuser", "WrongPass1"))
			codes[0] = rec.Code
		},
		func() {
			rec, _ := serveAuthMiddleware(server, userBasicAuthRequest("testuser", "WrongPass2"))
			codes[1] = rec.Code
		},
	)

	require.Equal(t, [2]int{http.StatusUnauthorized, http.StatusUnauthorized}, codes)
	require.NoError(t, mock.ExpectationsWereMet(), "the second attempt must see the lock written by the first, not check its password alongside it")
}

func TestLoginGuardReleasesUsernames(t *testing.T) {
	var guard loginGuard

	unlockA := guard.lock("alice")
	unlockB := guard.lock("bob")

	acquired := make(chan struct{})
	// Closed after the waiter releases "alice". The acquire signal is not
	// enough: it fires before unlock, so the map check below would race the
	// delete and could still see the username.
	done := make(chan struct{})
	go func() {
		unlock := guard.lock("alice")
		close(acquired)
		unlock()
		close(done)
	}()

	select {
	case <-acquired:
		t.Fatal("a second attempt for the same username must wait")
	case <-time.After(50 * time.Millisecond):
	}

	unlockA()
	<-acquired
	unlockB()
	<-done

	guard.mu.Lock()
	defer guard.mu.Unlock()
	require.Empty(t, guard.users, "released usernames must not stay in memory")
}
