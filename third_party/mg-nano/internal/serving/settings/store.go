// Package settings builds immutable settings versions from a snapshot and
// publishes them.
//
// A snapshot carries the deployments and settings sections, and one price
// document per deployment. Build turns them into one Version: a store value
// wins over the environment, the environment over the built-in default. New
// requests read the current version once at admission and keep it for their
// whole lifetime; a later Publish never changes a version that a request
// already holds.
package settings

import (
	"sync/atomic"
	"time"
)

// Version is one immutable, validated settings snapshot. Nothing in it,
// including the maps, is modified after the version is published, and no
// map is shared with another version.
type Version struct {
	// Generation increases by one for every published version.
	Generation uint64
	// LoadedAt is when the loader finished assembling the version.
	LoadedAt time.Time

	// MasterKey is MODELGATEWAY_MASTER_KEY. Never log it.
	MasterKey string

	// Gateway and Router are the merged "gateway" and "router" sections with
	// defaults applied.
	Gateway GatewaySettings
	Router  RouterSettings

	// Deployments in the order of the snapshot's rows.
	Deployments []*Deployment

	// Warnings are the problems Build tolerated, such as unknown keys of a
	// section, in the order found. Build logs them once per version.
	Warnings []string

	byID   map[string]*Deployment
	byName map[string][]*Deployment
	// environ is the store's environment section. It wins over the process
	// environment.
	environ map[string]string
}

// Environment returns a variable the config sets in its environment section,
// and whether it sets it. The caller falls back to the process environment
// when it does not.
func (v *Version) Environment(name string) (string, bool) {
	s, ok := v.environ[name]
	return s, ok
}

// Deployment returns the deployment with the given id, or nil.
func (v *Version) Deployment(id string) *Deployment {
	return v.byID[id]
}

// DeploymentsFor returns the deployments serving a model group, in order.
func (v *Version) DeploymentsFor(group string) []*Deployment {
	return v.byName[group]
}

// index fills the lookup maps. Build calls it once before publishing.
func (v *Version) index() {
	v.byID = make(map[string]*Deployment, len(v.Deployments))
	v.byName = make(map[string][]*Deployment)
	for _, d := range v.Deployments {
		v.byID[d.ID] = d
		v.byName[d.Group] = append(v.byName[d.Group], d)
	}
}

// Store holds the version that new requests use and how fresh it is.
type Store struct {
	maxAge   time.Duration
	current  atomic.Pointer[Version]
	verified atomic.Int64 // unix nanoseconds of the last confirmation
}

// NewStore returns a store with no published version. A version stops
// admitting new requests maxAge after config last confirmed it.
func NewStore(maxAge time.Duration) *Store {
	return &Store{maxAge: maxAge}
}

// Current returns the published version, or nil before the first publish.
// It ignores freshness; use Admitting at admission.
func (s *Store) Current() *Version {
	return s.current.Load()
}

// Publish makes v the version for requests admitted from now on and marks it
// verified at the given time.
func (s *Store) Publish(v *Version, at time.Time) {
	s.current.Store(v)
	s.MarkVerified(at)
}

// MarkVerified records that config confirmed at the given time that the
// current version is still the latest.
func (s *Store) MarkVerified(at time.Time) {
	s.verified.Store(at.UnixNano())
}

// VerifiedAt returns the time of the last confirmation, or the zero time.
func (s *Store) VerifiedAt() time.Time {
	ns := s.verified.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// Admitting returns the current version and whether new requests may use
// it: a version must be published and confirmed within maxAge of now.
func (s *Store) Admitting(now time.Time) (*Version, bool) {
	v := s.current.Load()
	if v == nil {
		return nil, false
	}
	ns := s.verified.Load()
	if ns == 0 || now.Sub(time.Unix(0, ns)) > s.maxAge {
		return v, false
	}
	return v, true
}
