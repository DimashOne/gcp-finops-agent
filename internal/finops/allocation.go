package finops

import (
	"fmt"
	"sort"
	"strings"
)

// RecommendedLabels is advisory: coverage is reported against it, but it does not define "labeled".
var RecommendedLabels = []string{"team", "env", "service", "cost-center", "app", "owner"}

type OwnerCost struct {
	Owner     string  `json:"owner"`
	Cost      float64 `json:"cost"`
	Pct       float64 `json:"pct"`
	Resources int     `json:"resource_count"`
}

type EntityCost struct {
	Entity string  `json:"entity"`
	Cost   float64 `json:"cost"`
}

type LabelCoverage struct {
	Key       string  `json:"key"`
	Present   bool    `json:"present"`
	Resources int     `json:"resource_count"`
	Cost      float64 `json:"cost"`
	Pct       float64 `json:"pct"`
}

// SpellingVariant reports one owner written several ways, such as "Prod" and "prod".
type SpellingVariant struct {
	Canonical string             `json:"canonical"`
	Variants  map[string]float64 `json:"variants"`
	Cost      float64            `json:"cost_affected"`
}

// AllocationResult attributes cost to the values of one label key.
type AllocationResult struct {
	LabelKey string  `json:"label_key"`
	Total    float64 `json:"total"`
	// Allocated + Unallocated + NonUsage equals Total.
	Allocated      float64           `json:"allocated"`
	Unallocated    float64           `json:"unallocated"`
	UnallocatedPct float64           `json:"unallocated_pct"`
	NonUsage       float64           `json:"unowned_non_usage"` // tax, adjustments and similar rows nobody owns
	Owners         []OwnerCost       `json:"owners"`
	TopUnallocated []EntityCost      `json:"top_unallocated"`
	Unlabeled      float64           `json:"unlabeled"` // rows with no labels at all; part of Unallocated
	TopUnlabeled   []EntityCost      `json:"top_unlabeled"`
	Inventory      []LabelCoverage   `json:"label_inventory"`
	Recommended    []LabelCoverage   `json:"recommended_coverage"`
	Hygiene        []SpellingVariant `json:"label_hygiene"`
}

var keySeparators = strings.NewReplacer("-", "", "_", "")

// normKey makes cost_center, cost-center and CostCenter the same key.
func normKey(k string) string {
	return keySeparators.Replace(strings.ToLower(strings.TrimSpace(k)))
}

func normValue(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

// lookupLabel finds a non-empty label value, preferring an exact key match.
func lookupLabel(labels map[string]string, key string) (string, bool) {
	if v := strings.TrimSpace(labels[key]); v != "" {
		return v, true
	}
	want, best := normKey(key), ""
	for k, v := range labels {
		if normKey(k) == want && strings.TrimSpace(v) != "" && (best == "" || k < best) {
			best = k
		}
	}
	if best == "" {
		return "", false
	}
	return strings.TrimSpace(labels[best]), true
}

// entity identifies what a row paid for, as precisely as the source allows.
func entity(r CostRow) string {
	what := r.Resource
	if what == "" {
		what = strings.Trim(r.Service+" / "+r.SKU, " /")
	}
	switch {
	case r.Project == "":
		return what
	case what == "":
		return r.Project
	}
	return r.Project + ": " + what
}

type tally struct {
	cost     float64
	entities map[string]struct{}
	spelling map[string]float64
}

func add(m map[string]*tally, key, raw, ent string, cost float64) {
	t := m[key]
	if t == nil {
		t = &tally{entities: map[string]struct{}{}, spelling: map[string]float64{}}
		m[key] = t
	}
	t.cost += cost
	t.entities[ent] = struct{}{}
	t.spelling[raw] += cost
}

// display picks the most expensive spelling, breaking ties alphabetically.
func (t *tally) display() string {
	best, found := "", false
	for s, c := range t.spelling {
		if !found || c > t.spelling[best] || c == t.spelling[best] && s < best {
			best, found = s, true
		}
	}
	return best
}

// Allocate attributes every row to a value of labelKey. Cost without that label stays in an explicit
// unallocated bucket and is never spread over the labeled owners. Labels are part of each billing
// row, so a label change in mid-period is split correctly.
func Allocate(rows []CostRow, labelKey string, recommended []string) (AllocationResult, error) {
	labelKey = strings.TrimSpace(labelKey)
	if normKey(labelKey) == "" {
		return AllocationResult{}, fmt.Errorf("label key is required")
	}
	if len(recommended) == 0 {
		recommended = RecommendedLabels
	}
	res := AllocationResult{LabelKey: labelKey}
	owners, keys := map[string]*tally{}, map[string]*tally{}
	unallocated, unlabeled := map[string]float64{}, map[string]float64{}

	for _, r := range rows {
		if !finite(r.Cost) {
			return AllocationResult{}, fmt.Errorf("cost on %s is not a finite number", r.Day.Format(dayLayout))
		}
		res.Total += r.Cost
		ent := entity(r)

		rowKeys := map[string]string{}
		for k, v := range r.Labels {
			nk := normKey(k)
			if nk == "" || strings.TrimSpace(v) == "" {
				continue
			}
			if prev, ok := rowKeys[nk]; !ok || k < prev {
				rowKeys[nk] = k // a row counts once per key, however many spellings it carries
			}
		}
		for nk, raw := range rowKeys {
			add(keys, nk, strings.TrimSpace(raw), ent, r.Cost)
		}

		owner, owned := lookupLabel(r.Labels, labelKey)
		switch {
		case owned:
			res.Allocated += r.Cost
			add(owners, normValue(owner), owner, ent, r.Cost)
		case !r.IsUsage():
			res.NonUsage += r.Cost
		default:
			res.Unallocated += r.Cost
			unallocated[ent] += r.Cost
			if len(rowKeys) == 0 {
				res.Unlabeled += r.Cost
				unlabeled[ent] += r.Cost
			}
		}
	}

	res.Owners = []OwnerCost{}
	res.Hygiene = []SpellingVariant{}
	for _, t := range owners {
		name := t.display()
		res.Owners = append(res.Owners, OwnerCost{name, round2(t.cost), pct(t.cost, res.Total), len(t.entities)})
		if len(t.spelling) > 1 {
			v := make(map[string]float64, len(t.spelling))
			for s, c := range t.spelling {
				v[s] = round2(c)
			}
			res.Hygiene = append(res.Hygiene, SpellingVariant{name, v, round2(t.cost)})
		}
	}
	sort.Slice(res.Owners, func(i, j int) bool {
		a, b := res.Owners[i], res.Owners[j]
		return a.Cost > b.Cost || a.Cost == b.Cost && a.Owner < b.Owner
	})
	sort.Slice(res.Hygiene, func(i, j int) bool {
		a, b := res.Hygiene[i], res.Hygiene[j]
		return a.Cost > b.Cost || a.Cost == b.Cost && a.Canonical < b.Canonical
	})

	coverage := func(name, nk string) LabelCoverage {
		t := keys[nk]
		if t == nil {
			return LabelCoverage{Key: name}
		}
		return LabelCoverage{name, true, len(t.entities), round2(t.cost), pct(t.cost, res.Total)}
	}
	res.Inventory = []LabelCoverage{}
	for nk, t := range keys {
		res.Inventory = append(res.Inventory, coverage(t.display(), nk))
	}
	sort.Slice(res.Inventory, func(i, j int) bool {
		a, b := res.Inventory[i], res.Inventory[j]
		return a.Cost > b.Cost || a.Cost == b.Cost && a.Key < b.Key
	})
	for _, k := range recommended {
		res.Recommended = append(res.Recommended, coverage(k, normKey(k)))
	}

	res.TopUnallocated, res.TopUnlabeled = ranked(unallocated), ranked(unlabeled)
	res.UnallocatedPct = pct(res.Unallocated, res.Total)
	for _, f := range []*float64{&res.Total, &res.Allocated, &res.Unallocated, &res.NonUsage, &res.Unlabeled} {
		*f = round2(*f)
	}
	return res, nil
}

func ranked(m map[string]float64) []EntityCost {
	out := make([]EntityCost, 0, len(m))
	for e, c := range m {
		out = append(out, EntityCost{e, round2(c)})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Cost > out[j].Cost || out[i].Cost == out[j].Cost && out[i].Entity < out[j].Entity
	})
	return out
}
