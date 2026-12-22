// Package pricing defines the JSON price document and evaluates the cost of a
// call against it.
//
// A document holds an ordered list of rate sets. Each set is the complete set of
// rates for one condition; the first set whose condition matches the call wins
// and the last set is the unconditional base. Token rates are numbers per
// UnitTokens tokens; rates of non-token units are per single unit.
//
// The unit rate keys and what one unit is:
//
//	request       one request
//	image         one image returned (a price that depends on the request is
//	              chosen with the size and quality conditions of a rate set)
//	audio_input   one second of input audio (transcription)
//	audio_output  one second of output audio (speech)
//	character     one character of input text (speech)
//	query         one search query, or one rerank search unit
//	web_search    one web search the model ran
//
// A document may mix token and unit rates.
package pricing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// SchemaVersion is the only document schema this package reads.
const SchemaVersion = 1

// Token classes. Usage counts them disjointly: Input is uncached input only.
const (
	Input        = "input"
	Output       = "output"
	Reasoning    = "reasoning" // priced at the output rate when the set has no reasoning rate
	CacheRead    = "cache_read"
	CacheWrite5m = "cache_write_5m"
	CacheWrite1h = "cache_write_1h"
)

// Non-token units; Usage.Units counts them by these keys.
const (
	Request     = "request"
	Image       = "image"
	AudioInput  = "audio_input"  // per second of input audio
	AudioOutput = "audio_output" // per second of output audio
	Character   = "character"    // per character of input text
	Query       = "query"        // per search query or rerank search unit
	WebSearch   = "web_search"
)

// Values the size and quality conditions take when the request names none.
const (
	DefaultSize    = "1024x1024"
	DefaultQuality = "standard"
)

// Service tiers a rate set can be conditioned on.
const (
	TierPriority = "priority"
	TierFlex     = "flex"
	TierBatch    = "batch"
)

var tokenClasses = []string{Input, Output, Reasoning, CacheRead, CacheWrite5m, CacheWrite1h}
var unitClasses = []string{Request, Image, AudioInput, AudioOutput, Character, Query, WebSearch}
var serviceTiers = []string{TierPriority, TierFlex, TierBatch}

var sizePattern = regexp.MustCompile(`^[1-9][0-9]*x[1-9][0-9]*$`)
var qualityPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Document is one model's price document.
type Document struct {
	Schema     int               `json:"schema"`
	Currency   string            `json:"currency"`
	UnitTokens int64             `json:"unit_tokens"`
	Windows    map[string]Window `json:"windows,omitempty"`
	RateSets   []RateSet         `json:"rate_sets"`
}

// Window is a named recurring time range in a time zone: on each of Days, from
// From (inclusive) to To (exclusive), in TZ's local time. A range whose To is
// not after From wraps midnight and ends on the next day, so it belongs to the
// day it starts on; From equal to To is the whole 24 hours from From.
type Window struct {
	TZ   string   `json:"tz"`
	Days []string `json:"days"`
	From string   `json:"from"` // HH:MM
	To   string   `json:"to"`
}

// RateSet is the complete rates for one condition.
type RateSet struct {
	Name  string             `json:"name"` // reported as the price tier; empty for the base set
	When  *When              `json:"when,omitempty"`
	Rates map[string]float64 `json:"rates"`
}

// When is the condition of a rate set. Every field present must match.
type When struct {
	// PromptTokensOver matches when total prompt tokens (uncached input plus
	// cache reads and writes) exceed it. A prompt equal to it is not over.
	PromptTokensOver *int64 `json:"prompt_tokens_over,omitempty"`
	Window           string `json:"window,omitempty"`
	ServiceTier      string `json:"service_tier,omitempty"`
	// Size is the requested image size as WxH, for example 1024x1792. A call
	// that names no size is 1024x1024.
	Size string `json:"size,omitempty"`
	// Quality is the requested image quality, for example hd. A call that
	// names no quality is standard.
	Quality string `json:"quality,omitempty"`
}

func (w *When) empty() bool {
	return w == nil || (w.PromptTokensOver == nil && w.Window == "" && w.ServiceTier == "" && w.Size == "" && w.Quality == "")
}

// Parse decodes and validates a price document. Unknown fields are errors.
func Parse(data []byte) (*Document, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var d Document
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("pricing: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("pricing: trailing data after the document")
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

var hhmm = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)
var weekdays = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

// Validate checks the document: schema, currency, unit, windows, the rate sets
// and their order. A document that passes can be evaluated by Cost.
func (d *Document) Validate() error {
	if d == nil {
		return errors.New("pricing: nil document")
	}
	if d.Schema != SchemaVersion {
		return fmt.Errorf("pricing: schema %d is not supported, want %d", d.Schema, SchemaVersion)
	}
	if strings.TrimSpace(d.Currency) == "" {
		return errors.New("pricing: currency is required")
	}
	if d.UnitTokens <= 0 {
		return errors.New("pricing: unit_tokens must be positive")
	}
	for name, w := range d.Windows {
		if err := w.validate(); err != nil {
			return fmt.Errorf("pricing: window %q: %w", name, err)
		}
	}
	if len(d.RateSets) == 0 {
		return errors.New("pricing: rate_sets is empty")
	}
	seen := map[string]bool{}
	for i, rs := range d.RateSets {
		last := i == len(d.RateSets)-1
		if rs.Name != "" {
			if seen[rs.Name] {
				return fmt.Errorf("pricing: rate set name %q is used twice", rs.Name)
			}
			seen[rs.Name] = true
		}
		if last {
			if !rs.When.empty() {
				return errors.New("pricing: the last rate set is the base and must have no condition")
			}
		} else {
			if rs.Name == "" {
				return fmt.Errorf("pricing: rate set %d needs a name", i)
			}
			if rs.When.empty() {
				return fmt.Errorf("pricing: rate set %q has no condition, so the sets after it are unreachable", rs.Name)
			}
		}
		if err := d.validateWhen(rs.When); err != nil {
			return fmt.Errorf("pricing: rate set %q: %w", rs.Name, err)
		}
		if err := rs.validateRates(); err != nil {
			return fmt.Errorf("pricing: rate set %q: %w", rs.Name, err)
		}
	}
	return nil
}

func (w Window) validate() error {
	if strings.TrimSpace(w.TZ) == "" {
		return errors.New("tz is required")
	}
	// "Local" would depend on the host's zone, so the same document would price differently per process.
	if _, err := location(w.TZ); err != nil || w.TZ == "Local" {
		return fmt.Errorf("tz %q is not a known time zone", w.TZ)
	}
	if len(w.Days) == 0 {
		return errors.New("days is empty")
	}
	for _, day := range w.Days {
		if !slices.Contains(weekdays, day) {
			return fmt.Errorf("day %q is not one of %s", day, strings.Join(weekdays, ", "))
		}
	}
	if !hhmm.MatchString(w.From) || !hhmm.MatchString(w.To) {
		return errors.New("from and to must be HH:MM")
	}
	return nil
}

// locations caches loaded time zones by name: a window is tested on every
// priced call, and loading parses the zone data each time.
var locations sync.Map

func location(name string) (*time.Location, error) {
	if loc, ok := locations.Load(name); ok {
		return loc.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, err
	}
	locations.Store(name, loc)
	return loc, nil
}

// minutes converts a validated HH:MM to minutes after midnight.
func minutes(hm string) int {
	return int(hm[0]-'0')*600 + int(hm[1]-'0')*60 + int(hm[3]-'0')*10 + int(hm[4]-'0')
}

// Contains reports whether t falls in the window. A zero t is in no window.
func (w Window) Contains(t time.Time) bool {
	if t.IsZero() {
		return false
	}
	loc, err := location(w.TZ)
	if err != nil {
		return false
	}
	local := t.In(loc)
	now := local.Hour()*60 + local.Minute()
	from, to := minutes(w.From), minutes(w.To)
	day := weekdays[(int(local.Weekday())+6)%7]
	if from < to {
		return now >= from && now < to && slices.Contains(w.Days, day)
	}
	// Wraps midnight: the part before midnight belongs to today, the part after
	// it to the range that started yesterday.
	if now >= from {
		return slices.Contains(w.Days, day)
	}
	yesterday := weekdays[(int(local.Weekday())+5)%7]
	return now < to && slices.Contains(w.Days, yesterday)
}

func (d *Document) validateWhen(w *When) error {
	if w == nil {
		return nil
	}
	if w.PromptTokensOver != nil && *w.PromptTokensOver <= 0 {
		return errors.New("prompt_tokens_over must be positive")
	}
	if w.ServiceTier != "" && !slices.Contains(serviceTiers, w.ServiceTier) {
		return fmt.Errorf("service_tier %q is not one of %s", w.ServiceTier, strings.Join(serviceTiers, ", "))
	}
	if w.Size != "" && !sizePattern.MatchString(w.Size) {
		return fmt.Errorf("size %q is not WxH (for example %s)", w.Size, DefaultSize)
	}
	if w.Quality != "" && !qualityPattern.MatchString(w.Quality) {
		return fmt.Errorf("quality %q must be lower case letters, digits, - or _, starting with a letter", w.Quality)
	}
	if w.Window != "" {
		if _, ok := d.Windows[w.Window]; !ok {
			return fmt.Errorf("window %q is not defined in windows", w.Window)
		}
	}
	return nil
}

func (rs RateSet) validateRates() error {
	if len(rs.Rates) == 0 {
		return errors.New("rates is empty")
	}
	for key, rate := range rs.Rates {
		if !slices.Contains(tokenClasses, key) && !slices.Contains(unitClasses, key) {
			return fmt.Errorf("unknown rate key %q", key)
		}
		if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
			return fmt.Errorf("rate %q must be a non-negative number", key)
		}
	}
	return nil
}
