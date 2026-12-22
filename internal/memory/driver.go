//go:build !nosqlite

package memory

import (
	// Register the pure-Go SQLite driver under the name "sqlite".
	_ "github.com/liustack/sqlite"
)

// sqliteLinked reports that the driver is part of this build.
const sqliteLinked = true
