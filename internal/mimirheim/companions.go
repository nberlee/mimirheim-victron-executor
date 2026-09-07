package mimirheim

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// LastSolve is the payload of Mimirheim's "<prefix>/status/last_solve" topic.
//
// It is used for one thing only: to log that the optimiser itself reported a
// failed solve. It deliberately does not feed the schedule. Its generated_at
// is the publish time, which a republish after a broker reconnect renews for
// an old result, and nothing in it identifies which solve it belongs to.
type LastSolve struct {
	Status             string
	SolveStatus        string
	Detail             string
	DispatchSuppressed bool
	GeneratedAt        time.Time
}

// OK reports whether the last solve attempt succeeded.
func (l LastSolve) OK() bool { return l.Status == "ok" }

// ParseLastSolve parses the solve-status payload.
func ParseLastSolve(payload []byte) (LastSolve, error) {
	var raw struct {
		Status             string `json:"status"`
		SolveStatus        string `json:"solve_status"`
		Detail             string `json:"detail"`
		DispatchSuppressed bool   `json:"dispatch_suppressed"`
		GeneratedAt        string `json:"generated_at"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return LastSolve{}, fmt.Errorf("decode last solve json: %w", err)
	}
	l := LastSolve{
		Status:             raw.Status,
		SolveStatus:        raw.SolveStatus,
		Detail:             raw.Detail,
		DispatchSuppressed: raw.DispatchSuppressed,
	}
	if raw.GeneratedAt == "" {
		return l, errors.New("last solve payload has no generated_at")
	}
	t, err := parseTime(raw.GeneratedAt)
	if err != nil {
		return l, fmt.Errorf("generated_at: %w", err)
	}
	l.GeneratedAt = t
	return l, nil
}

// PricePoint is one entry of Mimirheim's price input topic.
type PricePoint struct {
	Start  time.Time
	Import float64
	Export float64
}

// ParsePrices parses the price forecast payload: a JSON array of objects with
// ts, import_eur_per_kwh and export_eur_per_kwh. The series is a step
// function: a price applies until the next timestamp.
func ParsePrices(payload []byte) ([]PricePoint, error) {
	var raw []struct {
		TS     string   `json:"ts"`
		Import *float64 `json:"import_eur_per_kwh"`
		Export *float64 `json:"export_eur_per_kwh"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("decode prices json: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("price payload is empty")
	}
	out := make([]PricePoint, 0, len(raw))
	for i, p := range raw {
		if p.TS == "" || p.Import == nil {
			return nil, fmt.Errorf("price entry %d is missing ts or import_eur_per_kwh", i)
		}
		t, err := parseTime(p.TS)
		if err != nil {
			return nil, fmt.Errorf("price entry %d: %w", i, err)
		}
		pp := PricePoint{Start: t, Import: *p.Import}
		if p.Export != nil {
			pp.Export = *p.Export
		}
		out = append(out, pp)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Start.Before(out[b].Start) })
	return out, nil
}

// AttachPrices fills in the per-step prices of steps that have none, using the
// price series as a step function. Steps before the first price point are left
// untouched. It reports how many steps received a price.
//
// Mimirheim's SolveResult carries no prices, so the cheapest-window search of
// the full-charge policy needs this separate input.
func (s *Schedule) AttachPrices(points []PricePoint) int {
	if len(points) == 0 {
		return 0
	}
	filled := 0
	for i := range s.Steps {
		if s.Steps[i].PriceImport != nil {
			continue
		}
		idx := sort.Search(len(points), func(j int) bool { return points[j].Start.After(s.Steps[i].Start) }) - 1
		if idx < 0 {
			continue
		}
		imp := points[idx].Import
		exp := points[idx].Export
		s.Steps[i].PriceImport = &imp
		s.Steps[i].PriceExport = &exp
		filled++
	}
	return filled
}
