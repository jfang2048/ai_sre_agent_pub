package tracequery

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOnsetIsAnIntervalNotARequestTime(t *testing.T) {
	base := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	service := Service{Cluster: "test", Namespace: "shop", Name: "checkout"}
	makeTrace := func(i int, end time.Time, ms int) trace {
		return trace{"server": {ref: SpanRef{TraceID: fmt.Sprint(i), SpanID: "server"}, service: service, kind: 2,
			operation: "GET route", instance: "test-instance", start: end.Add(-time.Duration(ms) * time.Millisecond), end: end}}
	}
	var samples []trace
	for i := 1; i <= 5; i++ {
		samples = append(samples, makeTrace(i, base.Add(time.Duration(i)*time.Second), 10))
	}
	firstSlow := base.Add(6 * time.Second)
	samples = append(samples, makeTrace(6, firstSlow, 100), makeTrace(7, base.Add(7*time.Second), 110))
	got, ok := estimateOnset(samples, service, "GET route", "test-instance", base.Add(4*time.Second), base.Add(8*time.Second))
	require.True(t, ok)
	require.Equal(t, base.Add(5*time.Second), got.LastNormalAt)
	require.Equal(t, firstSlow, got.FirstElevatedAt)
	require.Equal(t, 10.0, got.BaselineMS)
	require.Equal(t, 100.0, got.ObservedMS)
	require.Len(t, got.References, 3)
	_, ok = estimateOnset(samples, service, "GET route", "different-instance", base.Add(4*time.Second), base.Add(8*time.Second))
	require.False(t, ok, "onset from a namesake replica cannot support the witness")
	_, ok = estimateOnset(samples, service, "GET route", "", base.Add(4*time.Second), base.Add(8*time.Second))
	require.False(t, ok, "missing instance identity is unresolved")
	_, ok = estimateOnset(samples[:len(samples)-1], service, "GET route", "test-instance", base.Add(4*time.Second), base.Add(8*time.Second))
	require.False(t, ok, "one slow request is not sustained onset evidence")
	samples = append(samples, makeTrace(8, base.Add(8*time.Second), 10))
	_, ok = estimateOnset(samples, service, "GET route", "test-instance", base.Add(4*time.Second), base.Add(9*time.Second))
	require.False(t, ok, "a later healthy observation clears the proposed active onset")
}

func TestOnsetOrderRequiresNonOverlappingIntervalsEvenWithSkew(t *testing.T) {
	base := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	up := Onset{LastNormalAt: base, FirstElevatedAt: base.Add(100 * time.Millisecond)}
	down := Onset{LastNormalAt: base.Add(140 * time.Millisecond), FirstElevatedAt: base.Add(200 * time.Millisecond)}
	require.True(t, StrictlyPrecedes(up, down, 5*time.Millisecond))
	require.False(t, StrictlyPrecedes(up, down, 20*time.Millisecond), "uncertainty envelopes touch")
	require.False(t, StrictlyPrecedes(down, up, 100*time.Millisecond), "skew cannot make a reversal causal")
	down.LastNormalAt = base.Add(90 * time.Millisecond)
	require.False(t, StrictlyPrecedes(up, down, 0))
}

func TestOnsetRequiresContinuousElevationsAndTwoFreshCompletions(t *testing.T) {
	split := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	sample := func(offset, duration time.Duration) trace {
		at := split.Add(offset)
		return trace{"server": {ref: SpanRef{TraceID: offset.String(), SpanID: "server"}, service: anchorFixture,
			kind: 2, operation: "GET", instance: "replica", start: at.Add(-duration), end: at}}
	}
	for _, tc := range []struct {
		name     string
		elevated []time.Duration
		want     bool
	}{
		{"one fresh completion", []time.Duration{time.Minute, 2 * time.Minute, 3 * time.Minute, 4 * time.Minute}, false},
		{"gap before two fresh completions", []time.Duration{time.Minute, 4 * time.Minute, 5 * time.Minute}, false},
		{"continuous series preserves original onset", []time.Duration{time.Minute, 2 * time.Minute, 3 * time.Minute, 4 * time.Minute, 5 * time.Minute}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var traces []trace
			for i := -3; i <= 0; i++ {
				traces = append(traces, sample(time.Duration(i)*time.Minute, 10*time.Millisecond))
			}
			for _, offset := range tc.elevated {
				traces = append(traces, sample(offset, 100*time.Millisecond))
			}
			got, ok := estimateOnset(traces, anchorFixture, "GET", "replica", split, split.Add(5*time.Minute+time.Second))
			require.Equal(t, tc.want, ok)
			if ok {
				require.Equal(t, split.Add(time.Minute), got.FirstElevatedAt)
			}
		})
	}
}
