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
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/SENERGY-Platform/timescale-wrapper/pkg/configuration"
	"github.com/jackc/pgx/v5"
)

// unreachableAddress is in TEST-NET-1 (RFC 5737), which is not routed: connecting to it fails or
// times out, but never reaches a server.
const unreachableAddress = "192.0.2.1"

// balancerDBTimeout is the connect timeout of the pools in these tests; the unreachable address
// costs this much once, before it is marked down.
const balancerDBTimeout = 500 * time.Millisecond

// newBalancerDBWrapper builds a wrapper whose reads go through a balancer over the addresses the
// fake lookup returns, against the database of TEST_POSTGRES_DSN. It skips the test when that is
// unset.
func newBalancerDBWrapper(t *testing.T, addresses func(dsnHost string) []string) (*Wrapper, *balancer) {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	connConfig, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config := &configuration.ConfigStruct{
		PostgresHost:     connConfig.Host,
		PostgresPort:     connConfig.Port,
		PostgresUser:     connConfig.User,
		PostgresPw:       connConfig.Password,
		PostgresDb:       connConfig.Database,
		PostgresMaxConns: 8,
	}
	ctx := t.Context()
	writePool, err := openPool(ctx, config, config.PostgresHost, config.PostgresUser, config.PostgresPw, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(writePool.Close)

	bal := newBalancerWith("discovery.example", writePool,
		func(context.Context, string) ([]string, error) { return addresses(connConfig.Host), nil },
		func(ctx context.Context, addr string) (backendPool, error) {
			pool, err := openPool(ctx, config, dialHost(addr), config.PostgresUser, config.PostgresPw, balancerDBTimeout)
			if err != nil {
				return nil, err
			}
			return pool, nil
		},
		time.Now)
	bal.refresh(ctx)
	t.Cleanup(bal.shutdown)
	return &Wrapper{config: config, writePool: writePool, readPool: bal}, bal
}

func (b *balancer) isDown(addr string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, be := range b.backends {
		if be.addr == addr {
			return b.now().Before(be.downUntil)
		}
	}
	return false
}

func (b *balancer) totalInflight() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, be := range b.backends {
		n += be.inflight
	}
	return n
}

func balancerTestQueries(n int) []string {
	queries := make([]string, n)
	for i := range queries {
		queries[i] = fmt.Sprintf("SELECT %d::int, pg_sleep(0.01)", i)
	}
	return queries
}

// TestBalancerSkipsTheUnreachableInstance: one address is the database, the other leads nowhere.
// Every query of a batch that is large enough to reach both must still come back with its own
// result, the dead address must end up marked down, and nothing may stay reserved.
func TestBalancerSkipsTheUnreachableInstance(t *testing.T) {
	// the dead address first, so that it wins every tie and the first queries go there
	wrapper, bal := newBalancerDBWrapper(t, func(host string) []string { return []string{unreachableAddress, host} })
	queries := balancerTestQueries(60)
	res, err := wrapper.ExecuteQueries(t.Context(), queries)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != len(queries) {
		t.Fatalf("got %v results for %v queries", len(res), len(queries))
	}
	for i, rows := range res {
		if len(rows) != 1 || len(rows[0]) != 2 || rows[0][0] != int32(i) {
			t.Fatalf("result %v is %v, want the row of its own query", i, rows)
		}
	}
	if !bal.isDown(unreachableAddress) {
		t.Error("the unreachable address was not marked down")
	}
	if got := bal.totalInflight(); got != 0 {
		t.Errorf("%v queries are still reserved after the batch", got)
	}

	// a second batch does not wait for the dead address again
	start := time.Now()
	if _, err := wrapper.ExecuteQueries(t.Context(), balancerTestQueries(20)); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= balancerDBTimeout {
		t.Errorf("second batch took %v, which looks like it waited for the dead address (connect timeout %v)", took, balancerDBTimeout)
	}
}

func TestBalancerFallsBackToTheWritePoolWithoutAReachableInstance(t *testing.T) {
	wrapper, bal := newBalancerDBWrapper(t, func(string) []string { return []string{unreachableAddress} })
	res, err := wrapper.ExecuteQueries(t.Context(), balancerTestQueries(5))
	if err != nil {
		t.Fatal(err)
	}
	for i, rows := range res {
		if len(rows) != 1 || rows[0][0] != int32(i) {
			t.Fatalf("result %v is %v", i, rows)
		}
	}
	if got := bal.totalInflight(); got != 0 {
		t.Errorf("%v queries are still reserved", got)
	}
	var one int
	if err := wrapper.readPool.QueryRow(t.Context(), "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Errorf("QueryRow got %v, %v", one, err)
	}
}

// TestBalancerSendsSQLErrorsBack: a failing statement is the caller's error, not a reason to
// try the next instance or to mark one down.
func TestBalancerSendsSQLErrorsBack(t *testing.T) {
	wrapper, bal := newBalancerDBWrapper(t, func(host string) []string { return []string{host} })
	if _, err := wrapper.ExecuteQuery(t.Context(), "SELECT * FROM ts_wrapper_balancer_missing_table"); err == nil {
		t.Fatal("expected an error")
	}
	if bal.isDown(bal.backends[0].addr) {
		t.Error("an SQL error marked the instance down")
	}
	if got := bal.totalInflight(); got != 0 {
		t.Errorf("%v queries are still reserved", got)
	}
}
