// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.
//

//go:build e2e
// +build e2e

package workflow

import (
	"context"
	"strings"

	"github.com/mattermost/mattermost-cloud/e2e/pkg"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
)

// NewTenantIsolationSuite creates a suite that checks two installations on
// shared database infrastructure cannot reach each other's data.
func NewTenantIsolationSuite(a, b *InstallationSuite, logger logrus.FieldLogger) *TenantIsolationSuite {
	return &TenantIsolationSuite{
		A:      a,
		B:      b,
		logger: logger.WithField("suite", "tenant-isolation"),
	}
}

// TenantIsolationSuite tests database isolation between two installations.
type TenantIsolationSuite struct {
	A, B   *InstallationSuite
	logger logrus.FieldLogger
}

// CheckDatabaseIsolation uses each installation's own database credentials to
// try to reach the other installation's database, in both directions. It
// fails if either can connect to, read, or write the other's data.
func (s *TenantIsolationSuite) CheckDatabaseIsolation(ctx context.Context) error {
	a, err := pkg.ParseTenantDB(s.A.Meta.ConnectionString)
	if err != nil {
		return errors.Wrapf(err, "installation %s connection string", s.A.Meta.InstallationID)
	}
	b, err := pkg.ParseTenantDB(s.B.Meta.ConnectionString)
	if err != nil {
		return errors.Wrapf(err, "installation %s connection string", s.B.Meta.InstallationID)
	}

	// Trying B's database name on A's endpoint only means something if both
	// installations are reached through the same endpoint.
	if a.Host != b.Host {
		return errors.Errorf("installations connect through different database hosts (%s and %s); cannot test isolation between them", a.Host, b.Host)
	}

	var violations []string
	for _, pair := range []struct {
		name             string
		attacker, victim pkg.TenantDB
	}{
		{"A to B", a, b},
		{"B to A", b, a},
	} {
		found, err := pkg.CheckCrossTenantAccess(ctx, pair.attacker, pair.victim, s.logger)
		if err != nil {
			return errors.Wrapf(err, "isolation check %s could not be completed", pair.name)
		}
		for _, v := range found {
			violations = append(violations, pair.name+": "+v)
		}
	}

	if len(violations) > 0 {
		return errors.Errorf("tenant isolation violated:\n  %s", strings.Join(violations, "\n  "))
	}

	s.logger.Info("Tenant isolation verified in both directions")

	return nil
}
