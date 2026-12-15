package qhelp

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/xraph/dql/dsl"
)

// RowEvalFunc evaluates an expression against a row map.
type RowEvalFunc func(ctx context.Context, expr string, row map[string]any) (any, error)

// ComputeAggregate evaluates any of the supported DQL aggregate functions over
// rows, sharing identical NULL-handling and statistical semantics across
// classic post-processing and pipe aggregation.
func ComputeAggregate(ctx context.Context, agg dsl.AggregateClause, rows []dsl.Row, outRow dsl.Row, eval RowEvalFunc) (any, error) {
	fn := strings.ToUpper(agg.Fn)
	switch fn {
	case "COUNT":
		if agg.Field == "*" || agg.Field == "" {
			return len(rows), nil
		}
		count := 0
		for _, row := range rows {
			if row[agg.Field] != nil {
				count++
			}
		}
		return count, nil

	case "COUNT_DISTINCT":
		seen := make(map[string]struct{}, len(rows))
		for _, row := range rows {
			v := row[agg.Field]
			if v == nil {
				continue
			}
			seen[CanonicalKey(v)] = struct{}{}
		}
		return len(seen), nil

	case "SUM":
		sum := 0.0
		for _, row := range rows {
			v := row[agg.Field]
			if v == nil {
				continue
			}
			sum += ToFloat(v)
		}
		return sum, nil

	case "AVG":
		sum := 0.0
		n := 0
		for _, row := range rows {
			v := row[agg.Field]
			if v == nil {
				continue
			}
			if f, ok := ToFloatOk(v); ok {
				sum += f
				n++
			}
		}
		if n == 0 {
			return nil, nil
		}
		return sum / float64(n), nil

	case "MIN":
		var best any
		have := false
		for _, row := range rows {
			v := row[agg.Field]
			if v == nil {
				continue
			}
			if !have || CompareValues(v, best) < 0 {
				best = v
				have = true
			}
		}
		if !have {
			return nil, nil
		}
		return best, nil

	case "MAX":
		var best any
		have := false
		for _, row := range rows {
			v := row[agg.Field]
			if v == nil {
				continue
			}
			if !have || CompareValues(v, best) > 0 {
				best = v
				have = true
			}
		}
		if !have {
			return nil, nil
		}
		return best, nil

	case "MEDIAN":
		vals := collectFloats(rows, agg.Field)
		if len(vals) == 0 {
			return nil, nil
		}
		sort.Float64s(vals)
		mid := len(vals) / 2
		if len(vals)%2 == 1 {
			return vals[mid], nil
		}
		return (vals[mid-1] + vals[mid]) / 2.0, nil

	case "PERCENTILE":
		vals := collectFloats(rows, agg.Field)
		if len(vals) == 0 {
			return nil, nil
		}
		p := 0.5
		if len(agg.Args) > 0 {
			p = ToFloat(agg.Args[0])
			if p > 1.0 && p <= 100.0 {
				p /= 100.0
			}
		}
		if p < 0 {
			p = 0
		} else if p > 1 {
			p = 1
		}
		sort.Float64s(vals)
		if len(vals) == 1 {
			return vals[0], nil
		}
		pos := p * float64(len(vals)-1)
		lo := int(math.Floor(pos))
		hi := int(math.Ceil(pos))
		if lo == hi {
			return vals[lo], nil
		}
		return vals[lo] + (pos-float64(lo))*(vals[hi]-vals[lo]), nil

	case "VARIANCE", "STDEV":
		vals := collectFloats(rows, agg.Field)
		if len(vals) < 2 {
			return nil, nil
		}
		// Welford's one-pass algorithm for sample variance (N-1 denominator).
		mean := 0.0
		m2 := 0.0
		for i, x := range vals {
			delta := x - mean
			mean += delta / float64(i+1)
			m2 += delta * (x - mean)
		}
		variance := m2 / float64(len(vals)-1)
		if fn == "STDEV" {
			return math.Sqrt(variance), nil
		}
		return variance, nil

	case "FIRST":
		for _, row := range rows {
			if v := row[agg.Field]; v != nil {
				return v, nil
			}
		}
		return nil, nil

	case "LAST":
		for i := len(rows) - 1; i >= 0; i-- {
			if v := rows[i][agg.Field]; v != nil {
				return v, nil
			}
		}
		return nil, nil

	case "ARRAY_AGG":
		out := make([]any, 0, len(rows))
		for _, row := range rows {
			if v := row[agg.Field]; v != nil {
				out = append(out, v)
			}
		}
		return out, nil

	case "STRING_AGG":
		sep := ","
		if len(agg.Args) > 0 && agg.Args[0] != nil {
			sep = FormatScalar(agg.Args[0])
		}
		var b strings.Builder
		wrote := 0
		for _, row := range rows {
			v := row[agg.Field]
			if v == nil {
				continue
			}
			if wrote > 0 {
				b.WriteString(sep)
			}
			b.WriteString(FormatScalar(v))
			wrote++
		}
		if wrote == 0 {
			return nil, nil
		}
		return b.String(), nil

	case "COUNTIF":
		pred := aggPredicateExpr(agg)
		if pred != "" {
			if eval == nil {
				return nil, fmt.Errorf("COUNTIF: expression evaluator not available")
			}
			count := 0
			for _, row := range rows {
				v, err := eval(ctx, pred, row)
				if err != nil {
					return nil, fmt.Errorf("COUNTIF: %w", err)
				}
				if ToBool(v) {
					count++
				}
			}
			return count, nil
		}
		count := 0
		for _, row := range rows {
			if ToBool(row[agg.Field]) {
				count++
			}
		}
		return count, nil

	case "SUMIF":
		pred := aggPredicateExpr(agg)
		if pred == "" {
			return 0.0, nil
		}
		if eval == nil {
			return nil, fmt.Errorf("SUMIF: expression evaluator not available")
		}
		sum := 0.0
		for _, row := range rows {
			v, err := eval(ctx, pred, row)
			if err != nil {
				return nil, fmt.Errorf("SUMIF: %w", err)
			}
			if ToBool(v) && row[agg.Field] != nil {
				sum += ToFloat(row[agg.Field])
			}
		}
		return sum, nil

	case "EXPR":
		if eval == nil {
			return nil, fmt.Errorf("EXPR: expression evaluator not available")
		}
		env := buildExprAggEnv(rows, outRow)
		val, err := eval(ctx, agg.Expr, env)
		if err != nil {
			return nil, fmt.Errorf("EXPR: %w", err)
		}
		return val, nil

	default:
		return nil, nil
	}
}

func collectFloats(rows []dsl.Row, field string) []float64 {
	vals := make([]float64, 0, len(rows))
	for _, row := range rows {
		v := row[field]
		if v == nil {
			continue
		}
		if f, ok := ToFloatOk(v); ok && !math.IsNaN(f) {
			vals = append(vals, f)
		}
	}
	return vals
}

func aggPredicateExpr(agg dsl.AggregateClause) string {
	if agg.Expr != "" {
		return agg.Expr
	}
	if len(agg.Args) > 0 {
		if s, ok := agg.Args[0].(string); ok {
			return s
		}
	}
	return ""
}

func buildExprAggEnv(rows []dsl.Row, outRow dsl.Row) map[string]any {
	env := make(map[string]any, len(outRow)+4)
	// Populate column slices from rows so array functions like sum(col) work.
	if len(rows) > 0 {
		colMap := make(map[string][]any, len(rows[0]))
		for _, r := range rows {
			for k := range r {
				if _, seen := colMap[k]; !seen {
					colMap[k] = make([]any, 0, len(rows))
				}
			}
		}
		for _, r := range rows {
			for k := range colMap {
				colMap[k] = append(colMap[k], r[k])
			}
		}
		for k, slice := range colMap {
			env[k] = slice
		}
	}
	// Overlay group-by keys and already-computed sibling aggregates from outRow.
	for k, v := range outRow {
		env[k] = v
	}
	if _, exists := env["rows"]; !exists {
		env["rows"] = rows
	}
	return env
}
