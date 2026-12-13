package acquire

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/skaphos/berth/pkg/client"
)

func newTestRenewer(t *testing.T, lc LeaseClient) (*Renewer, *State) {
	t.Helper()
	cfg := &Config{
		LeaseName:    "checkout",
		PodNamespace: "prod",
		PodName:      "checkout-x",
		PodUID:       "8c21b044-49ae-4db6-9fe3-530fb06cb5ea",
		Mode:         ModeRuntimeSingleton,
		Enforce:      EnforceProbe,
		TTL:          30 * time.Second,
		APIServer:    "https://berth.example",
	}
	cfg.ApplyDefaults()
	state := NewState(t.TempDir())
	return NewRenewer(cfg, lc, state, testLogger()), state
}

// newHangingRenewer builds a Renewer whose lease calls never return, with
// a short heartbeat so the per-tick bound is observable in test time.
func newHangingRenewer(t *testing.T, heartbeat time.Duration) (*Renewer, *State, *hangingClient) {
	t.Helper()
	hc := newHangingClient()
	r, state := newTestRenewer(t, hc)
	r.cfg.HeartbeatInterval = heartbeat
	return r, state, hc
}

// runBounded runs fn and reports whether it returned before limit. It
// leaks the goroutine on timeout rather than blocking the suite forever —
// which is the pre-fix behavior this guards against.
func runBounded(t *testing.T, limit time.Duration, fn func()) bool {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
		return true
	case <-time.After(limit):
		return false
	}
}

func TestTickHeldBoundsHungRenewAndEnforcesPastExpiry(t *testing.T) {
	const heartbeat = 50 * time.Millisecond
	r, state, hc := newHangingRenewer(t, heartbeat)
	r.held = true
	// The lease already expired, so enforce before attempting another RPC.
	r.expiresAt = time.Now().Add(-time.Second)
	if err := state.MarkHealthy(); err != nil {
		t.Fatalf("MarkHealthy: %v", err)
	}

	// Background(), never canceled: pre-fix, Renew parks here forever.
	if !runBounded(t, 5*time.Second, func() { r.tickHeld(context.Background()) }) {
		t.Fatal("tickHeld did not return: a hung renew wedged the loop (issue #97)")
	}

	if hc.callCount() != 0 {
		t.Errorf("renew calls = %d, want 0 for an expired lease", hc.callCount())
	}
	if r.held {
		t.Error("a renew hung past lease expiry must mark the lease lost")
	}
	if state.IsHealthy() {
		t.Error("a renew hung past lease expiry must gate the main container")
	}
}

func TestTickHeldHungRenewWithinTTLKeepsContainerRunning(t *testing.T) {
	const heartbeat = 50 * time.Millisecond
	r, state, _ := newHangingRenewer(t, heartbeat)
	r.held = true
	// Still comfortably inside the lease: a timed-out renew is transient,
	// so the container keeps running until the expiry actually passes.
	r.expiresAt = time.Now().Add(time.Minute)
	if err := state.MarkHealthy(); err != nil {
		t.Fatalf("MarkHealthy: %v", err)
	}

	if !runBounded(t, 5*time.Second, func() { r.tickHeld(context.Background()) }) {
		t.Fatal("tickHeld did not return within the heartbeat bound")
	}

	if !r.held {
		t.Error("a timed-out renew inside the TTL must not drop the lease")
	}
	if !state.IsHealthy() {
		t.Error("a timed-out renew inside the TTL must not gate the container")
	}
}

func TestTickReacquireBoundsHungAcquire(t *testing.T) {
	const heartbeat = 50 * time.Millisecond
	r, _, hc := newHangingRenewer(t, heartbeat)
	r.held = false

	if !runBounded(t, 5*time.Second, func() { r.tickReacquire(context.Background()) }) {
		t.Fatal("tickReacquire did not return: a hung acquire wedged the loop")
	}

	if hc.callCount() != 1 {
		t.Errorf("acquire calls = %d, want 1", hc.callCount())
	}
	if r.held {
		t.Error("a hung acquire must not be read as a won lease")
	}
}

// The loop must keep ticking through hung calls — one stall cannot stop
// the sidecar from ever re-evaluating enforcement.
func TestRunKeepsTickingThroughHungCalls(t *testing.T) {
	const heartbeat = 30 * time.Millisecond
	r, _, hc := newHangingRenewer(t, heartbeat)
	r.cfg.ReleaseOnShutdown = new(bool) // false: shutdown must not block on a hung Release

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.Run(ctx)
	}()

	// Wait for three separate calls to start; pre-fix the first one never
	// returns, so the second tick never issues a call.
	for i := 0; i < 3; i++ {
		select {
		case <-hc.inCall:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d lease calls started; the loop stopped ticking", hc.callCount())
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after context cancel")
	}
}

func TestTickHeldRenewSuccessKeepsHealthy(t *testing.T) {
	fc := &fakeClient{
		renewFn: func(string, int32) (acquireResult, error) { return acquired(9, 30*time.Second), nil },
	}
	r, state := newTestRenewer(t, fc)
	r.held = true
	r.token = 8

	r.tickHeld(context.Background())

	if !r.held {
		t.Error("should remain held on successful renew")
	}
	if r.token != 9 {
		t.Errorf("token = %d, want updated to 9", r.token)
	}
	if !state.IsHealthy() {
		t.Error("renew success should keep the marker healthy")
	}
}

func TestTickHeldConflictEnforces(t *testing.T) {
	fc := &fakeClient{
		renewFn: func(string, int32) (acquireResult, error) { return acquireResult{}, client.ErrConflict },
	}
	r, state := newTestRenewer(t, fc)
	r.held = true
	_ = state.MarkHealthy()

	r.tickHeld(context.Background())

	if r.held {
		t.Error("conflict should mark lease lost")
	}
	if state.IsHealthy() {
		t.Error("conflict should gate the main container (remove marker)")
	}
}

func TestTickHeldHeldByOtherEnforces(t *testing.T) {
	fc := &fakeClient{
		renewFn: func(string, int32) (acquireResult, error) { return heldByOther("rival"), nil },
	}
	r, state := newTestRenewer(t, fc)
	r.held = true
	_ = state.MarkHealthy()

	r.tickHeld(context.Background())

	if r.held || state.IsHealthy() {
		t.Error("a renew reporting another holder should gate the container")
	}
}

func TestTickHeldTransientWithinTTLKeepsRunning(t *testing.T) {
	fc := &fakeClient{
		renewFn: func(string, int32) (acquireResult, error) { return acquireResult{}, errors.New("network blip") },
	}
	r, state := newTestRenewer(t, fc)
	r.held = true
	_ = state.MarkHealthy()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.expiresAt = now.Add(10 * time.Second) // still within TTL

	r.tickHeld(context.Background())

	if !r.held {
		t.Error("a transient renew error within TTL must not give up the lease")
	}
	if !state.IsHealthy() {
		t.Error("a transient renew error within TTL must not gate the container")
	}
}

// TestTickHeldTransientPastExpiryEnforces is the SKA-436 failover-after-
// expiry guarantee: once we can no longer confirm the lease past its known
// expiry, we must stop the main container rather than risk split-brain.
func TestTickHeldTransientPastExpiryEnforces(t *testing.T) {
	fc := &fakeClient{
		renewFn: func(string, int32) (acquireResult, error) { return acquireResult{}, errors.New("api unreachable") },
	}
	r, state := newTestRenewer(t, fc)
	r.held = true
	_ = state.MarkHealthy()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.expiresAt = now.Add(-time.Second) // already expired

	r.tickHeld(context.Background())

	if r.held {
		t.Error("past expiry with failing renew must mark the lease lost")
	}
	if state.IsHealthy() {
		t.Error("past expiry with failing renew must gate the main container")
	}
}

func TestTickReacquireRestoresContainer(t *testing.T) {
	fc := &fakeClient{
		acquireFn: func(string) (acquireResult, error) { return acquired(13, 30*time.Second), nil },
	}
	r, state := newTestRenewer(t, fc)
	r.held = false
	_ = state.MarkUnhealthy()

	r.tickReacquire(context.Background())

	if !r.held {
		t.Error("successful reacquire should set held")
	}
	if r.token != 13 {
		t.Errorf("token = %d, want 13", r.token)
	}
	if !state.IsHealthy() {
		t.Error("reacquire should restore the health marker")
	}
	if tok, err := state.ReadToken(); err != nil || tok != 13 {
		t.Errorf("reacquire should persist token; got %d (%v)", tok, err)
	}
}

func TestTickReacquireStillHeldByOtherStaysGated(t *testing.T) {
	fc := &fakeClient{
		acquireFn: func(string) (acquireResult, error) { return heldByOther("rival"), nil },
	}
	r, state := newTestRenewer(t, fc)
	r.held = false
	_ = state.MarkUnhealthy()

	r.tickReacquire(context.Background())

	if r.held {
		t.Error("should stay not-held while another holder owns the lease")
	}
	if state.IsHealthy() {
		t.Error("should stay gated while waiting to reacquire")
	}
}

func TestShutdownReleasesWhenConfigured(t *testing.T) {
	fc := &fakeClient{}
	r, _ := newTestRenewer(t, fc)
	r.held = true
	r.token = 5

	r.shutdown()

	if fc.releaseCalls != 1 {
		t.Fatalf("release calls = %d, want 1", fc.releaseCalls)
	}
	if fc.lastRelease.token != 5 {
		t.Errorf("released token = %d, want 5", fc.lastRelease.token)
	}
}

func TestShutdownSkipsReleaseWhenDisabled(t *testing.T) {
	fc := &fakeClient{}
	r, _ := newTestRenewer(t, fc)
	no := false
	r.cfg.ReleaseOnShutdown = &no
	r.held = true

	r.shutdown()

	if fc.releaseCalls != 0 {
		t.Errorf("release calls = %d, want 0 when release-on-shutdown is false", fc.releaseCalls)
	}
}

func TestShutdownSkipsReleaseWhenNotHeld(t *testing.T) {
	fc := &fakeClient{}
	r, _ := newTestRenewer(t, fc)
	r.held = false

	r.shutdown()

	if fc.releaseCalls != 0 {
		t.Errorf("release calls = %d, want 0 when not held", fc.releaseCalls)
	}
}

func TestLoadHandoffFromState(t *testing.T) {
	fc := &fakeClient{}
	r, state := newTestRenewer(t, fc)
	if err := state.WriteAcquired(r.cfg.Holder(), 11); err != nil {
		t.Fatal(err)
	}

	r.loadHandoff()

	if !r.held || r.holder != r.cfg.Holder() || r.token != 11 {
		t.Errorf("loadHandoff = {held:%v holder:%q token:%d}, want the persisted handoff", r.held, r.holder, r.token)
	}
}

func TestLoadHandoffFallbackWhenStateMissing(t *testing.T) {
	fc := &fakeClient{}
	r, _ := newTestRenewer(t, fc)

	r.loadHandoff()

	if r.held {
		t.Error("missing handoff state should start not-held")
	}
	if r.holder != r.cfg.Holder() {
		t.Errorf("fallback holder = %q, want derived default %q", r.holder, r.cfg.Holder())
	}
}

// TestRunRenewsAndReleasesOnCancel drives the full loop with a fast
// heartbeat: it should renew at least once and release on context cancel.
func TestRunRenewsAndReleasesOnCancel(t *testing.T) {
	synctest.Test(t, testRunRenewsAndReleasesOnCancel)
}

func testRunRenewsAndReleasesOnCancel(t *testing.T) {
	renewed := make(chan struct{}, 1)
	fc := &fakeClient{
		renewFn: func(string, int32) (acquireResult, error) {
			select {
			case renewed <- struct{}{}:
			default:
			}
			return acquired(3, 30*time.Second), nil
		},
	}
	r, state := newTestRenewer(t, fc)
	r.cfg.HeartbeatInterval = 2 * time.Millisecond
	if err := state.WriteAcquired(r.cfg.Holder(), 1); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	// Observe an actual renewal before cancelling; a fixed sleep races the
	// scheduler on loaded race-test and container-build runners.
	select {
	case <-renewed:
	case err := <-done:
		t.Fatalf("Run returned before renewal: %v", err)
	case <-time.After(time.Second):
		t.Fatal("Run did not renew")
	}
	// Wait for the response to be processed before cancelling its context.
	synctest.Wait()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil on graceful shutdown", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return after context cancel")
	}

	if fc.renewCalls == 0 {
		t.Error("expected at least one renew during Run")
	}
	if fc.releaseCalls != 1 {
		t.Errorf("release calls = %d, want 1 on graceful shutdown", fc.releaseCalls)
	}
}

func TestRenewerRejectsForeignHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, holder string
		token        int32
	}{
		{"legacy format", "prod/pod:checkout-x", 7},
		{"other incarnation", "prod/pod:checkout-x:uid:other", 7},
		{"invalid token", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeClient{}
			r, state := newTestRenewer(t, fc)
			holder := tc.holder
			if holder == "" {
				holder = r.cfg.Holder()
			}
			if err := state.WriteAcquired(holder, tc.token); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := r.Run(ctx); err != nil {
				t.Fatal(err)
			}
			if r.held || r.holder != r.cfg.Holder() || r.token != 0 {
				t.Fatal("foreign handoff adopted")
			}
			if state.IsHealthy() {
				t.Fatal("invalid handoff left the workload gate open")
			}
			if fc.renewCalls != 0 || fc.releaseCalls != 0 {
				t.Fatal("old handoff was renewed or released")
			}
			fc.acquireFn = func(holder string) (acquireResult, error) {
				if holder != r.cfg.Holder() {
					t.Fatal("reacquired foreign holder")
				}
				return heldByOther("old"), nil
			}
			r.tickReacquire(context.Background())
			if fc.acquireCalls != 1 {
				t.Fatal("current holder not used for reacquisition")
			}
		})
	}
}

func TestRenewerPreservesExactExplicitHolder(t *testing.T) {
	fc := &fakeClient{}
	r, state := newTestRenewer(t, fc)
	r.cfg.HolderIdentity = " explicit holder "
	if err := state.WriteAcquired(r.cfg.Holder(), 11); err != nil {
		t.Fatal(err)
	}
	r.loadHandoff()
	if !r.held || r.holder != r.cfg.Holder() || r.token != 11 {
		t.Fatal("exact explicit holder was normalized")
	}
	r.shutdown()
	if fc.lastRelease.holder != r.cfg.Holder() || fc.lastRelease.token != 11 {
		t.Fatal("shutdown changed holder or epoch")
	}
}

// TestRunRetriesFailedRenewBeforeExpiryAtHalfTTL pins the boundary Validate
// accepts: heartbeat = ttl/2. A renewal at t0 confirms the lease until
// t0+ttl; if the next renewal (t0+ttl/2) fails, the regular cadence would
// retry exactly at the local expiry deadline, where tickHeld can only
// enforce. The retry must land while the lease is still live instead.
func TestRunRetriesFailedRenewBeforeExpiryAtHalfTTL(t *testing.T) {
	synctest.Test(t, testRunRetriesFailedRenewBeforeExpiryAtHalfTTL)
}

func testRunRetriesFailedRenewBeforeExpiryAtHalfTTL(t *testing.T) {
	const ttl = 30 * time.Second
	start := time.Now()
	var calls []time.Duration
	fc := &fakeClient{
		renewFn: func(string, int32) (acquireResult, error) {
			calls = append(calls, time.Since(start))
			if len(calls) == 2 {
				return acquireResult{}, errors.New("network blip")
			}
			return acquired(3, ttl), nil
		},
	}
	r, state := newTestRenewer(t, fc)
	r.cfg.TTL = ttl
	r.cfg.HeartbeatInterval = ttl / 2
	if err := r.cfg.Validate(); err != nil {
		t.Fatalf("heartbeat = ttl/2 must be a valid config: %v", err)
	}
	if err := state.WriteAcquired(r.cfg.Holder(), 1); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	// Past the first lease's local expiry (t0+30s) with margin.
	time.Sleep(40 * time.Second)
	synctest.Wait()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v, want nil on graceful shutdown", err)
	}

	if len(calls) < 3 {
		t.Fatalf("renew calls = %d at %v, want a retry after the failed renewal", len(calls), calls)
	}
	if retry := calls[2]; retry >= ttl {
		t.Fatalf("retry after the failed renewal ran at %v, want before the local expiry at %v", retry, ttl)
	}
	if !r.held {
		t.Error("a single failed renewal at heartbeat = ttl/2 must not lose the lease")
	}
}

func TestRetryIntervalAfterTransientFailure(t *testing.T) {
	r, _ := newTestRenewer(t, &fakeClient{})
	r.cfg.HeartbeatInterval = 15 * time.Second
	now := time.Now()
	r.now = func() time.Time { return now }

	cases := []struct {
		name      string
		remaining time.Duration
		want      time.Duration
	}{
		{"midpoint when it precedes the next heartbeat", 15 * time.Second, 7500 * time.Millisecond},
		{"regular heartbeat when the lease outlives two of them", 40 * time.Second, 15 * time.Second},
		{"regular heartbeat when the midpoint is below the floor", time.Second, 15 * time.Second},
		{"regular heartbeat when already expired", -time.Second, 15 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r.expiresAt = now.Add(tc.remaining)
			if got := r.retryInterval(); got != tc.want {
				t.Errorf("retryInterval() with %v remaining = %v, want %v", tc.remaining, got, tc.want)
			}
		})
	}
}
