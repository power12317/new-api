package relay

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
)

const ReasoningDisabledCode types.ErrorCode = "model_reasoning_effort_disabled"
const reasoningPolicyKey = "relay.reasoning_policy"

type reasoningPolicy struct {
	name   string
	names  []string
	levels model.ReasoningLevels
}

func (p reasoningPolicy) check(effort, param string) *types.NewAPIError {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" || !slices.Contains(p.levels.Disabled, effort) {
		return nil
	}
	allowed := p.levels.Allowed()
	key := i18n.MsgReasoningDisabled
	if len(allowed) == 0 {
		key = i18n.MsgReasoningDisabledUnknown
	}
	// Keep API denials in English like model_disabled and model_channel_disabled.
	message := i18n.Translate(i18n.LangEn, key, map[string]any{"Model": p.name, "Effort": effort, "Allowed": strings.Join(allowed, ", ")})
	metadata, err := common.Marshal(map[string]any{"model": p.name, "requested_effort": effort, "allowed_efforts": allowed})
	if err != nil {
		return types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
	}
	wire := types.OpenAIError{Type: "invalid_request_error", Code: string(ReasoningDisabledCode), Message: message, Param: param}
	// WithOpenAIError appends upstream provider metadata to the message.
	// Attach local machine-readable choices separately.
	apiErr := types.WithOpenAIError(wire, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	wire.Metadata = metadata
	apiErr.RelayError = wire
	return apiErr
}

// CheckParsedReasoning covers the decoded value after ingress processing,
// including alternative field spellings accepted by the native DTOs.
func CheckParsedReasoning(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	value, ok := c.Get(reasoningPolicyKey)
	if !ok || info.RequestReasoningEffort == "" {
		return nil
	}
	effort := info.RequestReasoningEffort
	// Gemini logs a derived level for thinkingBudget. Only thinkingLevel
	// identifies an actual named effort in the client request.
	if req, ok := info.Request.(*dto.GeminiChatRequest); ok && req != nil && req.GenerationConfig.ThinkingConfig != nil {
		effort = req.GenerationConfig.ThinkingConfig.ThinkingLevel
	}
	return value.(reasoningPolicy).check(effort, reasoningParam(info.RelayFormat))
}

func reasoningParam(format types.RelayFormat) string {
	switch format {
	case types.RelayFormatOpenAI:
		return "reasoning_effort"
	case types.RelayFormatClaude:
		return "output_config.effort"
	case types.RelayFormatGemini:
		return "generationConfig.thinkingConfig.thinkingLevel"
	default:
		return "reasoning.effort"
	}
}

// Only named levels are policy inputs. Numeric budgets, prompts, tool
// arguments and arbitrary metadata are not reasoning controls.
func reasoningPaths(format types.RelayFormat, doc *ojson.Doc) []string {
	paths := []string{reasoningParam(format)}
	switch format {
	case types.RelayFormatOpenAI:
		paths = append(paths, "reasoning.effort")
	case types.RelayFormatGemini:
		paths = append(paths, "generation_config.thinking_config.thinking_level")
	case types.RelayFormatOpenAIResponses, types.RelayFormatOpenAIResponsesCompaction:
		if input := doc.Get("input"); input.IsArray() {
			input.ForEach(func(index, item ojson.Result) bool {
				if item.Get("type").Str == "configuration_update" && strings.TrimSpace(item.Get("reasoning.effort").Str) != "" {
					paths = append(paths, "input."+strconv.FormatInt(index.Int(), 10)+".reasoning.effort")
				}
				return true
			})
		}
	}
	return paths
}

// Effort suffixes are significant on passthrough routes too. Only recognize
// legacy tails accepted by the host, or explicit CPA-style GPT suffixes.
func effortSuffix(name string) (string, string) {
	if model_setting.ShouldPreserveThinkingSuffix(name) {
		return name, ""
	}
	if bare, ok := strings.CutSuffix(name, ")"); ok {
		if base, suffix, found := strings.Cut(bare, "("); found && strings.HasPrefix(base, "gpt-") {
			if level, err := reasoning.ParseEffort(suffix); err == nil && level != "" {
				return base, string(level)
			}
		}
	}
	return name, helper.ExplicitModelModifierEffort(name)
}

func mappedEffortModel(name, source, target string) string {
	if base, ok := strings.CutSuffix(name, "("+source+")"); ok {
		return base + "(" + target + ")"
	}
	spec := reasoning.ParseModelModifiers(name)
	if spec.HasModifiers() {
		parts := strings.Split(name[len(spec.Base)+1:], "@")
		for i, modifier := range spec.Modifiers {
			if modifier.Key == "effort" && strings.EqualFold(strings.TrimSpace(modifier.Value), source) {
				parts[i] = "effort:" + target
			}
		}
		return mappedEffortModel(spec.Base, source, target) + "@" + strings.Join(parts, "@")
	}
	if base, ok := strings.CutSuffix(name, "-"+source); ok && helper.ExplicitModelModifierEffort(name) == source {
		return base + "-" + target
	}
	return name
}

const turnMetadataPath = "client_metadata.x-codex-turn-metadata"

func (p reasoningPolicy) rewrite(c *gin.Context, format types.RelayFormat, body []byte, mapping *relaycommon.ReasoningMapping) ([]byte, *types.NewAPIError) {
	if len(p.levels.Disabled) == 0 && mapping == nil {
		return body, nil
	}
	doc := ojson.NewDoc(body)
	paths := reasoningPaths(format, doc)
	meta := doc.Get(turnMetadataPath)
	// A new response.create can reuse an old handshake. Per-turn metadata
	// always wins; never infer this turn's UI mode from a previous WS turn.
	selected := ojson.Get(meta.Str, "reasoning_effort").Str
	if selected == "" && c.Request.Method != http.MethodGet {
		selected = ojson.Get(c.Request.Header.Get(relaycommon.CodexTurnMetadata), "reasoning_effort").Str
	}
	selected = strings.ToLower(strings.TrimSpace(selected))
	changed := false
	current := ""
	previousTarget := ""
	if mapping != nil {
		previousTarget = mapping.Target
	}
	for i, path := range paths {
		raw := doc.Get(path)
		if raw.Type != ojson.String || raw.Str == "" {
			continue
		}
		effort := strings.ToLower(strings.TrimSpace(raw.Str))
		if denial := p.check(effort, path); denial != nil {
			return nil, denial
		}
		source := effort
		// CLI 0.179 emits the resolved provider value for these two modes.
		// The metadata describes only the latest update, never historical ones.
		isUltra := selected == "ultra" && (effort == "xhigh" || effort == "max")
		isPersistent := selected == "persistent" && effort == "disabled"
		if i == len(paths)-1 && (isUltra || isPersistent) {
			source = selected
			if denial := p.check(source, path); denial != nil {
				return nil, denial
			}
		}
		if mapping == nil {
			continue
		}
		target := mapping.Targets[source]
		// The configured target for the active turn survives channel overrides.
		// Earlier configuration updates keep their own individual mappings.
		if previousTarget != "" && i == len(paths)-1 {
			target = previousTarget
		}
		if target != "" && target != effort {
			if denial := p.check(target, path); denial != nil {
				return nil, denial
			}
			if format == types.RelayFormatGemini && raw.Str == strings.ToUpper(raw.Str) {
				target = strings.ToUpper(target)
			}
			changed = true
			if err := doc.Set(path, target); err != nil {
				return nil, reasoningMappingError(err)
			}
		}
		current = source
		if target != "" {
			mapping.Target = strings.ToLower(target)
		} else {
			mapping.Target = ""
		}
	}
	if mapping == nil {
		return body, nil
	}
	name := doc.Get("model").Str
	_, suffix := effortSuffix(name)
	if target := mapping.Targets[suffix]; target != "" {
		if denial := p.check(target, "model"); denial != nil {
			return nil, denial
		}
		if mapped := mappedEffortModel(name, suffix, target); mapped != name {
			if err := doc.Set("model", mapped); err != nil {
				return nil, reasoningMappingError(err)
			}
			changed = true
			current = suffix
			mapping.Target = target
		}
	}
	if mapping.Requested == "" {
		mapping.Requested = current
	}
	if meta.Type == ojson.String {
		updated, err := mapping.TurnMetadata(meta.Str)
		if err != nil {
			return nil, reasoningMappingError(err)
		}
		if updated != meta.Str {
			changed = true
			if err := doc.Set(turnMetadataPath, updated); err != nil {
				return nil, reasoningMappingError(err)
			}
		}
	}
	if !changed {
		return body, nil
	}
	return doc.Bytes(), nil
}

func reasoningMappingError(err error) *types.NewAPIError {
	return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
}

const originalReasoningBodyKey = "relay.original_reasoning_body"

// MapReasoningRequest runs after ingress, before the validated DTO and billing
// snapshot are built. Keep an immutable source for retries onto other aliases.
func MapReasoningRequest(c *gin.Context, format types.RelayFormat) (bool, *types.NewAPIError) {
	mapping := relaycommon.CurrentReasoningMapping(c)
	policy, ok := c.Get(reasoningPolicyKey)
	if !ok || mapping == nil && len(policy.(reasoningPolicy).levels.Disabled) == 0 {
		return false, nil
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return false, reasoningMappingError(err)
	}
	raw, err := storage.Bytes()
	if err != nil {
		return false, reasoningMappingError(err)
	}
	updated, denial := policy.(reasoningPolicy).rewrite(c, format, raw, mapping)
	if denial != nil {
		return false, denial
	}
	if bytes.Equal(updated, raw) {
		return false, nil
	}
	if _, saved := c.Get(originalReasoningBodyKey); !saved {
		c.Set(originalReasoningBodyKey, raw)
	}
	return true, replaceReasoningBody(c, updated)
}

func replaceReasoningBody(c *gin.Context, data []byte) *types.NewAPIError {
	if requestplugin.OverBodyLimit(data) {
		return types.NewErrorWithStatusCode(common.ErrRequestBodyTooLarge, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
	}
	stored, err := common.CreateBodyStorage(data)
	if err != nil {
		return types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
	}
	common.CleanupBodyStorage(c)
	c.Set(common.KeyBodyStorage, stored)
	c.Set(common.KeyRequestBody, nil)
	c.Request.Body = io.NopCloser(stored)
	c.Request.ContentLength = int64(len(data))
	return nil
}

func RestoreReasoningRequest(c *gin.Context) (bool, *types.NewAPIError) {
	raw, ok := c.Get(originalReasoningBodyKey)
	if !ok {
		return false, nil
	}

	return true, replaceReasoningBody(c, raw.([]byte))
}

// CheckReasoningRequest is called after model access and channel selection.
// Reload on each create (even on a locked socket) and each new channel.
func CheckReasoningRequest(c *gin.Context, format types.RelayFormat, name string, originalEffort string) *types.NewAPIError {
	switch format {
	case types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses, types.RelayFormatOpenAIResponsesCompaction, types.RelayFormatClaude, types.RelayFormatGemini:
	default:
		return nil
	}
	if name == "" {
		return nil
	}
	var aliases map[string]string
	if mapping := c.GetString("model_mapping"); mapping != "" {
		_ = common.UnmarshalJsonStr(mapping, &aliases)
	}
	names := model.ReasoningModelNames(name, aliases)
	for _, key := range names {
		if strings.HasSuffix(key, ")") {
			if base, _ := effortSuffix(key); base != key && !slices.Contains(names, base) {
				names = append(names, base)
			}
		}
	}
	policies, err := model.LoadReasoningPolicies(c.Request.Context(), names)
	if err != nil {
		return types.NewErrorWithStatusCode(errors.New("Failed to check reasoning effort availability."), types.ErrorCodeQueryDataError, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
	}
	p := reasoningPolicy{name: name, names: names, levels: model.EffectiveReasoningLevels(policies, names)}
	c.Set(reasoningPolicyKey, p)
	var mapping *relaycommon.ReasoningMapping
	if len(p.levels.Mapping) > 0 {
		mapping = &relaycommon.ReasoningMapping{Targets: p.levels.Mapping}
	}
	c.Set(relaycommon.ReasoningMappingKey, mapping)
	if len(p.levels.Disabled) == 0 {
		return nil
	}
	for _, key := range names {
		_, source := effortSuffix(key)
		if apiErr := p.check(p.levels.Mapping[source], "model"); apiErr != nil {
			return apiErr
		}
		if apiErr := p.check(source, "model"); apiErr != nil {
			return apiErr
		}
	}
	if apiErr := p.check(originalEffort, reasoningParam(format)); apiErr != nil {
		return apiErr
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
	}
	data, err := storage.Bytes()
	if err != nil {
		return types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
	}
	_, denial := p.rewrite(c, format, data, nil)
	return denial
}

// Check the serialized request after conversion, overrides and finalization.
// A channel may replace the outgoing model as well as the effort.
func mapOutboundReasoning(c *gin.Context, info *relaycommon.RelayInfo, body []byte) ([]byte, *types.NewAPIError) {
	value, ok := c.Get(reasoningPolicyKey)
	if !ok {
		return body, nil
	}
	p := value.(reasoningPolicy)
	mapping := relaycommon.CurrentReasoningMapping(c)
	target := ojson.GetBytes(body, "model").String()
	if target != "" && !slices.Contains(p.names, target) {
		names := model.ReasoningModelNames(target, nil)
		policies, err := model.LoadReasoningPolicies(c.Request.Context(), names)
		if err != nil {
			return nil, types.NewErrorWithStatusCode(errors.New("Failed to check reasoning effort availability."), types.ErrorCodeQueryDataError, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
		}
		levels := model.EffectiveReasoningLevels(policies, names)
		if len(p.levels.Supported) == 0 {
			p.levels.Supported = levels.Supported
		}
		p.levels.Disabled = append(slices.Clone(p.levels.Disabled), levels.Disabled...)
		if len(levels.Mapping) > 0 {
			p.levels.MergeEffortMappings(levels.Mapping)
			if mapping == nil {
				mapping = &relaycommon.ReasoningMapping{Targets: p.levels.Mapping}
				c.Set(relaycommon.ReasoningMappingKey, mapping)
			}
		}
	}
	if len(p.levels.Disabled) == 0 && mapping == nil {
		return body, nil
	}
	_, suffix := effortSuffix(target)
	if err := p.check(suffix, "model"); err != nil {
		return nil, err
	}
	updated, denial := p.rewrite(c, info.GetFinalRequestRelayFormat(), body, mapping)
	if denial == nil && mapping != nil && mapping.Target != "" {
		info.SetReasoningEffort(mapping.Target)
	}
	return updated, denial
}
