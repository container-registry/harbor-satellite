package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	runtime "github.com/container-registry/harbor-satellite/internal/satellite/container_runtime"
	"github.com/container-registry/harbor-satellite/internal/satellite/events"
	"github.com/container-registry/harbor-satellite/internal/satellite/policy"
	"github.com/container-registry/harbor-satellite/internal/shared/logger"
	"github.com/container-registry/harbor-satellite/internal/shared/spiffe"
	"github.com/container-registry/harbor-satellite/internal/shared/utils"
	"github.com/container-registry/harbor-satellite/pkg/config"
)

const StatusReportRoute = "satellites/sync"

type StatusReportingProcess struct {
	name             string
	isRunning        bool
	mu               *sync.Mutex
	cm               *config.ConfigManager
	spiffeClient     *spiffe.Client
	pendingCRI       []runtime.CRIConfigResult
	rejectionTracker *policy.RejectionTracker
	eventScheduler   *events.EventScheduler
	criReported      bool
}

type StatusReportResponse struct {
	Events []string `json:"events"`
}

func NewStatusReportingProcess(cm *config.ConfigManager, eventScheduler *events.EventScheduler) *StatusReportingProcess {
	p := &StatusReportingProcess{
		name:           config.StatusReportJobName,
		mu:             &sync.Mutex{},
		cm:             cm,
		eventScheduler: eventScheduler,
	}

	if cm.IsSPIFFEEnabled() {
		spiffeCfg := cm.GetSPIFFEConfig()
		client, err := spiffe.NewClient(spiffe.Config{
			Enabled:          spiffeCfg.Enabled,
			EndpointSocket:   spiffeCfg.EndpointSocket,
			ExpectedServerID: spiffeCfg.ExpectedServerID,
		})
		if err == nil {
			p.spiffeClient = client
		}
	}

	return p
}

// SetPendingCRIResults stores CRI config results to be sent in the first heartbeat.
func (s *StatusReportingProcess) SetPendingCRIResults(results []runtime.CRIConfigResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingCRI = results
}

// SetRejectionTracker attaches the proxy policy rejection tracker drained into each heartbeat.
func (s *StatusReportingProcess) SetRejectionTracker(tracker *policy.RejectionTracker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectionTracker = tracker
}

func (s *StatusReportingProcess) Execute(ctx context.Context) error {
	s.start()
	defer s.stop()

	log := logger.FromContext(ctx).With().Str("process", s.name).Logger()

	stateURL := s.cm.GetStateURL()
	if stateURL == "" {
		log.Warn().Msg("State URL not available yet, skipping status report")
		return nil
	}

	satelliteName, err := extractSatelliteNameFromURL(stateURL)
	if err != nil {
		log.Error().Err(err).Msg("Failed to extract satellite name from state URL")
		return err
	}

	heartbeatExpr := s.cm.GetHeartbeatInterval()
	heartbeatDuration, err := parseEveryExpr(heartbeatExpr)
	if err != nil {
		log.Warn().Err(err).Msgf("Failed to parse heartbeat interval %q, using 30s", heartbeatExpr)
		heartbeatDuration = 30 * time.Second
	}

	metricsCfg := s.cm.GetMetricsConfig()

	req := &StatusReportParams{
		Name:                satelliteName,
		StateReportInterval: heartbeatExpr,
		RequestCreatedTime:  time.Now().UTC(),
	}

	// Include pending CRI results until successfully sent
	s.mu.Lock()
	hasPendingCRI := !s.criReported && len(s.pendingCRI) > 0
	if hasPendingCRI {
		req.Activity = formatCRIActivity(s.pendingCRI)
		log.Info().Str("activity", req.Activity).Msg("Reporting CRI config results")
	}
	rejectionTracker := s.rejectionTracker
	s.mu.Unlock()

	var rejectedUpTo uint64
	if rejectionTracker != nil {
		req.RejectedPulls, rejectedUpTo = rejectionTracker.Snapshot()
	}

	var registryURL string
	if s.cm.GetOwnRegistry() {
		registryURL = utils.FormatRegistryURL(s.cm.GetLocalRegistryURL())
	}
	insecure := s.cm.UseUnsecure()
	collectStatusReportParams(ctx, heartbeatDuration, req, metricsCfg, registryURL, insecure)

	log.Info().Msg("Sending Status Report")
	groundControlURL := s.cm.ResolveGroundControlURL()
	log.Info().Msgf("GC URL: %s", groundControlURL)
	resp, err := s.sendStatusReport(ctx, groundControlURL, req)
	if err != nil {
		log.Error().Err(err).Msg("Failed to send status report")
		return err
	}

	log.Info().Msgf("Received report: %v", *resp)

	// Sending response events to eventscheduler
	for _, v := range resp.Events {
		log.Info().Msgf("Sending event: %s", v)
		s.eventScheduler.SendEvent(v)
	}

	// Clear CRI results only after successful send
	if hasPendingCRI {
		s.mu.Lock()
		s.criReported = true
		s.pendingCRI = nil
		s.mu.Unlock()
	}
	if rejectionTracker != nil && rejectedUpTo > 0 {
		rejectionTracker.Ack(rejectedUpTo)
	}

	log.Info().Str("satellite", satelliteName).Msg("Status report sent successfully")
	return nil
}

// formatCRIActivity formats CRI config results into a structured string for the Activity field.
func formatCRIActivity(results []runtime.CRIConfigResult) string {
	var parts []string
	for _, r := range results {
		status := "ok"
		if !r.Success {
			status = "err:" + r.Error
		}
		entry := string(r.CRI) + "(" + status
		if r.BackupPath != "" {
			entry += ", backup:" + r.BackupPath
		}
		entry += ")"
		parts = append(parts, entry)
	}
	return "cri_fallback_configured: " + strings.Join(parts, ", ")
}

// newReportClient builds the HTTP client used to send a status report,
// preferring the SPIFFE-backed client when one is configured.
func (s *StatusReportingProcess) newReportClient(ctx context.Context) (*http.Client, error) {
	if s.spiffeClient != nil {
		if err := s.spiffeClient.Connect(ctx); err != nil {
			return nil, fmt.Errorf("connect to SPIRE agent: %w", err)
		}
		client, err := s.spiffeClient.CreateHTTPClient()
		if err != nil {
			return nil, fmt.Errorf("create SPIFFE HTTP client: %w", err)
		}
		return client, nil
	}

	client, err := createHTTPClient(s.cm.GetTLSConfig(), s.cm.UseUnsecure())
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	return client, nil
}

// checkStatusReportRedirect caps status-report redirects, blocks cross-scheme
// hops, and re-attaches the request body Go otherwise clears on redirect.
func checkStatusReportRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Scheme != via[0].URL.Scheme {
		return fmt.Errorf("refusing cross-scheme redirect from %s to %s", via[0].URL.Scheme, req.URL.Scheme)
	}
	if via[0].GetBody != nil {
		body, err := via[0].GetBody()
		if err != nil {
			return err
		}
		req.Body = body
	}
	req.Method = via[0].Method
	req.ContentLength = via[0].ContentLength
	return nil
}

func (s *StatusReportingProcess) sendStatusReport(ctx context.Context, groundControlURL string, req *StatusReportParams) (*StatusReportResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal status report: %w", err)
	}

	syncURL := fmt.Sprintf("%s/%s", strings.TrimRight(groundControlURL, "/"), StatusReportRoute)

	client, err := s.newReportClient(ctx)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, syncURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	if s.spiffeClient == nil {
		if !s.cm.UseUnsecure() && !strings.HasPrefix(syncURL, "https://") {
			return nil, fmt.Errorf("insecure connection: sync URL %q must use HTTPS when use_unsecure is false", syncURL)
		}
		username := s.cm.GetSourceRegistryUsername()
		password := s.cm.GetSourceRegistryPassword()
		if username != "" && password != "" {
			httpReq.SetBasicAuth(username, password)
		}
	}

	client.CheckRedirect = checkStatusReportRedirect

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			logger.FromContext(ctx).Warn().Err(err).Msg("error closing response body")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status report failed: %s", resp.Status)
	}

	var data StatusReportResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("error reading body: %w", err)
	}

	return &data, nil
}

func (s *StatusReportingProcess) Name() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.name
}

func (s *StatusReportingProcess) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isRunning
}

func (s *StatusReportingProcess) IsComplete() bool {
	return false
}

func (s *StatusReportingProcess) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.isRunning = true
}

func (s *StatusReportingProcess) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.isRunning = false
}
