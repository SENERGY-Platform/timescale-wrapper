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

// Package tablenames builds the hypertable names timescale-wrapper addresses devices and exports
// by, and looks up a continuous aggregate view matching a bucketed query. pkg/timescale's
// tableName and getCAQuery delegate here instead of keeping a second copy of this logic.
//
// This is a leaf package on purpose: it imports nothing beyond the standard library,
// github.com/SENERGY-Platform/models/go/models and pkg/sqlliteral (literal quoting, which needs
// pgx for identifiers), so a caller outside this module can compute the same table names and run
// the same continuous-aggregate lookup without also pulling in the wrapper's tracing and other
// service dependencies.
package tablenames

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/SENERGY-Platform/models/go/models"
	"github.com/SENERGY-Platform/timescale-wrapper/pkg/sqlliteral"
)

// DeviceTableName returns the hypertable name for a device/service pair: both ids shortened with
// models.ShortenId and joined as "device:<short>_service:<short>".
func DeviceTableName(deviceId, serviceId string) (string, error) {
	shortDeviceId, err := models.ShortenId(deviceId)
	if err != nil {
		return "", err
	}
	shortServiceId, err := models.ShortenId(serviceId)
	if err != nil {
		return "", err
	}
	return "device:" + shortDeviceId + "_" + "service:" + shortServiceId, nil
}

// ExportTableName returns the hypertable name for a user/export pair, joined as
// "userid:<short>_export:<short>".
func ExportTableName(userId, exportId string) (string, error) {
	shortUserId, err := models.ShortenId(userId)
	if err != nil {
		return "", err
	}
	shortExportId, err := models.ShortenId(exportId)
	if err != nil {
		return "", err
	}
	return "userid:" + shortUserId + "_" + "export:" + shortExportId, nil
}

// ContinuousAggregateColumn describes one column of a continuous-aggregate lookup: its name and
// the aggregation function applied to it, using the same GroupType vocabulary
// model.QueriesRequestElementColumn.GroupType accepts in timescale-wrapper (e.g. "last",
// "difference-last", "time-weighted-mean-linear").
type ContinuousAggregateColumn struct {
	Name      string
	GroupType string
	// Filter names the per-column FILTER the view must carry. The zero value is the unfiltered
	// aggregate, which never matches a filtered view definition.
	Filter ContinuousAggregateFilter
}

// ContinuousAggregateFilter is the FILTER clause a continuous aggregate puts on a column's
// aggregate, so that rows without a usable value do not take part in the bucket.
type ContinuousAggregateFilter string

const (
	// NoFilter is the plain aggregate: last(c, "time") AS c.
	NoFilter ContinuousAggregateFilter = ""
	// FilterNotNull is last(c, "time") FILTER (WHERE (c IS NOT NULL)) AS c.
	FilterNotNull ContinuousAggregateFilter = "not-null"
	// FilterNotZero is last(c, "time") FILTER (WHERE (c <> (0)::double precision)) AS c. A
	// comparison with NULL is not true, so it excludes NULL as well.
	FilterNotZero ContinuousAggregateFilter = "not-zero"
)

// ErrNoContinuousAggregate is returned where the filters of an element rule out every continuous
// aggregate, so the base table has to be read.
var ErrNoContinuousAggregate = errors.New("the filters of the element can not be answered by a continuous aggregate")

// ContinuousAggregateElementFilter is the part of an element filter that decides whether a
// continuous aggregate can answer it. It mirrors model.QueriesRequestElementFilter.
type ContinuousAggregateElementFilter struct {
	Column string
	Math   *string
	Type   string
	Value  interface{}
}

// ContinuousAggregateFilterFor decides which filtered view an element with filters can be read
// from. Without filters it returns NoFilter. With filters, a view may be used only if no filter
// has a math operation, every filter is on one column C, every requested column is C, and the
// filters are either "!= 0" (optionally with "!= null"), giving FilterNotZero, or only "!= null",
// giving FilterNotNull. Anything else returns ErrNoContinuousAggregate.
func ContinuousAggregateFilterFor(filters []ContinuousAggregateElementFilter, columns []string) (ContinuousAggregateFilter, error) {
	if len(filters) == 0 {
		return NoFilter, nil
	}
	column := filters[0].Column
	notZero, notNull := false, false
	for _, filter := range filters {
		if filter.Math != nil || filter.Column != column || filter.Type != "!=" {
			return NoFilter, ErrNoContinuousAggregate
		}
		switch {
		case filter.Value == nil:
			notNull = true
		case isZero(filter.Value):
			notZero = true
		default:
			return NoFilter, ErrNoContinuousAggregate
		}
	}
	if len(columns) == 0 {
		return NoFilter, ErrNoContinuousAggregate
	}
	for _, c := range columns {
		if c != column {
			return NoFilter, ErrNoContinuousAggregate
		}
	}
	if notZero {
		return FilterNotZero, nil
	}
	if notNull {
		return FilterNotNull, nil
	}
	return NoFilter, ErrNoContinuousAggregate
}

// isZero reports whether value is the number 0. A string "0" is not: it would compare as text.
func isZero(value interface{}) bool {
	switch v := value.(type) {
	case float64:
		return v == 0
	case float32:
		return v == 0
	case int:
		return v == 0
	case int16:
		return v == 0
	case int32:
		return v == 0
	case int64:
		return v == 0
	case json.Number:
		f, err := v.Float64()
		return err == nil && f == 0
	}
	return false
}

// ContinuousAggregateQuery returns the SQL that looks up, in
// timescaledb_information.continuous_aggregates, a continuous aggregate view on table whose
// bucket size is at most bucketInterval and whose view definition aggregates every one of
// columns with its given function. Which aggregations a view can answer: see
// continuousAggregateCall.
func ContinuousAggregateQuery(table string, bucketInterval string, timezone string, columns []ContinuousAggregateColumn) (string, error) {
	// timezone, table and column names are embedded in string literals, so single quotes have
	// to be doubled
	query := "SELECT view_name FROM (SELECT view_name, substring(view_definition, 'time_bucket\\((.*?)::interval, \"time\", ''" + sqlliteral.EscapeString(timezone) + "''')::interval as bucket FROM timescaledb_information.continuous_aggregates WHERE hypertable_name = " + sqlliteral.QuoteString(table) + " "

	for _, column := range columns {
		if column.GroupType == "" {
			return "", errors.New("expected all columns to contain GroupType")
		}
		call, err := continuousAggregateCall(column)
		if err != nil {
			return "", err
		}
		if column.Filter != NoFilter {
			item, err := filteredItemRegexp(column, call)
			if err != nil {
				return "", err
			}
			// a regular expression, because the type of the zero literal depends on the column
			query += "AND view_definition ~ " + sqlliteral.QuoteString(item) + " "
			continue
		}
		// PostgreSQL prints one select item per line: the item ends with a comma, or with the line
		// break before FROM. Matching the end keeps "AS value" from matching "AS value_last". The
		// call is followed directly by AS, so a filtered item (FILTER before AS) never matches.
		pattern := sqlliteral.EscapeString(likeEscape(call))
		query += "AND view_definition LIKE ANY (ARRAY['%" + pattern + ",%', '%" + pattern + "' || chr(10) || '%']) "
	}
	query += ") sub WHERE bucket <= " + sqlliteral.QuoteString(bucketInterval) + "::interval ORDER BY bucket DESC"
	query += " LIMIT 1;"

	return query, nil
}

// continuousAggregateCall renders the aggregate of column as PostgreSQL prints it in the
// definition of a continuous aggregate, e.g. last(value, "time") AS value or max("a.b") AS "a.b".
//
// The caller buckets the rows of the view again with the same function, so a view only answers
// aggregations that give the same result over pre-aggregated buckets as over the raw rows: first,
// last, min, max and sum, and their difference-* forms. mean, median and count do not (a mean of
// means, a count of buckets), and time-weighted means need the raw points.
func continuousAggregateCall(column ContinuousAggregateColumn) (string, error) {
	function := column.GroupType
	if base, found := strings.CutPrefix(function, "difference-"); found {
		function = base
	}
	name := viewDefinitionIdentifier(column.Name)
	switch function {
	case "first", "last":
		return function + "(" + name + ", \"time\") AS " + name, nil
	case "min", "max", "sum":
		return function + "(" + name + ") AS " + name, nil
	default:
		return "", errors.New("group type " + column.GroupType + " can not be read from a continuous aggregate")
	}
}

// filteredItemRegexp renders the select item of a filtered aggregate as a regular expression for
// view_definition: the call from continuousAggregateCall, the FILTER clause as PostgreSQL prints
// it, then AS name up to the comma or line break that ends the item. The zero literal is printed
// with a cast to the column's type, e.g. (0)::double precision, or bare for integer columns.
func filteredItemRegexp(column ContinuousAggregateColumn, call string) (string, error) {
	name := viewDefinitionIdentifier(column.Name)
	call = strings.TrimSuffix(call, " AS "+name)
	var condition string
	switch column.Filter {
	case FilterNotNull:
		condition = regexp.QuoteMeta(name + " IS NOT NULL")
	case FilterNotZero:
		condition = regexp.QuoteMeta(name+" <> ") + `(\(0\)::[a-z0-9_ ]+|0)`
	default:
		return "", errors.New("unknown continuous aggregate filter " + string(column.Filter))
	}
	// the caller appends a line break through chr(10) in LIKE; here the end is a character class
	return regexp.QuoteMeta(call+" FILTER (WHERE (") + condition + regexp.QuoteMeta(")) AS "+name) + "[,\n]", nil
}

// likeEscape escapes the wildcards of LIKE, with the default escape character backslash, so that
// s matches only itself: "_" in a column name would otherwise match any character.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// viewDefinitionIdentifier renders name as PostgreSQL prints an identifier in a view definition:
// unquoted if it consists of lower case letters, digits and underscores and does not start with a
// digit, quoted otherwise. Reserved words, which PostgreSQL quotes as well, are not handled; no
// column of a device table is named like one.
func viewDefinitionIdentifier(name string) string {
	plain := name != ""
	for i, r := range name {
		if !(r >= 'a' && r <= 'z' || r == '_' || i > 0 && r >= '0' && r <= '9') {
			plain = false
			break
		}
	}
	if plain {
		return name
	}
	return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\""
}

// EscapeSQLString escapes s for use inside a single quoted SQL string literal, without adding the
// surrounding quotes. It forwards to pkg/sqlliteral and stays for callers outside this module.
func EscapeSQLString(s string) string {
	return sqlliteral.EscapeString(s)
}

// QuoteSQLString renders s as a single quoted SQL string literal. It forwards to pkg/sqlliteral
// and stays for callers outside this module.
func QuoteSQLString(s string) string {
	return sqlliteral.QuoteString(s)
}

// TranslateFunctionName maps a GroupType aggregation name to the start of the SQL function call
// that implements it, e.g. "mean" to "avg(" and "difference-last" to "last(". It forwards to
// pkg/sqlliteral and stays for callers outside this module.
func TranslateFunctionName(name string) string {
	return sqlliteral.FunctionName(name)
}
