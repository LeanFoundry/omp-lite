// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package rawhook gives package raw the connection under a driver.Conn of
// the driver. Package sqlite fills it in as it is initialized.
package rawhook

import "github.com/liustack/sqlite/internal/csqlite"

// Conn gives the SQLite connection of dc, a driver.Conn of the driver, and
// takes it out of group commit and the query cache for good: its statements
// may be recorded by a session or seen by an authorizer, which SQLite asks
// only as it prepares a statement.
var Conn func(dc any) (*csqlite.Conn, error)
