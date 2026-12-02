// Package bpsbridge adapts Responses clients to the ChatGPT Excel gateway.
package bpsbridge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/MoeForge/moego/json"
)

const ResponsesURL = "https://bps.openai.com/basispoints/api/responses"

type object = map[string]any

type Bridge struct {
	RequestedEffort     string
	Effort              string
	Warnings            []string
	tools               map[string]tool
	unsupportedTools    map[string]bool
	webSearchDeclared   bool
	webSearchRestricted bool
	structured          *structuredOutput
	replay              *ReplayCache
	scope               string

	// OnInlineCompaction observes checkpoints in validated terminal output.
	OnInlineCompaction func(id, encrypted string)
	OnProtocolError    func(ProtocolDiagnostic)
	// OnToolHandoff receives a complete client-facing output_item.done envelope
	// after whole-response validation, before the first tool frame is written.
	// This boundary does not acknowledge downstream delivery.
	OnToolHandoff func([]byte)
}

func decode(raw []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

func text(value any) string {
	s, _ := value.(string)
	return s
}

// NormalizeEffort preserves the legacy BPS effort mappings. Model-aware callers
// must use NormalizeEffortForModel so a requested GPT-6.2 max is not lowered.
func NormalizeEffort(effort string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "", "medium":
		return "medium", nil
	case "low", "high":
		return strings.ToLower(strings.TrimSpace(effort)), nil
	case "xhigh", "x-high", "extra-high", "extra_high", "max", "ultra":
		return "xhigh", nil
	case "none", "minimal":
		return "low", nil
	default:
		return "", fmt.Errorf("upstream reasoning effort %q is unsupported", effort)
	}
}

// NormalizeEffortForModel keeps GPT-6.2's explicit max effort on the wire. This
// describes local translation, not upstream entitlement: BPS may reject a model
// or effort, and such failures must not trigger a downgrade or model fallback.
// Unknown models retain legacy behavior and are not blocked by a model catalog.
func NormalizeEffortForModel(model, effort string) (string, error) {
	switch strings.TrimSpace(model) {
	case "gpt-6.2-astra", "gpt-6.2-sol":
		switch normalized := strings.ToLower(strings.TrimSpace(effort)); normalized {
		case "":
			return "medium", nil
		case "low", "medium", "high", "xhigh", "max":
			return normalized, nil
		case "x-high", "extra-high", "extra_high":
			return "xhigh", nil
		case "none", "minimal":
			return "low", nil
		default:
			return "", fmt.Errorf("upstream reasoning effort %q is unsupported for %s; use low, medium, high, xhigh or max", effort, model)
		}
	default:
		return NormalizeEffort(effort)
	}
}

func fingerprint(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func message(role, content string) object {
	return object{"type": "message", "role": role, "content": []any{object{"type": "input_text", "text": content}}}
}

// PrepareOptions separates server-owned upstream task identity from local
// history/replay scope. SessionID preserves the standalone compatibility path.
// UpstreamTaskID and UpstreamTurnID are trusted server options, not client fields.
type PrepareOptions struct {
	SessionID      string
	UpstreamTaskID string
	UpstreamTurnID string
	AgentIteration int // Optional count from the original, untrimmed input.
	// EffortLevels is the selected credential's discovered reasoning catalog.
	EffortLevels []string
}

func validUpstreamIdentity(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// Validate rejects partial or malformed trusted identity overrides before any
// request adaptation, image rewriting, or replay-cache writes are attempted.
func (o PrepareOptions) Validate() error {
	if o.UpstreamTaskID == "" && o.UpstreamTurnID == "" {
		return nil
	}
	if !validUpstreamIdentity(o.UpstreamTaskID) || !validUpstreamIdentity(o.UpstreamTurnID) {
		return fmt.Errorf("invalid server-owned upstream task identity")
	}
	return nil
}

// Prepare preserves the legacy content-derived conversation identity. Callers
// with an explicit logical session use PrepareWithOptions instead.
func Prepare(raw []byte, scope string, replay *ReplayCache) ([]byte, *Bridge, error) {
	return PrepareWithOptions(raw, scope, replay, PrepareOptions{})
}

// PrepareWithOptions preserves the requested model and uses a whitelist for the
// Excel wire body. A logical session changes task identity only, never history.
func PrepareWithOptions(raw []byte, scope string, replay *ReplayCache, options PrepareOptions) ([]byte, *Bridge, error) {
	hasUpstreamIdentity := options.UpstreamTaskID != "" || options.UpstreamTurnID != ""
	if err := options.Validate(); err != nil {
		return nil, nil, err
	}
	var source object
	if err := decode(raw, &source); err != nil || source == nil {
		return nil, nil, fmt.Errorf("invalid request JSON")
	}
	if err := normalizeContent(source); err != nil {
		return nil, nil, err
	}
	model := strings.TrimSpace(text(source["model"]))
	if model == "" {
		return nil, nil, fmt.Errorf("upstream requires a model")
	}
	if text(source["previous_response_id"]) != "" {
		return nil, nil, fmt.Errorf("upstream requires expanded history instead of previous_response_id")
	}
	requested := text(source["reasoning_effort"])
	if reasoning, ok := source["reasoning"].(object); ok {
		requested = text(reasoning["effort"])
		if mode := text(reasoning["mode"]); mode != "" && mode != "standard" {
			return nil, nil, fmt.Errorf("upstream does not support reasoning mode %q", mode)
		}
	}
	// Historical configuration events are metadata. The current request's
	// explicit effort is authoritative; otherwise use the last history update.
	currentEffort := requested
	if input, ok := source["input"].([]any); ok {
		for _, raw := range input {
			item, _ := raw.(object)
			if text(item["type"]) != "configuration_update" {
				continue
			}
			updated, err := historyConfigurationEffort(item)
			if err != nil {
				return nil, nil, err
			}
			if currentEffort == "" {
				requested = updated
			}
		}
	}
	effort, err := NormalizeEffortForModel(model, requested)
	if len(options.EffortLevels) > 0 {
		if declared := strings.ToLower(strings.TrimSpace(requested)); slices.Contains(options.EffortLevels, declared) {
			effort, err = declared, nil
		} else if err == nil && !slices.Contains(options.EffortLevels, effort) {
			err = fmt.Errorf("upstream reasoning effort %q is not advertised for %s", requested, model)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	structured, err := prepareStructuredOutput(source["text"])
	if err != nil {
		return nil, nil, err
	}
	b := &Bridge{RequestedEffort: requested, Effort: effort, tools: make(map[string]tool), unsupportedTools: make(map[string]bool), structured: structured, replay: replay, scope: scope}
	choice := source["tool_choice"]
	if choice != nil && text(choice) != "auto" && text(choice) != "none" {
		return nil, nil, fmt.Errorf("upstream supports tool_choice auto or none only")
	}
	var catalog []any
	if text(choice) != "none" {
		// Each declaration batch is internally consistent. Later history updates
		// replace matching definitions, without rewriting past tool calls.
		positions := make(map[string]int)
		merge := func(value any) error {
			batch := &Bridge{tools: make(map[string]tool), unsupportedTools: make(map[string]bool)}
			entries, err := batch.collectTools(value, "")
			if err != nil {
				return err
			}
			b.webSearchDeclared = b.webSearchDeclared || batch.webSearchDeclared
			b.webSearchRestricted = b.webSearchRestricted || batch.webSearchRestricted
			for kind := range batch.unsupportedTools {
				b.unsupportedTools[kind] = true
			}
			for _, raw := range entries {
				entry := raw.(object)
				key := text(entry["name"])
				next := batch.tools[key]
				if previous, exists := b.tools[key]; exists && (previous.Namespace != next.Namespace || previous.Name != next.Name) {
					return fmt.Errorf("ambiguous client tool namespace")
				}
				b.tools[key] = next
				if index, exists := positions[key]; exists {
					catalog[index] = entry
				} else {
					positions[key] = len(catalog)
					catalog = append(catalog, entry)
				}
			}
			return nil
		}
		if err := merge(source["tools"]); err != nil {
			return nil, nil, err
		}
		if input, ok := source["input"].([]any); ok {
			for _, raw := range input {
				item, _ := raw.(object)
				if text(item["type"]) == "additional_tools" {
					if err := merge(item["tools"]); err != nil {
						return nil, nil, err
					}
				}
			}
		}
	}
	var input []any
	switch v := source["input"].(type) {
	case string:
		input = []any{message("user", v)}
	case []any:
		input = v
	default:
		return nil, nil, fmt.Errorf("upstream input must be text or a Responses item array")
	}
	translated, err := b.translateHistory(input)
	if err != nil {
		return nil, nil, err
	}
	prologue := make([]any, 0, 2)
	if instructions := text(source["instructions"]); instructions != "" {
		prologue = append(prologue, message("developer", instructions))
	}
	protocol := "This request comes from an external Responses client. Return the answer as assistant text. Do not call Excel, Office, workbook or connector tools."
	if len(catalog) > 0 {
		protocol = "This request comes from an external Responses client. For client-side actions, use only the tools in the catalog below. " +
			"There is no live Excel workbook for this request. The proxy intercepts run_officejs as a transport and never executes Office code. " +
			"To call one client tool, call native run_officejs using the transport matching its catalog type. " +
			"FUNCTION: code must contain one serialized JSON object {\"name\":\"CATALOG_NAME\",\"arguments\":{...}}. Arguments is an object, not an extra JSON string. " +
			"CUSTOM: set summary to exactly codex2api.custom/CATALOG_NAME and put the exact raw tool input directly in code. Do not wrap custom input in another JSON object or add Markdown fences. " +
			"For example, custom functions.exec uses summary=codex2api.custom/functions.exec and code containing its raw JavaScript; custom functions.apply_patch uses its exact patch text. The marker is mandatory for raw input. " +
			"CATALOG_NAME includes its exact namespace. Outer arguments also include extended_summary, destructive=false and references=[]. For FUNCTION transport, use an ordinary descriptive summary. " +
			"Never nest run_officejs inside code. Serialize outer native arguments with proper JSON escaping. For FUNCTION envelopes also escape all quotes, backslashes, newline, carriage return and tab characters within JSON string values. " +
			"Call one client tool at a time, including update_plan through this transport. After receiving its result continue the task; do not repeat completed calls. " +
			"Tool results replayed under run_officejs are the named client tool's results. When a tool is needed, emit its call in this response instead of only announcing it. " +
			"Follow the hosted search policy for web lookups. Do not call native workbook or connector tools. Use a suitable catalog tool for shell, filesystem or workspace access. " +
			"If no tool is needed, answer as assistant text. Client tool catalog:\n" + describeCatalog(catalog) +
			"\nEnd of catalog. For a client tool call, invoke native run_officejs once. FUNCTION uses a JSON envelope in code. CUSTOM uses the exact codex2api.custom/CATALOG_NAME summary marker and raw input in code. No Office code is executed by the proxy."
	}
	if b.webSearchDeclared && !b.webSearchRestricted {
		protocol += "\nHosted web search is enabled. When the user requests a web lookup, use the built-in web search directly and preserve its source citations. It runs on the server and returns web_search_call events. Do not look for it in the client catalog or wrap it in run_officejs."
	} else {
		protocol += "\nDo not use built-in web search for this request."
		if b.webSearchRestricted {
			warning := "BPS cannot honor the requested web search options."
			b.Warnings = append(b.Warnings, warning)
			protocol += " " + warning
		}
	}
	if len(b.unsupportedTools) > 0 {
		kinds := make([]string, 0, len(b.unsupportedTools))
		for kind := range b.unsupportedTools {
			kinds = append(kinds, kind)
		}
		sort.Strings(kinds)
		warning := "Hosted tools unavailable through the upstream provider: " + strings.Join(kinds, ", ")
		b.Warnings = append(b.Warnings, warning)
		protocol += "\n" + warning + ". These declarations were omitted. Do not claim to have used them. If the task requires one, explain the limitation or use a suitable declared client tool."
	}
	if structured != nil {
		protocol += "\n" + structured.instructions()
	}
	// A checkpoint can be from native Codex. Supply the complete current
	// protocol in the visible suffix, including when the client disabled tools.
	protocolAt := 0
	for i, raw := range translated {
		item, _ := raw.(object)
		if text(item["type"]) == "compaction" && text(item["encrypted_content"]) != "" && (item["status"] == nil || text(item["status"]) == "completed") {
			protocolAt = i + 1
		}
	}
	translated = slices.Insert(translated, protocolAt, any(message("developer", protocol)))
	if len(catalog) > 0 {
		guardAt := len(translated)
		last, _ := translated[guardAt-1].(object)
		if text(last["type"]) == "compaction_trigger" {
			guardAt--
		}
		translated = slices.Insert(translated, guardAt, any(message("developer", clientToolGuard)))
	}
	cacheKey := text(source["prompt_cache_key"])
	turnEnd := 0
	if len(input) > 0 {
		turnEnd = 1
	}
	iteration := 1
	for i := len(input) - 1; i >= 0; i-- {
		item, _ := input[i].(object)
		if text(item["role"]) == "user" {
			turnEnd = i + 1
			break
		}
		if strings.HasSuffix(text(item["type"]), "_call_output") {
			iteration++
		}
	}
	if options.AgentIteration > 0 {
		iteration = options.AgentIteration
	}
	taskID, turnID := options.UpstreamTaskID, options.UpstreamTurnID
	if !hasUpstreamIdentity {
		conversation := cacheKey
		if conversation == "" && len(input) > 0 {
			conversation = fingerprint(input[0])
		}
		if session := strings.TrimSpace(options.SessionID); session != "" {
			taskID = fingerprint([]any{"bps-session-v1", scope, session})
			turnID = fingerprint([]any{"bps-turn-v1", taskID, input[:turnEnd]})
		} else {
			taskID = fingerprint([]any{scope, conversation})
			turnID = fingerprint([]any{scope, input[:turnEnd]})
		}
	}
	output := object{
		"model": model, "model_selection": "explicit", "stream": true, "store": false,
		"input": append(prologue, translated...), "reasoning_effort": effort,
		"context_management": []any{object{"type": "compaction", "compact_threshold": 200000}},
		"metadata": object{
			"task_id": taskID,
			"turn_id": turnID, "agent_iteration": fmt.Sprint(iteration),
		},
	}
	if cacheKey != "" {
		output["prompt_cache_key"] = "bps-" + fingerprint([]any{scope, cacheKey})
	}
	// Preserve the requested service tier; upstream entitlement is authoritative.
	// Never retry with a slower tier if the selected tier is rejected.
	if tier := strings.ToLower(strings.TrimSpace(text(source["service_tier"]))); tier != "" {
		output["service_tier"] = tier
	}
	if management, ok := source["context_management"].([]any); ok {
		output["context_management"] = management
	}
	body, err := json.Marshal(output)
	return body, b, err
}
