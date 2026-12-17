package graphql

import (
	"context"
	"testing"

	gqlgen "github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/assert"
	"github.com/vektah/gqlparser/v2/ast"
)

func TestShouldDecorateTestQuarantineStatus(t *testing.T) {
	// The tests field resolves to a TaskTestResult whose immediate children are testResults,
	// totalTestCount, and filteredTestCount. isManuallyQuarantined is only reachable one level
	// deeper, nested under testResults.
	ctxWithTestResultsSelection := func(testResultsSelection ast.SelectionSet) context.Context {
		ctx := gqlgen.WithOperationContext(context.Background(), &gqlgen.OperationContext{})
		return gqlgen.WithFieldContext(ctx, &gqlgen.FieldContext{
			Field: gqlgen.CollectedField{
				Field: &ast.Field{Name: "tests", Alias: "tests"},
				Selections: ast.SelectionSet{
					&ast.Field{Name: "testResults", Alias: "testResults", SelectionSet: testResultsSelection},
					&ast.Field{Name: "totalTestCount", Alias: "totalTestCount"},
				},
			},
		})
	}

	t.Run("TrueWhenIsManuallyQuarantinedNestedUnderTestResults", func(t *testing.T) {
		ctx := ctxWithTestResultsSelection(ast.SelectionSet{
			&ast.Field{Name: "testFile", Alias: "testFile"},
			&ast.Field{Name: "isManuallyQuarantined", Alias: "isManuallyQuarantined"},
		})
		assert.True(t, shouldDecorateTestQuarantineStatus(ctx))
	})

	t.Run("TrueWhenCanQuarantineNestedUnderTestResults", func(t *testing.T) {
		ctx := ctxWithTestResultsSelection(ast.SelectionSet{
			&ast.Field{Name: "testFile", Alias: "testFile"},
			&ast.Field{Name: "canQuarantine", Alias: "canQuarantine"},
		})
		assert.True(t, shouldDecorateTestQuarantineStatus(ctx))
	})

	t.Run("FalseWhenQuarantineFieldsNotSelected", func(t *testing.T) {
		ctx := ctxWithTestResultsSelection(ast.SelectionSet{
			&ast.Field{Name: "testFile", Alias: "testFile"},
		})
		assert.False(t, shouldDecorateTestQuarantineStatus(ctx))
	})

	t.Run("TrueWithoutOperationContext", func(t *testing.T) {
		assert.True(t, shouldDecorateTestQuarantineStatus(context.Background()))
	})
}

func TestShouldPreloadTaskHistoryVersions(t *testing.T) {
	ctxWithSelections := func(t *testing.T, selections ast.SelectionSet) context.Context {
		ctx := gqlgen.WithOperationContext(t.Context(), &gqlgen.OperationContext{})
		return gqlgen.WithFieldContext(ctx, &gqlgen.FieldContext{
			Field: gqlgen.CollectedField{
				Field:      &ast.Field{Name: "taskHistory", Alias: "taskHistory"},
				Selections: selections,
			},
		})
	}
	tasksSelection := func(fieldNames ...string) ast.SelectionSet {
		taskFields := ast.SelectionSet{}
		for _, name := range fieldNames {
			taskFields = append(taskFields, &ast.Field{Name: name, Alias: name})
		}
		return ast.SelectionSet{
			&ast.Field{Name: "tasks", Alias: "tasks", SelectionSet: taskFields},
			&ast.Field{Name: "pagination", Alias: "pagination"},
		}
	}

	t.Run("TrueWhenVersionSelected", func(t *testing.T) {
		ctx := ctxWithSelections(t, tasksSelection("id", "version"))
		assert.True(t, shouldPreloadTaskHistoryVersions(ctx))
	})

	t.Run("TrueWhenVersionMetadataSelected", func(t *testing.T) {
		ctx := ctxWithSelections(t, tasksSelection("id", "versionMetadata"))
		assert.True(t, shouldPreloadTaskHistoryVersions(ctx))
	})

	t.Run("FalseWhenOnlyTaskFieldsSelected", func(t *testing.T) {
		ctx := ctxWithSelections(t, tasksSelection("id", "displayStatus", "order"))
		assert.False(t, shouldPreloadTaskHistoryVersions(ctx))
	})

	t.Run("FalseWhenTasksNotSelected", func(t *testing.T) {
		ctx := ctxWithSelections(t, ast.SelectionSet{
			&ast.Field{Name: "pagination", Alias: "pagination"},
		})
		assert.False(t, shouldPreloadTaskHistoryVersions(ctx))
	})

	t.Run("TrueWithoutOperationContext", func(t *testing.T) {
		assert.True(t, shouldPreloadTaskHistoryVersions(t.Context()))
	})
}
