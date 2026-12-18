package controller

import (
	"cmp"
	"context"
	_ "embed"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

var codexVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?(\+[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?$`)

func codexCatalogVersion(c *gin.Context, modelType int) string {
	if modelType != constant.ChannelTypeOpenAI || c.Request.Method != http.MethodGet || c.Request.URL.Path != "/v1/models" {
		return ""
	}
	versions := c.Request.URL.Query()["client_version"]
	if len(versions) != 1 || len(versions[0]) > 64 || !codexVersion.MatchString(versions[0]) {
		return ""
	}
	return versions[0]
}

// Offline projection of openai/codex rust-v0.177.3, Apache-2.0.
// Regenerate with python3 bin/codex_catalog.py < models.json > controller/codex_catalog.json.
// Only the embedded file may supply shared defaults. Never apply a remote
// catalog's top-level defaults to unrelated models.
//
//go:embed codex_catalog.json
var offlineCodexJSON []byte

type codexMetadata = map[string]any
type codexIndex map[string][]codexMetadata

var offlineCodex = func() codexIndex {
	var doc struct {
		Defaults codexMetadata
		Models   []codexMetadata
	}
	if err := common.Unmarshal(offlineCodexJSON, &doc); err != nil {
		panic(err)
	}
	index := codexIndex{}
	for _, m := range doc.Models {
		record := maps.Clone(doc.Defaults)
		maps.Copy(record, m)
		index[m["slug"].(string)] = []codexMetadata{record}
	}
	return index
}()

func parseCodexCatalog(body []byte) codexIndex {
	var doc map[string]common.RawMessage
	if common.Unmarshal(body, &doc) != nil {
		return nil
	}
	index := codexIndex{}
	// Codex models and OpenAI data may carry complementary capabilities.
	// Decode the arrays independently so a malformed one cannot mask the other.
	for _, field := range []string{"models", "data"} {
		var rows []common.RawMessage
		if len(doc[field]) == 0 || common.Unmarshal(doc[field], &rows) != nil {
			continue
		}
		for _, raw := range rows {
			var row codexMetadata
			if common.Unmarshal(raw, &row) != nil {
				continue
			}
			slug, _ := row["slug"].(string)
			if field == "data" {
				slug, _ = row["id"].(string)
				if !hasCodexCapabilities(row) {
					continue
				}
			}
			if slug != "" {
				index[slug] = append(index[slug], row)
			}
		}
	}
	return index
}

var codexBooleanCapabilities = []string{
	"support_verbosity", "supports_parallel_tool_calls", "supports_reasoning_summaries",
	"supports_reasoning_summary_parameter", "supports_reasoning_effort_updates", "supports_image_detail_original",
	"supports_search_tool", "supports_experimental_context", "prefer_websockets", "use_responses_lite",
	"multi_agent_tools_in_code_mode", "code_mode_all_tools_schema", "deferred_message_user_tools",
}

// Bare OpenAI identifiers, owners and timestamps never imply a capability.
func hasCodexCapabilities(row codexMetadata) bool {
	for _, key := range []string{"input_modalities", "supported_reasoning_levels", "experimental_supported_tools", "service_tiers", "additional_speed_tiers"} {
		if items, _ := row[key].([]any); len(items) > 0 {
			return true
		}
	}
	for _, key := range []string{"context_window", "max_context_window", "auto_compact_token_limit", "effective_context_window_percent"} {
		if v, _ := row[key].(float64); v > 0 {
			return true
		}
	}
	for _, key := range []string{"shell_type", "apply_patch_tool_type", "web_search_tool_type", "tool_mode", "multi_agent_version", "multi_agent_reasoning_effort", "default_service_tier", "default_verbosity", "default_reasoning_level", "default_reasoning_summary", "comp_hash"} {
		if v, _ := row[key].(string); v != "" {
			return true
		}
	}
	if _, ok := row["truncation_policy"].(map[string]any); ok {
		return true
	}
	for _, key := range codexBooleanCapabilities {
		if _, ok := row[key].(bool); ok {
			return true
		}
	}
	return false
}

type codexModelInputs struct {
	official, channel []codexMetadata
	seen              map[string]bool
	owner             *model.Channel
	policyNames       []string
}

func codexModelInputsFor(c *gin.Context, names, groups []string, version string) (map[string]*codexModelInputs, error) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	sources, err := codexSources(ctx, names, groups, version)
	if err != nil {
		return nil, err
	}
	catalogs := map[int]codexIndex{}
	if len(sources) > 0 {
		catalogs = codexCatalogs.load(ctx, sources, strings.Contains(c.GetHeader("Via"), catalogVia))
	}
	// Stable source order is independent of completion order and routing
	// priority. Public metadata is consulted only by exact outbound identity.
	byName := map[string]*codexModelInputs{}
	for _, src := range sources {
		for _, name := range src.names {
			in := byName[name]
			if in == nil {
				in = &codexModelInputs{seen: map[string]bool{}}
				byName[name] = in
			}
			if prev := in.owner; prev == nil || src.channel.GetPriority() > prev.GetPriority() ||
				(src.channel.GetPriority() == prev.GetPriority() && src.channel.GetWeight() > prev.GetWeight()) {
				in.owner = src.channel
			}
			for _, key := range model.ReasoningModelNames(name, src.aliases) {
				if !slices.Contains(in.policyNames, key) {
					in.policyNames = append(in.policyNames, key)
				}
			}
			actual := src.actualModel(name)
			if actual == "" {
				continue
			}
			if !in.seen[actual] {
				in.seen[actual] = true
				official := catalogs[0][actual]
				if !slices.ContainsFunc(official, hasCodexCapabilities) {
					official = offlineCodex[actual]
				}
				in.official = append(in.official, official...)
			}
			in.channel = append(in.channel, catalogs[src.channel.Id][actual]...)
		}
	}
	return byName, nil
}

func listCodexModels(c *gin.Context, names, groups []string, version string) {
	byName, err := codexModelInputsFor(c, names, groups, version)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	var keys []string
	owners := map[string]string{}
	for name, in := range byName {
		keys = append(keys, in.policyNames...)
		owners[name] = channelOwnerName(in.owner.Type)
	}
	policies, err := model.LoadReasoningPolicies(c.Request.Context(), keys)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	models := make([]codexMetadata, 0, len(byName))
	data := make([]dto.OpenAIModels, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		in := byName[name]
		row := mergeCodexModel(name, in.official, in.channel)
		levels := model.EffectiveReasoningLevels(policies, in.policyNames)
		filterReasoningLevels(row, levels.Disabled)
		models = append(models, row)
		data = append(data, buildOpenAIModel(name, owners))
	}
	wire, err := encodeCodexCatalog(models, data)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.Data(http.StatusOK, "application/json; charset=utf-8", wire)
}

// Read only known capability fields. A malformed enum, policy or tool from
// one provider must not make the client reject every model in the response.
func mergeCodexModel(name string, official, channels []codexMetadata) codexMetadata {
	out := codexMetadata{"slug": name, "visibility": "list", "supported_in_api": true,
		"priority": 1000, "shell_type": "disabled", "support_verbosity": false,
		"supports_reasoning_summary_parameter": false,
		"truncation_policy":                    gin.H{"mode": "tokens", "limit": 10000},
		"base_instructions":                    ""}
	efforts := []map[string]string{}
	var tiers []map[string]string
	seenLevels, seenTiers := map[string]bool{}, map[string]bool{}
	lists := map[string][]string{"input_modalities": {}, "experimental_supported_tools": {}}
	seenItems := map[[2]string]bool{}
	var defaults, defaultTiers []string
	// Only OpenAI's own metadata may supply instructions and policy. A
	// third-party channel contributes capabilities, never client policy.
	if len(official) > 0 {
		primary := official[0]
		if messages, ok := primary["model_messages"].(map[string]any); ok {
			if template, ok := messages["instructions_template"].(string); ok && template != "" {
				out["model_messages"] = messages
				delete(out, "base_instructions")
			}
		}
		for _, key := range []string{
			"node_repl_auto_review_required", "node_repl_disabled", "requires_sandboxed_review",
			"allow_only_codex_cloud_agent_orchestrator", "allow_only_chatgpt_workspace_executor",
			"include_skills_usage_instructions", "include_plugin_usage_instructions", "include_apps_usage_instructions",
		} {
			if value, ok := primary[key].(bool); ok {
				out[key] = value
			}
		}
	}
	var hasPolicy, hasPriority bool
	for _, m := range append(official, channels...) {
		for _, k := range []string{"display_name", "description", "comp_hash", "multi_agent_reasoning_effort"} {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" && len(v) <= 2048 && out[k] == nil {
				out[k] = v
			}
		}
		if p, ok := m["priority"].(float64); ok && !hasPriority && p >= 0 && p <= 2147483647 && float64(int(p)) == p {
			out["priority"] = int(p)
			hasPriority = true
		}
		if policy, ok := m["truncation_policy"].(map[string]any); ok && !hasPolicy {
			limit, _ := policy["limit"].(float64)
			if (policy["mode"] == "bytes" || policy["mode"] == "tokens") && limit >= 1 && limit <= 1<<31 {
				out["truncation_policy"] = gin.H{"mode": policy["mode"], "limit": int(limit)}
				hasPolicy = true
			}
		}
		for _, k := range []string{"context_window", "max_context_window", "auto_compact_token_limit", "effective_context_window_percent"} {
			v, _ := m[k].(float64)
			prev, _ := out[k].(int64)
			if v >= 1 && v <= 1<<50 && (k != "effective_context_window_percent" || v <= 100) && int64(v) > prev {
				out[k] = int64(v)
			}
		}
		for _, k := range codexBooleanCapabilities {
			if enabled, ok := m[k].(bool); ok && (enabled || out[k] == nil) {
				out[k] = enabled
			}
		}
		if shell, _ := m["shell_type"].(string); slices.Contains([]string{"default", "local", "shell_command", "unified_exec"}, shell) {
			out["shell_type"] = "unified_exec"
		}
		if m["web_search_tool_type"] == "text_and_image" {
			out["web_search_tool_type"] = "text_and_image"
		}
		if m["apply_patch_tool_type"] == "freeform" {
			out["apply_patch_tool_type"] = "freeform"
		}
		for key, accepted := range map[string][]string{
			"tool_mode": {"direct", "code_mode", "code_mode_only"}, "multi_agent_version": {"v1", "v2"},
			"default_reasoning_summary": {"none", "auto", "concise", "detailed"}, "default_verbosity": {"low", "medium", "high"},
		} {
			if v, _ := m[key].(string); out[key] == nil && slices.Contains(accepted, v) {
				out[key] = v
			}
		}
		for _, k := range []string{"input_modalities", "experimental_supported_tools", "additional_speed_tiers"} {
			values, _ := m[k].([]any)
			for _, val := range values {
				v, _ := val.(string)
				if v == "" || len(v) > 256 || (k == "input_modalities" && v != "text" && v != "image" && v != "audio") {
					continue
				}
				if item := [2]string{k, v}; !seenItems[item] {
					seenItems[item] = true
					lists[k] = append(lists[k], v)
				}
			}
		}
		levels, _ := m["supported_reasoning_levels"].([]any)
		for _, val := range levels {
			level, _ := val.(map[string]any)
			effort, _ := level["effort"].(string)
			if strings.TrimSpace(effort) == "" || len(effort) > 128 || seenLevels[effort] {
				continue
			}
			seenLevels[effort] = true
			desc, _ := level["description"].(string)
			if len(desc) > 1024 {
				desc = ""
			}
			efforts = append(efforts, map[string]string{"effort": effort, "description": cmp.Or(desc, effort)})
		}
		services, _ := m["service_tiers"].([]any)
		for _, val := range services {
			tier, _ := val.(map[string]any)
			id, _ := tier["id"].(string)
			if id == "" || len(id) > 128 || seenTiers[id] {
				continue
			}
			seenTiers[id] = true
			title, _ := tier["name"].(string)
			desc, _ := tier["description"].(string)
			if len(desc) > 1024 {
				desc = ""
			}
			if len(title) > 256 {
				title = ""
			}
			tiers = append(tiers, map[string]string{"id": id, "name": cmp.Or(title, id), "description": desc})
		}
		if level, ok := m["default_reasoning_level"].(string); ok {
			defaults = append(defaults, level)
		}
		if tier, ok := m["default_service_tier"].(string); ok {
			defaultTiers = append(defaultTiers, tier)
		}
	}
	if out["display_name"] == nil {
		out["display_name"] = name
	}
	if len(lists["input_modalities"]) == 0 {
		lists["input_modalities"] = []string{"text"}
	}
	for k, list := range lists {
		out[k] = list
	}
	out["supported_reasoning_levels"] = efforts
	if len(efforts) > 0 {
		out["default_reasoning_level"] = efforts[0]["effort"]
		for _, level := range defaults {
			if seenLevels[level] {
				out["default_reasoning_level"] = level
				break
			}
		}
	}
	if len(tiers) > 0 {
		out["service_tiers"] = tiers
	}
	for _, id := range defaultTiers {
		if seenTiers[id] {
			out["default_service_tier"] = id
			break
		}
	}
	if window, ok := out["context_window"].(int64); ok {
		if maximum, ok := out["max_context_window"].(int64); ok && maximum < window {
			out["max_context_window"] = window
		}
		if threshold, ok := out["auto_compact_token_limit"].(int64); ok && threshold > window {
			delete(out, "auto_compact_token_limit")
		}
	}
	return out
}

// Budget the core entries before adding model messages. An alias may repeat
// a long template thousands of times: never allocate that expanded response.
func encodeCodexCatalog(models []codexMetadata, data []dto.OpenAIModels) ([]byte, error) {
	const limit = 1 << 20
	response := gin.H{"models": models, "data": data, "object": "list", "success": true}
	messages := make(map[string]codexMetadata)
	var candidates []codexMetadata
	for _, m := range models {
		if msg, ok := m["model_messages"].(map[string]any); ok {
			messages[m["slug"].(string)] = msg
			candidates = append(candidates, m)
			delete(m, "model_messages")
			m["base_instructions"] = ""
		}
	}
	body, err := common.Marshal(response)
	if err != nil {
		return nil, err
	}
	if len(body) > limit {
		// Minimize descriptions before falling back to the Codex-only
		// envelope. Omit false flags only when false is the protocol default.
		for _, m := range models {
			delete(m, "description")
			for _, k := range []string{"supports_search_tool", "supports_experimental_context", "supports_image_detail_original", "supports_reasoning_effort_updates", "use_responses_lite", "deferred_message_user_tools"} {
				if m[k] == false {
					delete(m, k)
				}
			}
		}
		body, err = common.Marshal(response)
		if err != nil {
			return nil, err
		}
	}
	if len(body) > limit {
		delete(response, "data")
		for _, m := range models {
			if m["supports_reasoning_summary_parameter"] == true {
				delete(m, "supports_reasoning_summary_parameter")
			}
			for _, level := range m["supported_reasoning_levels"].([]map[string]string) {
				level["description"] = ""
			}
			tiers, _ := m["service_tiers"].([]map[string]string)
			for _, tier := range tiers {
				tier["description"] = ""
			}
		}
		body, err = common.Marshal(response)
		if err != nil {
			return nil, err
		}
	}
	if len(body) > limit {
		// Do not silently drop slugs or capabilities when even the compact
		// representation cannot fit a particular client.
		common.SysLog(common.LogText("Codex catalog exceeds the discovery limit after compaction: %d models, %d bytes", len(models), len(body)))
	}
	if len(candidates) == 0 || len(body) >= limit {
		return body, nil
	}
	remaining := limit - len(body)
	slices.SortStableFunc(candidates, func(a, b codexMetadata) int { return cmp.Compare(a["priority"].(int), b["priority"].(int)) })
	for _, m := range candidates {
		msg := messages[m["slug"].(string)]
		for _, v := range []codexMetadata{msg, {"instructions_template": msg["instructions_template"]}} {
			if len(msg["instructions_template"].(string)) > remaining {
				break
			}
			raw, err := common.Marshal(v)
			if err != nil {
				return nil, err
			}
			cost := len(raw) + len(`"model_messages":`) - len(`"base_instructions":""`)
			if cost <= remaining {
				remaining -= cost
				m["model_messages"] = common.RawMessage(raw)
				delete(m, "base_instructions")
				break
			}
		}
	}
	return common.Marshal(response)
}
