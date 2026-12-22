// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package csqlite

// Action is what SQLite asks an authorizer about: the action code Op and
// its four strings, each "" for NULL. HasB says B is not NULL: SQLite gives
// a PRAGMA without a value a NULL B, and one with an empty value "".
// Default says a SQLITE_FUNCTION comes from the DEFAULT of a column, which
// SQLite shows as it compiles a statement that stores or may use the
// default, and not from a call of the statement.
type Action struct {
	Op                int
	A, B, DB, Trigger string
	HasB, Default     bool
}

// Authorizer is an authorizer a program adds after the host's (goClassify in
// engine/os.c). It returns OK, AuthDeny or AuthIgnore.
type Authorizer func(Action) int

// The results of an Authorizer besides OK (sqlite3.h).
const (
	AuthDeny   = 1
	AuthIgnore = 2
)

// classifyUserOffset is goClassifyWord.user (engine/os.c).
const classifyUserOffset = 24

// authorizers holds the authorizers set on connections.
var authorizers table[Authorizer]

// SetAuthorizer has goClassify call fn for every action of the statements
// the connection prepares, after it has classified the action. nil removes
// it. A refusal of goClassify's own (a guarded PRAGMA) does not reach fn.
func (c *Conn) SetAuthorizer(fn Authorizer) {
	p := (*uintptr)(at(c.classifyWord() + classifyUserOffset))
	if *p != 0 {
		authorizers.remove(*p)
		*p = 0
	}
	if fn != nil {
		*p = authorizers.add(&fn)
	}
}

// host_authorize calls the authorizer of engine/host.h's struct
// host_authorize_args at a.
func host_authorize(sp, a uintptr) (ret uintptr) {
	defer failWith(sp, &ret, AuthDeny)
	fn := *authorizers.get(*(*uintptr)(at(a)))
	s := func(off uintptr) string { return cstring(*(*uintptr)(at(a + off))) }
	act := Action{Op: int(*(*int32)(at(a + 8))), A: s(16), B: s(24), DB: s(32), Trigger: s(40), HasB: *(*uintptr)(at(a + 24)) != 0, Default: *(*int32)(at(a + 48)) != 0}
	return uintptr(uint32(int32(authorize(fn, act))))
}

// authorize calls fn, and denies the action when fn panics: the statement
// fails to prepare and the connection stays usable.
func authorize(fn Authorizer, act Action) (r int) {
	defer func() {
		if recover() != nil {
			r = AuthDeny
		}
	}()
	return fn(act)
}
