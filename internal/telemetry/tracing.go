// Package telemetry is wired only by the standalone controller and worker CLI.
package telemetry

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/hejw/basalt/internal/tracecontext"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdk "go.opentelemetry.io/otel/sdk/trace"
)

func Open(ctx context.Context, service string) (func() error, error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		return func() error { return nil }, nil
	}
	var ex sdk.SpanExporter
	var err error
	protocol := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")
	if protocol == "" {
		protocol = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}
	switch protocol {
	case "", "grpc":
		ex, err = otlptracegrpc.New(ctx)
	case "http/protobuf":
		ex, err = otlptracehttp.New(ctx)
	default:
		return nil, errors.New("unsupported OTLP trace protocol")
	}
	if err != nil {
		return nil, err
	}
	provider := sdk.NewTracerProvider(sdk.WithBatcher(ex), sdk.WithResource(resource.NewSchemaless(attribute.String("service.name", "basalt-"+service))))
	tc := propagation.TraceContext{}
	tracer := provider.Tracer("basalt")
	var start tracecontext.Starter = func(ctx context.Context, op string) (context.Context, func()) {
		if p := tracecontext.Value(ctx); p != "" {
			ctx = tc.Extract(ctx, propagation.MapCarrier{"traceparent": p})
		}
		ctx, span := tracer.Start(ctx, op)
		c := propagation.MapCarrier{}
		tc.Inject(ctx, c)
		return tracecontext.With(ctx, c.Get("traceparent")), func() { span.End() }
	}
	tracecontext.Register(&start)
	return func() error {
		tracecontext.Register(nil)
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return provider.Shutdown(stop)
	}, nil
}
