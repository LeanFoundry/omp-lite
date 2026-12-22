package tui

import (
	"math"
	"strconv"
	"strings"
	"time"

	"omp-lite/internal/usage"
)

// statusQuota is the provider quota the status line shows, derived once per
// fetch like omp's StatusQuota.
type statusQuota struct {
	tier     string
	fiveHour *quotaWindow
	sevenDay *quotaWindow
}

// quotaWindow is one quota window. reset is minutes for the 5h window and
// hours for the 7d window; hasReset is false when the provider sent none.
type quotaWindow struct {
	percent  float64
	reset    int
	hasReset bool
}

// jsRound rounds half up, as JavaScript's Math.round does.
func jsRound(v float64) float64 { return math.Floor(v + 0.5) }

// quotaFromReport takes the first 5h and 7d limits that carry a fraction. It
// returns nil when neither is present, which hides the item.
func quotaFromReport(r *usage.Report, now time.Time) *statusQuota {
	if r == nil {
		return nil
	}
	q := &statusQuota{tier: r.PlanType}
	for _, l := range r.Limits {
		if !l.HasFraction {
			continue
		}
		w := &quotaWindow{percent: l.UsedFraction * 100}
		unit := time.Minute
		if l.ID == "7d" {
			unit = time.Hour
		}
		if !l.ResetsAt.IsZero() {
			w.reset = int(math.Max(0, jsRound(float64(l.ResetsAt.Sub(now))/float64(unit))))
			w.hasReset = true
		}
		switch {
		case l.ID == "5h" && q.fiveHour == nil:
			q.fiveHour = w
		case l.ID == "7d" && q.sevenDay == nil:
			q.sevenDay = w
		}
	}
	if q.fiveHour == nil && q.sevenDay == nil {
		return nil
	}
	return q
}

func quotaColor(percent float64) string {
	switch {
	case percent >= 80:
		return ansiRedL
	case percent >= 50:
		return ansiYellow
	}
	return ansiDim
}

// resetSpan formats minutes ("2h 15m") or hours ("3d 4h") as omp does.
func resetSpan(value int, unit string) string {
	if unit == "m" {
		if value < 60 {
			return strconv.Itoa(value) + "m"
		}
		if m := value % 60; m > 0 {
			return strconv.Itoa(value/60) + "h " + strconv.Itoa(m) + "m"
		}
		return strconv.Itoa(value/60) + "h"
	}
	if value < 24 {
		return strconv.Itoa(value) + "h"
	}
	if h := value % 24; h > 0 {
		return strconv.Itoa(value/24) + "d " + strconv.Itoa(h) + "h"
	}
	return strconv.Itoa(value/24) + "d"
}

// quotaSegment renders "⏱ tier · 5h 40% (2h 15m) · 7d 3% (3d 4h)". It is empty
// without a quota.
func quotaSegment(q *statusQuota) string {
	if q == nil || (q.fiveHour == nil && q.sevenDay == nil) {
		return ""
	}
	var groups []string
	if tier := strings.Join(strings.Fields(sanitize(q.tier)), " "); tier != "" {
		if runes := []rune(tier); len(runes) > 40 {
			tier = string(runes[:39]) + "…"
		}
		groups = append(groups, ansiAccent+tier+ansiReset)
	}
	window := func(label string, w *quotaWindow, unit string) {
		if w == nil {
			return
		}
		text := label + " " + quotaColor(w.percent) + strconv.Itoa(int(jsRound(w.percent))) + "%" + ansiReset
		if w.hasReset {
			text += ansiDim + " (" + resetSpan(w.reset, unit) + ")" + ansiReset
		}
		groups = append(groups, text)
	}
	window("5h", q.fiveHour, "m")
	window("7d", q.sevenDay, "h")
	return "⏱ " + strings.Join(groups, ansiDim+" · "+ansiReset)
}
