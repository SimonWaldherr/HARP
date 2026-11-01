// Package telemetry configures the optional OTLP trace exporter for HARP binaries.
package telemetry

import (
	"context"
	"fmt"
	"os"
	"strconv"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
)

// Setup enables tracing when HARP_TRACING_ENABLED is true. OTEL_EXPORTER_OTLP_*
// environment variables configure the collector and OTEL_TRACES_SAMPLER controls
// sampling. Call the returned shutdown function when the process stops.
func Setup(ctx context.Context, service string) (func(context.Context) error, error) {
	value := os.Getenv("HARP_TRACING_ENABLED")
	if value == "" {
		return func(context.Context) error { return nil }, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return nil, fmt.Errorf("invalid HARP_TRACING_ENABLED: %w", err)
	}
	if !enabled {
		return func(context.Context) error { return nil }, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	res, err := resource.New(ctx, resource.WithFromEnv(), resource.WithAttributes(semconv.ServiceName(service)))
	if err != nil {
		_ = exporter.Shutdown(ctx)
		return nil, err
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res))
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return provider.Shutdown, nil
}
