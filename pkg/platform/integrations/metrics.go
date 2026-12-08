package integrations

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type MetricsProvider string

const (
	Prometheus MetricsProvider = "prometheus" // Also supports Mimir's Prometheus API.
	Datadog    MetricsProvider = "datadog"
)

// QueryTemplate is an administrator-owned query bound to one exact scope.
// Query must contain {{stack}}, {{team}}, and {{environment}}. Scope values are
// restricted identifiers, so substitution cannot inject query syntax.
type QueryTemplate struct {
	ID             string
	Scope          Scope
	Query          string
	TimestampQuery string // Optional scoped PromQL returning source sample Unix seconds.
}

type MetricsConfig struct {
	Enabled               bool
	Provider              MetricsProvider
	Source                string
	Endpoint              string
	AllowLocalHTTP        bool
	BearerToken           SecretRef
	TenantID              string // Optional administrator-owned Mimir X-Scope-OrgID.
	DatadogAPIKey         SecretRef
	DatadogApplicationKey SecretRef
	Templates             []QueryTemplate
	Timeout               time.Duration
	MaxAge                time.Duration
}

type MetricRequest struct {
	TemplateID string
	Scope      Scope
	Start      time.Time
	End        time.Time
	Step       time.Duration
	Instant    bool
}

type Point struct {
	// At is PromQL evaluation time, or the Datadog sample time.
	At    time.Time `json:"at"`
	Value float64   `json:"value"`
}

type Series struct {
	Labels map[string]string `json:"labels"`
	Points []Point           `json:"points"`
}

type MetricsResponse struct {
	Available bool      `json:"available"`
	Source    string    `json:"source"`
	Scope     Scope     `json:"scope"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	// SampledAt is the oldest proven last source sample across series.
	// It remains zero when PromQL evaluation timestamps are the only evidence.
	SampledAt   time.Time `json:"sampledAt"`
	EvaluatedAt time.Time `json:"evaluatedAt"`
	FetchedAt   time.Time `json:"fetchedAt"`
	Freshness   string    `json:"freshness"` // fresh, stale, unknown, empty, unavailable
	Series      []Series  `json:"series"`
}

type metricsClient struct {
	cfg       MetricsConfig
	endpoint  *url.URL
	http      *http.Client
	templates map[string]QueryTemplate
}

func newMetrics(c MetricsConfig) (*metricsClient, error) {
	if !c.Enabled {
		return nil, nil
	}
	if c.Provider != Prometheus && c.Provider != Datadog {
		return nil, fmt.Errorf("%w: unsupported metrics provider", ErrInvalid)
	}
	if !identity.MatchString(c.Source) {
		return nil, fmt.Errorf("%w: metrics source identifier required", ErrInvalid)
	}
	if c.TenantID != "" && !identity.MatchString(c.TenantID) {
		return nil, fmt.Errorf("%w: invalid metrics tenant", ErrInvalid)
	}
	u, err := endpoint(c.Endpoint, c.AllowLocalHTTP)
	if err != nil {
		return nil, err
	}
	timeout, err := timeoutOrDefault(c.Timeout)
	if err != nil {
		return nil, err
	}
	if c.MaxAge == 0 {
		c.MaxAge = 5 * time.Minute
	}
	if c.MaxAge < time.Second || c.MaxAge > 24*time.Hour {
		return nil, fmt.Errorf("%w: metrics maximum age must be 1s to 24h", ErrInvalid)
	}
	m := &metricsClient{cfg: c, endpoint: u, http: httpClient(timeout), templates: map[string]QueryTemplate{}}
	for _, t := range c.Templates {
		if !identity.MatchString(t.ID) || !t.Scope.valid() {
			return nil, fmt.Errorf("%w: invalid metrics template", ErrInvalid)
		}
		if t.TimestampQuery != "" && c.Provider != Prometheus {
			return nil, fmt.Errorf("%w: timestamp queries require Prometheus", ErrInvalid)
		}
		queries := []string{t.Query}
		if t.TimestampQuery != "" {
			queries = append(queries, t.TimestampQuery)
		}
		for _, query := range queries {
			if len(query) > 16384 {
				return nil, fmt.Errorf("%w: metrics template query too long", ErrInvalid)
			}
			for _, name := range []string{"stack", "team", "environment"} {
				if !strings.Contains(query, "{{"+name+"}}") {
					return nil, fmt.Errorf("%w: metrics template must bind every scope field", ErrInvalid)
				}
			}
			replaced := renderScopedQuery(query, t.Scope)
			if strings.Contains(replaced, "{{") || strings.Contains(replaced, "}}") {
				return nil, fmt.Errorf("%w: unknown metrics placeholder", ErrInvalid)
			}
		}
		if _, exists := m.templates[t.ID]; exists {
			return nil, fmt.Errorf("%w: duplicate metrics template", ErrInvalid)
		}
		m.templates[t.ID] = t
	}
	return m, nil
}

func renderQuery(t QueryTemplate) string {
	return renderScopedQuery(t.Query, t.Scope)
}

func renderScopedQuery(query string, scope Scope) string {
	return strings.NewReplacer("{{stack}}", scope.Stack, "{{team}}", scope.Team, "{{environment}}", scope.Environment).Replace(query)
}

func (c *Client) QueryMetrics(ctx context.Context, r MetricRequest) (MetricsResponse, error) {
	out := MetricsResponse{Scope: r.Scope, Start: r.Start, End: r.End, Freshness: "unavailable"}
	if c == nil || c.metrics == nil {
		return out, ErrDisabled
	}
	m := c.metrics
	out.Source = m.cfg.Source
	t, ok := m.templates[r.TemplateID]
	if !ok || !r.Scope.valid() || t.Scope != r.Scope {
		return out, fmt.Errorf("%w: metrics template not authorized for scope", ErrInvalid)
	}
	now := time.Now().UTC()
	if r.End.IsZero() || r.End.After(now.Add(time.Minute)) || (!r.Instant && (r.Start.IsZero() || r.Start.After(r.End) || r.End.Sub(r.Start) > 31*24*time.Hour || r.Step < time.Second || r.End.Sub(r.Start)/r.Step > 10000)) {
		return out, fmt.Errorf("%w: invalid metrics range or step", ErrInvalid)
	}
	if r.Instant {
		out.Start = r.End
	}
	ctx, cancel := context.WithTimeout(ctx, m.http.Timeout)
	defer cancel()
	u := *m.endpoint
	q := url.Values{}
	if m.cfg.Provider == Prometheus {
		if r.Instant {
			u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/query"
			q.Set("time", strconv.FormatFloat(float64(r.End.UnixMilli())/1000, 'f', 3, 64))
		} else {
			u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/query_range"
			q.Set("start", strconv.FormatFloat(float64(r.Start.UnixMilli())/1000, 'f', 3, 64))
			q.Set("end", strconv.FormatFloat(float64(r.End.UnixMilli())/1000, 'f', 3, 64))
			q.Set("step", strconv.FormatFloat(r.Step.Seconds(), 'f', -1, 64))
		}
		q.Set("query", renderQuery(t))
	} else {
		// Datadog v1 supports ranges only. Do not silently fake instant data.
		if r.Instant {
			return out, fmt.Errorf("%w: Datadog requires a time range", ErrInvalid)
		}
		u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/query"
		q.Set("from", strconv.FormatInt(r.Start.Unix(), 10))
		q.Set("to", strconv.FormatInt(r.End.Unix(), 10))
		q.Set("query", renderQuery(t))
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return out, ErrInvalid
	}
	req.Header.Set("Accept", "application/json")
	if m.cfg.Provider == Prometheus {
		token, err := m.cfg.BearerToken.read(false)
		if err != nil {
			return out, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if m.cfg.TenantID != "" {
			req.Header.Set("X-Scope-OrgID", m.cfg.TenantID)
		}
	} else {
		key, err := m.cfg.DatadogAPIKey.read(true)
		if err != nil {
			return out, err
		}
		app, err := m.cfg.DatadogApplicationKey.read(true)
		if err != nil {
			return out, err
		}
		req.Header.Set("DD-API-KEY", key)
		req.Header.Set("DD-APPLICATION-KEY", app)
	}
	var raw metricsWire
	if err := doJSON(ctx, m.http, req, 2<<20, &raw); err != nil {
		return out, err
	}
	out.FetchedAt = time.Now().UTC()
	series, err := decodeMetrics(raw, m.cfg.Provider, r.Instant)
	if err != nil {
		return out, err
	}
	out.Series = series
	total := 0
	for _, s := range series {
		total += len(s.Points)
		if len(s.Points) == 0 {
			continue
		}
		latest := time.Time{}
		for _, p := range s.Points {
			if p.At.After(now.Add(time.Minute)) || p.At.Before(out.Start.Add(-time.Second)) || p.At.After(r.End.Add(time.Second)) {
				// Retain the API timestamp as evaluation time, not source freshness.
				if !r.Instant || p.At.After(r.End.Add(time.Second)) {
					return out, fmt.Errorf("%w: metrics timestamp outside requested range", ErrUnavailable)
				}
			}
			if p.At.After(latest) {
				latest = p.At
			}
			if m.cfg.Provider == Prometheus && p.At.After(out.EvaluatedAt) {
				out.EvaluatedAt = p.At
			}
		}
		if m.cfg.Provider == Datadog && (out.SampledAt.IsZero() || latest.Before(out.SampledAt)) {
			out.SampledAt = latest
		}
	}
	if total == 0 {
		out.Freshness = "empty"
		return out, fmt.Errorf("%w: no metrics samples", ErrUnavailable)
	}
	if m.cfg.Provider == Prometheus {
		out.Freshness = "unknown"
		unknown := fmt.Errorf("%w: metrics source sample time unverified", ErrUnavailable)
		if t.TimestampQuery == "" {
			return out, unknown
		}
		// Preserve the same endpoint, auth, scope and evaluation/range parameters.
		// Only the administrator-owned companion expression can change.
		timestampReq := req.Clone(ctx)
		params := timestampReq.URL.Query()
		params.Set("query", renderScopedQuery(t.TimestampQuery, t.Scope))
		timestampReq.URL.RawQuery = params.Encode()
		var timestampRaw metricsWire
		if err := doJSON(ctx, m.http, timestampReq, 2<<20, &timestampRaw); err != nil {
			return out, err
		}
		out.FetchedAt = time.Now().UTC()
		timestamps, err := decodeMetrics(timestampRaw, Prometheus, r.Instant)
		if err != nil {
			return out, err
		}
		sampledAt, verified := provenSampleTime(series, timestamps)
		if !verified || sampledAt.After(out.FetchedAt.Add(time.Second)) {
			return out, unknown
		}
		out.SampledAt = sampledAt
	}
	if out.FetchedAt.Sub(out.SampledAt) > m.cfg.MaxAge {
		out.Freshness = "stale"
		return out, ErrStale
	}
	out.Available, out.Freshness = true, "fresh"
	return out, nil
}

// timestamp() drops __name__; all other labels and evaluation timestamps must
// match. Aggregated queries need an administrator expression preserving the same
// labels and returning the oldest relevant underlying sample time.
func provenSampleTime(data, timestamps []Series) (time.Time, bool) {
	if len(data) != len(timestamps) {
		return time.Time{}, false
	}
	labelKey := func(labels map[string]string) string {
		copy := make(map[string]string, len(labels))
		for key, value := range labels {
			if key != "__name__" {
				copy[key] = value
			}
		}
		b, _ := json.Marshal(copy)
		return string(b)
	}
	byLabels := make(map[string]map[time.Time]float64, len(timestamps))
	for _, s := range timestamps {
		key := labelKey(s.Labels)
		if _, duplicate := byLabels[key]; duplicate {
			return time.Time{}, false
		}
		points := make(map[time.Time]float64, len(s.Points))
		for _, p := range s.Points {
			if _, duplicate := points[p.At]; duplicate {
				return time.Time{}, false
			}
			points[p.At] = p.Value
		}
		byLabels[key] = points
	}
	oldest := time.Time{}
	seen := map[string]bool{}
	for _, s := range data {
		if len(s.Points) == 0 {
			return time.Time{}, false
		}
		key := labelKey(s.Labels)
		if seen[key] {
			return time.Time{}, false
		}
		seen[key] = true
		latest := s.Points[0].At
		for _, p := range s.Points[1:] {
			if p.At.After(latest) {
				latest = p.At
			}
		}
		value, ok := byLabels[key][latest]
		if !ok || value <= 0 || value > float64(latest.Unix())+float64(latest.Nanosecond())/1e9+1 {
			return time.Time{}, false
		}
		seconds, fraction := math.Modf(value)
		at := time.Unix(int64(seconds), int64(fraction*1e9)).UTC()
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
	}
	return oldest, !oldest.IsZero()
}

type metricsWire struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string   `json:"metric"`
			Values [][]json.RawMessage `json:"values"`
			Value  []json.RawMessage   `json:"value"`
		} `json:"result"`
	} `json:"data"`
	Series []struct {
		Metric    string              `json:"metric"`
		Scope     string              `json:"scope"`
		Pointlist [][]json.RawMessage `json:"pointlist"`
	} `json:"series"`
}

func decodeMetrics(w metricsWire, provider MetricsProvider, instant bool) ([]Series, error) {
	var out []Series
	count := 0
	add := func(labels map[string]string, pairs [][]json.RawMessage, millis bool) error {
		if len(out) >= 100 || len(labels) > 100 {
			return ErrTooLarge
		}
		s := Series{Labels: labels, Points: []Point{}}
		for _, pair := range pairs {
			count++
			if count > 10000 {
				return ErrTooLarge
			}
			if len(pair) != 2 {
				return fmt.Errorf("%w: invalid metrics point", ErrUnavailable)
			}
			var stamp float64
			if json.Unmarshal(pair[0], &stamp) != nil || math.IsNaN(stamp) || math.IsInf(stamp, 0) || stamp < 0 || stamp > 1e13 {
				return fmt.Errorf("%w: invalid metrics timestamp", ErrUnavailable)
			}
			if string(pair[1]) == "null" && millis {
				continue // Datadog uses null for missing samples.
			}
			var value float64
			if millis {
				if json.Unmarshal(pair[1], &value) != nil {
					return fmt.Errorf("%w: invalid metrics value", ErrUnavailable)
				}
			} else {
				var str string
				if json.Unmarshal(pair[1], &str) != nil {
					return fmt.Errorf("%w: invalid metrics value", ErrUnavailable)
				}
				var err error
				value, err = strconv.ParseFloat(str, 64)
				if err != nil {
					return fmt.Errorf("%w: invalid metrics value", ErrUnavailable)
				}
			}
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return fmt.Errorf("%w: nonfinite metrics value", ErrUnavailable)
			}
			if millis {
				stamp /= 1000
			}
			s.Points = append(s.Points, Point{At: time.Unix(int64(stamp), int64((stamp-math.Floor(stamp))*1e9)).UTC(), Value: value})
		}
		out = append(out, s)
		return nil
	}
	if provider == Prometheus {
		expected := "matrix"
		if instant {
			expected = "vector"
		}
		if w.Status != "success" || w.Data.ResultType != expected {
			return nil, fmt.Errorf("%w: unsuccessful metrics response", ErrUnavailable)
		}
		for _, r := range w.Data.Result {
			values := r.Values
			if instant {
				values = [][]json.RawMessage{r.Value}
			}
			if err := add(r.Metric, values, false); err != nil {
				return nil, err
			}
		}
	} else {
		if w.Status != "ok" {
			return nil, fmt.Errorf("%w: unsuccessful metrics response", ErrUnavailable)
		}
		for _, r := range w.Series {
			if err := add(map[string]string{"metric": r.Metric, "scope": r.Scope}, r.Pointlist, true); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
