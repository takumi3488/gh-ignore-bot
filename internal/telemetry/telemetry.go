// Package telemetry exports one OpenTelemetry span per bot run.
//
// Only counts, success/failure and the error's type name are recorded:
// notification titles, repository names, logins and error messages must never
// be added to the span.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	name        = "gh-ignore-bot"
	runSpanName = name + ".run"

	// shutdownTimeout caps how long a run waits for the final flush.
	shutdownTimeout = 3 * time.Second
)

// Setup installs an OTLP/gRPC tracer provider when OTEL_EXPORTER_OTLP_ENDPOINT
// is set, and does nothing otherwise. The SDK reads the endpoint, headers and
// service name from the environment. The returned function flushes pending
// spans and must be called before the process exits.
//
// Telemetry problems are reported on stderr and never fail the run.
func Setup(ctx context.Context) (shutdown func()) {
	noop := func() {}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return noop
	}

	// The SDK's internal logger and error messages can echo raw environment
	// values, including the authentication headers. Report only error types.
	otel.SetLogger(logr.Discard())
	otel.SetErrorHandler(otel.ErrorHandlerFunc(warn))

	// The default retry schedule (5s initial interval) outlasts
	// shutdownTimeout, so use one that can actually retry within it.
	exporter, err := otlptracegrpc.New(ctx, otlptracegrpc.WithRetry(otlptracegrpc.RetryConfig{
		Enabled:         true,
		InitialInterval: 500 * time.Millisecond,
		MaxInterval:     time.Second,
		MaxElapsedTime:  2 * time.Second,
	}))
	if err != nil {
		warn(err)
		return noop
	}
	// Later options win, so OTEL_SERVICE_NAME overrides the default name.
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", name)),
		resource.WithTelemetrySDK(),
		resource.WithFromEnv(),
	)
	if err != nil {
		warn(err)
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res))
	otel.SetTracerProvider(provider)

	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := provider.Shutdown(ctx); err != nil {
			warn(err)
		}
	}
}

func warn(err error) {
	fmt.Fprintf(os.Stderr, "warning: telemetry: %s\n", errorType(err))
}

// errorType returns the type name of the innermost wrapped error.
func errorType(err error) string {
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	return fmt.Sprintf("%T", err)
}

// Run is the span of a single bot run, with its notification counts.
type Run struct {
	Found   int // pull request notifications listed
	Marked  int // marked done, or matched in a dry run
	Skipped int // left untouched
	Failed  int // could not be processed

	span trace.Span
}

// StartRun starts the run span. It is a no-op unless Setup enabled exporting.
func StartRun(ctx context.Context) (context.Context, *Run) {
	ctx, span := otel.Tracer(name).Start(ctx, runSpanName)
	return ctx, &Run{span: span}
}

// End records the counts and outcome and ends the span.
func (r *Run) End(err error) {
	r.span.SetAttributes(
		attribute.Int("notifications.found", r.Found),
		attribute.Int("notifications.marked", r.Marked),
		attribute.Int("notifications.skipped", r.Skipped),
		attribute.Int("notifications.failed", r.Failed),
	)
	if err == nil {
		r.span.SetStatus(codes.Ok, "")
	} else {
		// No RecordError or status description: messages can contain
		// repository names and URLs.
		r.span.SetAttributes(attribute.String("error.type", errorType(err)))
		r.span.SetStatus(codes.Error, "")
	}
	r.span.End()
}
