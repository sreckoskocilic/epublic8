package tracing

import (
	"context"
	"log"
	"sync"
	"time"

	"epublic8/internal/config"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

var (
	tracerProvider     *traceProvider
	tracerProviderOnce sync.Once
)

type traceProvider struct {
	provider trace.TracerProvider
	tracer   trace.Tracer
}

func Init(cfg config.TracingConfig) (func() error, error) {
	if !cfg.Enabled {
		log.Println("tracing: disabled")
		return func() error { return nil }, nil
	}

	var initErr error
	tracerProviderOnce.Do(func() {
		provider := sdktrace.NewTracerProvider()

		tracer := provider.Tracer(cfg.ServiceName)

		tracerProvider = &traceProvider{
			provider: provider,
			tracer:   tracer,
		}

		otel.SetTracerProvider(provider)

		log.Printf("tracing: enabled (service=%s)", cfg.ServiceName)
		if cfg.ConsoleExporter {
			log.Println("tracing: console exporter configured (no span exporter attached; spans are discarded)")
		}
	})

	if tracerProvider == nil {
		return func() error { return nil }, nil
	}

	cleanup := func() error {
		if tracerProvider != nil && tracerProvider.provider != nil {
			if sp, ok := tracerProvider.provider.(*sdktrace.TracerProvider); ok {
				shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer shutdownCancel()
				if err := sp.Shutdown(shutdownCtx); err != nil {
					log.Printf("tracing: shutdown error: %v", err)
					return err
				}
			}
			log.Println("tracing: shutdown complete")
		}
		return nil
	}

	return cleanup, initErr
}

func Tracer() trace.Tracer {
	if tracerProvider == nil {
		return otel.Tracer("epublic8")
	}
	return tracerProvider.tracer
}

func StartSpan(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return Tracer().Start(ctx, name, opts...)
}

func ContextWithCorrelationID(ctx context.Context, correlationID string) context.Context {
	if correlationID == "" {
		return ctx
	}
	span := trace.SpanFromContext(ctx)
	if span.SpanContext().IsValid() {
		span.SetAttributes(attribute.String("correlation.id", correlationID))
	}
	return ctx
}
