// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

// Package raw gives a program the SQLite connection under a database/sql
// connection of the driver: SQLite's session extension, changeset apply,
// sqlite3_db_config and an authorizer.
//
// A connection raw has once never merges its writes with other
// connections' (group commit) and keeps no query between runs, for as long
// as it is open. Write with it inside BEGIN IMMEDIATE (the driver's default
// begin), so that its writes are its own. Delete each Session before the
// connection closes.
package raw

import (
	_ "github.com/liustack/sqlite" // fills rawhook in
	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/rawhook"
)

// The results of an authorizer.
const (
	AuthOK     = 0
	AuthDeny   = csqlite.AuthDeny
	AuthIgnore = csqlite.AuthIgnore
)

// The flags of ApplyChangeset (SQLITE_CHANGESETAPPLY_*).
const (
	ApplyNoSavepoint = 1
	ApplyInvert      = 2
	ApplyIgnoreNoop  = 4
	ApplyFKNoAction  = 8
)

// Options of DBConfigBool (SQLITE_DBCONFIG_*).
const (
	DBConfigEnableFKey    = 1002
	DBConfigEnableTrigger = 1003
)

// Conn is the SQLite connection under a driver.Conn. It holds while the
// program holds the database/sql connection, as in the function of
// sql.Conn.Raw, and is not safe for use by several goroutines at once.
type Conn struct{ c *csqlite.Conn }

// FromDriverConn gives the connection of dc, the driver.Conn sql.Conn.Raw
// gives to its function.
func FromDriverConn(dc any) (*Conn, error) {
	c, err := rawhook.Conn(dc)
	if err != nil {
		return nil, err
	}
	return &Conn{c}, nil
}

// Action is what SQLite asks an Authorizer about (sqlite3_set_authorizer):
// Op is the SQLITE_* action code, A and B its arguments, DB the schema and
// Trigger the trigger that acts, each "" when SQLite gives NULL. HasB says
// B is not NULL: a PRAGMA without a value has a NULL B, one with an empty
// value "". Default says a SQLITE_FUNCTION comes from the DEFAULT of a
// column (SQLite shows the functions of a default as it compiles a
// statement that stores or may use it), not from a call of the statement.
type Action = csqlite.Action

// Authorizer is called as SQLite prepares a statement, for each action of
// it. It returns AuthOK, AuthDeny or AuthIgnore. A panic in it denies the
// action.
type Authorizer = func(Action) int

// SetAuthorizer sets the authorizer of the connection, nil to remove it.
func (c *Conn) SetAuthorizer(fn Authorizer) {
	if fn == nil {
		c.c.SetAuthorizer(nil)
		return
	}
	c.c.SetAuthorizer(csqlite.Authorizer(fn))
}

// Session records the rows the connection changes, as a changeset.
type Session struct{ s *csqlite.Session }

// NewSession starts a session on schema (sqlite3session_create). With
// rowid it also records tables without a PRIMARY KEY, by rowid. It records
// no table until Attach.
func (c *Conn) NewSession(schema string, rowid bool) (*Session, error) {
	s, err := c.c.NewSession(schema, rowid)
	if err != nil {
		return nil, err
	}
	return &Session{s}, nil
}

// Attach records the changes of table, or of every table when table is "".
func (s *Session) Attach(table string) error { return s.s.Attach(table) }

// Changeset gives what the session recorded so far, nil when nothing.
func (s *Session) Changeset() ([]byte, error) { return s.s.Changeset() }

// Delete ends the session. It may be called again.
func (s *Session) Delete() { s.s.Delete() }

// ApplyChangeset applies cs to the main database with the Apply* flags
// (sqlite3changeset_apply_v2). It stops at the first conflict, with an
// error of code sqlite.ABORT.
func (c *Conn) ApplyChangeset(cs []byte, flags int) error { return c.c.ApplyChangeset(cs, flags) }

// CountChanges gives how many row changes cs holds.
func (c *Conn) CountChanges(cs []byte) (int, error) { return c.c.CountChanges(cs) }

// DBConfigBool turns the DBConfig* option op of the connection on or off.
func (c *Conn) DBConfigBool(op int, on bool) error { return c.c.DBConfigBool(op, on) }

// TotalChanges is the number of rows the connection changed since it opened
// (sqlite3_total_changes64).
func (c *Conn) TotalChanges() int64 { return c.c.TotalChanges() }
