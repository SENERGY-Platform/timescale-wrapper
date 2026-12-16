/*
 *    Copyright 2026 InfAI (CC SES)
 *
 *    Licensed under the Apache License, Version 2.0 (the "License");
 *    you may not use this file except in compliance with the License.
 *    You may obtain a copy of the License at
 *
 *        http://www.apache.org/licenses/LICENSE-2.0
 *
 *    Unless required by applicable law or agreed to in writing, software
 *    distributed under the License is distributed on an "AS IS" BASIS,
 *    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *    See the License for the specific language governing permissions and
 *    limitations under the License.
 */

package timescale

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fakeClock is the time of a balancer under test: it moves only when the test says so.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeRows is a result with rowCount rows of one int column.
type fakeRows struct {
	rowCount int
	pos      int
	err      error
	closed   bool
}

func (r *fakeRows) Close()                                       { r.closed = true }
func (r *fakeRows) Err() error                                   { return r.err }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) TypeMap() *pgtype.Map                         { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRows) Values() ([]any, error)                       { return []any{r.pos}, nil }
func (r *fakeRows) Next() bool {
	if r.closed || r.err != nil || r.pos >= r.rowCount {
		return false
	}
	r.pos++
	return true
}
func (r *fakeRows) Scan(dest ...any) error {
	*(dest[0].(*int)) = r.pos
	return nil
}

// fakePool answers every query with rows, or fails it with queryErr.
type fakePool struct {
	name      string
	queryErr  error
	rowCount  int
	rowsErr   error
	queries   atomic.Int64
	closed    atomic.Bool
	closedCh  chan struct{}
	closeOnce sync.Once
	lastRows  *fakeRows
}

func (p *fakePool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.queries.Add(1)
	if p.queryErr != nil {
		return nil, p.queryErr
	}
	p.lastRows = &fakeRows{rowCount: p.rowCount, err: p.rowsErr}
	return p.lastRows, nil
}

func (p *fakePool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	panic("the balancer builds QueryRow on Query")
}

func (p *fakePool) Close() {
	p.closed.Store(true)
	p.closeOnce.Do(func() { close(p.closeCh()) })
}

var fakePoolMu sync.Mutex

func (p *fakePool) closeCh() chan struct{} {
	fakePoolMu.Lock()
	defer fakePoolMu.Unlock()
	if p.closedCh == nil {
		p.closedCh = make(chan struct{})
	}
	return p.closedCh
}

// waitClosed waits for the Close that the balancer runs in its own goroutine.
func (p *fakePool) waitClosed(timeout time.Duration) bool {
	select {
	case <-p.closeCh():
		return true
	case <-time.After(timeout):
		return false
	}
}

// retryableError stands for any error pgconn guarantees to have happened before the query was sent.
type retryableError struct{}

func (retryableError) Error() string     { return "before sending" }
func (retryableError) SafeToRetry() bool { return true }

var connectErrorOnce = sync.OnceValue(func() error {
	pool, err := pgxpool.New(context.Background(), "postgres://u:p@127.0.0.1:1/db?connect_timeout=1")
	if err != nil {
		return err
	}
	defer pool.Close()
	_, err = pool.Exec(context.Background(), "SELECT 1")
	return err
})

// connectError is the error of a connection that could not be opened, produced the way pgx
// produces it: an attempt against a port nothing listens on. Built once, an attempt can take as
// long as its connect timeout.
func connectError(t *testing.T) error {
	t.Helper()
	err := connectErrorOnce()
	var connectErr *pgconn.ConnectError
	if !errors.As(err, &connectErr) {
		t.Fatalf("got %T %v, want a *pgconn.ConnectError", err, err)
	}
	return err
}

type balancerFixture struct {
	clock    *fakeClock
	fallback *fakePool
	pools    map[string]*fakePool
	lookup   func(context.Context, string) ([]string, error)
	bal      *balancer
	opened   []string
}

// newBalancerFixture builds a balancer over the named instances without a loop and without a
// database; Query hits the fakePool of the instance it picks.
func newBalancerFixture(t *testing.T, names ...string) *balancerFixture {
	t.Helper()
	f := &balancerFixture{clock: newFakeClock(), fallback: &fakePool{name: "fallback", rowCount: 1}, pools: map[string]*fakePool{}}
	for _, name := range names {
		f.pools[name] = &fakePool{name: name, rowCount: 1}
	}
	f.lookup = func(context.Context, string) ([]string, error) { return names, nil }
	f.bal = newBalancerWith("discovery.example", f.fallback,
		func(ctx context.Context, host string) ([]string, error) { return f.lookup(ctx, host) },
		func(ctx context.Context, addr string) (backendPool, error) {
			f.opened = append(f.opened, addr)
			pool, ok := f.pools[addr]
			if !ok {
				pool = &fakePool{name: addr, rowCount: 1}
				f.pools[addr] = pool
			}
			return pool, nil
		},
		f.clock.Now)
	f.bal.refresh(t.Context())
	return f
}

func (f *balancerFixture) backend(addr string) *backend {
	f.bal.mu.Lock()
	defer f.bal.mu.Unlock()
	for _, be := range f.bal.backends {
		if be.addr == addr {
			return be
		}
	}
	return nil
}

func (f *balancerFixture) addrs() []string {
	f.bal.mu.Lock()
	defer f.bal.mu.Unlock()
	var res []string
	for _, be := range f.bal.backends {
		res = append(res, be.addr)
	}
	return res
}

func (f *balancerFixture) inflight(addr string) int {
	f.bal.mu.Lock()
	defer f.bal.mu.Unlock()
	for _, be := range f.bal.backends {
		if be.addr == addr {
			return be.inflight
		}
	}
	return -1
}

func drain(t *testing.T, rows pgx.Rows) int {
	t.Helper()
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return n
}

func approx(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }

// --- selection ---

func TestPickBackendTakesTheLowestScore(t *testing.T) {
	now := newFakeClock().Now()
	a := &backend{addr: "a", latency: 0.1, stamp: now, inflight: 3}
	b := &backend{addr: "b", latency: 0.1, stamp: now, inflight: 1}
	c := &backend{addr: "c", latency: 0.5, stamp: now, inflight: 0}
	// scores: a 0.4, b 0.2, c 0.5
	if got := pickBackend([]*backend{a, b, c}, now, nil); got != b {
		t.Errorf("got %v, want b", got.addr)
	}
}

func TestPickBackendTieGoesToTheFirst(t *testing.T) {
	now := newFakeClock().Now()
	a := &backend{addr: "a", latency: 0.1, stamp: now}
	b := &backend{addr: "b", latency: 0.1, stamp: now}
	if got := pickBackend([]*backend{a, b}, now, nil); got != a {
		t.Errorf("got %v, want a", got.addr)
	}
}

func TestPickBackendSkipsDownAndSkipped(t *testing.T) {
	now := newFakeClock().Now()
	a := &backend{addr: "a", latency: 0.01, stamp: now, downUntil: now.Add(time.Second)}
	b := &backend{addr: "b", latency: 0.1, stamp: now}
	c := &backend{addr: "c", latency: 0.2, stamp: now}
	if got := pickBackend([]*backend{a, b, c}, now, nil); got != b {
		t.Errorf("got %v, want b (a is down)", got.addr)
	}
	if got := pickBackend([]*backend{a, b, c}, now, []*backend{b}); got != c {
		t.Errorf("got %v, want c (a is down, b is skipped)", got.addr)
	}
	if got := pickBackend([]*backend{a, b, c}, now.Add(2*time.Second), nil); got != a {
		t.Errorf("got %v, want a once its cooldown is over", got.addr)
	}
}

func TestPickBackendAllDownTakesTheLeastBusy(t *testing.T) {
	now := newFakeClock().Now()
	a := &backend{addr: "a", latency: 0.1, stamp: now, inflight: 4, downUntil: now.Add(time.Second)}
	b := &backend{addr: "b", latency: 9, stamp: now, inflight: 2, downUntil: now.Add(time.Second)}
	if got := pickBackend([]*backend{a, b}, now, nil); got != b {
		t.Errorf("got %v, want b, which has the fewest queries", got.addr)
	}
	if got := pickBackend([]*backend{a, b}, now, []*backend{a, b}); got != nil {
		t.Errorf("got %v with everything skipped, want nil", got.addr)
	}
}

func TestPickBackendEmpty(t *testing.T) {
	if got := pickBackend(nil, newFakeClock().Now(), nil); got != nil {
		t.Errorf("got %v, want nil", got.addr)
	}
}

// Without the reservation under the lock, all goroutines of a batch that starts at once see the
// same instance as the least busy.
func TestReserveSpreadsConcurrentQueries(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	var wg sync.WaitGroup
	for range 26 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if f.bal.reserve(nil) == nil {
				t.Error("no instance")
			}
		}()
	}
	wg.Wait()
	if a, b := f.inflight("a"), f.inflight("b"); a != 13 || b != 13 {
		t.Errorf("a has %v and b has %v queries, want 13 each", a, b)
	}
}

func TestSlowerInstanceGetsProportionallyFewerQueries(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	for addr, latency := range map[string]float64{"a": 0.2, "b": 0.1} {
		be := f.backend(addr)
		be.latency = latency
		be.stamp = f.clock.Now()
	}
	for range 30 {
		f.bal.reserve(nil)
	}
	a, b := f.inflight("a"), f.inflight("b")
	if a < 9 || a > 11 || a+b != 30 {
		t.Errorf("a (double latency) has %v and b has %v, want about 10 and 20", a, b)
	}
}

// --- latency average ---

func TestLatencyDecaysTowardsTheTarget(t *testing.T) {
	clock := newFakeClock()
	be := &backend{latency: 1, stamp: clock.Now()}
	if got := be.latencyAt(clock.Now(), 0.1); !approx(got, 1) {
		t.Errorf("got %v at age zero, want 1", got)
	}
	if got, want := be.latencyAt(clock.Now().Add(balancerLatencyDecay), 0.1), 0.1+0.9*math.Exp(-1); !approx(got, want) {
		t.Errorf("got %v after one time constant, want %v", got, want)
	}
	if got := be.latencyAt(clock.Now().Add(100*24*time.Hour), 0.1); !approx(got, 0.1) {
		t.Errorf("got %v after a long time, want the target 0.1", got)
	}
	if got := be.latencyAt(clock.Now().Add(-time.Hour), 0.1); !approx(got, 1) {
		t.Errorf("got %v for a clock that went backwards, want 1", got)
	}
	if got := be.latencyAt(clock.Now().Add(100*24*time.Hour), 5); !approx(got, 1) {
		t.Errorf("got %v below a slower target, want the stored 1", got)
	}
	if got := be.latencyAt(clock.Now().Add(100*24*time.Hour), 0); got != balancerMinLatency.Seconds() {
		t.Errorf("got %v for a target of zero, want the floor", got)
	}
}

// With no other instance there is nothing to decay towards, and the stored value stands.
func TestLatencyOfASingleInstanceDoesNotDecay(t *testing.T) {
	now := newFakeClock().Now()
	be := &backend{latency: 0.7, stamp: now.Add(-24 * time.Hour)}
	if target := peerLatency([]*backend{be}, be); target != 0.7 {
		t.Fatalf("got a target of %v, want its own average", target)
	}
	if got := be.score(now, peerLatency([]*backend{be}, be)); !approx(got, 0.7) {
		t.Errorf("got a score of %v, want 0.7", got)
	}
}

func TestPeerLatencyIsTheMeanOfTheOthers(t *testing.T) {
	a, b, c := &backend{latency: 0.1}, &backend{latency: 0.2}, &backend{latency: 0.6}
	if got := peerLatency([]*backend{a, b, c}, a); !approx(got, 0.4) {
		t.Errorf("got %v, want 0.4", got)
	}
}

// The instance measured longest ago must not take every query: with a decay towards zero, b below
// went from 0.1 to almost nothing and a got none of 25 queries.
func TestLongIdleInstanceIsNotAMagnet(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.backend("a").latency, f.backend("a").stamp = 0.05, f.clock.Now().Add(-5*time.Second)
	f.backend("b").latency, f.backend("b").stamp = 0.1, f.clock.Now().Add(-60*time.Second)
	for range 25 {
		f.bal.reserve(nil)
	}
	if a, b := f.inflight("a"), f.inflight("b"); a < 8 || a > 13 || a+b != 25 {
		t.Errorf("a got %v and b got %v of 25 queries, want a roughly even split", a, b)
	}
}

func TestRecentlyMeasuredSlowInstanceStaysAvoided(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.backend("a").latency, f.backend("a").stamp = 0.05, f.clock.Now().Add(-time.Second)
	f.backend("b").latency, f.backend("b").stamp = 5, f.clock.Now().Add(-time.Second)
	for range 25 {
		f.bal.reserve(nil)
	}
	// a is faster than b and does not drift towards it, so b stays out until a carries about
	// ninety queries.
	if a, b := f.inflight("a"), f.inflight("b"); b != 0 || a != 25 {
		t.Errorf("a got %v and b got %v of 25 queries, want all on a", a, b)
	}
}

func TestObserveTakesAPeakAtOnce(t *testing.T) {
	clock := newFakeClock()
	be := &backend{latency: 0.1, stamp: clock.Now()}
	be.observe(3*time.Second, clock.Now())
	if !approx(be.latency, 3) {
		t.Errorf("got %v, want the peak of 3", be.latency)
	}
}

func TestObserveBlendsByElapsedTime(t *testing.T) {
	clock := newFakeClock()
	be := &backend{latency: 1, stamp: clock.Now()}
	clock.Advance(balancerLatencyDecay)
	be.observe(100*time.Millisecond, clock.Now())
	w := math.Exp(-1)
	if want := w*1 + (1-w)*0.1; !approx(be.latency, want) {
		t.Errorf("got %v, want %v", be.latency, want)
	}
	if !be.stamp.Equal(clock.Now()) {
		t.Errorf("stamp not moved")
	}
}

func TestObserveHasNoSingularities(t *testing.T) {
	clock := newFakeClock()
	for name, step := range map[string]time.Duration{
		"same instant":  0,
		"backwards":     -time.Hour,
		"a year later":  365 * 24 * time.Hour,
		"huge interval": 1<<63 - 1,
	} {
		t.Run(name, func(t *testing.T) {
			be := &backend{latency: 0.5, stamp: clock.Now()}
			be.observe(100*time.Millisecond, clock.Now().Add(step))
			if math.IsNaN(be.latency) || math.IsInf(be.latency, 0) || be.latency <= 0 {
				t.Errorf("got %v", be.latency)
			}
			if score := be.score(clock.Now().Add(step), 0.05); math.IsNaN(score) || score <= 0 {
				t.Errorf("score %v", score)
			}
		})
	}
	be := &backend{latency: 0.5, stamp: clock.Now()}
	be.observe(0, clock.Now()) // an instant query must not take the average to zero
	be.observe(-time.Second, clock.Now().Add(time.Hour))
	if be.latency < balancerMinLatency.Seconds() {
		t.Errorf("got %v below the floor", be.latency)
	}
}

func TestNewInstanceStartsAtTheMeanOfTheOthers(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.backend("a").latency, f.backend("a").stamp = 0.2, f.clock.Now()
	f.backend("b").latency, f.backend("b").stamp = 0.4, f.clock.Now()
	f.lookup = func(context.Context, string) ([]string, error) { return []string{"a", "b", "c"}, nil }
	f.bal.refresh(t.Context())
	if got := f.backend("c").latency; !approx(got, 0.3) {
		t.Errorf("got %v, want 0.3", got)
	}
}

func TestFirstInstanceStartsAtTheInitialLatency(t *testing.T) {
	f := newBalancerFixture(t, "a")
	if got := f.backend("a").latency; !approx(got, balancerInitialLatency.Seconds()) {
		t.Errorf("got %v, want %v", got, balancerInitialLatency.Seconds())
	}
}

// --- Query ---

func TestRowsReleaseTheReservationOnClose(t *testing.T) {
	f := newBalancerFixture(t, "a")
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.inflight("a"); got != 1 {
		t.Fatalf("got %v running queries while the rows are open, want 1", got)
	}
	f.clock.Advance(2 * time.Second)
	rows.Close()
	rows.Close() // idempotent
	if got := f.inflight("a"); got != 0 {
		t.Errorf("got %v after Close, want 0", got)
	}
	if got := f.backend("a").latency; !approx(got, 2) {
		t.Errorf("got %v, want the duration of the query from reservation to release", got)
	}
}

func TestRowsReleaseTheReservationWhenExhausted(t *testing.T) {
	f := newBalancerFixture(t, "a")
	f.pools["a"].rowCount = 3
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	if n := drain(t, rows); n != 3 {
		t.Fatalf("got %v rows", n)
	}
	if got := f.inflight("a"); got != 0 {
		t.Errorf("got %v after the last row, want 0", got)
	}
	rows.Close()
	if got := f.inflight("a"); got != 0 {
		t.Errorf("got %v after Close, want 0: released twice", got)
	}
}

func TestFailedQueriesDoNotEnterTheAverage(t *testing.T) {
	f := newBalancerFixture(t, "a")
	f.pools["a"].rowsErr = errors.New("boom while reading")
	be := f.backend("a")
	before := be.latency
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Minute)
	rows.Close()
	if f.inflight("a") != 0 {
		t.Error("reservation leaked")
	}
	if be.latency != before {
		t.Errorf("average moved from %v to %v on a failed query", before, be.latency)
	}
}

func TestSQLErrorIsNotRetried(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	sqlErr := &pgconn.PgError{Code: "42P01", Message: "relation does not exist"}
	f.pools["a"].queryErr = sqlErr
	f.pools["b"].queryErr = sqlErr
	_, err := f.bal.Query(t.Context(), "select 1")
	if !errors.Is(err, sqlErr) && err != error(sqlErr) {
		t.Fatalf("got %v", err)
	}
	if n := f.pools["a"].queries.Load() + f.pools["b"].queries.Load(); n != 1 {
		t.Errorf("%v instances were asked, want 1", n)
	}
	if f.fallback.queries.Load() != 0 {
		t.Error("the fallback was asked")
	}
	if f.inflight("a")+f.inflight("b") != 0 {
		t.Error("reservation leaked")
	}
	if now := f.clock.Now(); now.Before(f.backend("a").downUntil) || now.Before(f.backend("b").downUntil) {
		t.Error("an SQL error marked an instance down")
	}
}

func TestConnectionErrorFailsOverAndMarksDown(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.pools["a"].queryErr = connectError(t)
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.pools["b"].queries.Load(); got != 1 {
		t.Errorf("b got %v queries, want 1", got)
	}
	if got := f.inflight("a"); got != 0 {
		t.Errorf("reservation on a leaked: %v", got)
	}
	if !f.clock.Now().Before(f.backend("a").downUntil) {
		t.Error("a is not marked down")
	}
	drain(t, rows)
	rows.Close()

	// down: the next queries do not touch a
	asked := f.pools["a"].queries.Load()
	for range 3 {
		rows, err := f.bal.Query(t.Context(), "select 1")
		if err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	if got := f.pools["a"].queries.Load(); got != asked {
		t.Errorf("a was asked %v more times while down", got-asked)
	}

	// after the cooldown a is tried again, and a success takes it back
	f.clock.Advance(balancerDownCooldown + time.Second)
	f.pools["a"].queryErr = nil
	f.backend("a").latency = 0.001
	f.backend("a").stamp = f.clock.Now()
	rows, err = f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if got := f.pools["a"].queries.Load(); got != asked+1 {
		t.Errorf("a was not tried after the cooldown")
	}
	if !f.backend("a").downUntil.IsZero() {
		t.Error("a is still marked down after a success")
	}
}

func TestSafeToRetryErrorFailsOver(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.pools["a"].queryErr = retryableError{}
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if f.pools["b"].queries.Load() != 1 {
		t.Error("b was not asked")
	}
}

func TestEveryInstanceIsTriedOnceThenTheFallback(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.pools["a"].queryErr = connectError(t)
	f.pools["b"].queryErr = connectError(t)
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if a, b, fb := f.pools["a"].queries.Load(), f.pools["b"].queries.Load(), f.fallback.queries.Load(); a != 1 || b != 1 || fb != 1 {
		t.Errorf("a %v, b %v, fallback %v queries, want 1 each", a, b, fb)
	}
	if f.inflight("a")+f.inflight("b") != 0 {
		t.Error("reservation leaked")
	}
}

func TestFallbackErrorIsReturnedLast(t *testing.T) {
	f := newBalancerFixture(t, "a")
	f.pools["a"].queryErr = connectError(t)
	want := errors.New("fallback is down too")
	f.fallback.queryErr = want
	if _, err := f.bal.Query(t.Context(), "select 1"); !errors.Is(err, want) {
		t.Errorf("got %v, want the error of the fallback", err)
	}
}

func TestNoInstanceUsesTheFallback(t *testing.T) {
	f := newBalancerFixture(t)
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if f.fallback.queries.Load() != 1 {
		t.Error("the fallback was not asked")
	}
}

func TestDoneContextIsNotRetried(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.pools["a"].queryErr = retryableError{} // what pgconn reports for a done context: safe to retry
	f.pools["b"].queryErr = retryableError{}
	if _, err := f.bal.Query(ctx, "select 1"); err == nil {
		t.Fatal("expected an error")
	}
	if n := f.pools["a"].queries.Load() + f.pools["b"].queries.Load(); n != 1 {
		t.Errorf("%v instances were asked, want 1", n)
	}
	if now := f.clock.Now(); now.Before(f.backend("a").downUntil) || now.Before(f.backend("b").downUntil) {
		t.Error("a cancelled query marked an instance down")
	}
}

func TestQueryRow(t *testing.T) {
	f := newBalancerFixture(t, "a")
	var got int
	if err := f.bal.QueryRow(t.Context(), "select 1").Scan(&got); err != nil || got != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
	if f.inflight("a") != 0 {
		t.Error("reservation leaked after Scan")
	}

	f.pools["a"].rowCount = 0
	if err := f.bal.QueryRow(t.Context(), "select 1").Scan(&got); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("got %v, want pgx.ErrNoRows", err)
	}
	if f.inflight("a") != 0 {
		t.Error("reservation leaked after an empty result")
	}

	want := errors.New("rows failed")
	f.pools["a"].rowCount = 1
	f.pools["a"].rowsErr = want
	if err := f.bal.QueryRow(t.Context(), "select 1").Scan(&got); !errors.Is(err, want) {
		t.Errorf("got %v, want the error of the rows", err)
	}
	if f.inflight("a") != 0 {
		t.Error("reservation leaked after a failed result")
	}

	f.pools["a"].queryErr = errors.New("query failed")
	if err := f.bal.QueryRow(t.Context(), "select 1").Scan(&got); err == nil || err.Error() != "query failed" {
		t.Errorf("got %v", err)
	}
}

// --- discovery ---

func TestReconcileAddsAndRemoves(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.lookup = func(context.Context, string) ([]string, error) { return []string{"b", "c", "c"}, nil }
	f.bal.refresh(t.Context())
	if got := f.addrs(); fmt.Sprint(got) != "[b c]" {
		t.Fatalf("got %v, want [b c]", got)
	}
	if !f.pools["a"].waitClosed(5 * time.Second) {
		t.Error("the pool of the removed instance was not closed")
	}
	if f.pools["b"].closed.Load() {
		t.Error("the pool of a kept instance was closed")
	}
	if fmt.Sprint(f.opened) != "[a b c]" {
		t.Errorf("opened %v, want each address once", f.opened)
	}
}

func TestRemovedInstanceClosesAfterItsLastQuery(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.backend("b").latency = 100 // a is picked
	f.backend("b").stamp = f.clock.Now()
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	f.lookup = func(context.Context, string) ([]string, error) { return []string{"b"}, nil }
	f.bal.refresh(t.Context())
	if f.pools["a"].waitClosed(20 * time.Millisecond) { // can only miss a wrong close, never fail a right one
		t.Fatal("the pool was closed under a running query")
	}
	// the removed instance takes no new query
	for range 3 {
		if be := f.bal.reserve(nil); be == nil || be.addr != "b" {
			t.Fatalf("got %v, want b", be)
		}
	}
	rows.Close()
	if !f.pools["a"].waitClosed(5 * time.Second) {
		t.Error("the pool was not closed after the last query released it")
	}
}

func TestNotFoundEmptiesTheList(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.lookup = func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "discovery.example", IsNotFound: true}
	}
	f.bal.refresh(t.Context())
	if got := f.addrs(); len(got) != 0 {
		t.Errorf("got %v, want none", got)
	}
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if f.fallback.queries.Load() != 1 {
		t.Error("reads did not go to the fallback")
	}
}

func TestOtherLookupErrorKeepsTheList(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.lookup = func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{Err: "server misbehaving", Name: "discovery.example", IsTemporary: true}
	}
	f.bal.refresh(t.Context())
	if got := f.addrs(); fmt.Sprint(got) != "[a b]" {
		t.Errorf("got %v, want [a b]", got)
	}
	f.lookup = func(context.Context, string) ([]string, error) { return nil, errors.New("something else") }
	f.bal.refresh(t.Context())
	if got := f.addrs(); fmt.Sprint(got) != "[a b]" {
		t.Errorf("got %v, want [a b]", got)
	}
}

func TestFailedFirstLookupStartsEmptyAndRecovers(t *testing.T) {
	f := newBalancerFixture(t)
	f.lookup = func(context.Context, string) ([]string, error) { return nil, errors.New("dns down") }
	f.bal.refresh(t.Context())
	if len(f.addrs()) != 0 {
		t.Fatal("expected no instance")
	}
	f.lookup = func(context.Context, string) ([]string, error) { return []string{"a"}, nil }
	f.bal.refresh(t.Context())
	if got := f.addrs(); fmt.Sprint(got) != "[a]" {
		t.Errorf("got %v, want [a]", got)
	}
}

func TestOpenFailureSkipsTheAddressAndRetriesLater(t *testing.T) {
	f := newBalancerFixture(t)
	fail := true
	open := f.bal.open
	f.bal.open = func(ctx context.Context, addr string) (backendPool, error) {
		if fail {
			return nil, errors.New("cannot open")
		}
		return open(ctx, addr)
	}
	f.lookup = func(context.Context, string) ([]string, error) { return []string{"a"}, nil }
	f.bal.refresh(t.Context())
	if len(f.addrs()) != 0 {
		t.Fatal("got an instance without a pool")
	}
	fail = false
	f.bal.refresh(t.Context())
	if got := f.addrs(); fmt.Sprint(got) != "[a]" {
		t.Errorf("got %v, want [a]", got)
	}
}

func TestShutdownClosesEveryPool(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.backend("a").latency = 100
	f.backend("a").stamp = f.clock.Now()
	rows, err := f.bal.Query(t.Context(), "select 1") // runs on b
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	f.lookup = func(context.Context, string) ([]string, error) { return []string{"a"}, nil }
	f.bal.refresh(t.Context()) // b leaves, with a query still running
	f.bal.shutdown()
	if !f.pools["a"].closed.Load() || !f.pools["b"].closed.Load() {
		t.Errorf("a closed: %v, b closed: %v", f.pools["a"].closed.Load(), f.pools["b"].closed.Load())
	}
}

func TestDialHost(t *testing.T) {
	for in, want := range map[string]string{"10.0.0.1": "10.0.0.1", "fd00::1": "[fd00::1]", "[fd00::1]": "[fd00::1]", "db.example": "db.example"} {
		if got := dialHost(in); got != want {
			t.Errorf("dialHost(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestDescribeConnectionErrorLeavesOutTheUser(t *testing.T) {
	err := connectError(t)
	got := describeConnectionError(fmt.Errorf("wrapped: %w", err))
	if got == "" || strings.Contains(got, "user=u") || strings.Contains(got, "database=db") {
		t.Errorf("got %q", got)
	}
}

// --- errors after the query was sent ---

func TestConnectionLevelError(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"unexpected EOF":       {io.ErrUnexpectedEOF, true},
		"EOF":                  {io.EOF, true},
		"network error":        {&net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, true},
		"wrapped network":      {fmt.Errorf("failed to receive message: %w", &net.OpError{Op: "read", Err: errors.New("reset")}), true},
		"connect error":        {connectErrorOnce(), true},
		"connection exception": {&pgconn.PgError{Code: "08006"}, true},
		"admin shutdown":       {&pgconn.PgError{Code: "57P01"}, true},
		"crash shutdown":       {&pgconn.PgError{Code: "57P02"}, true},
		"cannot connect now":   {&pgconn.PgError{Code: "57P03"}, true},
		"missing relation":     {&pgconn.PgError{Code: "42P01"}, false},
		"query canceled":       {&pgconn.PgError{Code: "57014"}, false},
		"plain error":          {errors.New("boom"), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := connectionLevelError(tc.err); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func rowsErrorMarksDown(t *testing.T, ctx context.Context, rowsErr error) (down bool, f *balancerFixture) {
	t.Helper()
	f = newBalancerFixture(t, "a")
	f.pools["a"].rowsErr = rowsErr
	rows, err := f.bal.Query(ctx, "select 1")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if f.inflight("a") != 0 {
		t.Error("reservation leaked")
	}
	return f.clock.Now().Before(f.backend("a").downUntil), f
}

func TestErrorWhileReadingRowsMarksTheInstanceDown(t *testing.T) {
	for name, rowsErr := range map[string]error{
		"unexpected EOF": io.ErrUnexpectedEOF,
		"server restart": &pgconn.PgError{Code: "57P01"},
	} {
		t.Run(name, func(t *testing.T) {
			if down, _ := rowsErrorMarksDown(t, t.Context(), rowsErr); !down {
				t.Error("the instance is not marked down")
			}
		})
	}
}

func TestSQLErrorWhileReadingRowsDoesNotMarkDown(t *testing.T) {
	if down, _ := rowsErrorMarksDown(t, t.Context(), &pgconn.PgError{Code: "22012", Message: "division by zero"}); down {
		t.Error("an SQL error marked the instance down")
	}
}

func TestCancelledContextWhileReadingRowsDoesNotMarkDown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	f := newBalancerFixture(t, "a")
	f.pools["a"].rowsErr = context.Canceled
	rows, err := f.bal.Query(ctx, "select 1")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	rows.Close()
	if f.clock.Now().Before(f.backend("a").downUntil) {
		t.Error("a cancelled query marked the instance down")
	}
	// a deadline of the caller is a net.Error as well
	ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	f.pools["a"].rowsErr = context.DeadlineExceeded
	rows, err = f.bal.Query(ctx, "select 1")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if f.clock.Now().Before(f.backend("a").downUntil) {
		t.Error("an expired deadline of the caller marked the instance down")
	}
}

// --- a late success after the mark ---

func TestQueryStartedBeforeTheMarkDoesNotClearIt(t *testing.T) {
	f := newBalancerFixture(t, "a", "b")
	f.backend("b").latency, f.backend("b").stamp = 100, f.clock.Now() // a is picked
	rows, err := f.bal.Query(t.Context(), "select 1")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Second)
	f.bal.markDown(f.backend("a"), errors.New("another query found it dead"))
	f.clock.Advance(time.Second)
	rows.Close() // succeeds, but it started on a connection from before
	if !f.clock.Now().Before(f.backend("a").downUntil) {
		t.Error("a query that started before the mark ended it")
	}
}
