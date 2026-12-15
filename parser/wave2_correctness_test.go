package parser

import (
	"encoding/json"
	"testing"
)

func TestWave2_ResolveParameters_PipeAndNestedSubPipes(t *testing.T) {
	raw := json.RawMessage(`{
		"mode": "pipe",
		"from": "events",
		"parameters": {
			"$lvl": "ERROR",
			"$region": "us-east",
			"$minVal": 42
		},
		"pipe": [
			{"op": "filter", "where": {"field": "level", "op": "==", "value": "$lvl"}},
			{"op": "lookup", "dataset": "sites", "on": {"left": "site", "right": "id"}, "where": {"field": "region", "op": "==", "value": "$region"}},
			{
				"op": "branch",
				"when": "x > 0",
				"then": [
					{"op": "filter", "where": {"field": "val", "op": ">=", "value": "$minVal"}}
				]
			}
		]
	}`)

	q, errs := Parse(raw)
	if len(errs) > 0 {
		t.Fatalf("Parse failed: %v", errs)
	}

	var f0 struct {
		Where struct {
			Value any `json:"value"`
		} `json:"where"`
	}
	if err := json.Unmarshal(q.Pipe[0].Config, &f0); err != nil {
		t.Fatalf("unmarshal pipe[0]: %v", err)
	}
	if f0.Where.Value != "ERROR" {
		t.Fatalf("pipe[0] filter $lvl not resolved: got %v", f0.Where.Value)
	}

	var f1 struct {
		Where struct {
			Value any `json:"value"`
		} `json:"where"`
	}
	if err := json.Unmarshal(q.Pipe[1].Config, &f1); err != nil {
		t.Fatalf("unmarshal pipe[1]: %v", err)
	}
	if f1.Where.Value != "us-east" {
		t.Fatalf("pipe[1] lookup $region not resolved: got %v", f1.Where.Value)
	}

	var f2 struct {
		Then []struct {
			Where struct {
				Value any `json:"value"`
			} `json:"where"`
		} `json:"then"`
	}
	if err := json.Unmarshal(q.Pipe[2].Config, &f2); err != nil {
		t.Fatalf("unmarshal pipe[2]: %v", err)
	}
	if len(f2.Then) != 1 || f2.Then[0].Where.Value != float64(42) {
		t.Fatalf("pipe[2].then[0] $minVal not resolved: got %+v", f2.Then)
	}
}
