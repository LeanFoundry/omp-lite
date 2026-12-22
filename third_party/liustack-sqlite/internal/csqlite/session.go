// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package csqlite

import (
	"math"
	"slices"
	"unsafe"
)

// Session records the rows a connection changes, as a changeset (SQLite's
// session extension). Delete it before the connection closes.
type Session struct {
	c *Conn
	p uintptr
}

// NewSession starts a session on schema. With rowid it also records the
// tables that have no PRIMARY KEY, by rowid (SQLITE_SESSION_OBJCONFIG_ROWID).
// It records no table until Attach.
func (c *Conn) NewSession(schema string, rowid bool) (*Session, error) {
	if err := c.brokenErr(); err != nil {
		return nil, err
	}
	a := c.args()
	name := a.str(schema)
	pp := a.word()
	if r := int(int32(sqlite3session_create(a.top, c.db, name, pp))); r != OK {
		return nil, c.errOf(r)
	}
	s := &Session{c: c, p: *(*uintptr)(at(pp))}
	if rowid {
		const objconfigRowid = 2 // SQLITE_SESSION_OBJCONFIG_ROWID
		a = c.args()
		v := a.word()
		*(*int32)(at(v)) = 1
		if r := int(int32(sqlite3session_object_config(a.top, s.p, objconfigRowid, v))); r != OK {
			s.Delete()
			return nil, &Error{code: r, msg: errstr(c.sp, r)}
		}
	}
	return s, nil
}

// Attach records the changes of table, or of every table of the schema
// when table is "".
func (s *Session) Attach(table string) error {
	if err := s.c.brokenErr(); err != nil {
		return err
	}
	a := s.c.args()
	var name uintptr
	if table != "" {
		name = a.str(table)
	}
	if r := int(int32(sqlite3session_attach(a.top, s.p, name))); r != OK {
		return &Error{code: r, msg: errstr(s.c.sp, r)}
	}
	return nil
}

// Changeset gives what the session recorded so far, nil when nothing.
func (s *Session) Changeset() ([]byte, error) {
	if err := s.c.brokenErr(); err != nil {
		return nil, err
	}
	a := s.c.args()
	pn, pc := a.word(), a.word()
	if r := int(int32(sqlite3session_changeset(a.top, s.p, pn, pc))); r != OK {
		return nil, &Error{code: r, msg: errstr(s.c.sp, r)}
	}
	n, p := int(*(*int32)(at(pn))), *(*uintptr)(at(pc))
	if p == 0 {
		return nil, nil
	}
	defer sqlite3_free(s.c.sp, p)
	if n == 0 {
		return nil, nil
	}
	return slices.Clone(bytesAt(p, n)), nil
}

// Delete ends the session. It may be called again.
func (s *Session) Delete() {
	if s.p != 0 && s.c.brokenErr() == nil {
		sqlite3session_delete(s.c.sp, s.p)
	}
	s.p = 0
}

// ApplyChangeset applies cs to the main database with the
// SQLITE_CHANGESETAPPLY_* flags, and stops at the first conflict with
// SQLITE_ABORT.
func (c *Conn) ApplyChangeset(cs []byte, flags int) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if len(cs) > math.MaxInt32 {
		return &Error{code: 18, msg: "string or blob too big"}
	}
	if len(cs) == 0 {
		return nil
	}
	p, done, err := c.stage(unsafe.SliceData(cs), len(cs))
	if err != nil {
		return err
	}
	defer done()
	return c.err(int(int32(go_changeset_apply(c.sp+stageRoom(len(cs)), c.db, uintptr(len(cs)), p, uintptr(flags)))))
}

// CountChanges gives how many row changes cs holds.
func (c *Conn) CountChanges(cs []byte) (int, error) {
	if err := c.brokenErr(); err != nil {
		return 0, err
	}
	if len(cs) > math.MaxInt32 {
		return 0, &Error{code: 18, msg: "string or blob too big"}
	}
	if len(cs) == 0 {
		return 0, nil
	}
	p, done, err := c.stage(unsafe.SliceData(cs), len(cs))
	if err != nil {
		return 0, err
	}
	defer done()
	a := args{c.sp + stageRoom(len(cs))}
	pp := a.word()
	if r := int(int32(sqlite3changeset_start(a.top, pp, uintptr(len(cs)), p))); r != OK {
		return 0, &Error{code: r, msg: errstr(c.sp, r)}
	}
	it := *(*uintptr)(at(pp))
	n := 0
	r := int(int32(sqlite3changeset_next(a.top, it)))
	for ; r == Row; r = int(int32(sqlite3changeset_next(a.top, it))) {
		n++
	}
	if fr := int(int32(sqlite3changeset_finalize(a.top, it))); r != Done || fr != OK {
		code := fr
		if r != Done {
			code = r
		}
		return 0, &Error{code: code, msg: "malformed changeset"}
	}
	return n, nil
}

// DBConfigBool sets the on/off option op of the connection
// (SQLITE_DBCONFIG_ENABLE_TRIGGER, SQLITE_DBCONFIG_ENABLE_FKEY and the like).
func (c *Conn) DBConfigBool(op int, on bool) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	v := uintptr(0)
	if on {
		v = 1
	}
	return c.err(int(int32(go_db_config_bool(c.sp, c.db, uintptr(op), v))))
}
