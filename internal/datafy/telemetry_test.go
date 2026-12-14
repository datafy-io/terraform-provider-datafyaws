package datafy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/hashicorp/terraform-provider-aws/version"
)

func TestTelemetryLogsURL(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		in      string
		want    string
		wantErr bool
	}{
		"prod":        {in: "https://iac.datafy.io", want: "https://dso.datafy.io/otel/v1/logs"},
		"dev":         {in: "https://iac-dev.datafy.io", want: "https://dso-dev.datafy.io/otel/v1/logs"},
		"trailing":    {in: "https://iac-stg.datafy.io/", want: "https://dso-stg.datafy.io/otel/v1/logs"},
		"port":        {in: "http://iac.local:8080", want: "http://dso.local:8080/otel/v1/logs"},
		"not iac":     {in: "https://api.datafy.io", wantErr: true},
		"unparseable": {in: "://", wantErr: true},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := telemetryLogsURL(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSendUsage(t *testing.T) {
	t.Parallel()

	var got otlpLogsRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/otel/v1/logs" {
			t.Errorf("path = %s, want /otel/v1/logs", r.URL.Path)
		}
		if h := r.Header.Get("Authorization"); h != "Bearer test-token" {
			t.Errorf("Authorization = %q", h)
		}
		if h := r.Header.Get("Content-Type"); h != "application/json" {
			t.Errorf("Content-Type = %q", h)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"partialSuccess":{}}`))
	}))
	defer server.Close()

	now := time.Unix(1700000000, 5)

	if err := NewDatafyClient(server.URL, "test-token").sendUsage(context.Background(), server.URL+"/otel/v1/logs", newUsageLogsRequest("1.12.2", now)); err != nil {
		t.Fatalf("sendUsage: %v", err)
	}

	if len(got.ResourceLogs) != 1 || len(got.ResourceLogs[0].ScopeLogs) != 1 || len(got.ResourceLogs[0].ScopeLogs[0].LogRecords) != 1 {
		t.Fatalf("unexpected payload shape: %+v", got)
	}

	resourceAttrs := attrMap(got.ResourceLogs[0].Resource.Attributes)
	wantResource := map[string]string{
		"service.name":     "terraform-provider-datafyaws",
		"service.version":  version.ProviderVersion,
		"application.name": "terraform-provider-datafyaws",
		"subsystem.name":   "terraform-provider-datafyaws",
	}
	if !reflect.DeepEqual(resourceAttrs, wantResource) {
		t.Errorf("resource attributes = %v, want %v", resourceAttrs, wantResource)
	}

	record := got.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if record.TimeUnixNano != "1700000000000000005" {
		t.Errorf("timeUnixNano = %q", record.TimeUnixNano)
	}
	if record.SeverityNumber != otlpSeverityInfo || record.SeverityText != "INFO" {
		t.Errorf("severity = %d/%s", record.SeverityNumber, record.SeverityText)
	}

	attrs := attrMap(record.Attributes)
	wantAttrs := map[string]string{"terraform.version": "1.12.2", "provider.version": version.ProviderVersion}
	if !reflect.DeepEqual(attrs, wantAttrs) {
		t.Errorf("record attributes = %v, want %v", attrs, wantAttrs)
	}
}

func TestSendUsage_rejected(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	err := NewDatafyClient(server.URL, "t").sendUsage(context.Background(), server.URL, newUsageLogsRequest("", time.Now()))
	if err == nil {
		t.Fatal("expected error for 403")
	}
}

func TestTelemetryDisabled(t *testing.T) {
	for v, want := range map[string]bool{"": false, "true": true, "1": true, "false": false, "nope": false} {
		t.Setenv(TelemetryDisableEnvVar, v)
		if got := TelemetryDisabled(); got != want {
			t.Errorf("%s=%q: got %v, want %v", TelemetryDisableEnvVar, v, got, want)
		}
	}
}

func attrMap(kvs []otlpKeyValue) map[string]string {
	m := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		m[kv.Key] = kv.Value.StringValue
	}
	return m
}
