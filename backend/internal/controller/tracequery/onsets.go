package tracequery

import (
	"cmp"
	"slices"
	"time"
)

// Onset brackets the transition in the sampled request-completion signal.
// It is not the physical fault onset or a span's start timestamp.
type Onset struct {
	LastNormalAt    time.Time
	FirstElevatedAt time.Time
	BaselineMS      float64
	ObservedMS      float64
	References      []SpanRef
}

// StrictlyPrecedes requires disjoint onset intervals after expanding each
// clock by its configured error bound. Skew never turns a reversal into proof.
func StrictlyPrecedes(upstream, downstream Onset, skew time.Duration) bool {
	return skew >= 0 && skew <= maxClockSkew &&
		!upstream.LastNormalAt.IsZero() && upstream.LastNormalAt.Before(upstream.FirstElevatedAt) &&
		!downstream.LastNormalAt.IsZero() && downstream.LastNormalAt.Before(downstream.FirstElevatedAt) &&
		upstream.FirstElevatedAt.Add(skew).Before(downstream.LastNormalAt.Add(-skew))
}

func estimateOnset(traces []trace, service Service, operation, instance string, split, end time.Time) (Onset, bool) {
	var values []span
	var reference []time.Duration
	if instance == "" {
		return Onset{}, false
	}
	seenTraces := make(map[string]bool)
	for _, tr := range traces {
		var sample span
		count := 0
		for _, s := range tr {
			if s.kind == 2 && s.service == service && s.operation == operation {
				sample = s
				count++
			}
		}
		// Respect one sampled invocation per trace and operation. Multiple
		// calls or retries are inspectable dependencies, not onset samples.
		if count != 1 || sample.end.After(end) || seenTraces[sample.ref.TraceID] {
			continue
		}
		seenTraces[sample.ref.TraceID] = true
		if instance != sample.instance {
			return Onset{}, false // do not attribute an onset across replicas
		}
		if sample.end.Before(split) && (sample.failed == nil || !*sample.failed) {
			reference = append(reference, sample.duration())
		}
		values = append(values, sample)
	}
	if len(reference) < minReference {
		return Onset{}, false
	}
	slices.Sort(reference)
	baseline := reference[len(reference)/2]
	slices.SortFunc(values, func(a, b span) int {
		if n := a.end.Compare(b.end); n != 0 {
			return n
		}
		return cmp.Compare(a.ref.TraceID, b.ref.TraceID)
	})
	// Keep the original transition for sustained degradation, but do not
	// bridge a sampling gap or let one recent request refresh an old episode.
	start := len(values)
	for start > 0 && !values[start-1].end.Before(split) && slow(values[start-1].duration(), baseline) {
		if start < len(values) && values[start].end.Sub(values[start-1].end) > maxFreshness {
			return Onset{}, false
		}
		start--
	}
	if start == 0 || len(values)-start < minCurrent || !fresh(values[len(values)-minCurrent].end, end) {
		return Onset{}, false
	}
	normal, first, second := values[start-1], values[start], values[start+1]
	if slow(normal.duration(), baseline) || (normal.failed != nil && *normal.failed) ||
		!normal.end.Before(first.end) || !first.end.Before(second.end) ||
		first.end.Sub(normal.end) > maxFreshness {
		return Onset{}, false
	}
	return Onset{
		LastNormalAt: normal.end, FirstElevatedAt: first.end,
		BaselineMS: float64(baseline) / float64(time.Millisecond),
		ObservedMS: float64(first.duration()) / float64(time.Millisecond),
		References: []SpanRef{normal.ref, first.ref, second.ref},
	}, true
}
