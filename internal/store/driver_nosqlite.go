//go:build nosqlite

package store

// sqliteLinked is false when the package is built with the nosqlite tag, so
// the dependency closure can be priced without the driver. Open reports an
// error and no store is usable.
const sqliteLinked = false
