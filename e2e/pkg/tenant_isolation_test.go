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
// by CLOUD_DATABASE, laid out like the pgbouncer provisioning path: a database
// per tenant with a schema owned by the tenant, search_path set to "$user",
// and a Mattermost-like `users` table.
func setupProbeTenants(t *testing.T) (*sql.DB, probeTenant, probeTenant) {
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

	provision := func(name string) probeTenant {
		user := fmt.Sprintf("probe_user_%s_%s", name, suffix)
		pt := probeTenant{
			TenantDB: TenantDB{
				User:     user,
				Password: "probe_password_" + model.NewID(),
				Host:     hostQuery.host,
				Database: fmt.Sprintf("probe_db_%s_%s", name, suffix),
				Query:    hostQuery.query,
			},
			schema: user,
		}

		_, err := admin.Exec(fmt.Sprintf("CREATE USER %s WITH PASSWORD '%s'", pq.QuoteIdentifier(user), pt.Password))
		require.NoError(t, err)
		_, err = admin.Exec("CREATE DATABASE " + pq.QuoteIdentifier(pt.Database))
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pq.QuoteIdentifier(pt.Database)))
			_, _ = admin.Exec("DROP ROLE IF EXISTS " + pq.QuoteIdentifier(user))
		})

		// Inside the tenant's database, as the admin: schema owned by the tenant.
		adminInDB := openAdminInDatabase(t, adminDSN, pt.Database)
		defer adminInDB.Close()
		_, err = adminInDB.Exec(fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s", pq.QuoteIdentifier(user), pq.QuoteIdentifier(user)))
		require.NoError(t, err)
		_, err = adminInDB.Exec(fmt.Sprintf(`ALTER DATABASE %s SET search_path = "$user"`, pq.QuoteIdentifier(pt.Database)))
		require.NoError(t, err)
		_, err = adminInDB.Exec(fmt.Sprintf("CREATE TABLE %s.users (id text)", pq.QuoteIdentifier(user)))
		require.NoError(t, err)
		_, err = adminInDB.Exec(fmt.Sprintf("ALTER TABLE %s.users OWNER TO %s", pq.QuoteIdentifier(user), pq.QuoteIdentifier(user)))
		require.NoError(t, err)

		return pt
	}

	return admin, provision("a"), provision("b")
}

func TestCheckCrossTenantAccess(t *testing.T) {
	logger := logrus.New()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t.Run("default Postgres privileges: connect is allowed, data is protected", func(t *testing.T) {
		_, a, b := setupProbeTenants(t)

		violations, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
		require.NoError(t, err)

		require.NotEmpty(t, violations)
		assert.Contains(t, violations[0], "can connect to database")
		for _, v := range violations {
			// The users table must stay protected. (Creating a table in
			// public is Postgres-version dependent, so not asserted here.)
			assert.NotContains(t, v, ".users", v)
		}
	})

	t.Run("connect revoked from PUBLIC: no violations", func(t *testing.T) {
		admin, a, b := setupProbeTenants(t)
		for _, tenant := range []probeTenant{a, b} {
			_, err := admin.Exec(fmt.Sprintf("REVOKE ALL ON DATABASE %s FROM PUBLIC", pq.QuoteIdentifier(tenant.Database)))
			require.NoError(t, err)
			_, err = admin.Exec(fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s", pq.QuoteIdentifier(tenant.Database), pq.QuoteIdentifier(tenant.User)))
			require.NoError(t, err)
		}

		violations, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
		require.NoError(t, err)
		assert.Empty(t, violations)
	})

	t.Run("detects an over-granted tenant", func(t *testing.T) {
		_, a, b := setupProbeTenants(t)

		// Break isolation on purpose: let a read, write and use b's schema.
		adminInB := openAdminInDatabase(t, os.Getenv("CLOUD_DATABASE"), b.Database)
		defer adminInB.Close()
		_, err := adminInB.Exec(fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", pq.QuoteIdentifier(b.schema), pq.QuoteIdentifier(a.User)))
		require.NoError(t, err)
		_, err = adminInB.Exec(fmt.Sprintf("GRANT ALL ON %s.users TO %s", pq.QuoteIdentifier(b.schema), pq.QuoteIdentifier(a.User)))
		require.NoError(t, err)

		violations, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
		require.NoError(t, err)

		joined := strings.Join(violations, "\n")
		for _, op := range []string{"read", "insert into", "update", "delete from"} {
			assert.Contains(t, joined, fmt.Sprintf("can %s %s.users", op, b.schema))
		}
	})

	t.Run("fails when the attacker cannot use its own database", func(t *testing.T) {
		_, a, b := setupProbeTenants(t)
		// Not a wrong password: CI Postgres may use trust auth, which accepts any.
		a.Database = "probe_db_does_not_exist"

		violations, err := CheckCrossTenantAccess(ctx, a.TenantDB, b.TenantDB, logger)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "control failed")
		assert.Empty(t, violations)
		assert.NotContains(t, err.Error(), a.Password)
	})

	t.Run("refuses to compare a tenant with itself", func(t *testing.T) {
		_, a, _ := setupProbeTenants(t)

		_, err := CheckCrossTenantAccess(ctx, a.TenantDB, a.TenantDB, logger)
		require.Error(t, err)
	})
}
