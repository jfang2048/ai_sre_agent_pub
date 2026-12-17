package tracequery

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	maxDependencies = 128
	maxFreshness    = 2 * time.Minute
	minIncrease     = 20 * time.Millisecond
	minReference    = 3
	minCurrent      = 2
	minP95          = 20
	Source          = "jaeger-v3"
)

const maxAdditionalOnsetQueries = 3

// Request describes an investigation's authorized anchor and source window.
// The deployment-owned binding, not a workflow prompt, supplies the identity.
type Request struct {
	CollectorID string
	Start, End  time.Time
	MaxResults  int
}

type Dependency struct {
	ID                    string    `json:"id"`
	Caller                Service   `json:"caller"`
	Callee                Service   `json:"callee"`
	ObservedAt            time.Time `json:"observed_at"`
	SupportAt             time.Time `json:"propagation_witness_at,omitzero"`
	FirstCallerCompletion time.Time `json:"first_caller_witness_completion,omitzero"`
	FirstCalleeCompletion time.Time `json:"first_callee_witness_completion,omitzero"`
	Requests              int       `json:"sampled_requests"`
	Attempts              int       `json:"paired_attempts"`
	StatusKnown           int       `json:"status_observations"`
	Errors                *int      `json:"observed_errors,omitempty"`
	LatencySamples        int       `json:"latency_observations"`
	P95                   *float64  `json:"sample_p95_ms,omitempty"`
	Quality               string    `json:"quality"`
	Freshness             string    `json:"freshness"`
	References            []SpanRef `json:"span_references"`
	Support               []SpanRef `json:"propagation_witnesses,omitempty"`
}

type Anomaly struct {
	Onset          *Onset
	operation      string
	operationMixed bool
	instance       string
	instanceMixed  bool
	Origin         bool
	ID             string
}

type Report struct {
	TrustDomain     string              `json:"trust_domain,omitempty"`
	QueryDurationMS float64             `json:"query_duration_ms"`
	Status          string              `json:"status"`
	WindowStart     time.Time           `json:"window_start,omitzero"`
	WindowEnd       time.Time           `json:"window_end,omitzero"`
	ReferenceStart  time.Time           `json:"reference_start,omitzero"`
	ReferenceEnd    time.Time           `json:"reference_end,omitzero"`
	Dependencies    []Dependency        `json:"dependencies,omitempty"`
	ClockSkew       time.Duration       `json:"-"`
	Anomalies       map[Service]Anomaly `json:"-"`
}

type pairedCall struct {
	caller, client, callee span
}

type dependencyKey struct{ caller, callee Service }
type serverKey struct {
	service   Service
	operation string
	instance  string
}
type clientKey struct {
	relation  dependencyKey
	operation string
	instance  string
}

func (p pairedCall) key() dependencyKey { return dependencyKey{p.caller.service, p.callee.service} }
func (p pairedCall) clientKey() clientKey {
	return clientKey{p.key(), p.client.operation, p.client.instance}
}
func (s span) serverKey() serverKey { return serverKey{s.service, s.operation, s.instance} }

// Observe queries two samples of the same ingress service: the earlier half
// supplies a reference by operation; the later half supplies recent evidence.
// A busy adapter refuses rather than queueing up additional workflow requests.
func (j *Jaeger) Observe(ctx context.Context, req Request) (Report, error) {
	anchor, ok := j.Anchor(req.CollectorID)
	if !ok {
		return Report{Status: "unmapped_collector"}, nil
	}
	start, end, limit := req.Start, req.End, req.MaxResults
	if !start.Before(end) || limit < 1 || limit > traceLimit {
		return Report{}, errors.New("invalid or unbounded trace observation request")
	}
	if end.Sub(start) > maxWindow {
		start = end.Add(-maxWindow)
	}
	select {
	case j.slots <- struct{}{}:
		defer func() { <-j.slots }()
	default:
		return Report{}, errors.New("Jaeger observation concurrency limit reached")
	}
	timer := time.Now()
	ctx, cancel := context.WithTimeout(ctx, j.timeout)
	defer cancel()
	mid := start.Add(end.Sub(start) / 2)
	reference, err := j.fetch(ctx, anchor, start, mid, limit)
	if err != nil {
		return Report{}, err
	}
	current, err := j.fetch(ctx, anchor, mid, end, limit)
	if err != nil {
		return Report{}, err
	}
	data := summarize(anchor, reference.traces, current.traces, end, j.skew)
	data.ReferenceStart, data.ReferenceEnd, data.WindowStart, data.WindowEnd, data.ClockSkew = start, mid, mid, end, j.skew
	data.TrustDomain = j.trustDomain
	if reference.saturated || current.saturated {
		data.Status = "observation_limit"
		data.QueryDurationMS = float64(time.Since(timer)) / float64(time.Millisecond)
		return data, nil
	}

	// Dependency witnesses and onset observations solve different problems.
	// Ingress traces alone only see all downstream services after a caller
	// samples them. Exact bound service queries can observe earlier healthy
	// and degraded calls independently without expanding discovery scope.
	var services []Service
	for service := range data.Anomalies {
		services = append(services, service)
	}
	slices.SortFunc(services, func(a, b Service) int { return cmp.Compare(a.ID(), b.ID()) })
	lookups := 0
	for _, service := range services {
		anomaly := data.Anomalies[service]
		if anomaly.operationMixed || anomaly.operation == "" || anomaly.instanceMixed || anomaly.instance == "" {
			continue
		}
		var samples []trace
		if service == anchor {
			samples = append(slices.Clone(reference.traces), current.traces...)
		} else {
			if !j.allowed[service] || lookups >= maxAdditionalOnsetQueries || ctx.Err() != nil {
				continue
			}
			lookups++
			sample, err := j.fetch(ctx, service, start, end, limit)
			if err != nil || sample.saturated {
				continue // a capped sample may omit the last normal or first elevated observation
			}
			samples = sample.traces
		}
		if onset, ok := estimateOnset(samples, service, anomaly.operation, anomaly.instance, mid, end); ok {
			anomaly.Onset = &onset
			data.Anomalies[service] = anomaly
		}
	}
	data.QueryDurationMS = float64(time.Since(timer)) / float64(time.Millisecond)
	return data, nil
}

func localServerAncestor(tr trace, child span) (span, bool) {
	parent := child.parent
	// Traverse local wrapper spans only, with a hop bound even for
	// malformed/cyclic ancestry.
	for depth := 0; depth < 8 && parent != ""; depth++ {
		ancestor, ok := tr[parent]
		if !ok || ancestor.service != child.service || ancestor.instance != child.instance ||
			child.start.Before(ancestor.start) || child.end.After(ancestor.end) {
			break
		}
		if ancestor.kind == 2 {
			return ancestor, true
		}
		if ancestor.kind != 1 { // only INTERNAL wrappers preserve a synchronous local call
			break
		}
		parent = ancestor.parent
	}
	return span{}, false
}

func pairedCalls(tr trace, skew time.Duration) []pairedCall {
	serversByClient := make(map[string]int)
	for _, s := range tr {
		if s.kind == 2 {
			serversByClient[s.parent]++
		}
	}
	var out []pairedCall
	for _, callee := range tr {
		if callee.kind != 2 || serversByClient[callee.parent] != 1 {
			continue
		}
		client, ok := tr[callee.parent]
		// One clock offset must fit both endpoints. Shifting a longer
		// server span can never place it inside the client span.
		if !ok || client.kind != 3 || client.service == callee.service ||
			callee.duration() > client.duration() || callee.start.Add(skew).Before(client.start) ||
			callee.end.After(client.end.Add(skew)) {
			continue
		}
		if caller, ok := localServerAncestor(tr, client); ok {
			out = append(out, pairedCall{caller, client, callee})
		}
	}
	return out
}

func localDurations(tr trace) map[SpanRef]time.Duration {
	local := make(map[SpanRef]time.Duration)
	clients := make(map[SpanRef][]span)
	for _, s := range tr {
		if s.kind == 2 {
			local[s.ref] = s.duration()
		} else if s.kind == 3 {
			if server, ok := localServerAncestor(tr, s); ok {
				clients[server.ref] = append(clients[server.ref], s)
			}
		}
	}
	for server, spans := range clients {
		slices.SortFunc(spans, func(a, b span) int { return a.start.Compare(b.start) })
		// Subtract the union of all instrumented outbound time, including
		// calls with missing server spans. Never double count parallel calls.
		var cursor time.Time
		for _, s := range spans {
			if s.end.After(cursor) {
				start := s.start
				if cursor.After(start) {
					start = cursor
				}
				local[server] -= s.end.Sub(start)
				cursor = s.end
			}
		}
	}
	return local
}

func summarize(anchor Service, reference, current []trace, end time.Time, skew time.Duration) Report {
	out := Report{Status: "insufficient_evidence", Anomalies: make(map[Service]Anomaly)}
	oldServers := make(map[serverKey][]time.Duration)
	oldClients := make(map[clientKey][]time.Duration)
	oldLocal := make(map[serverKey][]time.Duration)
	for _, tr := range reference {
		local := localDurations(tr)
		for _, s := range tr {
			if s.kind == 2 && s.operation != "" && (s.failed == nil || !*s.failed) {
				oldServers[s.serverKey()] = append(oldServers[s.serverKey()], s.duration())
				oldLocal[s.serverKey()] = append(oldLocal[s.serverKey()], local[s.ref])
			}
		}
		for _, pair := range pairedCalls(tr, skew) {
			if pair.client.operation != "" && (pair.client.failed == nil || !*pair.client.failed) {
				key := pair.clientKey()
				oldClients[key] = append(oldClients[key], pair.client.duration())
			}
		}
	}
	servers := medians(oldServers)
	clients := medians(oldClients)
	localReference := medians(oldLocal)

	var ingress []span
	for _, tr := range current {
		var roots []span
		for _, s := range tr {
			if s.kind == 2 && s.service == anchor && !s.end.After(end) {
				roots = append(roots, s)
			}
		}
		// A single ingress operation per trace makes the witness unambiguous.
		if len(roots) == 1 {
			ingress = append(ingress, roots[0])
		}
	}
	slices.SortFunc(ingress, func(a, b span) int {
		if n := b.end.Compare(a.end); n != 0 {
			return n
		}
		return cmp.Compare(a.ref.TraceID, b.ref.TraceID)
	})
	witnesses := make(map[string]string)
	if len(ingress) >= minCurrent {
		eligible := true
		for _, s := range ingress[:minCurrent] {
			baseline, ok := servers[s.serverKey()]
			eligible = eligible && ok && fresh(s.end, end) && slow(s.duration(), baseline) &&
				s.operation == ingress[0].operation
		}
		if eligible {
			for _, s := range ingress[:minCurrent] {
				witnesses[s.ref.TraceID] = s.ref.SpanID
			}
		} else if ingress[0].operation == ingress[1].operation && fresh(ingress[1].end, end) {
			base, ok := servers[ingress[0].serverKey()]
			if ok && !slow(ingress[0].duration(), base) && !slow(ingress[1].duration(), base) {
				out.Status = "no_supported_path"
			}
		}
	}

	groups := make(map[dependencyKey][]pairedCall)
	onIngress := make(map[SpanRef]bool)
	originWitnesses := make(map[Service]map[string]bool)
	for _, tr := range current {
		local := localDurations(tr)
		scopedServers := make(map[Service]int)
		bound := make(map[SpanRef]bool)
		for _, s := range tr {
			if root := witnesses[s.ref.TraceID]; s.kind == 2 && root != "" && below(tr, s, root) {
				scopedServers[s.service]++
				bound[s.ref] = true
			}
		}
		// In an individual trace, pin each service used for propagation to
		// exactly one SERVER span. A service-level graph must not splice
		// sibling calls at the same service or transfer origin evidence.
		unique := func(s span) bool { return bound[s.ref] && scopedServers[s.service] == 1 }
		for _, s := range tr {
			if unique(s) {
				if baseline, ok := localReference[s.serverKey()]; ok && slow(local[s.ref], baseline) {
					if originWitnesses[s.service] == nil {
						originWitnesses[s.service] = make(map[string]bool)
					}
					originWitnesses[s.service][s.ref.TraceID] = true
				}
			}
		}
		for _, pair := range pairedCalls(tr, skew) {
			key := pair.key()
			if len(groups[key]) == 0 && len(groups) >= maxDependencies {
				return Report{Status: "observation_limit"}
			}
			groups[key] = append(groups[key], pair)
			if unique(pair.caller) && unique(pair.callee) {
				onIngress[pair.client.ref] = true
			}
		}
	}
	keys := make([]dependencyKey, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b dependencyKey) int {
		if n := cmp.Compare(a.caller.ID(), b.caller.ID()); n != 0 {
			return n
		}
		return cmp.Compare(a.callee.ID(), b.callee.ID())
	})
	for _, key := range keys {
		pairs := groups[key]
		slices.SortFunc(pairs, func(a, b pairedCall) int {
			if n := b.client.end.Compare(a.client.end); n != 0 {
				return n
			}
			if n := cmp.Compare(a.client.ref.TraceID, b.client.ref.TraceID); n != 0 {
				return n
			}
			return cmp.Compare(a.callee.ref.SpanID, b.callee.ref.SpanID)
		})
		dep := Dependency{
			ID: scopedID("dependency", key.caller, key.callee), Caller: key.caller, Callee: key.callee,
			ObservedAt: pairs[0].client.end, Attempts: len(pairs),
			Quality: "paired_trace_sample", Freshness: "stale",
		}
		if fresh(dep.ObservedAt, end) {
			dep.Freshness = "fresh"
		}
		delays := make([]time.Duration, 0, len(pairs))
		confirmed := make(map[string]pairedCall, minCurrent)
		observedErrors := 0
		episodes := make(map[SpanRef]bool)
		for _, p := range pairs {
			// A repeated call from the same SERVER span is not another
			// independent request. Sample the latest paired attempt for
			// that caller request, while keeping the observed attempt count.
			if !episodes[p.caller.ref] {
				episodes[p.caller.ref] = true
				delays = append(delays, p.client.duration())
				if p.client.failed != nil {
					dep.StatusKnown++
					if *p.client.failed {
						observedErrors++
					}
				}
				if len(episodes) <= minCurrent {
					dep.References = append(dep.References, p.caller.ref, p.client.ref, p.callee.ref)
				}
			}
			id := p.client.ref.TraceID
			if _, seen := confirmed[id]; onIngress[p.client.ref] && !seen && fresh(p.client.end, end) && fresh(p.caller.end, end) &&
				fresh(p.callee.end, end) && representsWait(p, servers, clients) {
				confirmed[id] = p
			}
		}
		dep.Requests, dep.LatencySamples = len(episodes), len(delays)
		if dep.StatusKnown > 0 {
			dep.Errors = &observedErrors
		}
		if len(delays) >= minP95 {
			slices.Sort(delays)
			ms := float64(delays[(95*len(delays)+99)/100-1]) / float64(time.Millisecond)
			dep.P95 = &ms
		}
		if dep.Freshness == "fresh" && len(confirmed) == minCurrent {
			for _, root := range ingress[:minCurrent] {
				p := confirmed[root.ref.TraceID]
				if p.client.end.After(dep.SupportAt) {
					dep.SupportAt = p.client.end
				}
				if dep.FirstCallerCompletion.IsZero() || p.caller.end.Before(dep.FirstCallerCompletion) {
					dep.FirstCallerCompletion = p.caller.end
				}
				if dep.FirstCalleeCompletion.IsZero() || p.callee.end.Before(dep.FirstCalleeCompletion) {
					dep.FirstCalleeCompletion = p.callee.end
				}
				dep.Support = append(dep.Support, p.caller.ref, p.client.ref, p.callee.ref)
				addAnomaly(out.Anomalies, p.callee)
				addAnomaly(out.Anomalies, p.caller)
			}
			out.Status = "supported_wait_observed"
		}
		out.Dependencies = append(out.Dependencies, dep)
	}
	for service, a := range out.Anomalies {
		a.Origin = len(originWitnesses[service]) == minCurrent
		out.Anomalies[service] = a
	}
	return out
}

func below(tr trace, child span, root string) bool {
	for depth := 0; depth <= 24; depth++ {
		if child.ref.SpanID == root {
			return true
		}
		parent, ok := tr[child.parent]
		if !ok {
			return false
		}
		child = parent
	}
	return false
}

func representsWait(p pairedCall, servers map[serverKey]time.Duration, clients map[clientKey]time.Duration) bool {
	caller, a := servers[p.caller.serverKey()]
	client, b := clients[p.clientKey()]
	callee, c := servers[p.callee.serverKey()]
	if !a || !b || !c || !slow(p.caller.duration(), caller) || !slow(p.client.duration(), client) || !slow(p.callee.duration(), callee) {
		return false
	}
	callerExtra, clientExtra, calleeExtra := p.caller.duration()-caller, p.client.duration()-client, p.callee.duration()-callee
	// A slow callee must explain a material share of the actual measured
	// additional client wait, and that wait must explain caller latency.
	return calleeExtra >= clientExtra/2 && clientExtra >= callerExtra/3
}

func medians[K comparable](samples map[K][]time.Duration) map[K]time.Duration {
	out := make(map[K]time.Duration, len(samples))
	for key, durations := range samples {
		if len(durations) >= minReference {
			slices.Sort(durations)
			out[key] = durations[len(durations)/2]
		}
	}
	return out
}

func slow(current, previous time.Duration) bool {
	return current-previous >= max(minIncrease, previous/2)
}

func fresh(sample, now time.Time) bool {
	return !sample.After(now) && now.Sub(sample) <= maxFreshness
}

func scopedID(kind string, services ...Service) string {
	keys := []string{kind}
	for _, s := range services {
		keys = append(keys, s.ID())
	}
	// Scope components exclude slashes and NULs, so tuples are unambiguous.
	return fmt.Sprintf("%s-%x", kind, sha256.Sum256([]byte(fmt.Sprint(keys))))
}

func addAnomaly(anomalies map[Service]Anomaly, s span) {
	a := anomalies[s.service]
	if a.ID == "" {
		a.operation = s.operation
		a.instance = s.instance
	} else {
		a.operationMixed = a.operationMixed || a.operation != s.operation
		a.instanceMixed = a.instanceMixed || a.instance != s.instance
	}
	a.ID = scopedID("anomaly", s.service)
	anomalies[s.service] = a
}
