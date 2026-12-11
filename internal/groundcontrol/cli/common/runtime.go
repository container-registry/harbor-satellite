package common

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/container-registry/harbor-satellite/pkg/groundcontrol"
)

func (r *Runtime) Initialize() error {
	serverURL, err := url.ParseRequestURI(r.config.GetString(urlKey))
	if err != nil {
		return fmt.Errorf("invalid --server: %w", err)
	}
	if serverURL.Scheme != "http" && serverURL.Scheme != "https" {
		return fmt.Errorf("invalid --server scheme %q: expected http or https", serverURL.Scheme)
	}
	if serverURL.Host == "" {
		return fmt.Errorf("invalid --server: host is required")
	}
	if r.config.GetDuration(timeoutKey) <= 0 {
		return fmt.Errorf("invalid --timeout: must be greater than zero")
	}
	if r.config.GetBool(insecureKey) && serverURL.Scheme != "https" {
		return fmt.Errorf("--insecure can only be used with an HTTPS server")
	}

	httpClient := &http.Client{Timeout: r.config.GetDuration(timeoutKey)}
	if r.config.GetBool(insecureKey) {
		httpClient.Transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: true, //nolint:gosec // Explicitly requested by the CLI user.
			},
		}
	}

	doer := &storedTokenDoer{client: httpClient, runtime: r}
	options := []groundcontrol.ClientOption{groundcontrol.WithHTTPClient(doer)}
	if token := strings.TrimSpace(r.config.GetString(tokenKey)); token != "" {
		options = append(options, groundcontrol.WithRequestEditorFn(
			func(_ context.Context, request *http.Request) error {
				request.Header.Set("Authorization", "Bearer "+token)
				return nil
			},
		))
	}

	r.client, err = groundcontrol.NewClientWithResponses(r.config.GetString(urlKey), options...)
	if err != nil {
		return fmt.Errorf("create Ground Control client: %w", err)
	}
	return nil
}

func (r *Runtime) Client() *groundcontrol.ClientWithResponses {
	return r.client
}

func (r *Runtime) ValidateAuth() error {
	if strings.TrimSpace(r.config.GetString(tokenKey)) == "" {
		return fmt.Errorf("authentication token is required: run auth login, use --token, or set GROUND_CONTROL_TOKEN")
	}
	return nil
}

// wrongCurrentPasswordMessage is the error message Ground Control returns when
// the current password of an own-password change does not match.
const wrongCurrentPasswordMessage = "Current password is incorrect"

// maxErrorBodySize bounds how much of a 401 response is read to find its message.
const maxErrorBodySize = 64 << 10

// passwordWasRejected reports whether a 401 response rejects a password in the
// request body rather than the session token. Such a response says nothing
// about the session, so the stored session stays.
func passwordWasRejected(request *http.Request, response *http.Response) bool {
	path := strings.TrimRight(request.URL.Path, "/")
	switch request.Method {
	case http.MethodPost:
		// Login is public, so its 401 is always about the submitted credentials.
		return strings.HasSuffix(path, "/login")
	case http.MethodPatch:
		// The auth middleware answers this route with 401 too when the session
		// itself is rejected, so only the handler's own message keeps the session.
		return strings.HasSuffix(path, "/api/users/password") &&
			errorMessage(response) == wrongCurrentPasswordMessage
	default:
		return false
	}
}

// errorMessage returns the message of a JSON error response. The body stays
// readable for the caller.
func errorMessage(response *http.Response) string {
	original := response.Body
	read, err := io.ReadAll(io.LimitReader(original, maxErrorBodySize))
	response.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(read), original), original}
	if err != nil {
		return ""
	}

	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(read, &payload); err != nil {
		return ""
	}
	return payload.Message
}

type storedTokenDoer struct {
	client  *http.Client
	runtime *Runtime
}

func (d *storedTokenDoer) Do(request *http.Request) (*http.Response, error) {
	// The generated client constructs this request from the server URL validated in Initialize.
	response, err := d.client.Do(request) //nolint:gosec // Request destination has already been validated.
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusUnauthorized || !d.runtime.UsingStoredToken() {
		return response, nil
	}
	if passwordWasRejected(request, response) {
		return response, nil
	}
	if err := d.runtime.RemoveStoredToken(); err != nil {
		_ = response.Body.Close()
		return nil, fmt.Errorf("remove invalid stored token: %w", err)
	}
	return response, nil
}
