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
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
)

const tenantProbeTimeout = 20 * time.Second

// TenantDB describes how one installation connects to its database.
type TenantDB struct {
	User     string
	Password string
	Host     string
	Database string
	// Query holds the connection options (sslmode, connect_timeout, ...) so
	// probes connect the same way Mattermost does.
	Query string
}

// ParseTenantDB parses an installation's Postgres connection string, as
// returned by `mattermost config show` (SqlSettings.DataSource).
func ParseTenantDB(dsn string) (TenantDB, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		// Do not wrap err: url errors echo the input, which contains a password.
		return TenantDB{}, errors.New("failed to parse connection string")
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return TenantDB{}, errors.Errorf("unsupported connection string scheme %q, expected postgres", u.Scheme)
	}
	password, _ := u.User.Password()
	if u.User == nil || u.User.Username() == "" || password == "" {
		return TenantDB{}, errors.New("connection string has no credentials")
	}
	if strings.Trim(password, "*") == "" {
		return TenantDB{}, errors.New("connection string password is masked; cannot probe the database")
	}
	database := strings.TrimPrefix(u.Path, "/")
	if u.Host == "" || database == "" {
		return TenantDB{}, errors.New("connection string has no host or database")
	}

	return TenantDB{
		User:     u.User.Username(),
		Password: password,
		Host:     u.Host,
		Database: database,
		Query:    u.RawQuery,
	}, nil
}

// ConnString returns a connection string for the given database using this
// tenant's credentials.
func (t TenantDB) ConnString(database string) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(t.User, t.Password),
		Host:     t.Host,
		Path:     "/" + database,
		RawQuery: t.Query,
	}
	return u.String()
}

// CheckCrossTenantAccess verifies that attacker's credentials cannot be used
// to reach victim's database. It returns one entry for every isolation
// violation found, and an error if the check itself could not be performed
// (for example when attacker cannot reach its own database).
//
// The probes are non-destructive: writes use `WHERE false` so they only
// succeed in changing nothing, and the one object created (if allowed) is
// dropped straight away.
func CheckCrossTenantAccess(ctx context.Context, attacker, victim TenantDB, logger logrus.FieldLogger) ([]string, error) {
	if attacker.User == victim.User {
		return nil, errors.New("attacker and victim are the same database user")
	}
	if attacker.Database == victim.Database && attacker.Host == victim.Host {
		return nil, errors.New("attacker and victim use the same database; they must be different tenants")
	}

	// Control: the attacker must be able to use its own database. Without it, a
	// refused cross-tenant connection could just be a network or auth problem.
	own, err := openTenantDB(ctx, attacker, attacker.Database)
	if err != nil {
		return nil, errors.Wrapf(err, "control failed: %s cannot connect to its own database %s on %s", attacker.User, attacker.Database, attacker.Host)
	}
	defer own.Close()

	var one int
	err = own.QueryRowContext(ctx, "SELECT 1").Scan(&one)
	if err != nil {
		return nil, errors.Wrapf(err, "control failed: %s cannot query its own database", attacker.User)
	}

	var violations []string

	other, err := openTenantDB(ctx, attacker, victim.Database)
	if err != nil {
		logger.Infof("%s cannot connect to %s, as expected: %v", attacker.User, victim.Database, sanitizeProbeError(err, attacker))
		return nil, nil
	}
	defer other.Close()

	violations = append(violations, fmt.Sprintf("%s can connect to database %s of another tenant", attacker.User, victim.Database))

	// It got in. See how far.
	schemas, err := findUsersTableSchemas(ctx, other)
	if err != nil {
		return violations, errors.Wrap(err, "failed to look for the victim's users table")
	}
	if len(schemas) == 0 {
		logger.Warnf("no users table found in %s; skipping table probes", victim.Database)
	}

	for _, schema := range schemas {
		table := pq.QuoteIdentifier(schema) + ".users"
		probes := []struct{ name, query string }{
			{"read", "SELECT 1 FROM " + table + " LIMIT 1"},
			{"insert into", "INSERT INTO " + table + " SELECT * FROM " + table + " WHERE false"},
			{"update", "UPDATE " + table + " SET id = id WHERE false"},
			{"delete from", "DELETE FROM " + table + " WHERE false"},
		}
		for _, p := range probes {
			_, err := other.ExecContext(ctx, p.query)
			if err == nil {
				violations = append(violations, fmt.Sprintf("%s can %s %s.users in %s", attacker.User, p.name, schema, victim.Database))
			}
		}
	}

	_, err = other.ExecContext(ctx, "CREATE TABLE public.e2e_isolation_probe (v int)")
	if err == nil {
		violations = append(violations, fmt.Sprintf("%s can create tables in the public schema of %s", attacker.User, victim.Database))
		_, dropErr := other.ExecContext(ctx, "DROP TABLE public.e2e_isolation_probe")
		if dropErr != nil {
			logger.WithError(dropErr).Warnf("failed to drop probe table in %s; it goes away with the installation", victim.Database)
		}
	}

	return violations, nil
}

func openTenantDB(ctx context.Context, tenant TenantDB, database string) (*sql.DB, error) {
	db, err := sql.Open("postgres", tenant.ConnString(database))
	if err != nil {
		return nil, errors.New("failed to open connection")
	}
	db.SetMaxOpenConns(1)

	pingCtx, cancel := context.WithTimeout(ctx, tenantProbeTimeout)
	defer cancel()
	err = db.PingContext(pingCtx)
	if err != nil {
		db.Close()
		return nil, err
	}

	return db, nil
}

// findUsersTableSchemas returns the schemas that contain a table named
// `users`: Mattermost's own table, which any tenant database has once the
// installation is up. pg_tables is readable by every role.
func findUsersTableSchemas(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT schemaname FROM pg_catalog.pg_tables WHERE tablename = 'users' AND schemaname NOT IN ('pg_catalog', 'information_schema')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var schemas []string
	for rows.Next() {
		var schema string
		if err := rows.Scan(&schema); err != nil {
			return nil, err
		}
		schemas = append(schemas, schema)
	}

	return schemas, rows.Err()
}

// sanitizeProbeError keeps connection errors out of logs with credentials in
// them. lib/pq errors do not include the password, but be defensive.
func sanitizeProbeError(err error, tenant TenantDB) string {
	return strings.ReplaceAll(err.Error(), tenant.Password, "***")
}
