// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.
//

//go:build e2e
// +build e2e

package workflow

import (
	"context"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func installationWithConnectionString(id, connectionString string) *InstallationSuite {
	return &InstallationSuite{Meta: InstallationSuiteMeta{InstallationID: id, ConnectionString: connectionString}}
}

func TestCheckDatabaseIsolation_InvalidSetup(t *testing.T) {
	logger := logrus.New()

	t.Run("different database hosts", func(t *testing.T) {
		suite := NewTenantIsolationSuite(
			installationWithConnectionString("a", "postgres://usera:passa@host-1:5432/dba"),
			installationWithConnectionString("b", "postgres://userb:passb@host-2:5432/dbb"),
			logger,
		)

		err := suite.CheckDatabaseIsolation(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different database hosts")
	})

	t.Run("unusable connection string does not leak the password", func(t *testing.T) {
		suite := NewTenantIsolationSuite(
			installationWithConnectionString("a", "postgres://usera:********@host-1:5432/dba"),
			installationWithConnectionString("b", "postgres://userb:passb@host-1:5432/dbb"),
			logger,
		)

		err := suite.CheckDatabaseIsolation(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "masked")
		assert.NotContains(t, err.Error(), "passb")
	})

	t.Run("not postgres", func(t *testing.T) {
		suite := NewTenantIsolationSuite(
			installationWithConnectionString("a", "mysql://usera:passa@host-1:3306/dba"),
			installationWithConnectionString("b", "postgres://userb:passb@host-1:5432/dbb"),
			logger,
		)

		require.Error(t, suite.CheckDatabaseIsolation(context.Background()))
	})
}
