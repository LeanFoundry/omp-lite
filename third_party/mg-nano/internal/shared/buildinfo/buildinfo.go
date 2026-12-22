// Package buildinfo reads a component's commit record and holds the record of the running process.
//
// The record is the JSON file {"git_commit":"<sha>"} that the component repository's pre-commit and post-commit
// hooks (scripts/hooks/version-hook) write: the commit before the one that contains it, so a deployment built
// from commit C reports C^, which scripts/wait-previous-version.sh compares with the checkout's HEAD^.
// A component embeds its record and registers it once, from an init function, with SetComponent; startup
// records, the stats push and HTTP endpoints read it with Component.
package buildinfo

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"sync/atomic"
)

// Unknown is the commit of a record that is missing, unreadable or empty, and of a process that registered none.
const Unknown = "unknown"

// Record is the content of a component's commit record.
type Record struct {
	GitCommit string `json:"git_commit"`
}

// ReadRecord reads the record at path in fsys. On any error it returns a Record with GitCommit Unknown along with
// the error, so callers that only report the value can ignore the error. An empty commit reads as Unknown.
func ReadRecord(fsys fs.FS, path string) (Record, error) {
	data, err := fs.ReadFile(fsys, path)
	if err != nil {
		return Record{GitCommit: Unknown}, fmt.Errorf("buildinfo: read %s: %w", path, err)
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return Record{GitCommit: Unknown}, fmt.Errorf("buildinfo: parse %s: %w", path, err)
	}
	r.GitCommit = strings.TrimSpace(r.GitCommit)
	if r.GitCommit == "" {
		r.GitCommit = Unknown
	}
	return r, nil
}

var component atomic.Pointer[Record]

// SetComponent registers the running component's record. An empty commit is stored as Unknown.
func SetComponent(r Record) {
	r.GitCommit = strings.TrimSpace(r.GitCommit)
	if r.GitCommit == "" {
		r.GitCommit = Unknown
	}
	component.Store(&r)
}

// Component returns the record registered with SetComponent, or a Record with GitCommit Unknown.
func Component() Record {
	if r := component.Load(); r != nil {
		return *r
	}
	return Record{GitCommit: Unknown}
}
