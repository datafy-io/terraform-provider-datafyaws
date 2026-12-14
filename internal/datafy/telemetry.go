package datafy

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-provider-aws/version"
)

const (
	telemetryServiceName = "terraform-provider-datafyaws"

	// TelemetryDisableEnvVar turns usage reporting off when set to a true value (strconv.ParseBool).
	TelemetryDisableEnvVar = "DATAFY_DISABLE_TELEMETRY"

	// Bounds how long reporting can delay provider configuration.
	telemetryTimeout = 2 * time.Second

	otlpSeverityInfo = 9
)

type otlpAnyValue struct {
	StringValue string `json:"stringValue"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes"`
}

type otlpLogRecord struct {
	// OTLP/JSON encodes 64-bit integers as decimal strings.
	TimeUnixNano   string         `json:"timeUnixNano"`
	SeverityNumber int            `json:"severityNumber"`
	SeverityText   string         `json:"severityText"`
	Body           otlpAnyValue   `json:"body"`
	Attributes     []otlpKeyValue `json:"attributes"`
}

type otlpScopeLogs struct {
	LogRecords []otlpLogRecord `json:"logRecords"`
}

type otlpResourceLogs struct {
	Resource  otlpResource    `json:"resource"`
	ScopeLogs []otlpScopeLogs `json:"scopeLogs"`
}

type otlpLogsRequest struct {
	ResourceLogs []otlpResourceLogs `json:"resourceLogs"`
}

// TelemetryDisabled reports whether TelemetryDisableEnvVar is set to a true value.
func TelemetryDisabled() bool {
	v, err := strconv.ParseBool(os.Getenv(TelemetryDisableEnvVar))
	return err == nil && v
}

// telemetryLogsURL maps a Datafy IaC API URL (iac[-env].<domain>) to the OTLP/HTTP logs
// endpoint on the matching dso[-env].<domain> host.
func telemetryLogsURL(iacURL string) (string, error) {
	u, err := url.Parse(iacURL)
	if err != nil {
		return "", err
	}
	host := u.Hostname()
	if !strings.HasPrefix(host, "iac") {
		return "", fmt.Errorf("datafy url host %q does not start with \"iac\"", host)
	}
	dsoHost := "dso" + strings.TrimPrefix(host, "iac")
	if port := u.Port(); port != "" {
		dsoHost = dsoHost + ":" + port
	}
	return (&url.URL{Scheme: u.Scheme, Host: dsoHost, Path: "/otel/v1/logs"}).String(), nil
}

func newUsageLogsRequest(terraformVersion string, now time.Time) otlpLogsRequest {
	kv := func(k, v string) otlpKeyValue { return otlpKeyValue{Key: k, Value: otlpAnyValue{StringValue: v}} }

	return otlpLogsRequest{
		ResourceLogs: []otlpResourceLogs{{
			Resource: otlpResource{Attributes: []otlpKeyValue{
				kv("application.name", telemetryServiceName),
				kv("subsystem.name", telemetryServiceName),
				kv("service.name", telemetryServiceName),
				kv("service.version", version.ProviderVersion),
			}},
			ScopeLogs: []otlpScopeLogs{{
				LogRecords: []otlpLogRecord{{
					TimeUnixNano:   strconv.FormatInt(now.UnixNano(), 10),
					SeverityNumber: otlpSeverityInfo,
					SeverityText:   "INFO",
					Body:           otlpAnyValue{StringValue: fmt.Sprintf("terraform-provider-datafyaws %s configured", version.ProviderVersion)},
					Attributes: []otlpKeyValue{
						kv("terraform.version", terraformVersion),
						kv("provider.version", version.ProviderVersion),
					},
				}},
			}},
		}},
	}
}

// ReportUsage sends one OTLP log record carrying the provider version and terraformVersion to the
// Datafy telemetry endpoint derived from the client's IaC URL. It blocks for at most
// telemetryTimeout.
func (c *ClientImpl) ReportUsage(ctx context.Context, terraformVersion string) error {
	endpoint, err := telemetryLogsURL(c.url)
	if err != nil {
		return err
	}
	return c.sendUsage(ctx, endpoint, newUsageLogsRequest(terraformVersion, time.Now()))
}

func (c *ClientImpl) sendUsage(ctx context.Context, endpoint string, payload otlpLogsRequest) error {
	ctx, cancel := context.WithTimeout(ctx, telemetryTimeout)
	defer cancel()

	resp, err := c.do(ctx, http.MethodPost, endpoint, payload)
	if err != nil {
		return err
	}
	defer drain(resp)

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("usage log rejected: %s", resp.Status)
	}
	return nil
}
