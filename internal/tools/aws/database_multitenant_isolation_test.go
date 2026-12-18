// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.
//

package aws

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mattermost/mattermost-cloud/model"
	"github.com/stretchr/testify/require"
)

// tenantConnString returns a connection string for the given user and
// database on the same Postgres server pointed to by adminDSN.
func tenantConnString(t *testing.T, adminDSN, user, password, database string) string {
	t.Helper()

	u, err := url.Parse(adminDSN)
	require.NoError(t, err)
	u.User = url.UserPassword(user, password)
	u.Path = "/" + database

	return u.String()
}

type isolationTenant struct {
	database string
	user     string
	password string
}

// TestMultitenantPostgresTenantIsolation provisions two tenants on the same
// Postgres server using the same SQL helpers the provisioner uses against RDS,
// then verifies that one tenant's credentials cannot be used to read the
// other tenant's data.
//
// Note: this does not assert that a tenant cannot connect to, or create
// objects in, another tenant's database. Provisioning does not currently
// prevent that (Postgres grants CONNECT to PUBLIC by default, and on
// Postgres 14 anyone can create objects in the public schema).
//
// It needs a Postgres server where CLOUD_DATABASE points to a superuser, the
// same one used by the store tests (see `make unittest`). It is skipped
// otherwise.
func TestMultitenantPostgresTenantIsolation(t *testing.T) {
	adminDSN := os.Getenv("CLOUD_DATABASE")
	if adminDSN == "" {
		t.Skip("CLOUD_DATABASE not set; skipping Postgres tenant isolation test")
	}

	admin, err := sql.Open("postgres", adminDSN)
	require.NoError(t, err)
	// Registered first so it runs last: the tenant cleanups below still need
	// the admin connection (a defer would close it before t.Cleanup runs).
	t.Cleanup(func() { _ = admin.Close() })
	require.NoError(t, admin.Ping())

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	suffix := strings.ToLower(model.NewID()[:8])
	newTenant := func(name string) isolationTenant {
		return isolationTenant{
			database: fmt.Sprintf("iso_db_%s_%s", name, suffix),
			user:     fmt.Sprintf("iso_user_%s_%s", name, suffix),
			password: "iso_password_" + model.NewID(),
		}
	}
	tenants := []isolationTenant{newTenant("a"), newTenant("b")}
	tenantA, tenantB := tenants[0], tenants[1]

	// Provision tenants exactly like runProvisionSQLCommands does.
	d := &RDSMultitenantDatabase{
		databaseType: model.DatabaseEngineTypePostgres,
		db:           admin,
	}
	for _, tenant := range tenants {
		tenant := tenant
		t.Cleanup(func() {
			// Not tied to the test context as it may be cancelled by now.
			_, err := admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", tenant.database))
			if err != nil {
				t.Logf("failed to drop database %s: %v", tenant.database, err)
			}
			_, err = admin.Exec(fmt.Sprintf("DROP ROLE IF EXISTS %s", tenant.user))
			if err != nil {
				t.Logf("failed to drop role %s: %v", tenant.user, err)
			}
		})

		require.NoError(t, d.ensureDatabaseIsCreated(ctx, tenant.database))
		require.NoError(t, d.ensureDatabaseUserIsCreated(ctx, tenant.user, tenant.password))
		require.NoError(t, d.ensureDatabaseUserHasFullPermissions(ctx, tenant.database, tenant.user))
	}

	open := func(t *testing.T, user isolationTenant, database string) (*sql.DB, error) {
		db, err := sql.Open("postgres", tenantConnString(t, adminDSN, user.user, user.password, database))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })

		return db, db.PingContext(ctx)
	}

	// Positive control: each tenant can use its own database. Without this a
	// failed cross-tenant connection could just be a networking or auth
	// problem.
	for _, tenant := range tenants {
		db, err := open(t, tenant, tenant.database)
		require.NoError(t, err, "tenant %s must be able to connect to its own database", tenant.user)

		_, err = db.ExecContext(ctx, "CREATE TABLE secrets (value text)")
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, "INSERT INTO secrets VALUES ($1)", "data-of-"+tenant.user)
		require.NoError(t, err)
	}

	t.Run("tenant cannot read another tenant's data", func(t *testing.T) {
		for _, c := range []struct{ from, to isolationTenant }{
			{tenantA, tenantB},
			{tenantB, tenantA},
		} {
			db, err := open(t, c.from, c.to.database)
			if err != nil {
				// Not being able to connect at all also keeps the data safe.
				continue
			}

			var value string
			err = db.QueryRowContext(ctx, "SELECT value FROM secrets").Scan(&value)
			require.Error(t, err, "%s must not be able to read %s's data, but read %q", c.from.user, c.to.user, value)
			require.Contains(t, err.Error(), "permission denied")
		}
	})
	t.Run("tenant cannot write to another tenant's data", func(t *testing.T) {
		writes := []struct{ name, query string }{
			{"insert", "INSERT INTO secrets VALUES ('planted')"},
			{"update", "UPDATE secrets SET value = 'tampered'"},
			{"delete", "DELETE FROM secrets"},
			{"truncate", "TRUNCATE secrets"},
			{"drop", "DROP TABLE secrets"},
		}

		for _, c := range []struct{ from, to isolationTenant }{
			{tenantA, tenantB},
			{tenantB, tenantA},
		} {
			db, err := open(t, c.from, c.to.database)
			if err != nil {
				// Not being able to connect at all also keeps the data safe.
				continue
			}

			for _, w := range writes {
				_, err = db.ExecContext(ctx, w.query)
				require.Error(t, err, "%s must not be able to %s in %s's table", c.from.user, w.name, c.to.user)
				// Postgres words the denial differently depending on the
				// statement (e.g. DROP reports "must be owner").
				require.Regexp(t, "permission denied|must be owner", err.Error(), w.name)
			}
		}

		// The owners' data must be untouched.
		for _, tenant := range tenants {
			db, err := open(t, tenant, tenant.database)
			require.NoError(t, err)

			var values []string
			rows, err := db.QueryContext(ctx, "SELECT value FROM secrets")
			require.NoError(t, err)
			defer rows.Close()
			for rows.Next() {
				var v string
				require.NoError(t, rows.Scan(&v))
				values = append(values, v)
			}
			require.Equal(t, []string{"data-of-" + tenant.user}, values)
		}
	})
}
