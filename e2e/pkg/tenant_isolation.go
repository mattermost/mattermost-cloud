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

// checkTimeout bounds a whole CheckCrossTenantAccess call: a statement stuck
// behind a lock must not hang the test run.
const checkTimeout = 2 * time.Minute

// IsolationFindings is the outcome of a cross-tenant access check.
type IsolationFindings struct {
	// Violations are isolation failures. Any of them should fail the test.
	Violations []string
	// Warnings are weaknesses that are known and tracked separately (for
	// example Postgres letting every role create objects in the public
	// schema). They are reported, but should not fail the test.
	Warnings []string
}

// CheckCrossTenantAccess verifies that attacker's credentials cannot be used
// to reach victim's data. It returns the isolation findings, and an error if
// the check could not be completed or was inconclusive (for example when
// attacker cannot reach its own database, or a connection fails for a reason
// other than being denied).
//
// Two layouts are supported. Tenants with their own database must not be able
// to connect to each other's. Tenants that share a database (separate schemas,
// as the pgbouncer provisioning does) are already connected, so there the
// probes cover the other tenants' schemas only, never the attacker's own.
//
// The probes are non-destructive: writes use `WHERE false`, and the one object
// create is attempted in a transaction that is always rolled back.
func CheckCrossTenantAccess(ctx context.Context, attacker, victim TenantDB, logger logrus.FieldLogger) (IsolationFindings, error) {
	var findings IsolationFindings

	if attacker.User == victim.User {
		return findings, errors.New("attacker and victim are the same database user")
	}

	// Trying the victim's database name on the attacker's endpoint only means
	// something if both are reached through the same endpoint.
	if attacker.Host != victim.Host {
		return findings, errors.Errorf("tenants connect through different database hosts (%s and %s); cannot test isolation between them", attacker.Host, victim.Host)
	}

	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	shared := attacker.Host == victim.Host && attacker.Database == victim.Database

	// Control: the attacker must be able to use its own database. Without it, a
	// refused cross-tenant connection could just be a network or auth problem.
	own, err := openTenantDB(ctx, attacker, attacker.Database)
	if err != nil {
		return findings, errors.Errorf("control failed: %s cannot connect to its own database %s on %s: %s", attacker.User, attacker.Database, attacker.Host, describeProbeError(err, attacker))
	}
	defer own.Close()

	var one int
	err = own.QueryRowContext(ctx, "SELECT 1").Scan(&one)
	if err != nil {
		return findings, errors.Errorf("control failed: %s cannot query its own database: %s", attacker.User, describeProbeError(err, attacker))
	}

	other := own
	if !shared {
		other, err = openTenantDB(ctx, attacker, victim.Database)
		if err != nil {
			if isAccessDenied(err) {
				logger.Infof("%s cannot connect to %s, as expected: %s", attacker.User, victim.Database, describeProbeError(err, attacker))
				return findings, nil
			}
			// A timeout or network error says nothing about isolation.
			return findings, errors.Errorf("inconclusive: connecting %s to %s failed without being denied: %s", attacker.User, victim.Database, describeProbeError(err, attacker))
		}
		defer other.Close()

		findings.Violations = append(findings.Violations, fmt.Sprintf("%s can connect to database %s of another tenant", attacker.User, victim.Database))
	}

	// It is in. See how far.
	schemas, err := findUsersTableSchemas(ctx, other)
	if err != nil {
		return findings, errors.Errorf("failed to look for the victim's users table: %s", describeProbeError(err, attacker))
	}

	probed := 0
	for _, schema := range schemas {
		if shared && schema == attacker.User {
			// The attacker's own schema: it is meant to have access.
			continue
		}
		probed++

		// None of these statements read the table, so a write-only grant is
		// detected too. WHERE false makes them no-ops when they are allowed.
		table := pq.QuoteIdentifier(schema) + ".users"
		probes := []struct{ name, query string }{
			{"read", "SELECT 1 FROM " + table + " LIMIT 1"},
			{"insert into", "INSERT INTO " + table + " (id) SELECT 'e2e-isolation-probe' WHERE false"},
			{"update", "UPDATE " + table + " SET id = 'e2e-isolation-probe' WHERE false"},
			{"delete from", "DELETE FROM " + table + " WHERE false"},
		}
		for _, p := range probes {
			_, err := other.ExecContext(ctx, p.query)
			if err == nil {
				findings.Violations = append(findings.Violations, fmt.Sprintf("%s can %s %s.users in %s", attacker.User, p.name, schema, victim.Database))
				continue
			}
			if !isAccessDenied(err) {
				return findings, errors.Errorf("inconclusive: trying to %s %s.users as %s failed without being denied: %s", p.name, schema, attacker.User, describeProbeError(err, attacker))
			}
		}
	}
	if probed == 0 {
		logger.Warnf("no users table found in %s outside %s's own schema; table probes skipped", victim.Database, attacker.User)
	}

	if created, err := canCreateInPublicSchema(ctx, other); err != nil {
		logger.Warnf("could not probe table creation in %s: %s", victim.Database, describeProbeError(err, attacker))
	} else if created {
		findings.Warnings = append(findings.Warnings, fmt.Sprintf("%s can create tables in the public schema of %s", attacker.User, victim.Database))
	}

	return findings, nil
}

// canCreateInPublicSchema tries to create a table in the public schema and
// always rolls the attempt back, so nothing is left behind either way.
func canCreateInPublicSchema(ctx context.Context, db *sql.DB) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, "CREATE TABLE public.e2e_isolation_probe (v int)")
	if err == nil {
		return true, nil
	}
	if isAccessDenied(err) {
		return false, nil
	}

	return false, err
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

// isAccessDenied reports whether err is the database refusing the tenant:
// failed authentication, missing privileges, or the proxy not knowing the
// user or database. Timeouts and network errors are not denials.
func isAccessDenied(err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return false
	}

	code := string(pqErr.Code)
	if strings.HasPrefix(code, "28") || code == "42501" || code == "3D000" {
		return true
	}

	// pgbouncer reports some refusals with its own SQLSTATE codes.
	message := strings.ToLower(pqErr.Message)
	for _, denied := range []string{"no such user", "no such database", "authentication failed", "permission denied"} {
		if strings.Contains(message, denied) {
			return true
		}
	}

	return false
}

// describeProbeError renders an error for logs and messages, with the SQLSTATE
// when there is one, and never the tenant's password.
func describeProbeError(err error, tenant TenantDB) string {
	message := err.Error()
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		message = fmt.Sprintf("%s (SQLSTATE %s)", pqErr.Message, pqErr.Code)
	}

	return strings.ReplaceAll(message, tenant.Password, "***")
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
