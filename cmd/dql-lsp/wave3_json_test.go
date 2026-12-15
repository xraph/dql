package main

import "testing"

func TestWave3_JSONDocumentDiagnostics(t *testing.T) {
	// 1. Valid JSON classic query -> 0 diagnostics.
	validClassic := `{
  "from": "events",
  "where": {"field": "status", "op": "==", "value": "open"},
  "limit": 10
}`
	c := newConversation(t)
	msgs := c.send(note("textDocument/didOpen",
		`{"textDocument":{"uri":"file:///valid.dql","text":`+jsonString(validClassic)+`}}`))
	if len(msgs) == 0 {
		t.Fatal("expected publishDiagnostics notification")
	}
	diags := msgs[0]["params"].(map[string]any)["diagnostics"].([]any)
	if len(diags) != 0 {
		t.Fatalf("valid JSON query should produce 0 diagnostics, got: %v", diags)
	}

	// 2. Broken JSON syntax -> diagnostic pointing to syntax error line.
	brokenSyntax := "{\n  \"from\": \"events\",\n  \"limit\": \n}"
	msgs = c.send(note("textDocument/didOpen",
		`{"textDocument":{"uri":"file:///syntax.dql","text":`+jsonString(brokenSyntax)+`}}`))
	diags = msgs[0]["params"].(map[string]any)["diagnostics"].([]any)
	if len(diags) == 0 {
		t.Fatal("expected diagnostic for invalid JSON syntax")
	}

	// 3. Structurally invalid JSON DQL (unknown operator in where + missing from) -> diagnostics!
	invalidDQL := "{\n  \"where\": {\"field\": \"status\", \"op\": \"BOGUS_OP\", \"value\": 1}\n}"
	msgs = c.send(note("textDocument/didOpen",
		`{"textDocument":{"uri":"file:///invalid_dql.dql","text":`+jsonString(invalidDQL)+`}}`))
	diags = msgs[0]["params"].(map[string]any)["diagnostics"].([]any)
	if len(diags) < 2 {
		t.Fatalf("expected >= 2 diagnostics (missing from + unknown operator), got %d: %v", len(diags), diags)
	}

	// 4. Invalid pipe stage in JSON mode -> diagnostic with stage error!
	invalidPipe := "{\n  \"mode\": \"pipe\",\n  \"from\": \"events\",\n  \"pipe\": [\n    {\"op\": \"no_such_pipe_op\"}\n  ]\n}"
	msgs = c.send(note("textDocument/didOpen",
		`{"textDocument":{"uri":"file:///invalid_pipe.dql","text":`+jsonString(invalidPipe)+`}}`))
	diags = msgs[0]["params"].(map[string]any)["diagnostics"].([]any)
	if len(diags) == 0 {
		t.Fatal("expected diagnostic for unknown pipe op in JSON document")
	}
	rng := diags[0].(map[string]any)["range"].(map[string]any)
	start := rng["start"].(map[string]any)
	if start["line"].(float64) < 3 {
		t.Fatalf("expected pipe stage diagnostic mapped near line >= 3, got %v", start)
	}
}
