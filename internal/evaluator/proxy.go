package evaluator

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/dgraph-io/ristretto/v2"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
)

// proxyCacheBytes bounds the memory used for cached results. Results are cached
// per flag and context, so the number of entries grows with the number of users.
const proxyCacheBytes = 64 << 20

// Proxy resolves flags by asking an upstream evaluator and caching its answers.
// It has no conditions or context descriptor of its own, so it cannot evaluate
// anything itself and doesn't need to.
type Proxy struct {
	client  *FlagServerClient
	kills   *CacheStore // only its kill set is used
	tracker *HealthTracker
	logger  *slog.Logger
	metrics *Metrics
	cfg     ProxyConfig

	results *ristretto.Cache[string, *proxyResult]
	refresh singleflight.Group

	// Background refreshes write to results, so Close has to stop them first.
	refreshCtx  context.Context
	stopRefresh context.CancelFunc
	refreshes   sync.WaitGroup
}

// ProxyConfig sets how long a Proxy trusts a cached result.
type ProxyConfig struct {
	// TTL is how long a result is fresh. 0 asks upstream every time and keeps
	// results only for when it is unreachable.
	TTL           time.Duration
	JitterPercent int
	// UncertainTTL replaces TTL, if shorter, for results that upstream may have
	// given only because it couldn't reach its own source.
	UncertainTTL time.Duration
}

// proxyResult outlives freshUntil on purpose: an expired result is still better
// than the compiled default when upstream is unreachable.
type proxyResult struct {
	eval       *pbflagsv1.EvaluateResponse
	freshUntil time.Time
}

// NewProxy creates a Proxy. Kills are read from the kill set in cache, which a
// KillPoller keeps up to date.
func NewProxy(client *FlagServerClient, cache *CacheStore, logger *slog.Logger, cfg ProxyConfig) (*Proxy, error) {
	results, err := ristretto.NewCache(&ristretto.Config[string, *proxyResult]{
		NumCounters: 1_000_000,
		MaxCost:     proxyCacheBytes,
		BufferItems: 64,
	})
	if err != nil {
		return nil, err
	}
	refreshCtx, stopRefresh := context.WithCancel(context.Background())
	return &Proxy{
		client:      client,
		kills:       cache,
		tracker:     client.tracker,
		logger:      logger,
		metrics:     client.metrics,
		cfg:         cfg,
		results:     results,
		refreshCtx:  refreshCtx,
		stopRefresh: stopRefresh,
	}, nil
}

// Close stops background refreshes and releases cache resources.
func (p *Proxy) Close() {
	p.stopRefresh()
	p.refreshes.Wait()
	p.results.Close()
}

// Evaluate resolves flags in order. It fails only if upstream rejects the
// request. If upstream is unreachable, flags resolve to their last known value,
// or to DEFAULT without a value if there is none.
func (p *Proxy) Evaluate(ctx context.Context, flagIDs []string, evalCtx *anypb.Any) ([]*pbflagsv1.EvaluateResponse, error) {
	evals := make([]*pbflagsv1.EvaluateResponse, len(flagIDs))
	stale := make(map[string]*pbflagsv1.EvaluateResponse)
	var missing []string

	kills := p.kills.GetKillSet()
	now := time.Now()
	for i, id := range flagIDs {
		if kills.IsKilled(id) {
			p.metrics.cacheHitKillSet.Inc()
			evals[i] = &pbflagsv1.EvaluateResponse{FlagId: id, Source: pbflagsv1.EvaluationSource_EVALUATION_SOURCE_KILLED}
			continue
		}
		if r, ok := p.results.Get(proxyKey(id, evalCtx)); ok {
			if now.Before(r.freshUntil) {
				p.metrics.cacheHitFlags.Inc()
				evals[i] = r.eval
				continue
			}
			stale[id] = r.eval
		}
		p.metrics.cacheMissFlags.Inc()
		missing = append(missing, id)
	}

	if len(missing) > 0 {
		fetched, err := p.fetchMissing(ctx, missing, evalCtx, len(stale) == len(missing))
		if isRejection(err) {
			return nil, relayError(err)
		}
		for i, id := range flagIDs {
			if evals[i] == nil {
				evals[i] = resolveMissing(id, fetched, stale)
			}
		}
	}

	for _, e := range evals {
		p.metrics.incEval(e.GetSource())
	}
	return evals, nil
}

// fetchMissing asks upstream for flags. While upstream is known to be down and
// every flag has a stale value, it retries in the background instead, so that an
// outage doesn't add the fetch timeout to every request.
func (p *Proxy) fetchMissing(ctx context.Context, flagIDs []string, evalCtx *anypb.Any, allStale bool) (map[string]*pbflagsv1.EvaluateResponse, error) {
	if allStale && p.tracker.Status() == pbflagsv1.EvaluatorStatus_EVALUATOR_STATUS_DEGRADED {
		p.refreshes.Go(func() {
			_, _, _ = p.refresh.Do("", func() (any, error) {
				_, err := p.fetch(p.refreshCtx, flagIDs, evalCtx)
				if err != nil {
					p.metrics.bgRefreshErr.Inc()
				} else {
					p.metrics.bgRefreshOK.Inc()
				}
				return nil, err
			})
		})
		return nil, nil
	}
	return p.fetch(ctx, flagIDs, evalCtx)
}

// fetch evaluates flags upstream and caches the results.
func (p *Proxy) fetch(ctx context.Context, flagIDs []string, evalCtx *anypb.Any) (map[string]*pbflagsv1.EvaluateResponse, error) {
	evals, err := p.client.BulkEvaluate(ctx, flagIDs, evalCtx)
	if err != nil {
		p.logger.Debug("upstream evaluation failed", "flag_ids", flagIDs, "error", err)
		return nil, err
	}
	fetched := make(map[string]*pbflagsv1.EvaluateResponse, len(evals))
	for _, e := range evals {
		fetched[e.GetFlagId()] = e
		ttl := p.cfg.TTL
		switch e.GetSource() {
		case pbflagsv1.EvaluationSource_EVALUATION_SOURCE_KILLED:
			// The kill set decides when a kill starts and ends.
			continue
		case pbflagsv1.EvaluationSource_EVALUATION_SOURCE_DEFAULT,
			pbflagsv1.EvaluationSource_EVALUATION_SOURCE_STALE,
			pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CACHED:
			ttl = min(ttl, p.cfg.UncertainTTL)
		}
		key := proxyKey(e.GetFlagId(), evalCtx)
		p.results.Set(key, &proxyResult{eval: e, freshUntil: time.Now().Add(p.jitter(ttl))},
			int64(len(key)+proto.Size(e)))
	}
	return fetched, nil
}

func (p *Proxy) jitter(ttl time.Duration) time.Duration {
	return ttl + time.Duration((rand.Float64()*2-1)*float64(ttl)*float64(p.cfg.JitterPercent)/100)
}

// resolveMissing picks the value for a flag that had no fresh cached result.
func resolveMissing(flagID string, fetched, stale map[string]*pbflagsv1.EvaluateResponse) *pbflagsv1.EvaluateResponse {
	if e, ok := fetched[flagID]; ok {
		return e
	}
	if e, ok := stale[flagID]; ok {
		return &pbflagsv1.EvaluateResponse{
			FlagId: flagID,
			Value:  e.GetValue(),
			Source: pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CACHED,
		}
	}
	return &pbflagsv1.EvaluateResponse{FlagId: flagID, Source: pbflagsv1.EvaluationSource_EVALUATION_SOURCE_DEFAULT}
}

func proxyKey(flagID string, evalCtx *anypb.Any) string {
	return flagID + "\x00" + evalCtx.GetTypeUrl() + "\x00" + string(evalCtx.GetValue())
}

// isRejection reports whether upstream answered that the request itself is bad,
// as opposed to failing to handle it.
func isRejection(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeResourceExhausted:
		return err != nil
	}
	return false
}
