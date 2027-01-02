package evaluator

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
	"github.com/stretchr/testify/require"
)

func TestCacheStore_FlagState_SetAndGet(t *testing.T) {
	cs := newTestCache(t)

	state := &CachedFlagState{
		FlagID: "feature/1",
		State:  pbflagsv1.State_STATE_ENABLED,
		Value:  &pbflagsv1.FlagValue{Value: &pbflagsv1.FlagValue_BoolValue{BoolValue: true}},
	}
	cs.SetFlagState(state)
	waitCaches(cs)

	got := cs.GetFlagState("feature/1")
	require.NotNil(t, got, "expected cached flag state")
	require.Equal(t, pbflagsv1.State_STATE_ENABLED, got.State, "state")
	require.Equal(t, true, got.Value.GetBoolValue(), "value")
}

func TestCacheStore_FlagState_MissReturnsNil(t *testing.T) {
	cs := newTestCache(t)
	got := cs.GetFlagState("nonexistent")
	require.Nil(t, got, "expected nil for missing flag")
}

func TestCacheStore_FlagState_TTLExpiry(t *testing.T) {
	cs := newTestCache(t)

	state := &CachedFlagState{
		FlagID: "feature/1",
		State:  pbflagsv1.State_STATE_ENABLED,
		Value:  &pbflagsv1.FlagValue{Value: &pbflagsv1.FlagValue_BoolValue{BoolValue: true}},
	}
	cs.SetFlagState(state)
	waitCaches(cs)
	require.NotNil(t, cs.GetFlagState("feature/1"), "expected cached state before TTL expiry")

	time.Sleep(100 * time.Millisecond)
	require.Nil(t, cs.GetFlagState("feature/1"), "expected nil after TTL expiry")
}

func TestCacheStore_StaleFlagState_SurvivesTTL(t *testing.T) {
	cs := newTestCache(t)

	state := &CachedFlagState{
		FlagID: "feature/1",
		State:  pbflagsv1.State_STATE_ENABLED,
		Value:  &pbflagsv1.FlagValue{Value: &pbflagsv1.FlagValue_StringValue{StringValue: "hello"}},
	}
	cs.SetFlagState(state)
	time.Sleep(100 * time.Millisecond)

	require.Nil(t, cs.GetFlagState("feature/1"), "expected Ristretto cache expired")

	stale := cs.GetStaleFlagState("feature/1")
	require.NotNil(t, stale, "expected stale flag state to survive TTL")
	require.Equal(t, "hello", stale.Value.GetStringValue(), "stale value")
}

func TestCacheStore_StaleFlagState_MissReturnsNil(t *testing.T) {
	cs := newTestCache(t)
	require.Nil(t, cs.GetStaleFlagState("nonexistent"), "expected nil stale for missing flag")
}

func TestCacheStore_KillSet_SetAndGet(t *testing.T) {
	cs := newTestCache(t)

	ks := cs.GetKillSet()
	require.NotNil(t, ks, "expected non-nil default kill set")
	require.False(t, ks.IsKilled("flag-1"), "expected flag-1 not killed initially")

	cs.SetKillSet(&KillSet{
		FlagIDs: map[string]struct{}{
			"flag-1": {},
			"flag-2": {},
		},
	})

	ks = cs.GetKillSet()
	require.True(t, ks.IsKilled("flag-1"), "expected flag-1 killed")
	require.True(t, ks.IsKilled("flag-2"), "expected flag-2 killed")
	require.False(t, ks.IsKilled("flag-3"), "expected flag-3 NOT globally killed")
}

func TestCacheStore_KillSet_AtomicReplace(t *testing.T) {
	cs := newTestCache(t)

	cs.SetKillSet(&KillSet{
		FlagIDs: map[string]struct{}{"flag-1": {}},
	})
	cs.SetKillSet(&KillSet{
		FlagIDs: map[string]struct{}{"flag-2": {}},
	})

	ks := cs.GetKillSet()
	require.False(t, ks.IsKilled("flag-1"), "flag-1 should no longer be killed after replacement")
	require.True(t, ks.IsKilled("flag-2"), "flag-2 should be killed after replacement")
}

func TestKillSet_NilSafe(t *testing.T) {
	var ks *KillSet
	require.False(t, ks.IsKilled("anything"), "nil KillSet.IsKilled should return false")
}

func TestCacheStore_JitteredTTL_NoJitter(t *testing.T) {
	cs, err := NewCacheStore(CacheStoreConfig{
		FlagTTL:       time.Second,
		JitterPercent: 0,
	})
	require.NoError(t, err)
	defer cs.Close()

	ttl := cs.jitteredTTL(time.Second)
	require.Equal(t, time.Second, ttl, "jitteredTTL with 0%% jitter")
}

func newWriteThroughCache(t *testing.T) *CacheStore {
	t.Helper()
	cs, err := NewCacheStore(CacheStoreConfig{
		FlagTTL:       0,
		JitterPercent: 0,
	})
	require.NoError(t, err)
	t.Cleanup(cs.Close)
	return cs
}

func TestCacheStore_WriteThrough_FlagGetAlwaysMisses(t *testing.T) {
	cs := newWriteThroughCache(t)

	state := &CachedFlagState{
		FlagID: "feature/1",
		State:  pbflagsv1.State_STATE_ENABLED,
		Value:  &pbflagsv1.FlagValue{Value: &pbflagsv1.FlagValue_BoolValue{BoolValue: true}},
	}
	cs.SetFlagState(state)
	waitCaches(cs)

	require.Nil(t, cs.GetFlagState("feature/1"), "write-through: hot cache should always miss")
}

func TestCacheStore_WriteThrough_FlagStaleMapPopulated(t *testing.T) {
	cs := newWriteThroughCache(t)

	state := &CachedFlagState{
		FlagID: "feature/1",
		State:  pbflagsv1.State_STATE_ENABLED,
		Value:  &pbflagsv1.FlagValue{Value: &pbflagsv1.FlagValue_StringValue{StringValue: "hello"}},
	}
	cs.SetFlagState(state)

	stale := cs.GetStaleFlagState("feature/1")
	require.NotNil(t, stale, "write-through: stale map should still be populated")
	require.Equal(t, "hello", stale.Value.GetStringValue())
}

func TestCacheStore_JitteredTTL_WithJitter(t *testing.T) {
	cs, err := NewCacheStore(CacheStoreConfig{
		FlagTTL:       time.Second,
		JitterPercent: 20,
	})
	require.NoError(t, err)
	defer cs.Close()

	base := time.Second
	minExpected := base - time.Duration(float64(base)*0.20)
	maxExpected := base + time.Duration(float64(base)*0.20)

	for i := 0; i < 100; i++ {
		ttl := cs.jitteredTTL(base)
		require.GreaterOrEqual(t, ttl, minExpected, "jitteredTTL below minimum")
		require.LessOrEqual(t, ttl, maxExpected, "jitteredTTL above maximum")
	}
}

// pb-2j7h: the cache must hold as many flags as it is configured for, and
// report how many it holds.
func TestCacheStore_HoldsConfiguredNumberOfFlags(t *testing.T) {
	cs, err := NewCacheStore(CacheStoreConfig{FlagTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(cs.Close)
	require.Zero(t, cs.CachedFlagCount())

	for i := range maxCachedFlags {
		cs.SetFlagState(&CachedFlagState{FlagID: fmt.Sprintf("feature/%d", i)})
	}
	cs.WaitAll()

	held := 0
	for i := range maxCachedFlags {
		if cs.GetFlagState(fmt.Sprintf("feature/%d", i)) != nil {
			held++
		}
	}
	require.Equal(t, maxCachedFlags, held)
	require.EqualValues(t, maxCachedFlags, cs.CachedFlagCount())

	// Setting a flag again replaces it.
	cs.SetFlagState(&CachedFlagState{FlagID: "feature/0"})
	cs.WaitAll()
	require.EqualValues(t, maxCachedFlags, cs.CachedFlagCount())

	cs.FlushHot()
	require.Zero(t, cs.CachedFlagCount())
}

// pb-7bz8: background refreshes and requests can still use the cache while it
// is being closed. That used to panic with "send on closed channel".
func TestCacheStore_UseDuringClose(t *testing.T) {
	var panics atomic.Int64
	for range 300 {
		cs, err := NewCacheStore(CacheStoreConfig{FlagTTL: time.Hour})
		require.NoError(t, err)

		stop := make(chan struct{})
		var started, done sync.WaitGroup
		for range 4 {
			started.Add(1)
			done.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						panics.Add(1)
					}
				}()
				started.Done()
				for {
					select {
					case <-stop:
						return
					default:
						cs.SetFlagState(&CachedFlagState{FlagID: "feature/1"})
						cs.GetFlagState("feature/1")
					}
				}
			})
		}
		started.Wait()
		cs.Close()
		close(stop)
		done.Wait()
		require.Nil(t, cs.GetFlagState("feature/1"), "closed cache should miss")
	}
	require.Zero(t, panics.Load(), "goroutines that panicked")
}
