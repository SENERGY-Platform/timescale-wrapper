/*
 *    Copyright 2021 InfAI (CC SES)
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
	serving "github.com/SENERGY-Platform/analytics-serving/client"
	importRepo "github.com/SENERGY-Platform/import-repository/lib/client"
	"github.com/SENERGY-Platform/timescale-wrapper/pkg/cache"
	"github.com/SENERGY-Platform/timescale-wrapper/pkg/configuration"
	"github.com/jackc/pgx/v5/pgxpool"
)

// the materialized view name prefix used to be defined here as wrapperMaterializedViewPrefix; it
// moved to locate.MaterializedViewPrefix (via locate.ViewName) so that a caller outside this
// module - the measures service - builds the same view name without depending on this package.
const wrapperMaterializedViewProcedureName = "ts_wrapper_refresh_mat_view"

type Wrapper struct {
	config configuration.Config
	// writePool serves only the statements that change the database: the materialized views and
	// refresh jobs of the locate import and the job cleanup at startup. Everything else goes
	// through readPool, which may point at a replica. Without configuration.PostgresReadHost and
	// configuration.PostgresReadDiscoveryHost both are the same pool.
	//
	// readPool is the reader interface rather than a pool: with PostgresReadDiscoveryHost it is a
	// balancer over one pool per database instance. writePool stays a *pgxpool.Pool because
	// pgx.BeginFunc takes the pool itself.
	writePool        *pgxpool.Pool
	readPool         reader
	importRepoClient importRepo.Interface
	servingClient    *serving.Client
	// caViews caches the outcome of the continuous-aggregate lookup in tableName, keyed by the
	// lookup query text: the view name, or "" for no view. Nil (a Wrapper built as a struct
	// literal in tests) disables the cache.
	caViews *cache.LocalCache
}
