package evaluator

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeKillFetcher implements KillFetcher for testing. The poller calls it from
// its own goroutine, so tests must go through set and waitForPoll.
type fakeKillFetcher struct {
	mu    sync.Mutex
	ks    *KillSet
	err   error
	calls int
}

func (f *fakeKillFetcher) GetKilledFlags(_ context.Context) (*KillSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.ks, f.err
}

// set changes what later polls get.
func (f *fakeKillFetcher) set(ks *KillSet, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ks, f.err = ks, err
}

func (f *fakeKillFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// waitForPoll waits until a poll that started after this call has finished.
// Polls don't overlap, so the start of a second one means the first is done.
func (f *fakeKillFetcher) waitForPoll(t *testing.T) {
	t.Helper()
	start := f.callCount()
	require.Eventually(t, func() bool { return f.callCount() >= start+2 },
		5*time.Second, time.Millisecond, "poller stopped polling")
}

func TestKillPoller_InitialPoll(t *testing.T) {
	t.Parallel()

	cache := newTestCache(t)
	tracker := NewHealthTracker(NewNoopMetrics())
	fetcher := &fakeKillFetcher{
		ks: &KillSet{FlagIDs: map[string]struct{}{"flag/1": {}}},
	}

	poller := NewKillPoller(fetcher, cache, tracker, 10*time.Second, 5*time.Second, slog.Default(), NewNoopMetrics())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		poller.Run(ctx)
		close(done)
	}()

	// Give the initial poll time to execute.
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	require.GreaterOrEqual(t, fetcher.callCount(), 1, "poller should call fetcher at least once on start")
	require.True(t, cache.GetKillSet().IsKilled("flag/1"), "cache should contain killed flag after initial poll")
}

func TestKillPoller_PreservesLastKnownOnFailure(t *testing.T) {
	t.Parallel()

	cache := newTestCache(t)
	tracker := NewHealthTracker(NewNoopMetrics())

	fetcher := &fakeKillFetcher{
		ks: &KillSet{FlagIDs: map[string]struct{}{"flag/1": {}}},
	}

	poller := NewKillPoller(fetcher, cache, tracker, 20*time.Millisecond, 5*time.Second, slog.Default(), NewNoopMetrics())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		poller.Run(ctx)
		close(done)
	}()

	// Wait for initial successful poll.
	fetcher.waitForPoll(t)

	// Now make fetcher fail.
	fetcher.set(nil, errors.New("connection refused"))

	// Wait for at least one failed poll.
	fetcher.waitForPoll(t)

	cancel()
	<-done

	// Kill set should still contain the previously fetched data.
	require.True(t, cache.GetKillSet().IsKilled("flag/1"), "kill set should be preserved after fetch failure")
}

func TestKillPoller_CancelsGracefully(t *testing.T) {
	t.Parallel()

	cache := newTestCache(t)
	tracker := NewHealthTracker(NewNoopMetrics())
	fetcher := &fakeKillFetcher{
		ks: &KillSet{FlagIDs: map[string]struct{}{}},
	}

	poller := NewKillPoller(fetcher, cache, tracker, 1*time.Hour, 5*time.Second, slog.Default(), NewNoopMetrics())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		poller.Run(ctx)
		close(done)
	}()

	// Cancel immediately after the initial poll completes.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("poller did not shut down within 2 seconds after context cancel")
	}
}

func TestKillPoller_UpdatesCacheOnSuccess(t *testing.T) {
	t.Parallel()

	cache := newTestCache(t)
	tracker := NewHealthTracker(NewNoopMetrics())

	fetcher := &fakeKillFetcher{
		ks: &KillSet{FlagIDs: map[string]struct{}{"flag/1": {}}},
	}

	poller := NewKillPoller(fetcher, cache, tracker, 20*time.Millisecond, 5*time.Second, slog.Default(), NewNoopMetrics())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		poller.Run(ctx)
		close(done)
	}()

	// Wait for first poll.
	fetcher.waitForPoll(t)
	require.True(t, cache.GetKillSet().IsKilled("flag/1"))

	// Update kill set.
	fetcher.set(&KillSet{FlagIDs: map[string]struct{}{"flag/2": {}}}, nil)

	// Wait for next poll.
	fetcher.waitForPoll(t)

	cancel()
	<-done

	require.False(t, cache.GetKillSet().IsKilled("flag/1"), "flag/1 should no longer be killed")
	require.True(t, cache.GetKillSet().IsKilled("flag/2"), "flag/2 should now be killed")
}
