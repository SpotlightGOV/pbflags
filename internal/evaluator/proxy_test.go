package evaluator

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"

	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
)

// fakeUpstream answers BulkEvaluate and records which flags it was asked for.
type fakeUpstream struct {
	mockEvalClient

	mu     sync.Mutex
	asked  [][]string
	source pbflagsv1.EvaluationSource
	err    error
	block  bool // wait for the deadline instead of answering

	onReturn func() // called when a call ends, if set
}

func (u *fakeUpstream) BulkEvaluate(ctx context.Context, req *pbflagsv1.BulkEvaluateRequest) (*pbflagsv1.BulkEvaluateResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asked = append(u.asked, req.GetFlagIds())
	if u.onReturn != nil {
		defer u.onReturn()
	}
	if u.block {
		<-ctx.Done()
		return nil, connect.NewError(connect.CodeDeadlineExceeded, "too slow")
	}
	if u.err != nil {
		return nil, u.err
	}
	resp := &pbflagsv1.BulkEvaluateResponse{}
	for _, id := range req.GetFlagIds() {
		resp.Evaluations = append(resp.Evaluations, &pbflagsv1.EvaluateResponse{
			FlagId: id,
			Value:  &pbflagsv1.FlagValue{Value: &pbflagsv1.FlagValue_StringValue{StringValue: id + "@" + string(req.GetContext().GetValue())}},
			Source: u.source,
		})
	}
	return resp, nil
}

func (u *fakeUpstream) set(f func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	f()
}

func (u *fakeUpstream) calls() [][]string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.asked
}

func newTestProxy(t *testing.T, cfg ProxyConfig) (*Proxy, *fakeUpstream) {
	t.Helper()
	up := &fakeUpstream{source: pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CONDITION}
	client := newTestClient(nil)
	client.eval = up
	client.timeout = 200 * time.Millisecond
	p, err := NewProxy(client, newTestCache(t), slog.Default(), cfg)
	require.NoError(t, err)
	t.Cleanup(p.Close)
	return p, up
}

func proxyEval(t *testing.T, p *Proxy, evalCtx string, ids ...string) []*pbflagsv1.EvaluateResponse {
	t.Helper()
	evals, err := p.Evaluate(context.Background(), ids, &anypb.Any{TypeUrl: "t", Value: []byte(evalCtx)})
	require.NoError(t, err)
	require.Len(t, evals, len(ids))
	p.results.Wait()
	return evals
}

func TestProxy_CachesPerFlagAndContext(t *testing.T) {
	p, up := newTestProxy(t, ProxyConfig{TTL: time.Hour, UncertainTTL: time.Hour})

	require.Equal(t, "f/1@alice", proxyEval(t, p, "alice", "f/1")[0].GetValue().GetStringValue())
	require.Equal(t, "f/1@bob", proxyEval(t, p, "bob", "f/1")[0].GetValue().GetStringValue())

	// Only the flag that isn't cached goes upstream, and order is kept.
	evals := proxyEval(t, p, "alice", "f/2", "f/1")
	require.Equal(t, "f/2@alice", evals[0].GetValue().GetStringValue())
	require.Equal(t, "f/1@alice", evals[1].GetValue().GetStringValue())
	require.Equal(t, [][]string{{"f/1"}, {"f/1"}, {"f/2"}}, up.calls())
}

func TestProxy_ExpiredResultIsFetchedAgain(t *testing.T) {
	p, up := newTestProxy(t, ProxyConfig{TTL: 0})
	proxyEval(t, p, "", "f/1")
	proxyEval(t, p, "", "f/1")
	require.Len(t, up.calls(), 2)
}

// A root that can't reach its database answers DEFAULT. Keeping that for the
// whole TTL would turn a short outage into a long one.
func TestProxy_DefaultIsNotCachedForTheWholeTTL(t *testing.T) {
	p, up := newTestProxy(t, ProxyConfig{TTL: time.Hour, UncertainTTL: 0})
	up.source = pbflagsv1.EvaluationSource_EVALUATION_SOURCE_DEFAULT
	proxyEval(t, p, "", "f/1")
	up.set(func() { up.source = pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CONDITION })
	require.Equal(t, pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CONDITION, proxyEval(t, p, "", "f/1")[0].GetSource())
}

func TestProxy_UpstreamDown(t *testing.T) {
	p, up := newTestProxy(t, ProxyConfig{TTL: 0})
	proxyEval(t, p, "", "f/1")
	up.set(func() { up.err = connect.NewError(connect.CodeUnavailable, "down") })

	evals := proxyEval(t, p, "", "f/1", "f/2")
	require.Equal(t, "f/1@", evals[0].GetValue().GetStringValue())
	require.Equal(t, pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CACHED, evals[0].GetSource())
	require.Nil(t, evals[1].GetValue())
	require.Equal(t, pbflagsv1.EvaluationSource_EVALUATION_SOURCE_DEFAULT, evals[1].GetSource())
}

// While upstream hangs, only the first few requests may wait for the timeout.
// Once it is back, the proxy has to notice without the kill poller's help.
func TestProxy_DegradedServesStaleWithoutWaiting(t *testing.T) {
	p, up := newTestProxy(t, ProxyConfig{TTL: 0})
	proxyEval(t, p, "", "f/1")
	up.set(func() { up.block = true })
	for range 3 {
		proxyEval(t, p, "", "f/1")
	}
	require.Equal(t, pbflagsv1.EvaluatorStatus_EVALUATOR_STATUS_DEGRADED, p.tracker.Status())

	start := time.Now()
	for range 20 {
		require.Equal(t, "f/1@", proxyEval(t, p, "", "f/1")[0].GetValue().GetStringValue())
	}
	require.Less(t, time.Since(start), 100*time.Millisecond, "20 calls should not wait for upstream")

	up.set(func() { up.block = false })
	require.Eventually(t, func() bool {
		return proxyEval(t, p, "", "f/1")[0].GetSource() == pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CONDITION
	}, 5*time.Second, 10*time.Millisecond, "proxy did not recover")
}

// A refresh that finishes after the cache is closed would panic.
func TestProxy_CloseStopsBackgroundRefresh(t *testing.T) {
	p, up := newTestProxy(t, ProxyConfig{TTL: 0})
	p.client.timeout = time.Minute
	proxyEval(t, p, "", "f/1")
	for range 3 {
		p.tracker.RecordFailure()
	}
	returned := make(chan struct{})
	up.set(func() { up.block, up.onReturn = true, func() { close(returned) } })
	proxyEval(t, p, "", "f/1")

	p.Close()
	select {
	case <-returned:
	default:
		t.Fatal("Close returned while a refresh was still running")
	}
}

// Bad requests are the caller's fault: pass them on, and don't count them
// against upstream's health.
func TestProxy_RelaysRejection(t *testing.T) {
	p, up := newTestProxy(t, ProxyConfig{TTL: time.Hour})
	up.err = connect.NewError(connect.CodeInvalidArgument, "bad context")
	_, err := p.Evaluate(context.Background(), []string{"f/1"}, nil)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	var cErr *connect.Error
	require.ErrorAs(t, err, &cErr)
	require.Equal(t, "bad context", cErr.Message())
	require.Zero(t, p.tracker.ConsecutiveFailures())
}

func TestProxy_CallerGivingUpIsNotAnUpstreamFailure(t *testing.T) {
	p, up := newTestProxy(t, ProxyConfig{TTL: time.Hour})
	up.block = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := p.Evaluate(ctx, []string{"f/1"}, nil)
	require.NoError(t, err)
	require.Zero(t, p.tracker.ConsecutiveFailures())
}

// errStateServer fails every state RPC with err.
type errStateServer struct {
	StateServer
	err error
}

func (s errStateServer) GetFlagStateProto(context.Context, string) (*pbflagsv1.GetFlagStateResponse, error) {
	return nil, s.err
}

func (s errStateServer) GetKilledFlagsProto(context.Context) (*pbflagsv1.GetKilledFlagsResponse, error) {
	return nil, s.err
}

func TestService_StateErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want connect.Code
	}{
		{"upstream not found", connect.NewError(connect.CodeNotFound, ""), connect.CodeNotFound},
		{"upstream unavailable", connect.NewError(connect.CodeUnavailable, "down"), connect.CodeUnavailable},
		{"database error", errors.New("connection refused"), connect.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(nil, nil, nil, errStateServer{err: tc.err})
			_, err := svc.GetFlagState(context.Background(), &pbflagsv1.GetFlagStateRequest{FlagId: "f/1"})
			require.Equal(t, tc.want, connect.CodeOf(err), "GetFlagState")
			_, err = svc.GetKilledFlags(context.Background(), &pbflagsv1.GetKilledFlagsRequest{})
			require.Equal(t, tc.want, connect.CodeOf(err), "GetKilledFlags")
		})
	}
}
