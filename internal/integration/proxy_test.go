package integration

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	example "github.com/SpotlightGOV/pbflags/gen/example"
	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
	"github.com/SpotlightGOV/pbflags/gen/pbflags/v1/pbflagsv1connect"
	"github.com/SpotlightGOV/pbflags/internal/evaluator"
	"github.com/SpotlightGOV/pbflags/internal/testdb"
)

// proxyEnv is a root evaluator backed by the database, with the real
// pbflags-evaluator binary in front of it in --upstream mode.
type proxyEnv struct {
	pool     *pgxpool.Pool
	root     pbflagsv1connect.FlagEvaluatorServiceClient
	proxy    pbflagsv1connect.FlagEvaluatorServiceClient
	stopRoot func()
}

func evaluatorClient(url string) pbflagsv1connect.FlagEvaluatorServiceClient {
	return pbflagsv1connect.NewFlagEvaluatorServiceClient(connect.NewClient(connecthttp.NewTransport(http.DefaultClient, url)))
}

func setupProxyEnv(t *testing.T, proxyArgs ...string) *proxyEnv {
	t.Helper()
	_, pool := testdb.Require(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	metrics := evaluator.NewNoopMetrics()
	tracker := evaluator.NewHealthTracker(metrics)
	cache, err := evaluator.NewCacheStore(evaluator.CacheStoreConfig{}) // write-through
	require.NoError(t, err)
	t.Cleanup(cache.Close)
	condEval, err := evaluator.NewConditionEvaluator((&example.EvaluationContext{}).ProtoReflect().Descriptor(), logger)
	require.NoError(t, err)
	fetcher := evaluator.NewDBFetcher(pool, tracker, logger, metrics, tracenoop.NewTracerProvider().Tracer("test"),
		evaluator.WithDBConditionEvaluator(condEval))
	eval := evaluator.NewEvaluator(cache, fetcher, logger, metrics,
		evaluator.WithConditionEvaluator(condEval), evaluator.WithInlineKillCheck())

	server := connect.NewServer()
	pbflagsv1connect.RegisterFlagEvaluatorServiceHandler(server, evaluator.NewService(eval, tracker, cache, fetcher))
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	rootSrv := httptest.NewServer(mux)
	t.Cleanup(rootSrv.Close)

	return &proxyEnv{
		pool:     pool,
		root:     evaluatorClient(rootSrv.URL),
		proxy:    evaluatorClient(startProxy(t, rootSrv.URL, proxyArgs...)),
		stopRoot: rootSrv.Close,
	}
}

// buildEvaluator builds the binary once for the whole package. TestMain removes it.
var buildEvaluator = sync.OnceValues(func() (string, error) {
	bin := filepath.Join(binDir, "pbflags-evaluator")
	out, err := exec.Command("go", "build", "-o", bin, "../../cmd/pbflags-evaluator").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("build pbflags-evaluator: %w\n%s", err, out)
	}
	return bin, nil
})

var binDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pbflags-integration-")
	if err != nil {
		panic(err)
	}
	binDir = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// startProxy runs pbflags-evaluator --upstream, and returns its URL.
func startProxy(t *testing.T, upstream string, args ...string) string {
	t.Helper()
	url, _ := startProxyProcess(t, upstream, args...)
	return url
}

// startProxyProcess is startProxy for tests that also need the process.
func startProxyProcess(t *testing.T, upstream string, args ...string) (string, *exec.Cmd) {
	t.Helper()
	bin, err := buildEvaluator()
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	cmd := exec.Command(bin, append([]string{"--upstream=" + upstream, "--listen=" + addr}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	url := "http://" + addr
	require.Eventually(t, func() bool {
		resp, err := http.Get(url + "/healthz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 20*time.Millisecond, "proxy did not start")
	return url, cmd
}

// setInternalOnly gives the flag the value "internal" for internal users and
// otherwise for everyone else.
func setInternalOnly(t *testing.T, pool *pgxpool.Pool, flagID, otherwise string) {
	t.Helper()
	value := func(s string) []byte {
		b, err := proto.Marshal(stringVal(s))
		require.NoError(t, err)
		return b
	}
	conds, err := proto.Marshal(&pbflagsv1.StoredConditions{Conditions: []*pbflagsv1.CompiledCondition{
		{Cel: "ctx.is_internal == true", Value: value("internal")},
		{Value: value(otherwise)},
	}})
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(),
		`UPDATE feature_flags.flags SET conditions = $2, cel_version = 'test', condition_count = 2 WHERE flag_id = $1`,
		flagID, conds)
	require.NoError(t, err)
}

func evalContext(t *testing.T, msg proto.Message) *anypb.Any {
	t.Helper()
	a, err := anypb.New(msg)
	require.NoError(t, err)
	return a
}

// pb-b1qw: a proxy must resolve conditions like the root it stands in for.
func TestProxy_EvaluatesConditions(t *testing.T) {
	t.Parallel()
	env := setupProxyEnv(t)
	tf := testdb.CreateTestFeature(t, env.pool, []testdb.FlagSpec{{FlagType: "STRING"}, {FlagType: "STRING"}})
	setInternalOnly(t, env.pool, tf.FlagID(1), "public") // flag 2 has no conditions
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		ctx  *anypb.Any
		want string
	}{
		{"matching context", evalContext(t, &example.EvaluationContext{IsInternal: true}), "internal"},
		{"other context", evalContext(t, &example.EvaluationContext{UserId: "u1"}), "public"},
		{"no context", nil, "public"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &pbflagsv1.EvaluateRequest{FlagId: tf.FlagID(1), Context: tc.ctx}
			want, err := env.root.Evaluate(ctx, req)
			require.NoError(t, err)
			require.Equal(t, tc.want, want.GetValue().GetStringValue(), "root")

			// The second call may come from the proxy's cache.
			for i := range 2 {
				got, err := env.proxy.Evaluate(ctx, req)
				require.NoError(t, err)
				require.True(t, proto.Equal(want, got), "call %d: root %v, proxy %v", i, want, got)
			}

			bulk := &pbflagsv1.BulkEvaluateRequest{
				FlagIds: []string{tf.FlagID(2), tf.FlagID(1), "missing/1"}, Context: tc.ctx,
			}
			wantBulk, err := env.root.BulkEvaluate(ctx, bulk)
			require.NoError(t, err)
			gotBulk, err := env.proxy.BulkEvaluate(ctx, bulk)
			require.NoError(t, err)
			require.True(t, proto.Equal(wantBulk, gotBulk), "root %v, proxy %v", wantBulk, gotBulk)
		})
	}
}

// pb-b1qw: the root rejects a malformed context, so a proxy must too.
func TestProxy_RejectsInvalidContext(t *testing.T) {
	t.Parallel()
	env := setupProxyEnv(t)
	malformed := evalContext(t, &example.EvaluationContext{})
	malformed.Value = []byte{0xff}
	req := &pbflagsv1.EvaluateRequest{FlagId: "any/1", Context: malformed}

	_, rootErr := env.root.Evaluate(context.Background(), req)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(rootErr), "root: %v", rootErr)
	_, proxyErr := env.proxy.Evaluate(context.Background(), req)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(proxyErr), "proxy")
}

// pb-b1qw: a value the proxy has seen must survive losing the root.
func TestProxy_ServesCachedValuesWhenRootIsDown(t *testing.T) {
	t.Parallel()
	for _, ttl := range []string{"10m", "1ms"} { // within the TTL, and past it
		t.Run("ttl "+ttl, func(t *testing.T) {
			t.Parallel()
			env := setupProxyEnv(t, "--cache-flag-ttl="+ttl)
			tf := testdb.CreateTestFeature(t, env.pool, []testdb.FlagSpec{{FlagType: "STRING"}})
			setInternalOnly(t, env.pool, tf.FlagID(1), "public")
			req := &pbflagsv1.EvaluateRequest{FlagId: tf.FlagID(1)}

			_, err := env.proxy.Evaluate(context.Background(), req)
			require.NoError(t, err)
			time.Sleep(100 * time.Millisecond) // let the cache write land
			env.stopRoot()

			for i := range 5 {
				got, err := env.proxy.Evaluate(context.Background(), req)
				require.NoError(t, err)
				require.Equal(t, "public", got.GetValue().GetStringValue(), "call %d: %v", i, got)
			}
		})
	}
}

// A kill must beat a value the proxy has cached.
func TestProxy_KillBeatsCache(t *testing.T) {
	t.Parallel()
	env := setupProxyEnv(t, "--cache-kill-ttl=50ms")
	tf := testdb.CreateTestFeature(t, env.pool, []testdb.FlagSpec{{FlagType: "STRING"}})
	setInternalOnly(t, env.pool, tf.FlagID(1), "public")
	source := func() pbflagsv1.EvaluationSource {
		got, err := env.proxy.Evaluate(context.Background(), &pbflagsv1.EvaluateRequest{FlagId: tf.FlagID(1)})
		require.NoError(t, err)
		return got.GetSource()
	}
	require.Equal(t, pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CONDITION, source())

	setKilled := func(v string) {
		_, err := env.pool.Exec(context.Background(),
			fmt.Sprintf(`UPDATE feature_flags.flags SET killed_at = %s WHERE flag_id = $1`, v), tf.FlagID(1))
		require.NoError(t, err)
	}
	setKilled("now()")
	require.Eventually(t, func() bool {
		return source() == pbflagsv1.EvaluationSource_EVALUATION_SOURCE_KILLED
	}, 5*time.Second, 20*time.Millisecond, "kill did not reach the proxy")

	// Reviving must not leave the kill cached for the flag TTL.
	setKilled("NULL")
	require.Eventually(t, func() bool {
		return source() == pbflagsv1.EvaluationSource_EVALUATION_SOURCE_CONDITION
	}, 5*time.Second, 20*time.Millisecond, "revival did not reach the proxy")
}

// pb-vq4c: GetFlagState must answer an unknown flag like the root does.
func TestProxy_GetFlagState_UnknownFlag(t *testing.T) {
	t.Parallel()
	env := setupProxyEnv(t)
	req := &pbflagsv1.GetFlagStateRequest{FlagId: "missing/1"}

	_, rootErr := env.root.GetFlagState(context.Background(), req)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(rootErr), "root")
	_, proxyErr := env.proxy.GetFlagState(context.Background(), req)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(proxyErr), "proxy: %v", proxyErr)
}
