// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package main

import (
	"testing"

	"ariga.io/atlas/sql/sqlclient"
	"github.com/stretchr/testify/require"
)

func TestRedshiftDriverRegistered(t *testing.T) {
	require.True(t, sqlclient.HasDriver("redshift"))
}
