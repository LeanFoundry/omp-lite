// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/rawhook"
)

func init() { rawhook.Conn = rawConn }

// rawConn is rawhook.Conn.
func rawConn(dc any) (*csqlite.Conn, error) {
	c, ok := dc.(*conn)
	if !ok {
		return nil, errors.New("sqlite: raw: not a connection of this driver")
	}
	if c.retired() {
		return nil, c.refusal()
	}
	if !c.raw {
		c.raw, c.alone = true, true
		c.dropQueries()
		c.dropWrites()
	}
	return c.c, nil
}
