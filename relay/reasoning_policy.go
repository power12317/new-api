package relay

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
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

func (p reasoningPolicy) checkBody(format types.RelayFormat, body []byte) *types.NewAPIError {
	if len(p.levels.Disabled) == 0 {
		return nil
	}
	// Match the wire values themselves. The log extractor also assigns
	// levels to budgets and adaptive modes that have no explicit effort.
	paths := []string{reasoningParam(format)}
	switch format {
	case types.RelayFormatOpenAI:
		paths = append(paths, "reasoning.effort")
	case types.RelayFormatGemini:
		paths = append(paths, "generation_config.thinking_config.thinking_level")
	}
	for _, path := range paths {
		if v := ojson.GetBytes(body, path); v.Type == ojson.String {
			if err := p.check(v.String(), path); err != nil {
				return err
			}
		}
	}
	return nil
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
	policies, err := model.LoadReasoningPolicies(c.Request.Context(), names)
	if err != nil {
		return types.NewErrorWithStatusCode(errors.New("Failed to check reasoning effort availability."), types.ErrorCodeQueryDataError, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
	}
	p := reasoningPolicy{name: name, names: names, levels: model.EffectiveReasoningLevels(policies, names)}
	c.Set(reasoningPolicyKey, p)
	if len(p.levels.Disabled) == 0 {
		return nil
	}
	for _, key := range names {
		if apiErr := p.check(helper.ExplicitModelModifierEffort(key), "model"); apiErr != nil {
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
	return p.checkBody(format, data)
}

// Check the serialized request after conversion, overrides and finalization.
// A channel may replace the outgoing model as well as the effort.
func checkOutboundReasoning(c *gin.Context, info *relaycommon.RelayInfo, body []byte) *types.NewAPIError {
	value, ok := c.Get(reasoningPolicyKey)
	if !ok {
		return nil
	}
	p := value.(reasoningPolicy)
	target := ojson.GetBytes(body, "model").String()
	if target != "" && !slices.Contains(p.names, target) {
		names := model.ReasoningModelNames(target, nil)
		policies, err := model.LoadReasoningPolicies(c.Request.Context(), names)
		if err != nil {
			return types.NewErrorWithStatusCode(errors.New("Failed to check reasoning effort availability."), types.ErrorCodeQueryDataError, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
		}
		levels := model.EffectiveReasoningLevels(policies, names)
		if len(p.levels.Supported) == 0 {
			p.levels.Supported = levels.Supported
		}
		p.levels.Disabled = append(slices.Clone(p.levels.Disabled), levels.Disabled...)
	}
	if len(p.levels.Disabled) == 0 {
		return nil
	}
	if err := p.check(helper.ExplicitModelModifierEffort(target), "model"); err != nil {
		return err
	}
	return p.checkBody(info.GetFinalRequestRelayFormat(), body)
}

func checkPassthroughReasoning(c *gin.Context, info *relaycommon.RelayInfo, storage common.BodyStorage) *types.NewAPIError {
	value, ok := c.Get(reasoningPolicyKey)
	if !ok || len(value.(reasoningPolicy).levels.Disabled) == 0 {
		return nil
	}
	data, err := storage.Bytes()
	if err != nil {
		return types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
	}
	return checkOutboundReasoning(c, info, data)
}
