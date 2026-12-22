//go:build nosqlite

package modeldiscovery

// sqliteLinked is false when the package is built with the nosqlite tag, so
// the dependency closure can be priced without the driver. Discovery then runs
// without a cache.
const sqliteLinked = false
