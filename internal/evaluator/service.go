package evaluator

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
)

// unmarshalEvalContext deserializes the evaluation context from an Any proto.
// Returns nil (not an error) if there is no context or no condition evaluator.
func (s *Service) unmarshalEvalContext(anyCtx *anypb.Any) (proto.Message, error) {
	ce := s.evaluator.condEval
	if ce == nil || anyCtx == nil {
		return nil, nil
	}
	return ce.UnmarshalContext(anyCtx)
}

// StateServer serves flag state RPCs. In root mode this reads from DB
// (via DBFetcher), in proxy mode it delegates to an upstream evaluator.
type StateServer interface {
	GetFlagStateProto(ctx context.Context, flagID string) (*pbflagsv1.GetFlagStateResponse, error)
	GetKilledFlagsProto(ctx context.Context) (*pbflagsv1.GetKilledFlagsResponse, error)
	GetOverridesProto(ctx context.Context, entityID string, flagIDs []string) (*pbflagsv1.GetOverridesResponse, error)
}

// Service implements the FlagEvaluatorService Connect handler.
type Service struct {
	evaluator *Evaluator // nil in proxy mode
	proxy     *Proxy     // nil in root mode
	tracker   *HealthTracker
	cache     *CacheStore
	state     StateServer
}

// NewService creates the evaluator Connect service.
func NewService(eval *Evaluator, tracker *HealthTracker, cache *CacheStore, state StateServer) *Service {
	return &Service{
		evaluator: eval,
		tracker:   tracker,
		cache:     cache,
		state:     state,
	}
}

// NewProxyService creates the evaluator Connect service for proxy mode, where
// flags are evaluated upstream.
func NewProxyService(proxy *Proxy, tracker *HealthTracker, cache *CacheStore, state StateServer) *Service {
	return &Service{
		proxy:   proxy,
		tracker: tracker,
		cache:   cache,
		state:   state,
	}
}

// Evaluate resolves a single flag value.
func (s *Service) Evaluate(ctx context.Context, req *pbflagsv1.EvaluateRequest) (*pbflagsv1.EvaluateResponse, error) {
	if s.proxy != nil {
		evals, err := s.proxyEvaluate(ctx, []string{req.FlagId}, req.Context)
		if err != nil {
			return nil, err
		}
		return evals[0], nil
	}

	evalCtx, err := s.unmarshalEvalContext(req.Context)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}

	value, source := s.evaluator.EvaluateWithContext(ctx, req.FlagId, evalCtx)

	logEvalDecision(ctx, s.evaluator.logger, req.FlagId, value, source)

	return &pbflagsv1.EvaluateResponse{
		FlagId: req.FlagId,
		Value:  value,
		Source: source,
	}, nil
}

// BulkEvaluate resolves multiple flags at once.
func (s *Service) BulkEvaluate(ctx context.Context, req *pbflagsv1.BulkEvaluateRequest) (*pbflagsv1.BulkEvaluateResponse, error) {
	flagIDs := req.FlagIds
	if len(flagIDs) == 0 {
		return &pbflagsv1.BulkEvaluateResponse{}, nil
	}
	if s.proxy != nil {
		evals, err := s.proxyEvaluate(ctx, flagIDs, req.Context)
		if err != nil {
			return nil, err
		}
		return &pbflagsv1.BulkEvaluateResponse{Evaluations: evals}, nil
	}

	evalCtx, err := s.unmarshalEvalContext(req.Context)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}

	evaluations := make([]*pbflagsv1.EvaluateResponse, 0, len(flagIDs))
	for _, flagID := range flagIDs {
		value, source := s.evaluator.EvaluateWithContext(ctx, flagID, evalCtx)
		logEvalDecision(ctx, s.evaluator.logger, flagID, value, source)
		evaluations = append(evaluations, &pbflagsv1.EvaluateResponse{
			FlagId: flagID,
			Value:  value,
			Source: source,
		})
	}

	return &pbflagsv1.BulkEvaluateResponse{
		Evaluations: evaluations,
	}, nil
}

func (s *Service) proxyEvaluate(ctx context.Context, flagIDs []string, evalCtx *anypb.Any) ([]*pbflagsv1.EvaluateResponse, error) {
	evals, err := s.proxy.Evaluate(ctx, flagIDs, evalCtx)
	for _, e := range evals {
		logEvalDecision(ctx, s.proxy.logger, e.GetFlagId(), e.GetValue(), e.GetSource())
	}
	return evals, err
}

// Health returns the evaluator's current health and degradation status.
func (s *Service) Health(_ context.Context, _ *pbflagsv1.HealthRequest) (*pbflagsv1.HealthResponse, error) {
	return &pbflagsv1.HealthResponse{
		Status:                    s.tracker.Status(),
		SecondsSinceServerContact: s.tracker.SecondsSinceContact(),
		CachedFlagCount:           s.cache.CachedFlagCount(),
		ConsecutiveFailures:       s.tracker.ConsecutiveFailures(),
	}, nil
}

// GetFlagState fetches state for a single flag via the StateServer.
func (s *Service) GetFlagState(ctx context.Context, req *pbflagsv1.GetFlagStateRequest) (*pbflagsv1.GetFlagStateResponse, error) {
	flagID := req.FlagId
	if flagID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}
	resp, err := s.state.GetFlagStateProto(ctx, flagID)
	if err != nil {
		return nil, relayError(err)
	}
	if resp == nil {
		return nil, connect.NewError(connect.CodeNotFound, "")
	}
	return resp, nil
}

// GetKilledFlags fetches the current kill set via the StateServer.
func (s *Service) GetKilledFlags(ctx context.Context, _ *pbflagsv1.GetKilledFlagsRequest) (*pbflagsv1.GetKilledFlagsResponse, error) {
	resp, err := s.state.GetKilledFlagsProto(ctx)
	if err != nil {
		return nil, relayError(err)
	}
	return resp, nil
}

// GetOverrides returns an empty response. The overrides table has been removed.
func (s *Service) GetOverrides(_ context.Context, _ *pbflagsv1.GetOverridesRequest) (*pbflagsv1.GetOverridesResponse, error) {
	return &pbflagsv1.GetOverridesResponse{}, nil
}

// relayError converts a StateServer or upstream error for the caller. An error
// from an upstream evaluator keeps its code, so that a proxy answers like the
// evaluator behind it. Anything else is internal.
func relayError(err error) error {
	code := connect.CodeInternal
	msg := err.Error()
	var upstream *connect.Error
	if errors.As(err, &upstream) {
		code, msg = upstream.Code(), upstream.Message()
	}
	return connect.NewError(code, msg).WithCause(err)
}
