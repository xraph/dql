// Package qhelp holds small pure helpers shared by more than one of the query
// packages. They lived together when the planner, generator and processor were
// one package; splitting that package left them with two callers each, and a
// shared internal home beats duplicating them or exporting them as API.
package qhelp

import (
	"fmt"

	"github.com/xraph/dql/dsl"
)

// MaxWhereDepth caps recursive WhereClause nesting to prevent stack exhaustion.
const MaxWhereDepth = 64

// CheckWhereDepth verifies that w does not nest deeper than MaxWhereDepth.
func CheckWhereDepth(w *dsl.WhereClause) error {
	return checkWhereDepth(w, 0)
}

func checkWhereDepth(w *dsl.WhereClause, depth int) error {
	if w == nil {
		return nil
	}
	if depth > MaxWhereDepth {
		return fmt.Errorf("where clause exceeds maximum nesting depth (%d)", MaxWhereDepth)
	}
	for i := range w.And {
		if err := checkWhereDepth(&w.And[i], depth+1); err != nil {
			return err
		}
	}
	for i := range w.Or {
		if err := checkWhereDepth(&w.Or[i], depth+1); err != nil {
			return err
		}
	}
	if w.Not != nil {
		return checkWhereDepth(w.Not, depth+1)
	}
	return nil
}

// HasExprWhere reports whether a WHERE tree contains an expression condition
// anywhere, which forces in-memory evaluation instead of push-down.
func HasExprWhere(w *dsl.WhereClause) bool {
	return hasExprWhereDepth(w, 0)
}

func hasExprWhereDepth(w *dsl.WhereClause, depth int) bool {
	if w == nil || depth > MaxWhereDepth {
		return false
	}
	if w.IsExpr() {
		return true
	}
	for i := range w.And {
		if hasExprWhereDepth(&w.And[i], depth+1) {
			return true
		}
	}
	for i := range w.Or {
		if hasExprWhereDepth(&w.Or[i], depth+1) {
			return true
		}
	}
	return hasExprWhereDepth(w.Not, depth+1)
}

// ContainsAny reports whether slice holds any of values.
func ContainsAny(slice []string, values ...string) bool {
	for _, v := range values {
		for _, s := range slice {
			if s == v {
				return true
			}
		}
	}
	return false
}
