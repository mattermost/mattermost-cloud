// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.
//

//go:build e2e
// +build e2e

package pkg

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/mattermost/mattermost-cloud/model"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTenantDB(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		db, err := ParseTenantDB("postgres://user1:pass1@pgbouncer.pgbouncer.svc.cluster.local:5432/db1?connect_timeout=10&sslmode=disable&binary_parameters=yes")
		require.NoError(t, err)
		assert.Equal(t, "user1", db.User)
		assert.Equal(t, "pass1", db.Password)
		assert.Equal(t, "pgbouncer.pgbouncer.svc.cluster.local:5432", db.Host)
		assert.Equal(t, "db1", db.Database)
		assert.Equal(t, "postgres://user1:pass1@pgbouncer.pgbouncer.svc.cluster.local:5432/db2?connect_timeout=10&sslmode=disable&binary_parameters=yes", db.ConnString("db2"))
	})

	t.Run("invalid", func(t *testing.T) {
		for name, dsn := range map[string]string{
			"mysql":       "mysql://user1:pass1@host:3306/db1",
			"no password": "postgres://user1@host:5432/db1",
			"masked":      "postgres://user1:********@host:5432/db1",
			"no database": "postgres://user1:pass1@host:5432",
			"garbage":     "::not a url::",
		} {
			_, err := ParseTenantDB(dsn)
			require.Error(t, err, name)
			assert.NotContains(t, err.Error(), "pass1", name)
		}
	})
}

type dsnParts struct{ host, query string }

func hostAndQueryFromDSN(t *testing.T, dsn string) dsnParts {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	return dsnParts{host: u.Host, query: u.RawQuery}
}

// openAdminInDatabase connects with the CLOUD_DATABASE credentials to another
// database on the same server.
func openAdminInDatabase(t *testing.T, adminDSN, database string) *sql.DB {
	t.Helper()
	u, err := url.Parse(adminDSN)
	require.NoError(t, err)
	u.Path = "/" + database
	db, err := sql.Open("postgres", u.String())
	require.NoError(t, err)
	require.NoError(t, db.Ping())
	return db
}

type probeTenant struct {
	TenantDB
	schema string
}

// setupProbeTenants provisions two tenants on the Postgres server pointed to
// by CLOUD_DATABASE, laid out like the pgbouncer provisioning path: a schema
// owned by each tenant, search_path set to "$user", and a Mattermost-like
// `users` table in that schema.
//
// With sharedDatabase both tenants live in one database as separate schemas
// (what the provisioner does when it packs installations together); otherwise
// each has its own database.
func setupProbeTenants(t *testing.T, sharedDatabase bool) (*sql.DB, probeTenant, probeTenant) {
	t.Helper()

	adminDSN := os.Getenv("CLOUD_DATABASE")
	if adminDSN == "" {
		t.Skip("CLOUD_DATABASE not set; skipping tenant isolation probe tests")
	}

	admin, err := sql.Open("postgres", adminDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	require.NoError(t, admin.Ping())

	suffix := strings.ToLower(model.NewID()[:8])
	hostQuery := hostAndQueryFromDSN(t, adminDSN)

	createDatabase := func(name string) string {
		database := fmt.Sprintf("probe_db_%s_%s", name, suffix)
		_, err := admin.Exec("CREATE DATABASE " + pq.QuoteIdentifier(database))
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pq.QuoteIdentifier(database)))
		})
		return database
	}

	sharedName := ""
	if sharedDatabase {
		sharedName = createDatabase("shared")
	}

	provision := func(name string) probeTenant {
		user := fmt.Sprintf("probe_user_%s_%s", name, suffix)
		database := sharedName
		if !sharedDatabase {
			database = createDatabase(name)
		}
		pt := probeTenant{
			TenantDB: TenantDB{
				User:     user,
				Password: "probe_password_" + model.NewID(),
				Host:     hostQuery.host,
				Database: database,
				Query:    hostQuery.query,
			},
			schema: user,
		}

		_, err := admin.Exec(fmt.Sprintf("CREATE USER %s WITH PASSWORD '%s'", pq.QuoteIdentifier(user), pt.Password))
		require.NoError(t, err)
		// Registered after the database cleanup, so it runs first and the
		// role can be dropped once its database is gone.
		t.Cleanup(func() {
			_, _ = admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pq.QuoteIdentifier(database)))
			_, _ = admin.Exec("DROP ROLE IF EXISTS " + pq.QuoteIdentifier(user))
		})

		adminInDB := openAdminInDatabase(t, adminDSN, database)
		defer adminInDB.Close()
		_, err = adminInDB.Exec(fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s", pq.QuoteIdentifier(user), pq.QuoteIdentifier(user)))
		require.NoError(t, err)
		_, err = adminInDB.Exec(fmt.Sprintf(`ALTER DATABASE %s SET search_path = "$user"`, pq.QuoteIdentifier(database)))
		require.NoError(t, err)
		_, err = adminInDB.Exec(fmt.Sprintf("CREATE TABLE %s.users (id text)", pq.QuoteIdentifier(user)))
		require.NoError(t, err)
		_, err = adminInDB.Exec(fmt.Sprintf("ALTER TABLE %s.users OWNER TO %s", pq.QuoteIdentifier(user), pq.QuoteIdentifier(user)))
		require.NoError(t, err)

		return pt
	}

	return admin, provision("a"), provision("b")
}

// grantOnVictim runs statements as the admin in the victim's database.
func grantOnVictim(t *testing.T, victim probeTenant, statements ...string) {
	t.Helper()

	db := openAdminInDatabase(t, os.Getenv("CLOUD_DATABASE"), victim.Database)
	defer db.Close()
	for _, statement := range statements {
		_, err := db.Exec(statement)
		require.NoError(t, err, statement)
	}
}

func usersTable(tenant probeTenant) string {
	return pq.QuoteIdentifier(tenant.schema) + ".users"
}

func TestCheckCrossTenantAccess(t *testing.T) {
	logger := logrus.New()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	t.Run("separate databases", func(t *testing.T) {
		t.Run("default Postgres privileges: connect is allowed, data is protected", func(t *testing.T) {
			_, a, b := setupProbeTenants(t, false)

			findings, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
			require.NoError(t, err)

			require.NotEmpty(t, findings.Violations)
			assert.Contains(t, findings.Violations[0], "can connect to database")
			for _, v := range findings.Violations {
				// The users table must stay protected. Creating a table in
				// public is Postgres-version dependent and only a warning.
				assert.NotContains(t, v, ".users", v)
				assert.NotContains(t, v, "create tables", v)
			}
		})

		t.Run("connect revoked from PUBLIC: no violations", func(t *testing.T) {
			admin, a, b := setupProbeTenants(t, false)
			for _, tenant := range []probeTenant{a, b} {
				_, err := admin.Exec(fmt.Sprintf("REVOKE ALL ON DATABASE %s FROM PUBLIC", pq.QuoteIdentifier(tenant.Database)))
				require.NoError(t, err)
				_, err = admin.Exec(fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s", pq.QuoteIdentifier(tenant.Database), pq.QuoteIdentifier(tenant.User)))
				require.NoError(t, err)
			}

			findings, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
			require.NoError(t, err)
			assert.Empty(t, findings.Violations)
		})

		t.Run("detects an over-granted tenant", func(t *testing.T) {
			_, a, b := setupProbeTenants(t, false)
			grantOnVictim(t, b,
				fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", pq.QuoteIdentifier(b.schema), pq.QuoteIdentifier(a.User)),
				fmt.Sprintf("GRANT ALL ON %s TO %s", usersTable(b), pq.QuoteIdentifier(a.User)),
			)

			findings, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
			require.NoError(t, err)

			joined := strings.Join(findings.Violations, "\n")
			for _, op := range []string{"read", "insert into", "update", "delete from"} {
				assert.Contains(t, joined, fmt.Sprintf("can %s %s.users", op, b.schema))
			}
		})

		t.Run("detects write-only grants", func(t *testing.T) {
			_, a, b := setupProbeTenants(t, false)
			grantOnVictim(t, b,
				fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", pq.QuoteIdentifier(b.schema), pq.QuoteIdentifier(a.User)),
				fmt.Sprintf("GRANT INSERT, UPDATE, DELETE ON %s TO %s", usersTable(b), pq.QuoteIdentifier(a.User)),
			)

			findings, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
			require.NoError(t, err)

			joined := strings.Join(findings.Violations, "\n")
			for _, op := range []string{"insert into", "update", "delete from"} {
				assert.Contains(t, joined, fmt.Sprintf("can %s %s.users", op, b.schema))
			}
			assert.NotContains(t, joined, fmt.Sprintf("can read %s.users", b.schema))
		})

		t.Run("probes leave nothing behind in the victim database", func(t *testing.T) {
			_, a, b := setupProbeTenants(t, false)

			_, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
			require.NoError(t, err)

			db := openAdminInDatabase(t, os.Getenv("CLOUD_DATABASE"), b.Database)
			defer db.Close()
			var leftovers int
			require.NoError(t, db.QueryRow("SELECT count(*) FROM pg_tables WHERE tablename = 'e2e_isolation_probe'").Scan(&leftovers))
			assert.Zero(t, leftovers)
		})
	})

	t.Run("shared database, separate schemas", func(t *testing.T) {
		t.Run("default privileges: no violations, own schema is not flagged", func(t *testing.T) {
			_, a, b := setupProbeTenants(t, true)
			require.Equal(t, a.Database, b.Database)

			for _, pair := range [][2]probeTenant{{a, b}, {b, a}} {
				findings, err := CheckCrossTenantAccess(ctx, pair[0].TenantDB, pair[1].TenantDB, logger)
				require.NoError(t, err)
				assert.Empty(t, findings.Violations)
			}
		})

		t.Run("detects access to another tenant's schema, not to its own", func(t *testing.T) {
			_, a, b := setupProbeTenants(t, true)
			grantOnVictim(t, b,
				fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", pq.QuoteIdentifier(b.schema), pq.QuoteIdentifier(a.User)),
				fmt.Sprintf("GRANT SELECT ON %s TO %s", usersTable(b), pq.QuoteIdentifier(a.User)),
			)

			findings, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
			require.NoError(t, err)

			require.Len(t, findings.Violations, 1, findings.Violations)
			assert.Contains(t, findings.Violations[0], fmt.Sprintf("can read %s.users", b.schema))
		})
	})

	t.Run("fails when the attacker cannot use its own database", func(t *testing.T) {
		_, a, b := setupProbeTenants(t, false)
		// Not a wrong password: CI Postgres may use trust auth, which accepts any.
		a.Database = "probe_db_does_not_exist"

		findings, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "control failed")
		assert.Empty(t, findings.Violations)
		assert.NotContains(t, err.Error(), a.Password)
	})

	t.Run("a connection failure that is not a denial is inconclusive, not isolation", func(t *testing.T) {
		admin, a, b := setupProbeTenants(t, false)
		// "too many connections": the server refuses the connection, but not
		// because the tenant is denied. (The admin is exempt from the limit.)
		_, err := admin.Exec(fmt.Sprintf("ALTER DATABASE %s CONNECTION LIMIT 0", pq.QuoteIdentifier(b.Database)))
		require.NoError(t, err)

		findings, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inconclusive")
		assert.Contains(t, err.Error(), "53300")
		assert.Empty(t, findings.Violations)
	})

	t.Run("refuses tenants on different hosts", func(t *testing.T) {
		_, a, b := setupProbeTenants(t, false)
		b.Host = "127.0.0.1:1"

		_, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different database hosts")
	})

	t.Run("refuses to compare a tenant with itself", func(t *testing.T) {
		_, a, _ := setupProbeTenants(t, false)

		_, err := CheckCrossTenantAccess(ctx, a.TenantDB, a.TenantDB, logger)
		require.Error(t, err)
	})
}

func TestIsAccessDenied(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		denied bool
	}{
		"insufficient privilege":     {&pq.Error{Code: "42501", Message: "permission denied for table users"}, true},
		"invalid password":           {&pq.Error{Code: "28P01", Message: "password authentication failed"}, true},
		"invalid authorization":      {&pq.Error{Code: "28000", Message: "role does not exist"}, true},
		"database does not exist":    {&pq.Error{Code: "3D000", Message: "database does not exist"}, true},
		"pgbouncer no such user":     {&pq.Error{Code: "08P01", Message: "no such user: someone"}, true},
		"pgbouncer no such database": {&pq.Error{Code: "08P01", Message: "no such database: db"}, true},
		"too many connections":       {&pq.Error{Code: "53300", Message: "too many connections"}, false},
		"query canceled":             {&pq.Error{Code: "57014", Message: "canceling statement due to user request"}, false},
		"undefined table":            {&pq.Error{Code: "42P01", Message: "relation does not exist"}, false},
		"deadline exceeded":          {context.DeadlineExceeded, false},
		"connection refused":         {fmt.Errorf("dial tcp 127.0.0.1:1: connect: connection refused"), false},
	} {
		assert.Equal(t, tc.denied, isAccessDenied(tc.err), name)
	}
}
