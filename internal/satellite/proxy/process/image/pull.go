package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/container-registry/harbor-satellite/internal/satellite/policy"
	proxy "github.com/container-registry/harbor-satellite/internal/satellite/proxy"
	"github.com/container-registry/harbor-satellite/internal/satellite/store"
	"github.com/container-registry/harbor-satellite/internal/shared/logger"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"
	"oras.land/oras-go/v2/errdef"
)

const (
	distributionAPIVersion = "registry/2.0"
	pullFillTimeout        = 30 * time.Minute
)

type pullHandler struct {
	lifecycleCtx context.Context
	mode         proxy.Mode
	localStore   store.Store
	remoteStore  store.Store
	policy       *policy.Evaluator
	rejections   *policy.RejectionTracker
	operations   singleflight.Group
}

type PullOption func(*pullHandler)

func WithPolicy(evaluator *policy.Evaluator) PullOption {
	return func(h *pullHandler) {
		h.policy = evaluator
	}
}

func WithRejectionTracker(tracker *policy.RejectionTracker) PullOption {
	return func(h *pullHandler) {
		h.rejections = tracker
	}
}

type policyDeniedError struct {
	imageRef string
	decision policy.Decision
}

func (e *policyDeniedError) Error() string {
	return fmt.Sprintf("image pull denied by proxy policy: %s", e.decision.Reason)
}

// NewPull serves retained content from localStore and fills it from remoteStore
// on a miss. The shared operation returns only an immutable descriptor; every
// HTTP request opens and streams its own reader after the flight completes.
func NewPull(lifecycleCtx context.Context, mode proxy.Mode, localStore, remoteStore store.Store, opts ...PullOption) (proxy.HandlerFunc, error) {
	if lifecycleCtx == nil {
		return nil, errors.New("image.NewPull: lifecycle context is required")
	}
	handler := &pullHandler{
		lifecycleCtx: lifecycleCtx,
		mode:         mode,
		localStore:   localStore,
		remoteStore:  remoteStore,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(handler)
		}
	}
	return handler.handle, nil
}

func (p *pullHandler) handle(request *proxy.Request) error {
	request.ResponseHeader().Set("Docker-Distribution-API-Version", distributionAPIVersion)
	if request.Operation == proxy.CheckRegistry {
		return request.Write(http.StatusOK, nil)
	}

	artifact, resource, identifier, err := pullArtifactFor(request)
	if err != nil {
		return err
	}
	if !p.mode.Valid() {
		return errors.New("proxy image pull mode is invalid")
	}
	if p.localStore == nil {
		return errors.New("proxy image pull requires a local store")
	}
	if p.mode.AllowsUpstreamPull() && p.remoteStore == nil {
		return errors.New("proxy mode requires a remote store")
	}
	if err := request.Context().Err(); err != nil {
		return err
	}

	metadataOnly := request.Operation == proxy.CheckManifest || request.Operation == proxy.CheckBlob
	key := pullKey(resource, artifact.Name, identifier)
	if metadataOnly {
		key += "\x00head"
	}
	resultChannel := p.operations.DoChan(key, func() (any, error) {
		fillCtx, cancel := context.WithTimeout(p.lifecycleCtx, pullFillTimeout)
		defer cancel()
		if err := fillCtx.Err(); err != nil {
			return nil, err
		}
		descriptor, err := p.localStore.Pull(fillCtx, artifact, resource)
		if err == nil {
			return descriptor, nil
		}
		if !errors.Is(err, errdef.ErrNotFound) {
			return nil, err
		}
		if !p.mode.AllowsUpstreamPull() {
			return nil, err
		}
		if p.policy != nil {
			ref := imageRefFor(artifact)
			if decision := p.policy.Evaluate(ref); !decision.Allowed {
				return nil, &policyDeniedError{imageRef: ref, decision: decision}
			}
		}
		if metadataOnly {
			return p.remoteStore.Pull(fillCtx, artifact, resource)
		}

		if err := p.localStore.Replicate(fillCtx, p.remoteStore, []store.Artifact{artifact}); err != nil {
			return nil, err
		}
		return p.localStore.Pull(fillCtx, artifact, resource)
	})

	var operationResult singleflight.Result
	select {
	case <-request.Context().Done():
		return request.Context().Err()
	case operationResult = <-resultChannel:
	}
	if operationResult.Err != nil {
		var deniedErr *policyDeniedError
		if errors.As(operationResult.Err, &deniedErr) {
			p.recordRejection(request, deniedErr)
			return proxy.NewError(proxy.ErrorCodeDenied, deniedErr.Error(), nil)
		}
		return mapPullError(resource, operationResult.Err)
	}
	descriptor, ok := operationResult.Val.(ocispec.Descriptor)
	if !ok {
		return errors.New("proxy image pull returned an invalid descriptor")
	}
	if metadataOnly {
		if descriptor.Size < 0 {
			setPullHeaders(request.ResponseHeader(), descriptor)
			return request.Write(http.StatusOK, nil)
		}
		return writePullResponse(request, descriptor, &metadataReadSeekCloser{
			SectionReader: io.NewSectionReader(metadataReaderAt{}, 0, descriptor.Size),
		})
	}

	response, err := p.localStore.Fetch(request.Context(), artifact, descriptor, resource, request.HTTPRequest().Header) //nolint:bodyclose // WriteContent owns and closes the content response body.
	if err != nil {
		return mapPullError(resource, err)
	}
	if response == nil || response.Body == nil {
		return errors.New("proxy image pull returned a nil content response")
	}
	return request.WriteContent(response)
}

func pullArtifactFor(request *proxy.Request) (
	artifact store.Artifact,
	resource store.PullResource,
	identifier string,
	err error,
) {
	artifact = store.Artifact{Name: request.Repository}
	switch request.Operation {
	case proxy.PullManifest, proxy.CheckManifest:
		artifact.Tag = request.Reference
		return artifact, store.PullResourceManifest, request.Reference, nil
	case proxy.PullBlob, proxy.CheckBlob:
		identifier = request.Digest.String()
		artifact.Digest = identifier
		return artifact, store.PullResourceBlob, identifier, nil
	case proxy.OperationUnknown,
		proxy.CheckRegistry,
		proxy.PushManifest,
		proxy.DeleteManifest,
		proxy.PushBlob,
		proxy.DeleteBlob,
		proxy.StartBlobUpload,
		proxy.CheckBlobUpload,
		proxy.UpdateBlobUpload,
		proxy.CompleteBlobUpload,
		proxy.MountBlob,
		proxy.ListTags,
		proxy.ListReferrers:
		return store.Artifact{}, 0, "", proxy.NewError(
			proxy.ErrorCodeUnsupported,
			fmt.Sprintf("operation %s is not supported by the image pull handler", request.Operation),
			nil,
		)
	}
	return store.Artifact{}, 0, "", errors.New("proxy image pull operation is invalid")
}

func imageRefFor(artifact store.Artifact) string {
	if artifact.Tag != "" {
		if strings.Contains(artifact.Tag, ":") {
			return artifact.Name + "@" + artifact.Tag
		}
		return artifact.Name + ":" + artifact.Tag
	}
	if artifact.Digest != "" {
		return artifact.Name + "@" + artifact.Digest
	}
	return artifact.Name
}

func clientIPFrom(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func (p *pullHandler) recordRejection(request *proxy.Request, denied *policyDeniedError) {
	now := time.Now().UTC()
	httpReq := request.HTTPRequest()
	clientIP := clientIPFrom(httpReq.RemoteAddr)

	if p.rejections != nil {
		p.rejections.Record(policy.RejectedPull{
			Image:          denied.imageRef,
			Reason:         denied.decision.Reason,
			MatchedPattern: denied.decision.MatchedPattern,
			ClientIP:       clientIP,
			UserAgent:      httpReq.UserAgent(),
			Timestamp:      now,
		})
	}

	log, ok := p.lifecycleCtx.Value(logger.LoggerKey).(*zerolog.Logger)
	if !ok || log == nil {
		return
	}

	log.Warn().
		Time("timestamp", now).
		Str("image", denied.imageRef).
		Str("reason", denied.decision.Reason).
		Str("matched_pattern", denied.decision.MatchedPattern).
		Str("client_ip", clientIP).
		Str("user_agent", httpReq.UserAgent()).
		Msg("proxy pull rejected by policy")
}

func pullKey(resource store.PullResource, repository, identifier string) string {
	return strings.Join([]string{strconv.Itoa(int(resource)), repository, identifier}, "\x00")
}

func mapPullError(resource store.PullResource, err error) error {
	if !errors.Is(err, errdef.ErrNotFound) {
		return err
	}
	if resource == store.PullResourceBlob {
		return proxy.NewError(proxy.ErrorCodeBlobUnknown, "blob is not available", nil)
	}
	return proxy.NewError(proxy.ErrorCodeManifestUnknown, "manifest is not available", nil)
}

func writePullResponse(request *proxy.Request, descriptor ocispec.Descriptor, body io.ReadCloser) error {
	header := make(http.Header)
	setPullHeaders(header, descriptor)

	return request.WriteContent(&http.Response{
		StatusCode:    http.StatusOK,
		Header:        header,
		Body:          body,
		ContentLength: descriptor.Size,
	})
}

func setPullHeaders(header http.Header, descriptor ocispec.Descriptor) {
	mediaType := descriptor.MediaType
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	if mediaType != "" {
		header.Set("Content-Type", mediaType)
	}
	if descriptor.Size >= 0 {
		header.Set("Content-Length", strconv.FormatInt(descriptor.Size, 10))
	}
	if descriptor.Digest != "" {
		digest := descriptor.Digest.String()
		header.Set("Docker-Content-Digest", digest)
		header.Set("ETag", strconv.Quote(digest))
	}
	header.Set("Docker-Distribution-API-Version", distributionAPIVersion)
}

// ServeContent only seeks a HEAD body to determine its length; it never reads
// bytes. This reader retains HEAD conditional and range behavior without
// opening content from either store.
type metadataReadSeekCloser struct {
	*io.SectionReader
}

func (*metadataReadSeekCloser) Close() error { return nil }

type metadataReaderAt struct{}

func (metadataReaderAt) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }
