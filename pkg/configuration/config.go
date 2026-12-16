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

package configuration

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

type ConfigStruct struct {
	ApiPort                string   `json:"api_port"`
	UnauthenticatedApiPort string   `json:"unauthenticated_api_port"`
	PostgresHost           string   `json:"postgres_host"`
	PostgresPort           uint16   `json:"postgres_port"`
	PostgresUser           string   `json:"postgres_user" config:"secret"`
	PostgresDb             string   `json:"postgres_db"`
	PostgresPw             string   `json:"postgres_pw" config:"secret"`
	PostgresUsageSchema    string   `json:"postgres_usage_schema"`
	PermissionsUrl         string   `json:"permissions_url"`
	ServingUrl             string   `json:"serving_url"`
	MemcachedUrls          []string `json:"memcached_urls"`
	Debug                  bool     `json:"debug"`
	DeviceRepoUrl          string   `json:"device_repo_url"`
	DeviceSelectionUrl     string   `json:"device_selection_url"`
	ImportRepoUrl          string   `json:"import_repo_url"`
	DefaultTimezone        string   `json:"default_timezone"`
	LogHandler             string   `json:"log_handler"`
	DetailedTracing        bool     `json:"detailed_tracing"` // one span per request element instead of one per batch, see pkg/tracing

	// PostgresMaxConns is the size of the connection pool, and it bounds how
	// many of a request's queries run at once.
	//
	// One query per request element: a caller sending a hundred elements in
	// one batch offers a hundred queries, and the pool decides how many of
	// them the database sees. It was hard-coded at 5, which made the pool the
	// binding constraint on every batched read - measured against
	// energy-metrics, 108 elements per call queued five at a time and a
	// year's window came to 108 seconds of waiting that was almost entirely
	// queue.
	//
	// int64 rather than the int32 pgxpool wants, because
	// HandleEnvironmentVars reads Int64 and not Int32; NewWrapper narrows it.
	// Zero or negative falls back to timescale.DefaultMaxConns rather than
	// reaching pgxpool, which panics below one.
	PostgresMaxConns int64 `json:"postgres_max_conns"`

	// PostgresReadHost opens a second pool for everything that only reads,
	// typically a service spreading over the replicas of the database. The
	// connection above stays the one that writes: the materialized views and
	// refresh jobs of the locate import, and the job cleanup at startup.
	//
	// Empty keeps reads on the write connection, which is what every
	// deployment does until it names a host here. PostgresReadUser and
	// PostgresReadPw fall back to PostgresUser and PostgresPw one by one; port,
	// database and PostgresMaxConns are shared with the write connection.
	PostgresReadHost string `json:"postgres_read_host"`
	PostgresReadUser string `json:"postgres_read_user" config:"secret"`
	PostgresReadPw   string `json:"postgres_read_pw" config:"secret"`

	// PostgresReadDiscoveryHost is a DNS name that resolves to every instance of the database, typically a
	// headless service. The wrapper resolves it itself, keeps one pool per address and sends each read to
	// the instance that is least busy, instead of leaving the choice to whatever sits behind
	// PostgresReadHost.
	//
	// That choice is what this replaces: a service in front of the replicas balances TCP connections, not
	// queries, and a pooled connection stays on its instance for up to an hour, so a few large queries
	// can share one instance while the other idles.
	//
	// It wins over PostgresReadHost when both are set, so a deployment can name both and drop this
	// variable to go back. Empty keeps the behaviour of PostgresReadHost. What the instances share with
	// each other and with the write connection: port, database and PostgresMaxConns (per instance, so one
	// instance can carry the full load when the others are gone; ExecuteQueries still runs at most
	// PostgresMaxConns queries at once in total), PostgresReadUser and PostgresReadPw with the same fallbacks to
	// PostgresUser and PostgresPw.
	PostgresReadDiscoveryHost string `json:"postgres_read_discovery_host"`
}

type Config = *ConfigStruct

func Load(location string) (config Config, err error) {
	file, err := os.Open(location)
	if err != nil {
		log.Println("error on config load: ", err)
		return config, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	err = decoder.Decode(&config)
	if err != nil {
		log.Println("invalid config json: ", err)
		return config, err
	}
	err = HandleEnvironmentVars(config)
	if err != nil {
		return config, err
	}
	return config, nil
}

var camel = regexp.MustCompile("(^[^A-Z]*|[A-Z]*)([A-Z][^A-Z]+|$)")

func fieldNameToEnvName(s string) string {
	var a []string
	for _, sub := range camel.FindAllStringSubmatch(s, -1) {
		if sub[1] != "" {
			a = append(a, sub[1])
		}
		if sub[2] != "" {
			a = append(a, sub[2])
		}
	}
	return strings.ToUpper(strings.Join(a, "_"))
}

// preparations for docker
//
// A value that does not parse as the type of its field is an error rather than a silent zero.
// Field kinds without an environment mapping are left untouched.
func HandleEnvironmentVars(config Config) error {
	configValue := reflect.Indirect(reflect.ValueOf(config))
	configType := configValue.Type()
	for index := 0; index < configType.NumField(); index++ {
		fieldName := configType.Field(index).Name
		fieldConfig := configType.Field(index).Tag.Get("config")
		envName := fieldNameToEnvName(fieldName)
		envValue := os.Getenv(envName)
		if envValue == "" {
			continue
		}
		if !strings.Contains(fieldConfig, "secret") {
			fmt.Println("use environment variable: ", envName, " = ", envValue)
		}
		field := configValue.Field(index)
		switch field.Kind() {
		case reflect.Int64:
			i, err := strconv.ParseInt(envValue, 10, 64)
			if err != nil {
				return fmt.Errorf("invalid value for %s: %w", envName, err)
			}
			field.SetInt(i)
		case reflect.Uint16:
			i, err := strconv.ParseUint(envValue, 10, 16)
			if err != nil {
				return fmt.Errorf("invalid value for %s: %w", envName, err)
			}
			field.SetUint(i)
		case reflect.String:
			field.SetString(envValue)
		case reflect.Bool:
			b, err := strconv.ParseBool(envValue)
			if err != nil {
				return fmt.Errorf("invalid value for %s: %w", envName, err)
			}
			field.SetBool(b)
		case reflect.Slice:
			val := []string{}
			for _, element := range strings.Split(envValue, ",") {
				val = append(val, strings.TrimSpace(element))
			}
			field.Set(reflect.ValueOf(val))
		}
	}
	return nil
}
