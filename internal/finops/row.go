// Package finops holds deterministic, offline cost analyzers. Nothing here talks to a cloud API
// or a model: sources hand over normalized rows, and the same rows always give the same answer.
package finops

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// CostRow is one normalized cost record: one day, one set of dimensions.
type CostRow struct {
	Day        time.Time // midnight UTC of the billing day
	Cost       float64
	Currency   string // empty when the source does not state it
	Project    string
	Service    string
	SKU        string
	Region     string
	Resource   string
	ChargeType string // "usage" (or empty) for consumption; "tax", "adjustment", "purchase", ... otherwise
	Labels     map[string]string
}

// IsUsage reports whether the row is ordinary consumption rather than tax, credit or adjustment.
func (r CostRow) IsUsage() bool { return r.ChargeType == "" || r.ChargeType == "usage" }

// Status says how far a result can be trusted. Missing data is never reported as zero cost.
type Status string

const (
	StatusReady       Status = "ready"
	StatusPartial     Status = "partial"
	StatusUnavailable Status = "unavailable"
)

const dayLayout = "2006-01-02"

// ParseDay reads the leading YYYY-MM-DD of a date or timestamp.
func ParseDay(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if len(s) < len(dayLayout) {
		return time.Time{}, fmt.Errorf("invalid date %q", s)
	}
	return time.Parse(dayLayout, s[:len(dayLayout)])
}

// SingleCurrency returns the only currency in rows. Amounts in different currencies cannot be summed.
func SingleCurrency(rows []CostRow) (string, error) {
	seen := map[string]struct{}{}
	for _, r := range rows {
		if r.Currency != "" {
			seen[r.Currency] = struct{}{}
		}
	}
	if len(seen) > 1 {
		names := make([]string, 0, len(seen))
		for c := range seen {
			names = append(names, c)
		}
		sort.Strings(names)
		return "", fmt.Errorf("rows mix currencies (%s); analyze one currency at a time", strings.Join(names, ", "))
	}
	for c := range seen {
		return c, nil
	}
	return "", nil
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

func round2(f float64) float64 { return math.Round(f*100) / 100 }

func pct(part, whole float64) float64 {
	if whole == 0 {
		return 0
	}
	return math.Round(1000*part/whole) / 10
}
