package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/stretchr/testify/require"

	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
	"github.com/SpotlightGOV/pbflags/gen/pbflags/v1/pbflagsv1connect"
)

// slowRoot holds every evaluation until release is closed.
type slowRoot struct {
	pbflagsv1connect.UnimplementedFlagEvaluatorServiceHandler
	arrived chan struct{}
	release chan struct{}
}

func (r *slowRoot) GetKilledFlags(context.Context, *pbflagsv1.GetKilledFlagsRequest) (*pbflagsv1.GetKilledFlagsResponse, error) {
	return &pbflagsv1.GetKilledFlagsResponse{}, nil
}

func (r *slowRoot) BulkEvaluate(_ context.Context, req *pbflagsv1.BulkEvaluateRequest) (*pbflagsv1.BulkEvaluateResponse, error) {
	r.arrived <- struct{}{}
	<-r.release
	resp := &pbflagsv1.BulkEvaluateResponse{}
	for _, id := range req.GetFlagIds() {
		resp.Evaluations = append(resp.Evaluations, &pbflagsv1.EvaluateResponse{
			FlagId: id, Value: stringVal("done"), Source: pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CONDITION,
		})
	}
	return resp, nil
}

// pb-h5eo: on SIGTERM the evaluator must finish the requests it has accepted.
func TestEvaluator_FinishesRequestsOnShutdown(t *testing.T) {
	t.Parallel()
	root := &slowRoot{arrived: make(chan struct{}, 1), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(root.release) })
	server := connect.NewServer()
	pbflagsv1connect.RegisterFlagEvaluatorServiceHandler(server, root)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	rootSrv := httptest.NewServer(mux)
	t.Cleanup(rootSrv.Close)
	t.Cleanup(release) // runs first, so that Close doesn't wait for a held call

	url, cmd := startProxyProcess(t, rootSrv.URL)
	type result struct {
		resp *pbflagsv1.EvaluateResponse
		err  error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := evaluatorClient(url).Evaluate(context.Background(), &pbflagsv1.EvaluateRequest{FlagId: "f/1"})
		got <- result{resp, err}
	}()
	<-root.arrived

	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	// New connections are refused once shutdown has begun.
	require.Eventually(t, func() bool {
		resp, err := http.Get(url + "/healthz")
		if err == nil {
			resp.Body.Close()
		}
		return err != nil
	}, 5*time.Second, 5*time.Millisecond, "evaluator did not stop listening")
	release()

	r := <-got
	require.NoError(t, r.err)
	require.Equal(t, "done", r.resp.GetValue().GetStringValue())

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("evaluator did not exit after its last request")
	}
}
