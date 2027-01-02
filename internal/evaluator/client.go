package evaluator

import (
	"context"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/anypb"

	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
	"github.com/SpotlightGOV/pbflags/gen/pbflags/v1/pbflagsv1connect"
)

var clientTracer = otel.Tracer("pbflags/client")

// FlagServerClient talks to the upstream evaluator's FlagEvaluatorService via Connect.
type FlagServerClient struct {
	eval    pbflagsv1connect.FlagEvaluatorServiceClient
	tracker *HealthTracker
	timeout time.Duration
	metrics *Metrics
}

// NormalizeConnectURL ensures a URL has an http:// or https:// scheme,
// which Connect-Go requires. Bare "host:port" strings get http:// prepended.
func NormalizeConnectURL(raw string) string {
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	return "http://" + raw
}

// NewFlagServerClient creates a Connect client for the upstream evaluator.
func NewFlagServerClient(serverURL string, tracker *HealthTracker, fetchTimeout time.Duration, m *Metrics, interceptors ...connect.ClientInterceptor) *FlagServerClient {
	// No limit on response size: the upstream is trusted, and the kill set
	// grows with the number of flags.
	transport := connecthttp.NewTransport(http.DefaultClient, NormalizeConnectURL(serverURL), connecthttp.WithReadMaxBytes(0))
	return &FlagServerClient{
		eval:    pbflagsv1connect.NewFlagEvaluatorServiceClient(connect.NewClient(transport, interceptors...)),
		tracker: tracker,
		timeout: fetchTimeout,
		metrics: m,
	}
}

// GetKilledFlags fetches the current kill set from the server.
func (c *FlagServerClient) GetKilledFlags(ctx context.Context) (*KillSet, error) {
	ctx, span := clientTracer.Start(ctx, "FlagServerClient.GetKilledFlags")
	defer span.End()

	timer := prometheus.NewTimer(c.metrics.FetchDuration.WithLabelValues("upstream", "killed_flags"))
	defer timer.ObserveDuration()

	resp, err := c.eval.GetKilledFlags(ctx, &pbflagsv1.GetKilledFlagsRequest{})
	if err != nil {
		c.tracker.RecordFailure()
		return nil, err
	}
	c.tracker.RecordSuccess()

	ks := &KillSet{
		FlagIDs: make(map[string]struct{}, len(resp.FlagIds)),
	}
	for _, id := range resp.FlagIds {
		ks.FlagIDs[id] = struct{}{}
	}
	return ks, nil
}

// BulkEvaluate evaluates flags upstream.
func (c *FlagServerClient) BulkEvaluate(ctx context.Context, flagIDs []string, evalCtx *anypb.Any) ([]*pbflagsv1.EvaluateResponse, error) {
	ctx, span := clientTracer.Start(ctx, "FlagServerClient.BulkEvaluate",
		trace.WithAttributes(attribute.StringSlice("flag_ids", flagIDs)))
	defer span.End()

	timer := prometheus.NewTimer(c.metrics.FetchDuration.WithLabelValues("upstream", "evaluate"))
	defer timer.ObserveDuration()

	fetchCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	resp, err := c.eval.BulkEvaluate(fetchCtx, &pbflagsv1.BulkEvaluateRequest{FlagIds: flagIDs, Context: evalCtx})
	switch {
	case err == nil, isRejection(err):
		c.tracker.RecordSuccess()
	case ctx.Err() == nil: // a caller that gave up says nothing about upstream
		c.tracker.RecordFailure()
	}
	return resp.GetEvaluations(), err
}

// StateServer returns a StateServer that delegates to the upstream evaluator.
func (c *FlagServerClient) StateServer() StateServer {
	return &proxyStateServer{client: c.eval}
}

type proxyStateServer struct {
	client pbflagsv1connect.FlagEvaluatorServiceClient
}

func (p *proxyStateServer) GetFlagStateProto(ctx context.Context, flagID string) (*pbflagsv1.GetFlagStateResponse, error) {
	resp, err := p.client.GetFlagState(ctx, &pbflagsv1.GetFlagStateRequest{FlagId: flagID})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *proxyStateServer) GetKilledFlagsProto(ctx context.Context) (*pbflagsv1.GetKilledFlagsResponse, error) {
	resp, err := p.client.GetKilledFlags(ctx, &pbflagsv1.GetKilledFlagsRequest{})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *proxyStateServer) GetOverridesProto(ctx context.Context, entityID string, flagIDs []string) (*pbflagsv1.GetOverridesResponse, error) {
	resp, err := p.client.GetOverrides(ctx, &pbflagsv1.GetOverridesRequest{
		EntityId: entityID,
		FlagIds:  flagIDs,
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}
