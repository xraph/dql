package pipe

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/internal/qhelp"
)

// LookupConfig performs an in-memory hash join against another dataset.
//
//	Dataset     — required, the name of the dataset to look up in.
//	On.Left     — the column on the current row to match.
//	On.Right    — the column on the right-side (looked-up) row to match.
//	As          — optional prefix. When set, looked-up columns are stored as
//	              {As}_{col}. When empty, columns are merged directly (later
//	              matches may overwrite earlier ones).
//	Select      — optional list of right-side columns to keep (empty = keep all).
//	Mode        — "left" (default) or "inner". In "left" unmatched left rows
//	              pass through with right-side columns set to nil when As is set.
//	              In "inner" unmatched left rows are dropped.
//	Where       — optional filter applied to the right-side query before the
//	              join so we only fetch relevant rows.
//	Limit       — optional cap on how many right-side rows are fetched.
type LookupConfig struct {
	Dataset string           `json:"dataset"`
	On      LookupOn         `json:"on"`
	As      string           `json:"as,omitempty"`
	Select  []string         `json:"select,omitempty"`
	Mode    string           `json:"mode,omitempty"`
	Where   *dsl.WhereClause `json:"where,omitempty"`
	Limit   *int             `json:"limit,omitempty"`
	// CacheTTLMs caches the right-side query result for this many milliseconds
	// across Apply calls on the same op instance. 0 (default) disables caching
	// — every Apply re-runs the right-side query. Useful for live
	// subscriptions where the right side changes rarely (e.g. a sites/users
	// dimension table); set CacheTTLMs to avoid re-fetching on every event.
	// Stale data is possible during the TTL window.
	CacheTTLMs int `json:"cacheTtlMs,omitempty"`
}

// LookupOn names the join key on each side.
type LookupOn struct {
	Left  string `json:"left"`
	Right string `json:"right"`
}

type lookupCacheKey struct {
	ws   string
	proj string
}

type cachedLookupEntry struct {
	index    map[string]dsl.Row
	cols     []string
	cachedAt time.Time
}

type lookupOp struct {
	cfg     LookupConfig
	classic ClassicExecutor
	// Cache state (used only when cfg.CacheTTLMs > 0), partitioned by
	// (workspaceID, projectID) so cached right-side rows never cross tenants.
	cacheMu sync.Mutex
	cache   map[lookupCacheKey]cachedLookupEntry
}

func (o *lookupOp) Name() string     { return "lookup" }
func (o *lookupOp) IsLiveSafe() bool { return true }

func (o *lookupOp) Apply(ctx context.Context, in []dsl.Row) ([]dsl.Row, error) {
	ws, proj := scopeFrom(ctx)
	if ws == "" {
		return nil, fmt.Errorf("lookup: workspace not set in context")
	}

	entry, err := o.fetchIndex(ctx, ws, proj, in)
	if err != nil {
		return nil, err
	}

	inner := o.cfg.Mode == "inner"

	// For each left row, find the match and merge. The merge plan is built once
	// here rather than rebuilt per row. NULL join keys never match NULL != NULL.
	out := make([]dsl.Row, 0, len(in))
	plan := newMergePlan(o.cfg)
	nullCols := o.cfg.Select
	if len(nullCols) == 0 {
		nullCols = entry.cols
	}
	for _, left := range in {
		lv := left[o.cfg.On.Left]
		var match dsl.Row
		var found bool
		if lv != nil {
			match, found = entry.index[qhelp.CanonicalKey(lv)]
		}
		if !found {
			if inner {
				continue
			}
			out = append(out, plan.mergeUnmatched(left, nullCols))
			continue
		}
		out = append(out, plan.merge(left, match))
	}
	return out, nil
}

const maxLookupPushdownKeys = 1000

// fetchIndex returns the right-side hash index, optionally serving from a
// tenant-scoped cache.
func (o *lookupOp) fetchIndex(ctx context.Context, ws, proj string, leftRows []dsl.Row) (cachedLookupEntry, error) {
	ck := lookupCacheKey{ws: ws, proj: proj}
	if o.cfg.CacheTTLMs > 0 {
		o.cacheMu.Lock()
		if entry, ok := o.cache[ck]; ok && time.Since(entry.cachedAt) < time.Duration(o.cfg.CacheTTLMs)*time.Millisecond {
			o.cacheMu.Unlock()
			return entry, nil
		}
		o.cacheMu.Unlock()
	}

	where := o.cfg.Where
	if o.cfg.CacheTTLMs <= 0 && len(leftRows) > 0 {
		distinct := make([]any, 0, min(len(leftRows), maxLookupPushdownKeys+1))
		seen := make(map[string]struct{}, min(len(leftRows), maxLookupPushdownKeys+1))
		tooMany := false
		for _, r := range leftRows {
			lv := r[o.cfg.On.Left]
			if lv == nil {
				continue
			}
			k := qhelp.CanonicalKey(lv)
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			if len(distinct) >= maxLookupPushdownKeys {
				tooMany = true
				break
			}
			distinct = append(distinct, lv)
		}
		if !tooMany && len(distinct) == 0 {
			// No left row carries a non-null join key; skip right-side query altogether.
			return cachedLookupEntry{index: map[string]dsl.Row{}}, nil
		}
		if !tooMany && len(distinct) > 0 {
			inClause := &dsl.WhereClause{
				Field: o.cfg.On.Right,
				Op:    "in",
				Value: distinct,
			}
			where = mergeAnd(where, inClause)
		}
	}

	limit := o.cfg.Limit
	if limit == nil {
		maxR := maxRowsFrom(ctx)
		limit = &maxR
	}

	rightQ := &dsl.QueryDSL{
		From:      dsl.FromClause{Dataset: o.cfg.Dataset},
		ProjectID: proj,
		Where:     where,
		Limit:     limit,
	}
	rightRes, err := o.classic.Execute(ctx, rightQ, ws, proj)
	if err != nil {
		return cachedLookupEntry{}, fmt.Errorf("lookup %s: fetch right side: %w", o.cfg.Dataset, err)
	}

	index := make(map[string]dsl.Row, len(rightRes.Rows))
	var colSet map[string]struct{}
	if o.cfg.As != "" && len(o.cfg.Select) == 0 {
		colSet = make(map[string]struct{})
	}
	for _, r := range rightRes.Rows {
		if colSet != nil {
			for c := range r {
				colSet[c] = struct{}{}
			}
		}
		rv := r[o.cfg.On.Right]
		if rv == nil {
			continue
		}
		key := qhelp.CanonicalKey(rv)
		if o.cfg.CacheTTLMs > 0 {
			index[key] = cloneRowDeep(r)
		} else {
			index[key] = r
		}
	}
	var cols []string
	if len(colSet) > 0 {
		cols = make([]string, 0, len(colSet))
		for c := range colSet {
			cols = append(cols, c)
		}
		sort.Strings(cols)
	}

	entry := cachedLookupEntry{
		index:    index,
		cols:     cols,
		cachedAt: time.Now(),
	}
	if o.cfg.CacheTTLMs > 0 {
		o.cacheMu.Lock()
		if o.cache == nil {
			o.cache = make(map[lookupCacheKey]cachedLookupEntry)
		}
		o.cache[ck] = entry
		o.cacheMu.Unlock()
	}
	return entry, nil
}

func cloneRowDeep(r dsl.Row) dsl.Row {
	if r == nil {
		return nil
	}
	dup := make(dsl.Row, len(r))
	for k, v := range r {
		dup[k] = cloneValue(v)
	}
	return dup
}

func cloneValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		dup := make(map[string]any, len(val))
		for k, mv := range val {
			dup[k] = cloneValue(mv)
		}
		return dup
	case []any:
		dup := make([]any, len(val))
		for i, elem := range val {
			dup[i] = cloneValue(elem)
		}
		return dup
	case []string:
		return append([]string(nil), val...)
	case []int:
		return append([]int(nil), val...)
	case []float64:
		return append([]float64(nil), val...)
	case []map[string]any:
		dup := make([]map[string]any, len(val))
		for i, m := range val {
			dup[i] = cloneRowDeep(m)
		}
		return dup
	default:
		return v
	}
}

// mergePlan hoists the parts of a merge that do not vary per row.
type mergePlan struct {
	sel        []string
	as         string
	cloneRight bool
	keys       map[string]string // right column -> output key
}

func newMergePlan(cfg LookupConfig) *mergePlan {
	p := &mergePlan{
		sel:        cfg.Select,
		as:         cfg.As,
		cloneRight: cfg.CacheTTLMs > 0,
	}
	if cfg.As != "" {
		p.keys = make(map[string]string, len(cfg.Select))
	}
	return p
}

// outKey names a right-side column in the output, caching the prefixed form.
func (p *mergePlan) outKey(col string) string {
	if p.as == "" {
		return col
	}
	if k, ok := p.keys[col]; ok {
		return k
	}
	k := p.as + "_" + col
	p.keys[col] = k
	return k
}

func (p *mergePlan) merge(left, right dsl.Row) dsl.Row {
	width := len(left)
	if len(p.sel) > 0 {
		width += len(p.sel)
	} else {
		width += len(right)
	}
	out := make(dsl.Row, width)
	for k, v := range left {
		out[k] = v
	}
	if len(p.sel) > 0 {
		for _, c := range p.sel {
			rv := right[c]
			if p.cloneRight {
				rv = cloneValue(rv)
			}
			out[p.outKey(c)] = rv
		}
		return out
	}
	for c, v := range right {
		if p.cloneRight {
			v = cloneValue(v)
		}
		out[p.outKey(c)] = v
	}
	return out
}

func (p *mergePlan) mergeUnmatched(left dsl.Row, nullCols []string) dsl.Row {
	extra := 0
	if p.as != "" {
		extra = len(nullCols)
	}
	out := make(dsl.Row, len(left)+extra)
	for k, v := range left {
		out[k] = v
	}
	if p.as != "" {
		for _, c := range nullCols {
			k := p.outKey(c)
			if _, exists := out[k]; !exists {
				out[k] = nil
			}
		}
	}
	return out
}

// mergeLookup merges a single pair. Hot paths should build a mergePlan once and
// call merge per row instead.
func mergeLookup(left, right dsl.Row, cfg LookupConfig) dsl.Row {
	return newMergePlan(cfg).merge(left, right)
}

func lookupFactory(raw json.RawMessage, octx *OpContext) (Operator, error) {
	var cfg LookupConfig
	if err := decodeConfig(raw, &cfg); err != nil {
		return nil, fmt.Errorf("lookup: decode config: %w", err)
	}
	if cfg.Dataset == "" {
		return nil, fmt.Errorf("lookup: dataset is required")
	}
	if cfg.On.Left == "" || cfg.On.Right == "" {
		return nil, fmt.Errorf("lookup: on.left and on.right are required")
	}
	switch cfg.Mode {
	case "", "left", "inner":
	default:
		return nil, fmt.Errorf("lookup: unknown mode %q (want left or inner)", cfg.Mode)
	}
	if octx == nil || octx.Classic == nil {
		return nil, fmt.Errorf("lookup: classic executor not available")
	}
	return &lookupOp{cfg: cfg, classic: octx.Classic}, nil
}

func init() { Register("lookup", lookupFactory) }
