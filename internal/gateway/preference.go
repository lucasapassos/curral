package gateway

import (
	"context"
	"iter"
	"slices"
)

// Preference is a single Acquire's optional routing hint. The caller owns
// the hint exclusively and may read both decisions after a successful Acquire.
type Preference struct {
	WorkerID string
	// Resources is immutable through admission and covers all dedicated
	// workers. Demand is light, medium or heavy. Leave WorkerID empty.
	Resources map[string]WorkerResources
	Demand    string
	Apply     bool
	Decision  string
	// Valid optionally rechecks freshness at grant time. It runs under the
	// scheduler lock and must use only atomic reads.
	Valid func() bool
	// Pressure optionally samples each tied resource candidate at grant time.
	// It runs under the scheduler lock and must be lock-free.
	Pressure func(workerID string) (hot bool, fresh bool)
	// PressureDecision compares against static ranking, even in shadow mode.
	PressureDecision string
}

type preferenceKey struct{}

// WithPreference attaches a hint for one admission, including time in queue.
func WithPreference(ctx context.Context, pref *Preference) context.Context {
	return context.WithValue(ctx, preferenceKey{}, pref)
}

// preferred runs under the scheduler lock. Shadow compares against the
// actual pool state without consuming an override. Each affinity override
// must be followed by a normal grant in the same pool.
func (s *Scheduler) preferred(pool Class, normal int, pref *Preference) int {
	if pref == nil {
		return normal
	}
	pref.Decision = "blocked"
	pref.PressureDecision = ""
	if pref.Resources != nil || pref.Demand != "" {
		return s.preferredResource(pool, normal, pref)
	}
	if pool == "" || pref.WorkerID == "" || (pref.Valid != nil && !pref.Valid()) {
		return normal
	}
	i, ok := s.pool.byID[pref.WorkerID]
	if !ok {
		return normal
	}
	if i == normal {
		pref.Decision = "same"
		return normal
	}
	w := &s.pool.workers[i]
	if s.overrode[pool] || w.pool != pool || w.State != Ready || w.inFlight >= w.Capacity ||
		lessLoaded(&s.pool.workers[normal], w) {
		return normal
	}
	if !pref.Apply {
		pref.Decision = "would_change"
		return normal
	}
	pref.Decision = "changed"
	return i
}

// preferredResource starts at the first minimum-load worker in rotation.
// Only peers tied at that exact load participate in the resource ranking.
func (s *Scheduler) preferredResource(pool Class, normal int, pref *Preference) int {
	if pool == "" || pref.WorkerID != "" || len(pref.Resources) == 0 ||
		(pref.Demand != "light" && pref.Demand != "medium" && pref.Demand != "heavy") ||
		(pref.Valid != nil && !pref.Valid()) || ValidateResources(s.cfg.Pools, pref.Resources) != nil {
		return normal
	}

	workers := s.pool.workers
	candidates := func(yield func(int, float64) bool) {
		for offset := range workers {
			i := (normal + offset) % len(workers)
			w := &workers[i]
			if w.pool != pool || w.State != Ready || w.inFlight >= w.Capacity || lessLoaded(&workers[normal], w) {
				continue
			}
			if !yield(i, slotScore(pref.Resources[w.ID], w.Capacity)) {
				return
			}
		}
	}
	best := rankResource(pref.Demand, candidates)
	if pref.Pressure != nil {
		// Sample once per peer, including when median ranking needs a rescan.
		var cool []int
		anyHot := false
		pref.PressureDecision = "balanced"
		for i := range candidates {
			hot, fresh := pref.Pressure(workers[i].ID)
			if !fresh {
				pref.PressureDecision = "unavailable"
				break
			}
			if hot {
				anyHot = true
			} else {
				cool = append(cool, i)
			}
		}
		if pref.PressureDecision != "unavailable" && anyHot && len(cool) > 0 {
			adaptive := rankResource(pref.Demand, func(yield func(int, float64) bool) {
				for _, i := range cool {
					w := &workers[i]
					if !yield(i, slotScore(pref.Resources[w.ID], w.Capacity)) {
						return
					}
				}
			})
			pref.PressureDecision = "mixed"
			if adaptive != best {
				best = adaptive
				pref.PressureDecision = "avoided"
			}
		}
	}
	if best == normal {
		pref.Decision = "same"
		return normal
	}
	if !pref.Apply {
		pref.Decision = "would_change"
		return normal
	}
	pref.Decision = "changed"
	return best
}

// rankResource takes a nonempty sequence in rotation order.
func rankResource(demand string, candidates iter.Seq2[int, float64]) int {
	best := -1
	var score float64
	var scores []float64
	for i, value := range candidates {
		if demand == "medium" {
			scores = append(scores, value)
		} else if best == -1 || (demand == "heavy" && value > score) || (demand == "light" && value < score) {
			best, score = i, value
		}
	}
	if demand == "medium" {
		// Either central score qualifies for even counts. Rescan in rotation
		// order so repeated scores never pin the choice to one worker.
		slices.Sort(scores)
		low, high := scores[(len(scores)-1)/2], scores[len(scores)/2]
		for i, value := range candidates {
			if value >= low && value <= high {
				best = i
				break
			}
		}
	}
	return best
}

// Rank by the product of threads per slot and memory per slot. Convert
// before multiplying to avoid integer overflow. Rounded ties keep rotation.
func slotScore(r WorkerResources, slots int) float64 {
	return (float64(r.Threads) * float64(r.MemoryMiB)) / (float64(slots) * float64(slots))
}
