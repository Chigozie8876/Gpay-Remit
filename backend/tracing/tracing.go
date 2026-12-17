package tracing

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/resource"
	"gorm.io/gorm"
)

const instrumentationName = "github.com/Gpay-Remit/gpay-remit"

// Init installs the global tracer provider. An empty endpoint keeps tracing
// disabled while preserving propagation and the same instrumentation paths.
func Init(ctx context.Context, endpoint, serviceName string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	if strings.TrimSpace(endpoint) == "" {
		return func(context.Context) error { return nil }, nil
	}

	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(endpoint))
	if err != nil {
		return nil, fmt.Errorf("create OTLP trace exporter: %w", err)
	}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(resource.NewWithAttributes("", attribute.String("service.name", serviceName))),
	)
	otel.SetTracerProvider(provider)
	return provider.Shutdown, nil
}

// GinMiddleware extracts remote trace context and records a server span for
// each request without recording request bodies or sensitive headers.
func GinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := otel.GetTextMapPropagator().Extract(c.Request.Context(), propagation.HeaderCarrier(c.Request.Header))
		ctx, span := otel.Tracer(instrumentationName).Start(ctx, c.Request.Method, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		if requestID := c.GetString("requestID"); requestID != "" {
			span.SetAttributes(attribute.String("http.request_id", requestID))
		}
		c.Request = c.Request.WithContext(ctx)
		c.Next()

		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		span.SetName(c.Request.Method + " " + route)
		span.SetAttributes(
			attribute.String("http.request.method", c.Request.Method),
			attribute.String("http.route", route),
			attribute.Int("http.response.status_code", c.Writer.Status()),
		)
		if c.Writer.Status() >= 500 {
			span.SetStatus(codes.Error, httpStatusDescription(c.Writer.Status()))
		}
		for _, requestErr := range c.Errors {
			span.RecordError(requestErr.Err)
		}
	}
}

func httpStatusDescription(status int) string {
	return fmt.Sprintf("HTTP %d", status)
}

// InstallGORM registers query spans for the database operations issued through
// a GORM handle. Statement text is recorded only in its parameterized form.
func InstallGORM(db *gorm.DB) error {
	if db == nil {
		return errors.New("cannot instrument a nil GORM database")
	}
	plugin := gormTracingPlugin{}
	return db.Use(plugin)
}

type gormTracingPlugin struct{}

func (gormTracingPlugin) Name() string { return "gpay-remit-opentelemetry" }

func (gormTracingPlugin) Initialize(db *gorm.DB) error {
	if err := db.Callback().Query().Before("gorm:query").Register("otel:query:start", startGORMSpan("query")); err != nil {
		return fmt.Errorf("register GORM query tracing start: %w", err)
	}
	if err := db.Callback().Query().After("gorm:after_query").Register("otel:query:end", endGORMSpan("query")); err != nil {
		return fmt.Errorf("register GORM query tracing end: %w", err)
	}
	if err := db.Callback().Create().Before("gorm:create").Register("otel:create:start", startGORMSpan("create")); err != nil {
		return fmt.Errorf("register GORM create tracing start: %w", err)
	}
	if err := db.Callback().Create().After("gorm:after_create").Register("otel:create:end", endGORMSpan("create")); err != nil {
		return fmt.Errorf("register GORM create tracing end: %w", err)
	}
	if err := db.Callback().Update().Before("gorm:update").Register("otel:update:start", startGORMSpan("update")); err != nil {
		return fmt.Errorf("register GORM update tracing start: %w", err)
	}
	if err := db.Callback().Update().After("gorm:after_update").Register("otel:update:end", endGORMSpan("update")); err != nil {
		return fmt.Errorf("register GORM update tracing end: %w", err)
	}
	if err := db.Callback().Delete().Before("gorm:delete").Register("otel:delete:start", startGORMSpan("delete")); err != nil {
		return fmt.Errorf("register GORM delete tracing start: %w", err)
	}
	if err := db.Callback().Delete().After("gorm:after_delete").Register("otel:delete:end", endGORMSpan("delete")); err != nil {
		return fmt.Errorf("register GORM delete tracing end: %w", err)
	}
	return nil
}

const gormSpanKey = "gpay-remit-opentelemetry-span"

func startGORMSpan(operation string) func(*gorm.DB) {
	return func(db *gorm.DB) {
		ctx, span := otel.Tracer(instrumentationName).Start(
			db.Statement.Context,
			"db."+operation,
			trace.WithSpanKind(trace.SpanKindClient),
		)
		span.SetAttributes(
			attribute.String("db.system", db.Dialector.Name()),
			attribute.String("db.operation", operation),
		)
		db.Statement.Context = ctx
		db.InstanceSet(gormSpanKey, span)
	}
}

func endGORMSpan(operation string) func(*gorm.DB) {
	return func(db *gorm.DB) {
		value, ok := db.InstanceGet(gormSpanKey)
		if !ok {
			return
		}
		span, ok := value.(trace.Span)
		if !ok {
			return
		}
		defer span.End()
		span.SetAttributes(attribute.String("db.operation", operation))
		if statement := db.Statement.SQL.String(); statement != "" {
			span.SetAttributes(attribute.String("db.statement", statement))
		}
		if db.Error != nil {
			span.RecordError(db.Error)
			span.SetStatus(codes.Error, "database operation failed")
		}
	}
}

// NewRedisHook instruments Redis commands and pipelines while preserving the
// request context supplied to go-redis.
func NewRedisHook() redis.Hook { return redisTracingHook{} }

type redisTracingHook struct{}

func (redisTracingHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (redisTracingHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, command redis.Cmder) error {
		ctx, span := otel.Tracer(instrumentationName).Start(
			ctx,
			"redis "+command.Name(),
			trace.WithSpanKind(trace.SpanKindClient),
		)
		defer span.End()
		span.SetAttributes(attribute.String("db.system", "redis"), attribute.String("db.operation", command.Name()))
		err := next(ctx, command)
		recordError(span, err)
		return err
	}
}

func (redisTracingHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, commands []redis.Cmder) error {
		ctx, span := otel.Tracer(instrumentationName).Start(
			ctx,
			"redis pipeline",
			trace.WithSpanKind(trace.SpanKindClient),
		)
		defer span.End()
		span.SetAttributes(
			attribute.String("db.system", "redis"),
			attribute.String("db.operation", "pipeline"),
			attribute.Int("db.redis.commands", len(commands)),
		)
		err := next(ctx, commands)
		recordError(span, err)
		return err
	}
}

func recordError(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "Redis operation failed")
	}
}
