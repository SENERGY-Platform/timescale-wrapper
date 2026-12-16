/*
 *    Copyright 2020 InfAI (CC SES)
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
	"math"
	"net/url"
	"strconv"
	"sync"
	"time"

	serving "github.com/SENERGY-Platform/analytics-serving/client"
	"github.com/SENERGY-Platform/gin-middleware/otelx"
	importRepo "github.com/SENERGY-Platform/import-repository/lib/client"
	"github.com/SENERGY-Platform/timescale-wrapper/pkg/cache"
	"github.com/SENERGY-Platform/timescale-wrapper/pkg/configuration"
	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
)

// DefaultMaxConns is the pool size a configuration that names none gets.
//
// Twenty-five, and the number comes from a measurement rather than a habit.
// One request element is one query, so a batched read offers the pool as many
// queries as it has elements at once; with the pool at five, a reader sending
// 108 elements per call spent its whole latency in the queue - a year's
// window measured 1512 queries in 28.40 seconds of wall clock, which is
// exactly 5 connections at 94 ms per query, and no other term mattered.
//
// Not larger, because these connections point at a database several services
// share and this bound is per replica: what the database sees is this times
// however many of them are running.
const DefaultMaxConns = 25

// MaxConns is the configured pool size, narrowed to what pgxpool takes.
//
// Guarded rather than passed through: pgxpool's own pool panics below a size
// of one, so a configuration file that simply omits the field - which is
// every deployment until this one is rolled out - would take the process down
// at startup instead of falling back.
func MaxConns(config configuration.Config) int32 {
	if config.PostgresMaxConns <= 0 {
		return DefaultMaxConns
	}
	if config.PostgresMaxConns > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(config.PostgresMaxConns)
}

func NewWrapper(ctx context.Context, wg *sync.WaitGroup, config configuration.Config) (wrapper *Wrapper, err error) {
	servingClient := serving.New(config.ServingUrl)
	importRepoClient := importRepo.NewClient(config.ImportRepoUrl)
	otelx.GinOpenTelemetry(ctx, "timescale-wrapper", "") // Initialize OpenTelemetry with default settings. Required for otelpgx

	writePool, err := newPool(ctx, wg, config, config.PostgresHost, config.PostgresUser, config.PostgresPw)
	if err != nil {
		return nil, err
	}
	var readPool reader = writePool
	switch {
	case config.PostgresReadDiscoveryHost != "":
		if config.PostgresReadHost != "" {
			logger().InfoContext(ctx, "postgres_read_discovery_host is set, ignoring postgres_read_host", "read_host", config.PostgresReadHost, "discovery_host", config.PostgresReadDiscoveryHost)
		}
		readPool = newBalancer(ctx, wg, config, writePool)
	case config.PostgresReadHost != "":
		readPool, err = newPool(ctx, wg, config, config.PostgresReadHost,
			cmp.Or(config.PostgresReadUser, config.PostgresUser),
			cmp.Or(config.PostgresReadPw, config.PostgresPw))
		if err != nil {
			return nil, err
		}
	}
	return &Wrapper{config: config, writePool: writePool, readPool: readPool, servingClient: servingClient, importRepoClient: importRepoClient, caViews: cache.NewLocal()}, nil
}

// newPool opens a pool against host with the port, database and pool size of config, and closes
// it when ctx ends.
func newPool(ctx context.Context, wg *sync.WaitGroup, config configuration.Config, host, user, pw string) (*pgxpool.Pool, error) {
	pool, err := openPool(ctx, config, host, user, pw, 0)
	if err != nil {
		return nil, err
	}
	wg.Add(1)
	go func() {
		<-ctx.Done()
		pool.Close()
		wg.Done()
	}()
	return pool, nil
}

// openPool opens a pool like newPool but leaves closing it to the caller, because the balancer
// closes the pool of an instance that left the DNS answer long before ctx ends. A connectTimeout
// above zero bounds every attempt to open a connection, TCP connect included.
func openPool(ctx context.Context, config configuration.Config, host, user, pw string, connectTimeout time.Duration) (*pgxpool.Pool, error) {
	poolConfig, err := pgxpool.ParseConfig(postgresDSN(host, config.PostgresPort, config.PostgresDb, user, pw))
	if err != nil {
		return nil, err
	}
	poolConfig.ConnConfig.Tracer = otelpgx.NewTracer()
	poolConfig.MaxConns = MaxConns(config)
	if connectTimeout > 0 {
		poolConfig.ConnConfig.ConnectTimeout = connectTimeout
	}
	return pgxpool.NewWithConfig(ctx, poolConfig)
}

func (wrapper *Wrapper) Migrate(ctx context.Context) error {
	tracer := otel.Tracer("timescale/db.go:Migrate")
	c, span := tracer.Start(ctx, "Migrate")
	defer span.End()
	return wrapper.migrateMaterializedRefreshJobs(c)
}

// postgresDSN renders a connection URL. User and password go through url.UserPassword: userinfo
// escaping differs from query escaping, which writes a space as "+" and so changes the password.
func postgresDSN(host string, port uint16, db string, user string, pw string) string {
	return (&url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, pw),
		Host:   host + ":" + strconv.FormatUint(uint64(port), 10),
		Path:   "/" + db,
	}).String()
}
