package graphql

import (
	"context"
	"errors"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/errcode"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/lru"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/cloud"
	"github.com/evergreen-ci/evergreen/graphql/loaders"
	"github.com/evergreen-ci/gimlet"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/ravilushqa/otelgqlgen"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.opentelemetry.io/otel/attribute"
)

// errComplexityLimit mirrors the rejection code from gqlgen's fixed complexity limiter.
const errComplexityLimit = "COMPLEXITY_LIMIT_EXCEEDED"

// Handler returns a gimlet http handler func used as the gql route handler
func Handler(allowMutations bool, env evergreen.Environment) func(w http.ResponseWriter, r *http.Request) {
	schema := NewExecutableSchema(NewConfig())
	srv := handler.New(schema)

	srv.AddTransport(transport.Websocket{
		KeepAlivePingInterval: 10 * time.Second,
	})
	srv.AddTransport(transport.Options{})
	srv.AddTransport(transport.GET{})
	srv.AddTransport(transport.POST{})
	srv.AddTransport(transport.MultipartForm{})

	srv.SetQueryCache(lru.New[*ast.QueryDocument](1000))

	srv.Use(extension.Introspection{})
	srv.Use(extension.AutomaticPersistedQuery{
		Cache: lru.New[string](100),
	})

	// Send Otel traces for each request.
	// Only create spans for resolved fields.
	srv.Use(otelgqlgen.Middleware(
		otelgqlgen.WithCreateSpanFromFields(func(fieldCtx *graphql.FieldContext) bool {
			return fieldCtx.IsMethod
		}),
		otelgqlgen.WithRequestVariablesAttributesBuilder(
			otelgqlgen.RequestVariablesBuilderFunc(func(requestVariables map[string]any) []attribute.KeyValue {
				redactedRequestVariables := RedactFieldsInMap(context.Background(), requestVariables, redactedFields)
				flattenedVariables := flattenOtelVariables(redactedRequestVariables)

				return otelgqlgen.RequestVariables(flattenedVariables)
			}),
		),
	))

	ctx, cancel := env.Context()
	defer cancel()
	flags, err := evergreen.GetServiceFlags(ctx)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message": "getting service flags for GraphQL complexity limiter, defaulting to disabled",
		}))
	}

	complexityLimit := env.Settings().RateLimit.GraphQLComplexityLimit
	// Default to turning off limiter if settings can't be fetched.
	// Reject queries that exceed the enabled complexity limit.
	if flags != nil && !flags.GraphQLComplexityLimiterDisabled && complexityLimit > 0 {
		srv.Use(extension.FixedComplexityLimit(complexityLimit))
	}

	// This must be registered after the per-query complexity limiter so that it
	// can reuse the complexity score that limiter computes.
	if flags != nil && !flags.GraphQLComplexityRateLimiterDisabled && env.Settings().RateLimit.GraphQLComplexityPerHour > 0 {
		complexityRateLimit, err := NewComplexityRateLimit(env)
		if err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message": "creating GraphQL complexity rate limiter, defaulting to disabled",
			}))
		} else {
			srv.Use(complexityRateLimit)
		}
	}

	// Log graphql requests to splunk
	srv.Use(MakeSplunkTracing(schema))

	// Disable queries for service degradation
	srv.Use(DisableQuery{})

	if !allowMutations {
		srv.Use(DisableMutations{})
	}

	// Surface deprecated fields in "extensions".
	srv.Use(&DetectDeprecatedFields{})

	// Handler to log graphql panics to splunk
	srv.SetRecoverFunc(func(ctx context.Context, err any) error {
		queryPath := graphql.GetFieldContext(ctx).Path()

		grip.Critical(ctx, message.Fields{
			"path":    "/graphql/query",
			"message": "unhandled panic",
			"error":   err,
			"stack":   string(debug.Stack()),
			"request": gimlet.GetRequestID(ctx),
			"query":   queryPath,
		})
		return errors.New("internal server error")
	})

	srv.SetErrorPresenter(presentError)

	// Wrap with dataloader middleware to batch database queries
	return loaders.Middleware(srv).ServeHTTP
}

func presentError(ctx context.Context, err error) *gqlerror.Error {
	responseErr := graphql.DefaultErrorPresenter(ctx, err)
	if responseErr == nil || loaders.IsBatchError(err) {
		return responseErr
	}
	code := responseErr.Extensions["code"]
	if code == errComplexityRateLimit {
		// The limiter already logs the rejection with the user's remaining budget.
		return responseErr
	}
	if ctx.Err() == context.Canceled && isCancellation(err) {
		return responseErr
	}

	fields := message.Fields{
		"path":    "/graphql/query",
		"query":   "",
		"args":    map[string]any{},
		"request": gimlet.GetRequestID(ctx),
	}
	if fieldCtx := graphql.GetFieldContext(ctx); fieldCtx != nil {
		fields["query"] = fieldCtx.Path().String()
		fields["args"] = RedactFieldsInMap(ctx, fieldCtx.Args, redactedFields)
	}
	// gqlgen includes the raw request body in unclassified JSON decoding errors.
	if code == nil && !graphql.HasOperationContext(ctx) && strings.HasPrefix(responseErr.Message, "json request body could not be decoded:") {
		fields["message"] = "malformed GraphQL JSON request"
		grip.Info(ctx, fields)
		return responseErr
	}
	log := message.WrapError(err, fields)
	if isRequestRejection(code, responseErr.Err) {
		grip.Info(ctx, log)
	} else {
		grip.Error(ctx, log)
	}
	return responseErr
}

func isRequestRejection(code any, cause error) bool {
	switch code {
	case errcode.ParseFailed, errcode.ValidationFailed, errComplexityLimit:
		return true
	case InputValidationError, Forbidden, ResourceNotFound:
		if cause == nil {
			return true
		}
	}
	// Some resolvers use the same client-facing code for a rejection and a
	// failed lookup. Only downgrade a backend error if it confirms invalid input.
	_, rejected := rootCause(cause).(cloud.ValidationError)
	return rejected
}

// Stop at joined errors so a single expected cause cannot hide another failure.
func rootCause(err error) error {
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(err) {
		err = cause
	}
	return err
}

func isCancellation(err error) bool {
	err = rootCause(err)
	if _, joined := err.(interface{ Unwrap() []error }); joined {
		return false
	}
	errText := err.Error()
	if gqlErr, ok := err.(*gqlerror.Error); ok {
		errText = gqlErr.Message
	}
	return errors.Is(err, context.Canceled) || (!strings.Contains(errText, "\n") && strings.HasSuffix(errText, context.Canceled.Error()))
}
