package bpsbridge

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
)

func TestHistoricalToolCatalogUpdates(t *testing.T) {
	old := object{"type": "function", "name": "run", "parameters": object{"type": "object", "properties": object{"old": object{"type": "string"}}}}
	latest := object{"type": "function", "name": "run", "parameters": object{"type": "object", "properties": object{"new": object{"type": "number"}}}}
	body := object{"model": "gpt-6-astra", "tools": []any{old}, "input": []any{
		object{"type": "additional_tools", "tools": []any{old}},
		object{"type": "function_call", "call_id": "call_old", "name": "run", "arguments": "{\"old\":\"keep\"}"},
		object{"type": "function_call_output", "call_id": "call_old", "output": "old result"},
		object{"type": "additional_tools", "tools": []any{latest}},
		object{"role": "user", "content": "continue"},
	}}
	raw, _ := json.Marshal(body)
	prepared, b, err := Prepare(raw, "scope", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.tools) != 1 || b.tools["run"].Parameters["properties"].(object)["new"] == nil {
		t.Fatal("latest catalog not selected")
	}
	var out object
	if err = decode(prepared, &out); err != nil {
		t.Fatal(err)
	}
	var historical bool
	for _, v := range out["input"].([]any) {
		item := v.(object)
		if text(item["call_id"]) == "call_old" && text(item["type"]) == "function_call" {
			historical = strings.Contains(text(item["arguments"]), `\"old\":\"keep\"`)
		}
		if text(item["type"]) == "additional_tools" {
			t.Fatal("catalog update leaked upstream")
		}
	}
	if !historical {
		t.Fatal("past call was lost or rewritten against new schema")
	}
}

func TestToolConflictWithinOneBatchStillRejected(t *testing.T) {
	a := object{"type": "function", "name": "run", "parameters": object{"type": "object"}}
	b := object{"type": "custom", "name": "run"}
	for _, top := range []bool{true, false} {
		body := object{"model": "gpt-6-astra", "input": []any{object{"role": "user", "content": "test"}}}
		if top {
			body["tools"] = []any{a, b}
		} else {
			body["input"] = []any{object{"type": "additional_tools", "tools": []any{a, b}}}
		}
		raw, _ := json.Marshal(body)
		if _, _, err := Prepare(raw, "scope", nil); err == nil || !strings.Contains(err.Error(), "conflicting duplicate") {
			t.Fatal("conflicting batch accepted")
		}
	}
}

func TestHistoricalConfigurationEffort(t *testing.T) {
	for _, current := range []string{"", "medium"} {
		body := object{"model": "gpt-6-astra", "input": []any{
			object{"type": "configuration_update", "reasoning": object{"effort": "low"}},
			object{"type": "configuration_update", "reasoning": object{"effort": "high"}},
			object{"role": "user", "content": "continue"},
		}}
		if current != "" {
			body["reasoning"] = object{"effort": current}
		}
		raw, _ := json.Marshal(body)
		prepared, b, err := Prepare(raw, "scope", nil)
		if err != nil {
			t.Fatal(err)
		}
		want := current
		if want == "" {
			want = "high"
		}
		if b.Effort != want || strings.Contains(string(prepared), "configuration_update") {
			t.Fatal("incorrect history configuration translation")
		}
	}
	body := object{"model": "gpt-6-astra", "input": []any{object{"type": "configuration_update", "reasoning": object{"effort": "high"}, "tools": []any{}}}}
	raw, _ := json.Marshal(body)
	if _, _, err := Prepare(raw, "scope", nil); err == nil {
		t.Fatal("unsupported update silently discarded")
	}
}

func TestHostedWebSearchPolicyAfterCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tool        object
		choice      string
		wantSearch  bool
		wantWarning bool
	}{
		{"implicit", nil, "auto", false, false},
		{"live", object{"type": "web_search", "external_web_access": true, "search_content_types": []any{"text", "image"}}, "auto", true, false},
		{"none", object{"type": "web_search"}, "none", false, false},
		{"cached", object{"type": "web_search", "external_web_access": false}, "auto", false, true},
		{"domain restricted", object{"type": "web_search", "filters": object{"allowed_domains": []any{"example.org"}}}, "auto", false, true},
		{"indexed", object{"type": "web_search", "indexed_web_access": true}, "auto", false, true},
		{"image only", object{"type": "web_search", "search_content_types": []any{"image"}}, "auto", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := []any{object{"type": "function", "name": "lookup"}}
			if tc.tool != nil {
				tools = append(tools, tc.tool)
			}
			req := object{"model": "gpt-6-astra", "tool_choice": tc.choice, "input": []any{object{"type": "additional_tools", "tools": tools}, object{"type": "compaction", "encrypted_content": "test"}, message("user", "Look up a page.")}}
			wire, b, err := Prepare(recoveryJSON(t, req), "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			var out object
			if err := decode(wire, &out); err != nil {
				t.Fatal(err)
			}
			protocol := out["input"].([]any)[1].(object)["content"].([]any)[0].(object)["text"].(string)
			if strings.Contains(protocol, "Hosted web search is enabled") != tc.wantSearch || strings.Contains(protocol, "Do not use built-in web search") == tc.wantSearch || (len(b.Warnings) > 0) != tc.wantWarning {
				t.Fatalf("wrong visible policy for %s", tc.name)
			}
			if _, exists := b.tools["web_search"]; exists {
				t.Fatal("hosted search entered client catalog")
			}
		})
	}
}
