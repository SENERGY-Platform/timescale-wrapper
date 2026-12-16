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
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// discoveryTestHost resolves on every machine, to the loopback addresses, and nothing listens
// there: the pools are only inspected, never queried.
const discoveryTestHost = "localhost"

// TestDiscoveryHostWinsOverReadHost: a deployment names both and drops the discovery variable to
// go back, so with both set the balancer must be the read connection and postgres_read_host must
// not open a pool.
func TestDiscoveryHostWinsOverReadHost(t *testing.T) {
	config := testWriteConfig()
	config.PostgresReadHost = "replicas.example"
	config.PostgresReadDiscoveryHost = discoveryTestHost
	wrapper := newTestWrapper(t, config)
	bal, ok := wrapper.readPool.(*balancer)
	if !ok {
		t.Fatalf("read connection is %T, want the balancer", wrapper.readPool)
	}
	if bal.fallback != reader(wrapper.writePool) {
		t.Error("the balancer does not fall back to the write pool")
	}
	if len(bal.backends) == 0 {
		t.Fatal("no instance found for " + discoveryTestHost)
	}
	for _, be := range bal.backends {
		if host := be.pool.(*pgxpool.Pool).Config().ConnConfig.Host; host == "replicas.example" {
			t.Errorf("instance %v points at postgres_read_host", be.addr)
		}
	}
}

func TestDiscoveryPoolsShareThePortDatabaseAndPoolSize(t *testing.T) {
	config := testWriteConfig()
	config.PostgresReadDiscoveryHost = discoveryTestHost
	bal := newTestWrapper(t, config).readPool.(*balancer)
	if len(bal.backends) == 0 {
		t.Fatal("no instance found for " + discoveryTestHost)
	}
	for _, be := range bal.backends {
		got := be.pool.(*pgxpool.Pool).Config()
		if got.ConnConfig.Port != 5433 || got.ConnConfig.Database != "timescale" || got.MaxConns != 7 {
			t.Errorf("instance %v built from the wrong values: %+v", be.addr, got.ConnConfig)
		}
		if got.ConnConfig.ConnectTimeout != balancerConnectTimeout {
			t.Errorf("instance %v has connect timeout %v, want %v", be.addr, got.ConnConfig.ConnectTimeout, balancerConnectTimeout)
		}
	}
}

// TestDiscoveryCredentialsFallBackOneByOne: the read user alone keeps the write password, as it
// does for postgres_read_host.
func TestDiscoveryCredentialsFallBackOneByOne(t *testing.T) {
	config := testWriteConfig()
	config.PostgresReadDiscoveryHost = discoveryTestHost
	for _, be := range newTestWrapper(t, config).readPool.(*balancer).backends {
		got := be.pool.(*pgxpool.Pool).Config().ConnConfig
		if got.User != "writer" || got.Password != "writer-pw" {
			t.Errorf("instance %v logs in as %v with %v, want writer with writer-pw", be.addr, got.User, got.Password)
		}
	}

	config = testWriteConfig()
	config.PostgresReadDiscoveryHost = discoveryTestHost
	config.PostgresReadUser = "reader"
	for _, be := range newTestWrapper(t, config).readPool.(*balancer).backends {
		got := be.pool.(*pgxpool.Pool).Config().ConnConfig
		if got.User != "reader" || got.Password != "writer-pw" {
			t.Errorf("instance %v logs in as %v with %v, want reader with writer-pw", be.addr, got.User, got.Password)
		}
	}

	config = testWriteConfig()
	config.PostgresReadDiscoveryHost = discoveryTestHost
	config.PostgresReadUser = "reader"
	config.PostgresReadPw = "reader-pw"
	for _, be := range newTestWrapper(t, config).readPool.(*balancer).backends {
		got := be.pool.(*pgxpool.Pool).Config().ConnConfig
		if got.User != "reader" || got.Password != "reader-pw" {
			t.Errorf("instance %v logs in as %v with %v, want reader with reader-pw", be.addr, got.User, got.Password)
		}
	}
}
