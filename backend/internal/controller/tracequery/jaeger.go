// Package tracequery reads application spans from a configured Jaeger query API.
// It does not collect, store, or export traces.
package tracequery

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	traceLimit       = 64 // per window
	maxWireSpans     = 4096
	maxSpansPerTrace = 256
	trustDomainAttr  = "sre.deployment.scope"
	maxJSONTokens    = 128 << 10
	maxResponse      = 4 << 20 // per window, after decoding transport
	maxWindow        = time.Hour
	maxClockSkew     = 250 * time.Millisecond
	maxQueryTimeout  = 5 * time.Second // combined reference and recent query
)

type Config struct {
	TrustDomain string             `yaml:"trust_domain" mapstructure:"trust_domain"`
	Endpoint    string             `yaml:"endpoint"`
	Timeout     time.Duration      `yaml:"timeout"`
	ClockSkew   time.Duration      `yaml:"clock_skew" mapstructure:"clock_skew"`
	Collectors  []CollectorBinding `yaml:"collectors"`
}

// CollectorBinding uses a scalar ID, not a YAML map key: the controller
// configuration reader canonicalizes keys but collector IDs are case-sensitive.
type CollectorBinding struct {
	CollectorID string  `yaml:"collector_id" mapstructure:"collector_id"`
	Service     Service `yaml:"identity" mapstructure:"identity"`
}

// Service is scoped by observed resource attributes, never inferred from a
// display name or an IP address.
type Service struct {
	Cluster   string `yaml:"cluster" json:"cluster"`
	Namespace string `yaml:"namespace" json:"namespace"`
	Name      string `yaml:"service" json:"service" mapstructure:"service"`
}

func (s Service) ID() string { return s.Cluster + "/" + s.Namespace + "/" + s.Name }

func (s Service) Valid() bool {
	return validIdentityPart(s.Cluster) && validIdentityPart(s.Namespace) && validIdentityPart(s.Name)
}

func validIdentityPart(part string) bool {
	if len(part) == 0 || len(part) > 128 {
		return false
	}
	for _, c := range part {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

type SpanRef struct {
	TraceID string `json:"trace_id"`
	SpanID  string `json:"span_id"`
}

type span struct {
	ref                         SpanRef
	parent, operation, instance string
	service                     Service
	kind                        int
	start, end                  time.Time
	failed                      *bool
}

func (s span) duration() time.Duration { return s.end.Sub(s.start) }

type trace map[string]span

type Jaeger struct {
	endpoint    *url.URL
	client      *http.Client
	timeout     time.Duration
	skew        time.Duration
	slots       chan struct{}
	anchors     map[string]Service
	allowed     map[Service]bool
	trustDomain string
}

// NewJaeger accepts an operator-owned query base URL. Query inputs can neither
// change that host nor follow redirects. An empty endpoint leaves it disabled.
func NewJaeger(cfg Config) (*Jaeger, error) {
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return nil, nil
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("invalid Jaeger query base URL")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Second
	}
	if cfg.Timeout < 0 || cfg.Timeout > maxQueryTimeout || cfg.ClockSkew < 0 || cfg.ClockSkew > maxClockSkew {
		return nil, errors.New("Jaeger query timeout or clock skew outside allowed limits")
	}
	if !validIdentityPart(cfg.TrustDomain) {
		return nil, errors.New("Jaeger query requires a trusted deployment scope")
	}
	if len(cfg.Collectors) == 0 || len(cfg.Collectors) > 256 {
		return nil, errors.New("Jaeger query requires 1 to 256 explicit collector-to-service mappings")
	}
	anchors := make(map[string]Service, len(cfg.Collectors))
	allowed := make(map[Service]bool, len(cfg.Collectors))
	for _, binding := range cfg.Collectors {
		id, service := binding.CollectorID, binding.Service
		if id == "" || strings.TrimSpace(id) != id || len(id) > 128 || !service.Valid() {
			return nil, errors.New("invalid Jaeger collector-to-service mapping")
		}
		if _, exists := anchors[id]; exists {
			return nil, errors.New("duplicate Jaeger collector binding")
		}
		anchors[id] = service
		allowed[service] = true
	}
	return &Jaeger{
		endpoint: u.JoinPath("api/v3/traces"),
		client: &http.Client{
			Transport: &http.Transport{
				DisableKeepAlives: true, MaxConnsPerHost: 2, MaxResponseHeaderBytes: 32 << 10,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		timeout: cfg.Timeout,
		skew:    cfg.ClockSkew,
		slots:   make(chan struct{}, 2),
		anchors: anchors, allowed: allowed, trustDomain: cfg.TrustDomain,
	}, nil
}

// Anchor resolves only an operator-configured collector binding.
func (j *Jaeger) Anchor(collector string) (Service, bool) {
	service, ok := j.anchors[collector]
	return service, ok
}

type wireAttr struct {
	Key   string `json:"key"`
	Value struct {
		String string `json:"stringValue"`
		Int    string `json:"intValue"`
	} `json:"value"`
}

type wireSpan struct {
	TraceID  string     `json:"traceId"`
	SpanID   string     `json:"spanId"`
	ParentID string     `json:"parentSpanId"`
	Name     string     `json:"name"`
	Kind     int        `json:"kind"`
	Start    int64      `json:"startTimeUnixNano,string"`
	End      int64      `json:"endTimeUnixNano,string"`
	Attrs    []wireAttr `json:"attributes"`
	Status   struct {
		Code int `json:"code"`
	} `json:"status"`
}

type wireResourceSpans struct {
	Resource struct {
		Attrs []wireAttr `json:"attributes"`
	} `json:"resource"`
	Scopes []struct {
		Spans []wireSpan `json:"spans"`
	} `json:"scopeSpans"`
}

type traceSample struct {
	traces    []trace
	saturated bool
}

func (j *Jaeger) fetch(ctx context.Context, anchor Service, start, end time.Time, limit int) (traceSample, error) {
	u := *j.endpoint
	q := u.Query()
	q.Set("query.serviceName", anchor.Name)
	q.Set("query.startTimeMin", start.UTC().Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", end.UTC().Format(time.RFC3339Nano))
	q.Set("query.searchDepth", strconv.Itoa(limit))
	// The v2.23 gateway supports this exact JSON map. It is an index-side
	// filter, not an authorization substitute; response scope is rechecked.
	attrs, err := json.Marshal(map[string]string{
		trustDomainAttr:      j.trustDomain,
		"k8s.cluster.name":   anchor.Cluster,
		"k8s.namespace.name": anchor.Namespace,
	})
	if err != nil {
		return traceSample{}, err
	}
	q.Set("query.attributes", string(attrs))
	q.Set("query.rawTraces", "true")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return traceSample{}, errors.New("build Jaeger query request")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := j.client.Do(req)
	if err != nil {
		return traceSample{}, errors.New("Jaeger query request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound && isEmptyJaegerResult(resp.Body) {
			return traceSample{}, nil
		}
		return traceSample{}, fmt.Errorf("Jaeger query HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return traceSample{}, errors.New("Jaeger query response read failed or exceeded byte limit")
	}
	if err := boundJSON(ctx, body); err != nil {
		return traceSample{}, err
	}
	return decodeTraces(body, j.trustDomain, anchor, start, end, j.skew, limit)
}

// Only the documented Jaeger empty-results envelope is absence of trace data.
// A proxy or wrong route returning 404 is still an unavailable backend.
func isEmptyJaegerResult(r io.Reader) bool {
	const limit = 1024
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	var envelope struct {
		Error struct {
			HTTPCode int    `json:"httpCode"`
			Message  string `json:"message"`
		} `json:"error"`
	}
	return err == nil && len(body) <= limit && json.Unmarshal(body, &envelope) == nil &&
		envelope.Error.HTTPCode == http.StatusNotFound && envelope.Error.Message == "No traces found"
}

// Preflight structural complexity before allocating wire slices. A compact but
// deeply repetitive JSON payload can otherwise cost far more than its bytes.
func boundJSON(ctx context.Context, body []byte) error {
	d := json.NewDecoder(bytes.NewReader(body))
	for n := 0; n < maxJSONTokens; n++ {
		if n%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := d.Token(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return errors.New("invalid Jaeger response JSON")
		}
	}
	return errors.New("Jaeger response exceeded JSON complexity limit")
}

func decodeTraces(body []byte, domain string, anchor Service, start, end time.Time, skew time.Duration, limit int) (traceSample, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	grouped := make(map[string]trace)
	invalid := make(map[string]bool)
	perTrace := make(map[string]int)
	total, frames := 0, 0
	for {
		var m struct {
			Result *struct {
				Resources []wireResourceSpans `json:"resourceSpans"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		if err := d.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil || m.Result == nil || len(m.Error) != 0 {
			return traceSample{}, errors.New("invalid Jaeger query response envelope")
		}
		frames++
		if frames > limit {
			return traceSample{}, errors.New("Jaeger query response exceeded frame limit")
		}
		for _, resource := range m.Result.Resources {
			service := Service{
				Cluster:   stringAttr(resource.Resource.Attrs, "k8s.cluster.name"),
				Namespace: stringAttr(resource.Resource.Attrs, "k8s.namespace.name"),
				Name:      stringAttr(resource.Resource.Attrs, "service.name"),
			}
			resourceDomain := stringAttr(resource.Resource.Attrs, trustDomainAttr)
			instance := stringAttr(resource.Resource.Attrs, "service.instance.id")
			if len(instance) > 128 || strings.TrimSpace(instance) == "" {
				// Count every wire span, but do not infer onset for an unknown replica.
				instance = ""
			}
			for _, scope := range resource.Scopes {
				for _, w := range scope.Spans {
					total++
					if total > maxWireSpans {
						return traceSample{}, errors.New("Jaeger query response exceeded span limit")
					}
					traceID := normalizeID(w.TraceID, 16)
					if traceID == "" {
						continue
					}
					perTrace[traceID]++
					if perTrace[traceID] > maxSpansPerTrace || len(perTrace) > limit {
						return traceSample{}, errors.New("Jaeger query response exceeded per-trace span or trace limit")
					}
					if resourceDomain != domain || !service.Valid() || service.Cluster != anchor.Cluster {
						continue
					}
					id, parent := normalizeID(w.SpanID, 8), normalizeID(w.ParentID, 8)
					started, ended := time.Unix(0, w.Start).UTC(), time.Unix(0, w.End).UTC()
					if id == "" || w.ParentID != "" && parent == "" || w.Start <= 0 || w.End <= w.Start ||
						started.Before(start.Add(-skew)) || !started.Before(end.Add(skew)) || ended.After(end.Add(skew)) {
						continue
					}
					if grouped[traceID] == nil {
						if len(grouped) == traceLimit {
							return traceSample{}, errors.New("Jaeger query response exceeded trace limit")
						}
						grouped[traceID] = make(trace)
					}

					if len(w.Name) > 128 {
						w.Name = "" // don't mix long untrusted operation labels into baselines
					}
					s := span{
						ref: SpanRef{traceID, id}, parent: parent, operation: w.Name, instance: instance,
						service: service, kind: w.Kind, start: started, end: ended, failed: spanFailed(w),
					}
					if previous, seen := grouped[traceID][id]; seen {
						if !sameSpan(previous, s) {
							invalid[traceID] = true
						}
						continue
					}
					grouped[traceID][id] = s
				}
			}
		}
	}
	if frames == 0 {
		return traceSample{}, errors.New("empty Jaeger response body")
	}
	out := make([]trace, 0, len(grouped))
	for id, tr := range grouped {
		if invalid[id] {
			continue
		}
		for _, s := range tr {
			if s.kind == 2 && s.service == anchor && !s.start.Before(start) && s.start.Before(end) && !s.end.After(end) {
				out = append(out, tr)
				break
			}
		}
	}
	return traceSample{traces: out, saturated: len(perTrace) == limit || frames == limit}, nil
}

func sameSpan(a, b span) bool {
	if a.failed == nil || b.failed == nil {
		if a.failed != b.failed {
			return false
		}
	} else if *a.failed != *b.failed {
		return false
	}
	a.failed, b.failed = nil, nil
	return a == b
}

func stringAttr(attrs []wireAttr, key string) string {
	var result string
	found := false
	for _, a := range attrs {
		if a.Key == key {
			if found {
				return ""
			} // duplicate identity attributes are ambiguous
			result, found = a.Value.String, true
		}
	}
	return result
}

func spanFailed(s wireSpan) *bool {
	switch s.Status.Code {
	case 2:
		v := true
		return &v
	case 1:
		v := false
		return &v
	}
	// Unset OTel status is not independently known success. The standardized
	// HTTP response attribute provides status when present.
	for _, a := range s.Attrs {
		if a.Key != "http.response.status_code" && a.Key != "http.status_code" {
			continue
		}
		if status, err := strconv.Atoi(a.Value.Int); err == nil && status >= 100 && status <= 599 {
			v := status >= 500 || (status >= 400 && s.Kind == 3)
			return &v
		}
	}
	return nil
}

// The Jaeger v3 gateway uses canonical pdata OTLP JSON (hex span IDs,
// not the byte representation suggested by some generated OpenAPI versions).
func normalizeID(raw string, size int) string {
	if len(raw) != size*2 {
		return ""
	}
	b, err := hex.DecodeString(raw)
	if err != nil {
		return ""
	}
	for _, v := range b {
		if v != 0 {
			return strings.ToLower(raw)
		}
	}
	return ""
}
