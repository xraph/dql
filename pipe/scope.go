package pipe

import (
	"context"
	"fmt"
)

// scopeKey is a private type for context values so we don't collide with
// anything else in the pipeline.
type scopeKey int

const (
	wsKey scopeKey = iota
	projKey
	budgetKey
)

const (
	defaultMaxRows  = 100000
	maxSubPipeDepth = 8
)

type execBudget struct {
	maxRows    int
	maxStages  int
	stagesUsed *int
	depth      int
}

// withScope stores workspace and project IDs on the context. The pipe Executor
// sets these before running ops so in-memory operators (compute(formula),
// lookup, callApp) can retrieve them without each op's config carrying the scope.
func withScope(ctx context.Context, workspaceID, projectID string) context.Context {
	ctx = context.WithValue(ctx, wsKey, workspaceID)
	ctx = context.WithValue(ctx, projKey, projectID)
	return ctx
}

// scopeFrom extracts workspace and project IDs previously stored with withScope.
// Missing values return empty strings — callers that require scope should error
// on empty, not panic.
func scopeFrom(ctx context.Context) (workspaceID, projectID string) {
	if v, ok := ctx.Value(wsKey).(string); ok {
		workspaceID = v
	}
	if v, ok := ctx.Value(projKey).(string); ok {
		projectID = v
	}
	return
}

// withExecBudget attaches per-execution row and stage ceilings to ctx so
// expanding operators and nested sub-pipes enforce the same limits intra-stage.
func withExecBudget(ctx context.Context, maxRows, maxStages, initialStages int) context.Context {
	if maxRows <= 0 {
		maxRows = defaultMaxRows
	}
	used := initialStages
	return context.WithValue(ctx, budgetKey, execBudget{
		maxRows:    maxRows,
		maxStages:  maxStages,
		stagesUsed: &used,
		depth:      0,
	})
}

// maxRowsFrom returns the active row ceiling on ctx, defaulting to defaultMaxRows.
func maxRowsFrom(ctx context.Context) int {
	if b, ok := ctx.Value(budgetKey).(execBudget); ok && b.maxRows > 0 {
		return b.maxRows
	}
	return defaultMaxRows
}

// enterSubPipe increments sub-pipe recursion depth and charges subStageCount
// against the shared cumulative stage budget.
func enterSubPipe(ctx context.Context, subStageCount int) (context.Context, error) {
	b, ok := ctx.Value(budgetKey).(execBudget)
	if !ok {
		b = execBudget{maxRows: defaultMaxRows}
	}
	b.depth++
	if b.depth > maxSubPipeDepth {
		return nil, fmt.Errorf("sub-pipe exceeds maximum recursion depth (%d)", maxSubPipeDepth)
	}
	if b.stagesUsed != nil && b.maxStages > 0 {
		*b.stagesUsed += subStageCount
		if *b.stagesUsed > b.maxStages {
			return nil, fmt.Errorf("pipe: cumulative stage count (%d) exceeds limit (%d)", *b.stagesUsed, b.maxStages)
		}
	}
	return context.WithValue(ctx, budgetKey, b), nil
}
