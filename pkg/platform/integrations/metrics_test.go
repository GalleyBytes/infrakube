package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var testScope = Scope{Stack: "redis", Team: "payments", Environment: "production"}

func metricConfig(endpoint string, provider MetricsProvider) MetricsConfig {
	return MetricsConfig{
		Enabled: true, Source: "metrics-primary", Provider: provider,
		Endpoint: endpoint, AllowLocalHTTP: true,
		BearerToken: SecretRef{Env: "INTEGRATION_TEST_KEY"}, TenantID: "tenant-1",
		DatadogAPIKey:         SecretRef{Env: "INTEGRATION_TEST_KEY"},
		DatadogApplicationKey: SecretRef{Env: "INTEGRATION_TEST_APP"},
		Templates: []QueryTemplate{{
			ID: "cpu", Scope: testScope,
			Query: `cpu{stack="{{stack}}",team="{{team}}",environment="{{environment}}"}`,
		}},
	}
}

func metricRequest() MetricRequest {
	end := time.Now().UTC().Truncate(time.Second)
	return MetricRequest{TemplateID: "cpu", Scope: testScope, Start: end.Add(-time.Minute), End: end, Step: 15 * time.Second}
}

func TestMetricsWireAndProvenance(t *testing.T) {
	t.Setenv("INTEGRATION_TEST_KEY", "fake-metric-key")
	t.Setenv("INTEGRATION_TEST_APP", "fake-app-key")
	for _, tc := range []struct {
		name     string
		provider MetricsProvider
		instant  bool
	}{
		{"prometheus-range", Prometheus, false},
		{"prometheus-instant", Prometheus, true},
		{"datadog-range", Datadog, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := metricRequest()
			r.Instant = tc.instant
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				query := req.URL.Query().Get("query")
				timestampQuery := query == `timestamp(cpu{stack="redis",team="payments",environment="production"})`
				if req.Method != "GET" || (query != `cpu{stack="redis",team="payments",environment="production"}` && !timestampQuery) {
					t.Errorf("unexpected metrics method or scoped query")
				}
				if strings.Contains(req.URL.RawQuery, "fake-") {
					t.Error("credentials leaked in query")
				}
				if tc.provider == Prometheus {
					path := "/api/v1/query_range"
					if tc.instant {
						path = "/api/v1/query"
						if req.URL.Query().Get("time") == "" {
							t.Error("missing evaluation time")
						}
					} else if req.URL.Query().Get("start") == "" || req.URL.Query().Get("end") == "" || req.URL.Query().Get("step") != "15" {
						t.Error("missing range parameters")
					}
					if req.URL.Path != path || req.Header.Get("Authorization") != "Bearer fake-metric-key" || req.Header.Get("X-Scope-OrgID") != "tenant-1" {
						t.Error("incorrect Prometheus path or authentication")
					}
					value := "1.25"
					if timestampQuery {
						value = fmt.Sprint(r.End.Unix())
					}
					if tc.instant {
						fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"name":"cpu"},"value":[%d,"%s"]}]}}`, r.End.Unix(), value)
					} else {
						fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"name":"cpu"},"values":[[%d,"%s"]]}]}}`, r.End.Unix(), value)
					}
				} else {
					if req.URL.Path != "/api/v1/query" || req.URL.Query().Get("from") != fmt.Sprint(r.Start.Unix()) || req.URL.Query().Get("to") != fmt.Sprint(r.End.Unix()) || req.Header.Get("DD-API-KEY") != "fake-metric-key" || req.Header.Get("DD-APPLICATION-KEY") != "fake-app-key" {
						t.Error("incorrect Datadog request")
					}
					fmt.Fprintf(w, `{"status":"ok","series":[{"metric":"cpu","scope":"stack:redis","pointlist":[[%d,null],[%d,1.25]]}]}`, r.Start.UnixMilli(), r.End.UnixMilli())
				}
			}))
			defer server.Close()
			cfg := metricConfig(server.URL, tc.provider)
			if tc.provider == Prometheus {
				cfg.Templates[0].TimestampQuery = "timestamp(" + cfg.Templates[0].Query + ")"
			}
			client, err := New(Config{Metrics: cfg})
			if err != nil {
				t.Fatal(err)
			}
			out, err := client.QueryMetrics(context.Background(), r)
			if err != nil || !out.Available || out.Source != "metrics-primary" || out.Freshness != "fresh" || !out.SampledAt.Equal(r.End) || out.FetchedAt.IsZero() || out.Scope != testScope {
				t.Fatalf("missing metrics provenance: %+v, %v", out, err)
			}
			if len(out.Series) != 1 || len(out.Series[0].Points) != 1 || out.Series[0].Points[0].Value != 1.25 {
				t.Fatalf("unexpected series: %+v", out.Series)
			}
			if tc.provider == Prometheus && !out.EvaluatedAt.Equal(r.End) {
				t.Fatal("PromQL evaluation time must remain separate from source time")
			}
			wantStart := r.Start
			if r.Instant {
				wantStart = r.End
			}
			if !out.Start.Equal(wantStart) || !out.End.Equal(r.End) {
				t.Fatal("range provenance changed")
			}
		})
	}
}

func TestMetricsEmptyStaleAndMalformed(t *testing.T) {
	now := metricRequest().End.Unix()
	for _, tc := range []struct {
		name, body, freshness string
		want                  error
	}{
		{"empty", `{"status":"success","data":{"resultType":"matrix","result":[]}}`, "empty", ErrUnavailable},
		{"old-evaluation-is-not-source-proof", fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"values":[[%d,"2"]]}]}}`, now-600), "unknown", ErrUnavailable},
		{"nonfinite", fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"values":[[%d,"NaN"]]}]}}`, now), "unavailable", ErrUnavailable},
		{"infinite", fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"values":[[%d,"+Inf"]]}]}}`, now), "unavailable", ErrUnavailable},
		{"provider-error", `{"status":"error","error":"fake-metric-key"}`, "unavailable", ErrUnavailable},
		{"invalid-pair", `{"status":"success","data":{"resultType":"matrix","result":[{"values":[[1]]}]}}`, "unavailable", ErrUnavailable},
		{"wrong-type", `{"status":"success","data":{"resultType":"vector","result":[]}}`, "unavailable", ErrUnavailable},
		{"future", fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"values":[[%d,"2"]]}]}}`, now+3600), "unavailable", ErrUnavailable},
		{"invalid-json", `{"secret":"fake-metric-key"`, "unavailable", ErrUnavailable},
		{"oversize", strings.Repeat("x", (2<<20)+1), "unavailable", ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			cfg := metricConfig(server.URL, Prometheus)
			cfg.BearerToken = SecretRef{}
			c, err := New(Config{Metrics: cfg})
			if err != nil {
				t.Fatal(err)
			}
			r := metricRequest()
			r.Start = r.End.Add(-time.Hour)
			out, err := c.QueryMetrics(context.Background(), r)
			if !errors.Is(err, tc.want) || out.Available || out.Freshness != tc.freshness || strings.Contains(fmt.Sprint(err), "fake-metric-key") {
				t.Fatalf("out=%+v err=%v, expected %v", out, err, tc.want)
			}
		})
	}
}

func TestMetricsScopeRangeAndDisabled(t *testing.T) {
	c, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := c.QueryMetrics(context.Background(), metricRequest()); !errors.Is(err, ErrDisabled) || out.Available {
		t.Fatal("metrics must default off")
	}
	cfg := metricConfig("http://127.0.0.1:1", Prometheus)
	c, err = New(Config{Metrics: cfg})
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*MetricRequest){
		func(r *MetricRequest) { r.Scope.Team = "other" },
		func(r *MetricRequest) { r.Scope.Stack = `redis"} or up{` },
		func(r *MetricRequest) { r.TemplateID = "arbitrary-query" },
		func(r *MetricRequest) { r.End = r.Start.Add(-time.Second) },
		func(r *MetricRequest) { r.Start = r.End.Add(-32 * 24 * time.Hour) },
		func(r *MetricRequest) { r.Step = 0 },
		func(r *MetricRequest) { r.End = time.Now().Add(time.Hour) },
		func(r *MetricRequest) { r.Start = r.End.Add(-24 * time.Hour); r.Step = time.Second },
	} {
		r := metricRequest()
		mutate(&r)
		if _, err := c.QueryMetrics(context.Background(), r); !errors.Is(err, ErrInvalid) {
			t.Errorf("expected invalid request before network: %v", err)
		}
	}
	cfg.Templates[0].Query = `cpu{stack="{{stack}}"}`
	if _, err := New(Config{Metrics: cfg}); !errors.Is(err, ErrInvalid) {
		t.Fatal("unscoped template accepted")
	}
}

func TestDecodeMetricsLimitsAndOldestFreshness(t *testing.T) {
	for _, n := range []int{101, 10001} {
		wire := metricsWire{Status: "ok"}
		if n == 101 {
			body := `{"status":"ok","series":[` + strings.Repeat(`{"pointlist":[]},`, 100) + `{"pointlist":[]}]}`
			if err := json.Unmarshal([]byte(body), &wire); err != nil {
				t.Fatal(err)
			}
		} else {
			body := `{"status":"ok","series":[{"pointlist":[` + strings.Repeat(`[1000,1],`, 10000) + `[1000,1]]}]}`
			if err := json.Unmarshal([]byte(body), &wire); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := decodeMetrics(wire, Datadog, false); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("limit %d not enforced: %v", n, err)
		}
	}
	r := metricRequest()
	r.Start = r.End.Add(-time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		values := []int64{1, 2}
		if strings.HasPrefix(req.URL.Query().Get("query"), "timestamp(") {
			values = []int64{r.End.Add(-5 * time.Second).Unix(), r.End.Add(-10 * time.Minute).Unix()}
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"node":"fresh"},"values":[[%d,"%d"]]},{"metric":{"node":"stale"},"values":[[%d,"%d"]]}]}}`, r.End.Unix(), values[0], r.End.Unix(), values[1])
	}))
	defer server.Close()
	cfg := metricConfig(server.URL, Prometheus)
	cfg.BearerToken = SecretRef{}
	cfg.Templates[0].TimestampQuery = "timestamp(" + cfg.Templates[0].Query + ")"
	c, _ := New(Config{Metrics: cfg})
	if out, err := c.QueryMetrics(context.Background(), r); !errors.Is(err, ErrStale) || out.Freshness != "stale" {
		t.Fatal("fresh series masked a stale series")
	}
}

func TestPrometheusInstantUnderlyingSampleFreshness(t *testing.T) {
	for _, tc := range []struct {
		name      string
		companion bool
		age       time.Duration
		labels    string
		freshness string
		wantErr   error
	}{
		{"query-time-alone-is-unknown", false, 0, `{"node":"cache"}`, "unknown", ErrUnavailable},
		{"fresh-evaluation-stale-source", true, 2 * time.Minute, `{"node":"cache"}`, "stale", ErrStale},
		{"verified-fresh-source", true, 5 * time.Second, `{"node":"cache"}`, "fresh", nil},
		{"wrong-series-cannot-prove-freshness", true, 5 * time.Second, `{"node":"other"}`, "unknown", ErrUnavailable},
		{"future-source-time-is-not-proof", true, -time.Minute, `{"node":"cache"}`, "unknown", ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := metricRequest()
			r.Instant = true
			sampledAt := r.End.Add(-tc.age)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if req.URL.Path != "/api/v1/query" || req.URL.Query().Get("time") != fmt.Sprintf("%d.000", r.End.Unix()) {
					t.Error("both expressions must use the same instant evaluation time")
				}
				if strings.HasPrefix(req.URL.Query().Get("query"), "timestamp(") {
					// timestamp() still stamps the vector with query time. Its VALUE
					// is the underlying source timestamp, with __name__ dropped.
					fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":%s,"value":[%d,"%d"]}]}}`, tc.labels, r.End.Unix(), sampledAt.Unix())
					return
				}
				fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"cpu","node":"cache"},"value":[%d,"0.8"]}]}}`, r.End.Unix())
			}))
			defer server.Close()
			cfg := metricConfig(server.URL, Prometheus)
			cfg.BearerToken = SecretRef{}
			cfg.MaxAge = time.Minute
			if tc.companion {
				cfg.Templates[0].TimestampQuery = "timestamp(" + cfg.Templates[0].Query + ")"
			}
			c, err := New(Config{Metrics: cfg, AI: aiConfig("http://127.0.0.1:1", OpenAI)})
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.QueryMetrics(context.Background(), r)
			if !errors.Is(err, tc.wantErr) || out.Freshness != tc.freshness || out.Available != (tc.wantErr == nil) || !out.EvaluatedAt.Equal(r.End) || !out.Series[0].Points[0].At.Equal(r.End) {
				t.Fatalf("evaluation time conflated with source freshness: %+v %v", out, err)
			}
			wantCalls := 1
			if tc.companion {
				wantCalls++
			}
			if calls.Load() != int32(wantCalls) {
				t.Fatal("unexpected freshness query count")
			}
			if tc.freshness == "unknown" {
				if !out.SampledAt.IsZero() {
					t.Fatal("unknown source time was fabricated")
				}
				request := aiRequest()
				request.Evidence[0].Freshness = out.Freshness
				// Even a caller substituting query time cannot bypass unknown
				// freshness in the existing sizing evidence validation.
				request.Evidence[0].SampledAt = out.EvaluatedAt
				if _, err := c.Analyze(context.Background(), request); !errors.Is(err, ErrInvalid) {
					t.Fatal("AI sizing accepted unknown metric freshness")
				}
			} else if !out.SampledAt.Equal(sampledAt) {
				t.Fatalf("source timestamp = %v, expected %v", out.SampledAt, sampledAt)
			}
		})
	}
	cfg := metricConfig("http://127.0.0.1:1", Prometheus)
	cfg.Templates[0].TimestampQuery = `timestamp(cpu{stack="{{stack}}"})`
	if _, err := New(Config{Metrics: cfg}); !errors.Is(err, ErrInvalid) {
		t.Fatal("freshness companion expression did not bind every scope field")
	}
}

func TestSecretReferences(t *testing.T) {
	t.Setenv("INTEGRATION_TEST_SECRET", "fake-env-secret\n")
	v, err := (SecretRef{Env: "INTEGRATION_TEST_SECRET"}).read(true)
	if err != nil || v != "fake-env-secret" {
		t.Fatal("environment reference failed")
	}
	f, err := os.CreateTemp(".", "integration-test-secret-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString("fake-file-secret\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	v, err = (SecretRef{File: f.Name()}).read(true)
	if err != nil || v != "fake-file-secret" {
		t.Fatal("file reference failed")
	}
	for _, ref := range []SecretRef{{}, {Env: "INTEGRATION_TEST_SECRET", File: f.Name()}, {Env: "MISSING_INTEGRATION_TEST_SECRET"}, {File: "./nonexistent-integration-secret"}} {
		if _, err := ref.read(true); err == nil || strings.Contains(err.Error(), "fake-") {
			t.Fatal("invalid secret reference was accepted or disclosed")
		}
	}
}
