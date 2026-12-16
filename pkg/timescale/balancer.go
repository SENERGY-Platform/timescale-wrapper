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
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SENERGY-Platform/timescale-wrapper/pkg/configuration"
	"github.com/SENERGY-Platform/timescale-wrapper/pkg/log"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// balancerLookupInterval is how often the discovery host is resolved again. CoreDNS may serve
	// an answer for up to 30 s on top, which the down marking and the retry in Query bridge.
	balancerLookupInterval = 10 * time.Second
	// balancerLookupTimeout bounds one lookup so that a stuck resolver does not hold the loop.
	balancerLookupTimeout = 5 * time.Second
	// balancerDownCooldown is how long an instance that refused a connection is skipped. Long
	// enough not to send every query into a connect timeout, short enough to take an instance
	// back soon after it restarted.
	balancerDownCooldown = 10 * time.Second
	// balancerConnectTimeout bounds opening a connection to an instance, so that a dead address
	// does not hang on the TCP timeout of the operating system.
	balancerConnectTimeout = 5 * time.Second
	// balancerLatencyDecay is the time constant of the latency average: a measurement counts
	// for 1/e of its weight after this long.
	balancerLatencyDecay = 10 * time.Second
	// balancerInitialLatency is the average of the first instance, when there is no other to take
	// the mean of.
	balancerInitialLatency = 100 * time.Millisecond
	// balancerMinLatency keeps the average above zero: with an average of zero the score is zero
	// whatever the load, and an instance with a hundred queries running would look idle.
	balancerMinLatency = time.Microsecond
)

// reader is what the code that only reads needs from a database connection: a *pgxpool.Pool, or
// the balancer over several of them.
type reader interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// backendPool is a reader that can be closed, which is what the balancer needs of the pool of one
// instance. *pgxpool.Pool is the implementation; tests put a fake in its place.
type backendPool interface {
	reader
	Close()
}

// backend is one database instance. Everything below addr and pool belongs to balancer.mu.
type backend struct {
	addr string
	pool backendPool

	// inflight counts the queries that reserved this instance and have not released it yet.
	inflight int
	// latency is the average duration of a query in seconds, as of stamp. It is not decayed
	// here; see latencyAt.
	latency float64
	stamp   time.Time
	// downUntil is when an instance that refused a connection is tried again. The zero value is
	// "not down".
	downUntil time.Time
	// downSince is when the mark in downUntil was last set. A query that started before it
	// says nothing about whether the instance is back, see release.
	downSince time.Time
	// removed marks an instance that is no longer in the DNS answer: it takes no new queries and
	// its pool closes once the last one has released it.
	removed bool
}

// latencyAt is the average duration with the age of the last measurement taken into account:
// a value above target, the mean average of the other instances, decays towards it with
// balancerLatencyDecay.
// With no other instance there is nothing to compare with and the stored value stands.
//
// Without a decay an instance that once had a slow query would keep its peak for good. The peak
// is taken over immediately (see observe), so a slow instance is avoided at once and then gets
// no queries that could show it has recovered, as long as the other one is not as slow. Letting
// the value of an idle instance fall towards the others lets it get a query again, and that
// query replaces the stale value (the weight of the old average is then close to zero).
//
// Towards the others and not towards zero: with zero the instance measured longest ago always
// has the lowest score, whatever it measured, and takes every query until it is measured again.
// Towards the others it can at most come level with them, so an instance that is slower than the
// rest, and measured recently, stays avoided, and one that is not is shared evenly.
//
// Only downwards: the decay exists so that a slow value can recover. A value below target is
// left as it is, otherwise a slow neighbour would pull a fast instance up between two of its
// measurements and push queries onto the slow one.
func (be *backend) latencyAt(now time.Time, target float64) float64 {
	if be.latency <= target {
		return math.Max(be.latency, balancerMinLatency.Seconds())
	}
	age := now.Sub(be.stamp).Seconds()
	if age < 0 {
		age = 0
	}
	value := target + (be.latency-target)*math.Exp(-age/balancerLatencyDecay.Seconds())
	return math.Max(value, balancerMinLatency.Seconds())
}

// peerLatency is the mean of the stored averages of the other backends in the list, which
// latencyAt decays towards; the average of be itself when there is no other.
func peerLatency(backends []*backend, be *backend) float64 {
	sum, n := 0.0, 0
	for _, other := range backends {
		if other != be {
			sum += other.latency
			n++
		}
	}
	if n == 0 {
		return be.latency
	}
	return sum / float64(n)
}

// score is the cost of sending the next query here: the queries already running, plus the new
// one, times how long a query takes on this instance ("peak EWMA"). An instance that is busy or
// slow, for whatever reason, costs more. target is passed on to latencyAt.
func (be *backend) score(now time.Time, target float64) float64 {
	return float64(be.inflight+1) * be.latencyAt(now, target)
}

// observe takes the duration of a finished query into the average.
//
// The weight of the old average is exp(-dt/tau) with dt the time since the last measurement, not
// a fixed factor: how much a measurement counts then does not depend on how many queries happen
// to finish in a second. dt is zero for a measurement at the very instant of the last one, which
// leaves the average as it is rather than dividing by anything; a clock that went backwards is
// treated as dt zero.
//
// A measurement above the average replaces it, so that an instance that suddenly slows down is
// avoided at once; recovery goes through the decay.
func (be *backend) observe(d time.Duration, now time.Time) {
	seconds := math.Max(d.Seconds(), balancerMinLatency.Seconds())
	dt := now.Sub(be.stamp).Seconds()
	if dt < 0 {
		dt = 0
	}
	if seconds > be.latency {
		be.latency = seconds
	} else {
		w := math.Exp(-dt / balancerLatencyDecay.Seconds())
		be.latency = w*be.latency + (1-w)*seconds
	}
	be.stamp = now
}

// pickBackend returns the instance with the lowest score that is not in skip, and not down. With
// every candidate down it is the one with the fewest queries running: trying a down instance is
// better than failing a query that nothing else can answer. Ties go to the first in the list.
// Nil when nothing is left.
//
// It reads and does not reserve; the caller holds the lock and increments the counter in the
// same critical section, otherwise concurrent callers would all see the same instance as the
// least busy.
func pickBackend(backends []*backend, now time.Time, skip []*backend) *backend {
	var best, bestDown *backend
	var bestScore float64
	for _, be := range backends {
		if slices.Contains(skip, be) {
			continue
		}
		if now.Before(be.downUntil) {
			if bestDown == nil || be.inflight < bestDown.inflight {
				bestDown = be
			}
			continue
		}
		if score := be.score(now, peerLatency(backends, be)); best == nil || score < bestScore {
			best, bestScore = be, score
		}
	}
	if best != nil {
		return best
	}
	return bestDown
}

// balancer is a reader that sends every query to the least busy of the database instances behind
// a DNS name, and falls back to another reader when there is none.
//
// The instances come from resolving host, typically a headless service whose answer is the
// address of every pod. Each gets its own pool, so the balancer decides per query where it runs;
// a service in front of the instances would decide per connection, and a connection lives for up
// to an hour. A dual-stack headless service answers with an IPv4 and an IPv6 address per pod, which
// would make two instances of one pod; the clusters this runs in are single-stack.
type balancer struct {
	host     string
	fallback reader
	// lookup resolves host to addresses and open builds the pool of one address; both are
	// fields so that tests can stand in for DNS and for the database.
	lookup func(ctx context.Context, host string) ([]string, error)
	open   func(ctx context.Context, addr string) (backendPool, error)
	now    func() time.Time

	mu       sync.Mutex
	backends []*backend
	// draining holds the removed instances that still have queries running, so that shutdown
	// can close them too.
	draining map[*backend]struct{}
}

// newBalancer resolves the discovery host once, in the caller, and starts the loop that keeps the
// list current until ctx ends. A failed first lookup is not an error: the balancer starts with no
// instance, reads go to fallback, and the loop picks the instances up when DNS answers.
func newBalancer(ctx context.Context, wg *sync.WaitGroup, config configuration.Config, fallback reader) *balancer {
	user := cmp.Or(config.PostgresReadUser, config.PostgresUser)
	pw := cmp.Or(config.PostgresReadPw, config.PostgresPw)
	b := newBalancerWith(config.PostgresReadDiscoveryHost, fallback,
		func(ctx context.Context, host string) ([]string, error) {
			return net.DefaultResolver.LookupHost(ctx, host)
		},
		func(ctx context.Context, addr string) (backendPool, error) {
			pool, err := openPool(ctx, config, dialHost(addr), user, pw, balancerConnectTimeout)
			if err != nil {
				return nil, err // not pool: a nil *pgxpool.Pool in the interface would not be nil
			}
			return pool, nil
		},
		time.Now)
	b.refresh(ctx)

	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(balancerLookupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				b.shutdown()
				return
			case <-ticker.C:
				b.refresh(ctx)
			}
		}
	}()
	return b
}

func newBalancerWith(host string, fallback reader,
	lookup func(ctx context.Context, host string) ([]string, error),
	open func(ctx context.Context, addr string) (backendPool, error),
	now func() time.Time) *balancer {
	return &balancer{host: host, fallback: fallback, lookup: lookup, open: open, now: now, draining: map[*backend]struct{}{}}
}

// dialHost brackets an IPv6 address, which the connection URL needs.
func dialHost(addr string) string {
	if strings.Contains(addr, ":") && !strings.HasPrefix(addr, "[") {
		return "[" + addr + "]"
	}
	return addr
}

// logger is log.Logger, or the default logger where it was never initialised (tests that build a
// wrapper without calling log.InitForTest).
func logger() *slog.Logger {
	if log.Logger != nil {
		return log.Logger
	}
	return slog.Default()
}

// reserve picks the instance for the next query and counts the query on it, in one step under the
// lock. Nil when no instance is left that is not in skip.
func (b *balancer) reserve(skip []*backend) *backend {
	b.mu.Lock()
	defer b.mu.Unlock()
	be := pickBackend(b.backends, b.now(), skip)
	if be != nil {
		be.inflight++
	}
	return be
}

// release gives back a reservation. A query that succeeded (ok) adds its duration to the average
// of the instance and ends its down marking, unless the query started before the mark was set:
// then it was already running on a connection that worked, and says nothing about whether the
// instance is back. Any other query does neither: a cancelled query, an SQL error and a
// connection error all have durations that say nothing about the speed of the instance.
// Connection errors mark the instance down in markDown instead.
func (b *balancer) release(be *backend, start time.Time, ok bool) {
	b.mu.Lock()
	be.inflight--
	if ok {
		now := b.now()
		be.observe(now.Sub(start), now)
		if start.After(be.downSince) {
			be.downUntil = time.Time{}
		}
	}
	closeNow := be.removed && be.inflight == 0
	if closeNow {
		delete(b.draining, be)
	}
	b.mu.Unlock()
	if closeNow {
		go be.pool.Close()
	}
}

func (b *balancer) markDown(be *backend, err error) {
	b.mu.Lock()
	now := b.now()
	wasDown := now.Before(be.downUntil)
	be.downUntil = now.Add(balancerDownCooldown)
	be.downSince = now
	b.mu.Unlock()
	if wasDown {
		return // queries that were already running when it failed report it too; log the first
	}
	logger().Warn("database instance unreachable, skipping it for a while", "address", be.addr, "cooldown", balancerDownCooldown.String(), "error", describeConnectionError(err))
}

// describeConnectionError leaves out the user and database that *pgconn.ConnectError puts in
// front of the cause.
func describeConnectionError(err error) string {
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		if cause := errors.Unwrap(connectErr); cause != nil {
			return cause.Error()
		}
	}
	return err.Error()
}

// retryable tells a failure of the instance from a failure of the query. A connection that could
// not be opened (*pgconn.ConnectError), and an error that pgconn guarantees happened before
// anything reached the server (pgconn.SafeToRetry), leave no trace, so the query may go to
// another instance. An SQL error would fail the same way everywhere, and an error while reading
// rows comes when the caller already holds data.
//
// A done context is excluded first: pgconn reports it as safe to retry, but the next instance
// would fail on it as well.
func retryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var connectErr *pgconn.ConnectError
	return pgconn.SafeToRetry(err) || errors.As(err, &connectErr)
}

// connectionLevelError tells an error of the connection to an instance from an error of the
// query, for errors that come while rows are read. A network error, an end of stream, a timeout
// that pgconn attributes to the connection, a failed connection attempt, and the server saying
// that the connection is gone or the server is going away: SQLSTATE class 08 (connection
// exception), 57P01 (admin shutdown), 57P02 (crash shutdown) and 57P03 (cannot connect now).
// Any other SQL error is the query's own and would come out the same on every instance.
//
// The caller excludes a done context of its own first, as retryable does: pgconn reports that
// as a timeout too.
func connectionLevelError(err error) bool {
	var netErr net.Error
	var connectErr *pgconn.ConnectError
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &netErr), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), pgconn.Timeout(err), errors.As(err, &connectErr):
		return true
	case errors.As(err, &pgErr):
		return strings.HasPrefix(pgErr.Code, "08") || pgErr.Code == "57P01" || pgErr.Code == "57P02" || pgErr.Code == "57P03"
	}
	return false
}

// Query runs sql on the least busy instance. When the instance cannot be reached it is marked
// down and the query goes to the next one, each instance at most once; after the last, to the
// fallback. Only the error of the last attempt is returned.
//
// The reservation lasts until the returned rows are closed or exhausted, not until Query
// returns: the connection stays busy while rows are read.
func (b *balancer) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	var tried []*backend
	for {
		be := b.reserve(tried)
		if be == nil {
			return b.fallback.Query(ctx, sql, args...)
		}
		tried = append(tried, be)
		start := b.now()
		rows, err := be.pool.Query(ctx, sql, args...)
		if err == nil {
			return &balancedRows{Rows: rows, finish: func(err error) {
				b.release(be, start, err == nil)
				// An error after the query was sent (a pod that died, an idle connection that
				// the network dropped) comes out of the rows, not out of Query. The query is not
				// repeated, the caller may hold data already, but the instance is avoided.
				if err != nil && ctx.Err() == nil && connectionLevelError(err) {
					b.markDown(be, err)
				}
			}}, nil
		}
		b.release(be, start, false)
		if !retryable(ctx, err) {
			return nil, err
		}
		b.markDown(be, err)
	}
}

// QueryRow behaves like pgx: an error, including pgx.ErrNoRows, appears at Scan.
func (b *balancer) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	rows, err := b.Query(ctx, sql, args...)
	return &balancedRow{rows: rows, err: err}
}

// balancedRows releases the reservation of the instance when the rows are closed or run out,
// whichever comes first: pgxpool gives the connection back at both.
type balancedRows struct {
	pgx.Rows
	once   sync.Once
	finish func(err error)
}

func (r *balancedRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.release()
	return false
}

func (r *balancedRows) Close() {
	r.Rows.Close()
	r.release()
}

func (r *balancedRows) release() {
	r.once.Do(func() { r.finish(r.Rows.Err()) })
}

// balancedRow is the pgx.Row of QueryRow, with the semantics of pgx's own: the first row is
// scanned, the rest discarded, an empty result is pgx.ErrNoRows, and the connection is released
// either way.
type balancedRow struct {
	rows pgx.Rows
	err  error
}

func (r *balancedRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer r.rows.Close()
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return pgx.ErrNoRows
	}
	if err := r.rows.Scan(dest...); err != nil {
		return err
	}
	r.rows.Close()
	return r.rows.Err()
}

// refresh resolves the discovery host and brings the instances in line with the answer.
//
// A name that does not exist means there is no instance, and the list is emptied. Any other
// failure is taken for a short outage of DNS, not for the instances being gone, and keeps the
// list: emptying it would send all reads to the primary because of a resolver hiccup.
func (b *balancer) refresh(ctx context.Context) {
	lookupCtx, cancel := context.WithTimeout(ctx, balancerLookupTimeout)
	defer cancel()
	addrs, err := b.lookup(lookupCtx, b.host)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			addrs = nil
		} else {
			logger().WarnContext(ctx, "could not resolve the database discovery host, keeping the known instances", "host", b.host, "error", err.Error())
			return
		}
	}
	b.reconcile(ctx, addrs)
}

// reconcile adds an instance for each new address and removes the ones that are gone. Only the
// discovery loop calls it (and the caller of newBalancer before the loop exists), so the list
// cannot change between reading it and writing it back.
//
// pgxpool connects lazily, so opening a pool does not wait for the instance.
//
// A removed instance leaves the list at once and takes no new query. Its pool closes when the
// last query running on it releases it (see release), and not before: closing a pool that a query
// has reserved but not yet used would fail the query.
func (b *balancer) reconcile(ctx context.Context, addrs []string) {
	want := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		if !slices.Contains(want, addr) {
			want = append(want, addr)
		}
	}

	b.mu.Lock()
	known := make([]string, 0, len(b.backends))
	for _, be := range b.backends {
		known = append(known, be.addr)
	}
	b.mu.Unlock()

	var added []*backend
	for _, addr := range want {
		if slices.Contains(known, addr) {
			continue
		}
		pool, err := b.open(ctx, addr)
		if err != nil {
			logger().WarnContext(ctx, "could not open a pool for a database instance", "address", addr, "error", err.Error())
			continue
		}
		added = append(added, &backend{addr: addr, pool: pool})
	}

	var removed, idle []*backend
	b.mu.Lock()
	now := b.now()
	kept := make([]*backend, 0, len(b.backends)+len(added))
	for _, be := range b.backends {
		if slices.Contains(want, be.addr) {
			kept = append(kept, be)
			continue
		}
		be.removed = true
		removed = append(removed, be)
		if be.inflight == 0 {
			idle = append(idle, be)
		} else {
			b.draining[be] = struct{}{}
		}
	}
	// A new instance starts with the mean of the others: with an average of zero its score would
	// beat everyone's and it would take all the load until it has a measurement.
	start := b.meanLatencyLocked(kept)
	for _, be := range added {
		be.latency = start
		be.stamp = now
		kept = append(kept, be)
	}
	b.backends = kept
	b.mu.Unlock()

	for _, be := range idle {
		go be.pool.Close()
	}
	for _, be := range added {
		logger().InfoContext(ctx, "database instance added", "address", be.addr)
	}
	for _, be := range removed {
		logger().InfoContext(ctx, "database instance removed", "address", be.addr)
	}
}

func (b *balancer) meanLatencyLocked(backends []*backend) float64 {
	if len(backends) == 0 {
		return balancerInitialLatency.Seconds()
	}
	sum := 0.0
	for _, be := range backends {
		sum += be.latency
	}
	return sum / float64(len(backends))
}

// shutdown closes every pool, including those of removed instances that still had queries running.
// Close waits for borrowed connections, so it returns when those queries have ended.
func (b *balancer) shutdown() {
	b.mu.Lock()
	all := slices.Clone(b.backends)
	for be := range b.draining {
		all = append(all, be)
	}
	b.mu.Unlock()
	for _, be := range all {
		be.pool.Close()
	}
}

var _ backendPool = (*pgxpool.Pool)(nil)
