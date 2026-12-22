//go:build nosqlite

package memory

// sqliteLinked is false when the package is built with the nosqlite tag, so
// the dependency closure can be priced without the driver. Open reports
// ErrNoSQLite and no store is usable.
const sqliteLinked = false
