package validator

import (
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestCheckProjectConfigurationIsValidValidatorSpans(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	originalTracer := tracer
	tracer = tp.Tracer(packageName)
	t.Cleanup(func() { tracer = originalTracer })

	_ = CheckProjectConfigurationIsValid(t.Context(), &evergreen.Settings{}, &model.Project{}, &model.ProjectRef{Id: "project"})
	require.NoError(t, tp.Shutdown(t.Context()))

	var root sdktrace.ReadOnlySpan
	for _, span := range spanRecorder.Ended() {
		if span.Name() == "check-configuration" {
			root = span
		}
	}
	require.NotNil(t, root)

	var childNames []string
	for _, span := range spanRecorder.Ended() {
		if span.Parent().SpanID() == root.SpanContext().SpanID() {
			childNames = append(childNames, span.Name())
		}
	}
	assert.Len(t, childNames, len(projectErrorValidators)+len(projectMixedValidators)+len(projectSettingsValidators))
	for _, name := range []string{"validateBVFields", "checkModulePrefixes", "validatePluginCommands", "validateProjectLimits"} {
		assert.Contains(t, childNames, name)
	}
	for _, name := range childNames {
		assert.Regexp(t, `^(validate|check)[A-Z]`, name, "validator span names should be the validator function name")
	}
}
