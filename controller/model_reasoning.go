package controller

import (
	"errors"
	"slices"
	"strings"

	"github.com/MoeForge/moego/regexp"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/gin-gonic/gin"
)

const reasoningCatalogVersion = "0.177.3"

var effortName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Use the upstream catalog when available. For native models, keep only
// levels that the converter can represent without coercing the effort.
func supportedReasoningLevels(name string, row codexMetadata) []string {
	var levels []string
	for _, level := range row["supported_reasoning_levels"].([]map[string]string) {
		effort := strings.ToLower(strings.TrimSpace(level["effort"]))
		if effortName.MatchString(effort) && !slices.Contains(levels, effort) {
			levels = append(levels, effort)
		}
	}
	if len(levels) > 0 {
		return levels
	}
	if name == "deepseek-flash" || strings.HasPrefix(name, "deepseek-v4-") {
		return []string{"none", "low", "high", "max"}
	}
	claude := reasoning.IsKnownClaudeModel(name)
	if !claude && !strings.HasPrefix(name, "gemini-") {
		return nil
	}
	for _, effort := range []reasoning.Effort{reasoning.EffortNone, reasoning.EffortMinimal, reasoning.EffortLow, reasoning.EffortMedium, reasoning.EffortHigh, reasoning.EffortXHigh, reasoning.EffortMax} {
		if claude {
			if reasoning.ClaudeEffort(name, effort) == effort {
				levels = append(levels, string(effort))
			}
			continue
		}
		render, err := reasoning.RenderGemini(name, reasoning.Intent{Effort: effort}, nil, 0)
		if err == nil && render.Config != nil && render.EffectiveEffort == effort {
			levels = append(levels, string(effort))
		}
	}
	return levels
}

func filterReasoningLevels(row codexMetadata, disabled []string) {
	if len(disabled) == 0 {
		return
	}
	levels, _ := row["supported_reasoning_levels"].([]map[string]string)
	levels = slices.DeleteFunc(levels, func(item map[string]string) bool {
		return slices.Contains(disabled, strings.ToLower(strings.TrimSpace(item["effort"])))
	})
	row["supported_reasoning_levels"] = levels
	for _, key := range []string{"default_reasoning_level", "multi_agent_reasoning_effort"} {
		value, ok := row[key].(string)
		if !ok || !slices.Contains(disabled, strings.ToLower(strings.TrimSpace(value))) {
			continue
		}
		delete(row, key)
		for _, level := range levels {
			eff := level["effort"]
			if row[key] == nil || eff == "low" || eff == "medium" {
				row[key] = eff
			}
			if eff == "medium" {
				break
			}
		}
	}
}

type modelEffortSettings struct {
	ModelName string `json:"model_name"`
	model.ReasoningLevels
	Allowed []string `json:"allowed_efforts"`
	Default string   `json:"default_effort,omitempty"`
	Custom  bool     `json:"custom"`
}

func modelEffortOptions(c *gin.Context, name string) (modelEffortSettings, error) {
	result := modelEffortSettings{ModelName: name}
	if strings.TrimSpace(name) == "" || len(name) > 2048 || strings.ContainsAny(name, "\x00\r\n") {
		return result, errors.New("Invalid model name")
	}
	policies, err := model.LoadReasoningPolicies(c.Request.Context(), []string{name})
	if err != nil {
		return result, err
	}
	stored := policies[name]
	result.Mapping = stored.Mapping
	result.Disabled = append([]string{}, stored.Disabled...)
	connections, err := model.GetModelConnections()
	if err != nil {
		return result, err
	}
	var groups []string
	for _, conn := range connections {
		if conn.Model == name && !slices.Contains(groups, conn.Group) {
			groups = append(groups, conn.Group)
		}
	}
	in, err := codexModelInputsFor(c, []string{name}, groups, reasoningCatalogVersion)
	if err != nil {
		return result, err
	}
	row := mergeCodexModel(name, offlineCodex[name], nil)
	if source := in[name]; source != nil {
		row = mergeCodexModel(name, source.official, source.channel)
	}
	result.Supported = supportedReasoningLevels(name, row)
	if len(result.Supported) == 0 {
		result.Custom = true
		result.Supported = append([]string{}, stored.Supported...)
	}
	result.Allowed = result.ReasoningLevels.Allowed()
	filterReasoningLevels(row, result.Disabled)
	result.Default, _ = row["default_reasoning_level"].(string)
	return result, nil
}

func GetModelReasoningEfforts(c *gin.Context) {
	options, err := modelEffortOptions(c, c.Query("model_name"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, options)
}

func SetModelReasoningEffort(c *gin.Context) {
	var input struct {
		ModelName string   `json:"model_name"`
		Effort    string   `json:"effort"`
		Enabled   *bool    `json:"enabled"`
		MapTo     *string  `json:"map_to"`
		Supported []string `json:"supported_efforts"`
	}
	if common.DecodeJson(c.Request.Body, &input) != nil || (input.Enabled == nil) == (input.MapTo == nil) || !effortName.MatchString(input.Effort) || len(input.Supported) > 64 {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	options, err := modelEffortOptions(c, input.ModelName)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if options.Custom && len(input.Supported) > 0 {
		options.Supported = nil
		for _, effort := range input.Supported {
			if !effortName.MatchString(effort) || slices.Contains(options.Supported, effort) {
				common.ApiErrorT(c, "Invalid parameters")
				return
			}
			options.Supported = append(options.Supported, effort)
		}
	}
	if input.MapTo != nil {
		if err := model.SetReasoningMapping(c.Request.Context(), input.ModelName, input.Effort, *input.MapTo, options.Supported, c.GetInt("id")); err != nil {
			common.ApiError(c, err)
			return
		}
		recordManageAudit(c, "model.reasoning_mapping", map[string]any{"model_name": input.ModelName, "effort": input.Effort, "map_to": *input.MapTo})
		common.ApiSuccess(c, nil)
		return
	}
	if err := model.SetReasoningEffort(c.Request.Context(), input.ModelName, input.Effort, *input.Enabled, options.Supported, c.GetInt("id")); err != nil {
		common.ApiError(c, err)
		return
	}
	recordManageAudit(c, "model.reasoning_effort_status", map[string]any{"model_name": input.ModelName, "effort": input.Effort, "enabled": *input.Enabled})
	common.ApiSuccess(c, nil)
}

func ResetModelReasoningEfforts(c *gin.Context) {
	var input struct {
		ModelName    string `json:"model_name"`
		MappingsOnly bool   `json:"mappings_only"`
	}
	if common.DecodeJson(c.Request.Body, &input) != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	if input.MappingsOnly {
		if err := model.SetReasoningMapping(c.Request.Context(), input.ModelName, "", "", nil, c.GetInt("id")); err != nil {
			common.ApiError(c, err)
			return
		}
		recordManageAudit(c, "model.reasoning_mapping_reset", map[string]any{"model_name": input.ModelName})
		common.ApiSuccess(c, nil)
		return
	}
	if err := model.SetReasoningEffort(c.Request.Context(), input.ModelName, "", true, nil, c.GetInt("id")); err != nil {
		common.ApiError(c, err)
		return
	}
	recordManageAudit(c, "model.reasoning_efforts_reset", map[string]any{"model_name": input.ModelName})
	common.ApiSuccess(c, nil)
}

// The playground only needs choices for models visible in this user group.
// Reuse discovery and do not expose channel or alias identities.
func playgroundReasoningLevels(c *gin.Context, names, groups []string) (map[string][]string, error) {
	inputs, err := codexModelInputsFor(c, names, groups, reasoningCatalogVersion)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, source := range inputs {
		keys = append(keys, source.policyNames...)
	}
	policies, err := model.LoadReasoningPolicies(c.Request.Context(), keys)
	if err != nil {
		return nil, err
	}
	result := map[string][]string{}
	for name, source := range inputs {
		row := mergeCodexModel(name, source.official, source.channel)
		levels := model.EffectiveReasoningLevels(policies, source.policyNames)
		if supported := supportedReasoningLevels(name, row); len(supported) > 0 {
			levels.Supported = supported
		}
		if len(levels.Supported) > 0 {
			result[name] = levels.Allowed()
		}
	}
	return result, nil
}
