package expand

import (
	"context"
	"fmt"
	"strings"

	"github.com/xraph/dql/dsl"
)

// System columns that are always treated as @user references.
var systemUserColumns = map[string]bool{
	"created_by":   true,
	"updated_by":   true,
	"deleted_by":   true,
	"committed_by": true,
}

type refSpec struct {
	kind      string // "@user", "@team", or dataset name
	refColumn string // target key column (defaults to "id" for dataset refs)
}

type datasetRefKey struct {
	dataset   string
	refColumn string
}

// Expander enriches query result rows with _meta for reference columns.
// Resolution is batched per column/target to minimize round-trips.
type Expander struct {
	users    UserResolver
	teams    TeamResolver
	datasets DatasetResolver
}

// NewExpander creates an expander with the given resolvers. Either may be nil.
func NewExpander(users UserResolver, teams TeamResolver) *Expander {
	return &Expander{users: users, teams: teams}
}

// SetDatasetResolver attaches an optional dataset-to-dataset reference resolver.
func (x *Expander) SetDatasetResolver(r DatasetResolver) {
	x.datasets = r
}

// Expand enriches result rows with a _meta field for reference columns.
// Returns an error if explicitly requested columns cannot be expanded.
func (x *Expander) Expand(ctx context.Context, result *dsl.QueryResult, expand *dsl.ExpandConfig, dataset *dsl.DatasetInfo) error {
	if expand == nil {
		return nil
	}

	refMap, err := x.buildRefMap(dataset, expand)
	if err != nil {
		return err
	}

	if len(refMap) == 0 || len(result.Rows) == 0 {
		return nil
	}

	userIDs := make(map[string]bool)
	teamIDs := make(map[string]bool)
	datasetIDs := make(map[datasetRefKey]map[string]bool)

	for _, row := range result.Rows {
		for col, spec := range refMap {
			id, ok := rowString(row, col)
			if !ok {
				continue
			}
			switch spec.kind {
			case "@user":
				userIDs[id] = true
			case "@team":
				teamIDs[id] = true
			default:
				dk := datasetRefKey{dataset: spec.kind, refColumn: spec.refColumn}
				if datasetIDs[dk] == nil {
					datasetIDs[dk] = make(map[string]bool)
				}
				datasetIDs[dk][id] = true
			}
		}
	}

	userCache := x.resolveUsers(ctx, userIDs)
	teamCache := x.resolveTeams(ctx, teamIDs)
	datasetCache := x.resolveDatasets(ctx, datasetIDs)

	for _, row := range result.Rows {
		meta := make(map[string]any)
		for col, spec := range refMap {
			id, ok := rowString(row, col)
			if !ok {
				continue
			}
			switch spec.kind {
			case "@user":
				if u, found := userCache[id]; found {
					meta[col] = u
				}
			case "@team":
				if t, found := teamCache[id]; found {
					meta[col] = t
				}
			default:
				dk := datasetRefKey{dataset: spec.kind, refColumn: spec.refColumn}
				if d, found := datasetCache[dk][id]; found {
					meta[col] = d
				}
			}
		}
		if len(meta) > 0 {
			row["_meta"] = meta
		}
	}

	return nil
}

func (x *Expander) buildRefMap(dataset *dsl.DatasetInfo, expand *dsl.ExpandConfig) (map[string]refSpec, error) {
	expandable := make(map[string]refSpec)

	if dataset != nil {
		for _, col := range dataset.Columns {
			if col.RefDataset != "" {
				kind := strings.TrimPrefix(col.RefDataset, "@dataset:")
				refCol := col.RefColumn
				if refCol == "" {
					refCol = "id"
				}
				expandable[col.Name] = refSpec{kind: kind, refColumn: refCol}
			}
		}
	}

	for col := range systemUserColumns {
		if _, already := expandable[col]; !already {
			expandable[col] = refSpec{kind: "@user"}
		}
	}

	refs := make(map[string]refSpec)

	if expand.All {
		for col, spec := range expandable {
			refs[col] = spec
		}
	} else {
		var invalid []string
		for _, col := range expand.Columns {
			spec, ok := expandable[col]
			if !ok {
				invalid = append(invalid, col)
				continue
			}
			refs[col] = spec
		}
		if len(invalid) > 0 {
			return nil, fmt.Errorf("cannot expand non-reference columns: %s", strings.Join(invalid, ", "))
		}
	}

	for col, spec := range refs {
		switch spec.kind {
		case "@user":
			if x.users == nil {
				delete(refs, col)
			}
		case "@team":
			if x.teams == nil {
				delete(refs, col)
			}
		default:
			if x.datasets == nil {
				delete(refs, col)
			}
		}
	}

	return refs, nil
}

func rowString(row dsl.Row, col string) (string, bool) {
	val, ok := row[col]
	if !ok {
		return "", false
	}
	s, ok := val.(string)
	if !ok || s == "" {
		return "", false
	}
	return s, true
}

func (x *Expander) resolveUsers(ctx context.Context, ids map[string]bool) map[string]map[string]any {
	cache := make(map[string]map[string]any, len(ids))
	if x.users == nil || len(ids) == 0 {
		return cache
	}

	if batch, ok := x.users.(BatchUserResolver); ok {
		idList := make([]string, 0, len(ids))
		for id := range ids {
			idList = append(idList, id)
		}
		if res, err := batch.GetUsers(ctx, idList); err == nil && res != nil {
			for id, m := range res {
				if m == nil {
					continue
				}
				if _, hasType := m["_type"]; !hasType {
					m["_type"] = "user"
				}
				cache[id] = m
			}
			return cache
		}
	}

	for id := range ids {
		u, err := x.users.GetUser(ctx, id)
		if err != nil || u == nil {
			continue
		}
		cache[id] = map[string]any{
			"id":           u.ID,
			"display_name": u.DisplayName,
			"email":        u.Email,
			"avatar_url":   u.AvatarURL,
			"_type":        "user",
		}
	}
	return cache
}

func (x *Expander) resolveTeams(ctx context.Context, ids map[string]bool) map[string]map[string]any {
	cache := make(map[string]map[string]any, len(ids))
	if x.teams == nil || len(ids) == 0 {
		return cache
	}

	if batch, ok := x.teams.(BatchTeamResolver); ok {
		idList := make([]string, 0, len(ids))
		for id := range ids {
			idList = append(idList, id)
		}
		if res, err := batch.GetTeams(ctx, idList); err == nil && res != nil {
			for id, m := range res {
				if m == nil {
					continue
				}
				if _, hasType := m["_type"]; !hasType {
					m["_type"] = "team"
				}
				cache[id] = m
			}
			return cache
		}
	}

	for id := range ids {
		t, err := x.teams.GetTeam(ctx, id)
		if err != nil || t == nil {
			continue
		}
		cache[id] = map[string]any{
			"id":    t.ID,
			"name":  t.Name,
			"_type": "team",
		}
	}
	return cache
}

func (x *Expander) resolveDatasets(ctx context.Context, byTarget map[datasetRefKey]map[string]bool) map[datasetRefKey]map[string]map[string]any {
	out := make(map[datasetRefKey]map[string]map[string]any, len(byTarget))
	if x.datasets == nil || len(byTarget) == 0 {
		return out
	}
	for dk, ids := range byTarget {
		if len(ids) == 0 {
			continue
		}
		idList := make([]string, 0, len(ids))
		for id := range ids {
			idList = append(idList, id)
		}
		resolved, err := x.datasets.ResolveDatasetRows(ctx, dk.dataset, dk.refColumn, idList)
		if err != nil || resolved == nil {
			continue
		}
		for _, m := range resolved {
			if m != nil {
				if _, hasType := m["_type"]; !hasType {
					m["_type"] = dk.dataset
				}
			}
		}
		out[dk] = resolved
	}
	return out
}
