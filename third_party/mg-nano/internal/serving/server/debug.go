package server

import (
	"embed"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/shared/buildinfo"
)

// buildRecordPath is serving's commit record: the commit before the one that contains it, kept by the repository's
// hooks (scripts/install-version-hook.sh internal/server/build-info/git-commit.json).
const buildRecordPath = "build-info/git-commit.json"

//go:embed build-info/git-commit.json
var buildRecord embed.FS

func init() {
	// A missing or malformed record yields "unknown", which /debug/version/previous and the startup record report.
	r, _ := buildinfo.ReadRecord(buildRecord, buildRecordPath)
	buildinfo.SetComponent(r)
}

// newDebugEndpoint serves the record as /debug/version/previous, unless enabled parses as false. The body is fixed
// when the routes are built.
func newDebugEndpoint(enabled string, record buildinfo.Record) http.Handler {
	if on, err := strconv.ParseBool(strings.TrimSpace(enabled)); err == nil && !on {
		return nil
	}
	body, _ := json.Marshal(record)
	body = append(body, '\n')
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
}
