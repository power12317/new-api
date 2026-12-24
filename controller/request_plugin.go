package controller

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/match"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// maxRequestPluginOptionBytes bounds the stored instance list. It fits a
// full keyword list, and stays under MySQL's default max_allowed_packet of
// 4 MiB.
const maxRequestPluginOptionBytes = 3 << 20

// Bounds of an instance's models.
const (
	maxRequestPluginModels     = 100
	maxRequestPluginModelRunes = 128
)

// maxRequestPluginDryRunReplyBytes bounds the sample answer of a dry run.
const maxRequestPluginDryRunReplyBytes = 16 << 10

type requestPluginInstancesRequest struct {
	Instances []request_plugin_setting.Instance `json:"instances"`
}

func GetRequestPluginInstances(c *gin.Context) {
	instances := request_plugin_setting.GetInstances()
	if instances == nil {
		instances = []request_plugin_setting.Instance{}
	}
	// Binding an instance to a channel needs no config, and a config may
	// hold the key of a service the root user set up.
	if c.GetInt("role") < common.RoleRootUser {
		bindable := make([]request_plugin_setting.Instance, len(instances))
		for i, instance := range instances {
			if !instance.SensitiveWords || instance.Plugin != "request-filter" {
				instance.Config = nil
			}
			bindable[i] = instance
		}
		instances = bindable
	}
	common.ApiSuccess(c, gin.H{"instances": instances})
}

// UpdateRequestPluginInstances replaces the instance list whole, in the order
// given. Each config is saved as the plugin validated it, with its defaults.
func UpdateRequestPluginInstances(c *gin.Context) {
	var request requestPluginInstancesRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Invalid parameters"))
		return
	}
	admin := c.GetInt("role") < common.RoleRootUser
	if admin {
		if c.GetInt("role") < common.RoleAdminUser {
			common.ApiErrorStatus(c, http.StatusForbidden, common.NewMessage("Invalid parameters"))
			return
		}
		err := model.UpdateAdministratorSensitiveWordInstances(func(current []request_plugin_setting.Instance) ([]request_plugin_setting.Instance, error) {
			authorized, err := authorizeAdministratorRequestPlugins(request.Instances, current)
			if err != nil {
				return nil, err
			}
			// Only the permitted filter is normalized. Root-owned configs keep
			// their exact authoritative values, even when a plugin is unavailable.
			for i, instance := range authorized {
				if !instance.SensitiveWords || instance.Plugin != "request-filter" {
					continue
				}
				normalized, err := normalizeRequestPluginInstances([]request_plugin_setting.Instance{instance})
				if err != nil {
					return nil, err
				}
				normalized[0].SensitiveWords = true
				authorized[i] = normalized[0]
			}
			return authorized, nil
		})
		if err != nil {
			common.ApiErrorStatus(c, http.StatusForbidden, err)
			return
		}
		GetRequestPluginInstances(c)
		return
	}
	instances, err := normalizeRequestPluginInstances(request.Instances)
	if err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, err)
		return
	}
	encoded, err := common.Marshal(instances)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if len(encoded) > maxRequestPluginOptionBytes {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Request plugin settings must not exceed {{max}} bytes", map[string]any{"max": maxRequestPluginOptionBytes}))
		return
	}
	if err = model.UpdateOption(request_plugin_setting.InstancesOption, string(encoded)); err != nil {
		common.ApiError(c, err)
		return
	}
	GetRequestPluginInstances(c)
}

// normalizeRequestPluginInstances checks an instance list and returns it as
// it is saved: ids filled in, names trimmed and configs validated. An enabled
// instance needs an available plugin; a disabled one may keep a plugin that
// was removed or switched off, so the rest of the list can still be saved.
func normalizeRequestPluginInstances(instances []request_plugin_setting.Instance) ([]request_plugin_setting.Instance, error) {
	normalized := make([]request_plugin_setting.Instance, 0, len(instances))
	ids := make(map[string]bool, len(instances))
	savedInstances := map[string]request_plugin_setting.Instance{}
	for _, saved := range request_plugin_setting.GetInstances() {
		savedInstances[saved.ID] = saved
	}
	for _, instance := range instances {
		if instance.ID != "" {
			if ids[instance.ID] {
				return nil, common.NewMessage("Request plugin instance id {{id}} is used more than once", map[string]any{"id": instance.ID})
			}
			ids[instance.ID] = true
		}
	}
	for _, instance := range instances {
		instance.SensitiveWords = savedInstances[instance.ID].SensitiveWords
		instance.Name = strings.TrimSpace(instance.Name)
		if instance.Name == "" || utf8.RuneCountInString(instance.Name) > 64 {
			return nil, common.NewMessage("Request plugin instance names must be 1 to 64 characters")
		}
		if instance.ID == "" {
			for instance.ID == "" || ids[instance.ID] {
				instance.ID = "rp_" + strings.ToLower(rand.Text()[:8])
			}
			ids[instance.ID] = true
		}
		if instance.Groups == nil {
			instance.Groups = []string{}
		}
		for _, group := range instance.Groups {
			if strings.TrimSpace(group) == "" {
				return nil, common.NewMessage("Request plugin instance {{name}} has an empty group", map[string]any{"name": instance.Name})
			}
		}
		models := make([]string, 0, len(instance.Models))
		for _, name := range instance.Models {
			name = strings.TrimSpace(name)
			if name == "" {
				return nil, common.NewMessage("Request plugin instance {{name}} has an empty model name", map[string]any{"name": instance.Name})
			}
			if utf8.RuneCountInString(name) > maxRequestPluginModelRunes {
				return nil, common.NewMessage("Request plugin instance {{name}} has a model name longer than {{max}} characters", map[string]any{"name": instance.Name, "max": maxRequestPluginModelRunes})
			}
			if instance.PluginScope == nil && match.ValidateModelRule(name) != nil {
				return nil, common.NewMessage("Request plugin instance {{name}} has an invalid model regex {{rule}}", map[string]any{"name": instance.Name, "rule": name})
			}
			if !slices.Contains(models, name) {
				models = append(models, name)
			}
		}
		if len(models) > maxRequestPluginModels {
			return nil, common.NewMessage("Request plugin instance {{name}} lists more than {{max}} models", map[string]any{"name": instance.Name, "max": maxRequestPluginModels})
		}
		instance.Models = models
		if len(instance.Config) == 0 || string(instance.Config) == "null" {
			instance.Config = json.RawMessage("{}")
		}
		// Request processing does not follow the plugin master switch.
		plugin, ok := jsplugin.DefaultRegistry.GetIgnoringMasterSwitch(instance.Plugin)
		if ok && !plugin.Meta.HasTransformPart() {
			return nil, common.NewMessage("Plugin {{plugin}} has no request processing hooks", map[string]any{"plugin": instance.Plugin})
		}
		saved := savedInstances[instance.ID]
		if instance.MediaReadHash != "" && (!ok || instance.MediaReadHash != plugin.MediaReadHash()) {
			// Saving another instance must not silently approve a new source
			// or prevent keeping an inactive approval for the previous one.
			if saved.Plugin != instance.Plugin || saved.MediaReadHash != instance.MediaReadHash {
				return nil, common.NewMessage("Review media access for {{plugin}} again before saving", map[string]any{"plugin": instance.Plugin})
			}
		}
		if instance.PluginScope != nil {
			// The confirmed scope is the plugin's current one, sent back as
			// the administrator saw it. A saved instance may keep the scope
			// it confirmed before, so other edits of the list still save.
			var declared *jsplugin.TransformScope
			if ok {
				declared = plugin.Meta.Scope
			}
			confirmsDeclared := declared != nil && instance.PluginScope.Equal(declared.Models, declared.ChannelTypes)
			keepsSaved := saved.Plugin == instance.Plugin && saved.PluginScope != nil && saved.PluginScope.Equal(instance.PluginScope.Models, instance.PluginScope.ChannelTypes)
			if !confirmsDeclared && !keepsSaved {
				return nil, common.NewMessage("Plugin {{plugin}} changed where it runs; review it again before saving", map[string]any{"plugin": instance.Plugin})
			}
			instance.Global, instance.Groups, instance.Models = false, []string{}, []string{}
			instance.PluginScope = instance.PluginScope.Clone()
		}
		if !ok {
			if instance.Enabled {
				return nil, common.NewMessage("Plugin {{plugin}} is not installed or is turned off", map[string]any{"plugin": instance.Plugin})
			}
			normalized = append(normalized, instance)
			continue
		}
		config, err := plugin.ValidateConfig(instance.Config)
		if err != nil {
			return nil, common.NewMessage("Request plugin instance {{name}} has an invalid config: {{error}}", map[string]any{"name": instance.Name, "error": err.Error()})
		}
		instance.Config = config
		normalized = append(normalized, instance)
	}
	return normalized, nil
}

type requestPluginDryRunRequest struct {
	Format    string          `json:"format"`
	Path      string          `json:"path"`
	Model     string          `json:"model"`
	Group     string          `json:"group"`
	ChannelID int             `json:"channel_id"`
	Body      json.RawMessage `json:"body"`
	// Reply is an answer text to run the reply checks on.
	Reply *string `json:"reply"`
	// Instance is an unsaved instance to run alone instead of the saved ones.
	Instance *request_plugin_setting.Instance `json:"instance"`
}

// DryRunRequestPlugins runs the saved instances on a request body as a relay
// request would, with a channel's bindings, without sending or charging it.
// Given an unsaved instance, it runs that one alone, as the editor tries it.
func DryRunRequestPlugins(c *gin.Context) {
	var request requestPluginDryRunRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Invalid parameters"))
		return
	}
	var savedInstances []request_plugin_setting.Instance
	if c.GetInt("role") < common.RoleRootUser {
		if c.GetInt("role") < common.RoleAdminUser {
			common.ApiErrorStatus(c, http.StatusForbidden, common.NewMessage("Invalid parameters"))
			return
		}
		// An empty selection must run nothing, even when Root has other
		// instances. Only explicit editor drafts override enabled and scope.
		savedInstances = []request_plugin_setting.Instance{}
		for _, instance := range request_plugin_setting.GetInstances() {
			if instance.SensitiveWords && instance.Plugin == "request-filter" {
				savedInstances = append(savedInstances, instance)
			}
		}
		if request.Instance != nil {
			// A new draft has no ID. Never treat an edit of a private or
			// deleted instance as the first sensitive word filter.
			if len(savedInstances) == 0 && request.Instance.ID != "" {
				common.ApiErrorStatus(c, http.StatusForbidden, common.NewMessage("Invalid parameters"))
				return
			}
			allowed, err := authorizeAdministratorRequestPlugins([]request_plugin_setting.Instance{*request.Instance}, savedInstances)
			if err != nil {
				common.ApiErrorStatus(c, http.StatusForbidden, err)
				return
			}
			request.Instance = &allowed[0]
		}
	}
	var body map[string]any
	if request.Format == "" || request.Model == "" || common.Unmarshal(request.Body, &body) != nil || body == nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("A dry run needs a format, a model and a JSON object body"))
		return
	}
	if request.Reply != nil && len(*request.Reply) > maxRequestPluginDryRunReplyBytes {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("A dry run reply must not exceed {{max}} bytes", map[string]any{"max": maxRequestPluginDryRunReplyBytes}))
		return
	}
	input := requestplugin.DryRunInput{
		Format:         request.Format,
		Path:           request.Path,
		Model:          request.Model,
		Group:          request.Group,
		Body:           request.Body,
		ModifierEffort: helper.ModelModifierEffort(request.Model),
		User:           jsplugin.TransformUser{ID: c.GetInt("id"), Username: c.GetString("username")},
		Reply:          request.Reply,
		SavedInstances: savedInstances,
	}
	if request.Instance != nil {
		instance := *request.Instance
		instance.Enabled = true
		if strings.TrimSpace(instance.Name) == "" {
			instance.Name = instance.Plugin
		}
		normalized, err := normalizeRequestPluginInstances([]request_plugin_setting.Instance{instance})
		if err != nil {
			common.ApiErrorStatus(c, http.StatusBadRequest, err)
			return
		}
		input.Instance = &normalized[0]
	}
	if request.ChannelID > 0 {
		channel, err := model.GetChannelById(request.ChannelID, false)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Channel does not exist"))
			return
		}
		if err != nil {
			common.ApiError(c, err)
			return
		}
		input.Channel = &jsplugin.TransformChannel{ID: channel.Id, Type: channel.Type}
		input.Bound = channel.GetSetting().RequestPlugins
	}
	common.ApiSuccess(c, requestplugin.DryRun(c.Request.Context(), input))
}

// Administrators keep the legacy keyword-filter capability through the same
// editor and API. Root-owned instances stay byte-for-byte unchanged, and their
// redacted configs must never be accepted as replacement configs.
func authorizeAdministratorRequestPlugins(submitted, saved []request_plugin_setting.Instance) ([]request_plugin_setting.Instance, error) {
	if len(submitted) < len(saved) || len(submitted) > len(saved)+1 {
		return nil, common.NewMessage("Invalid parameters")
	}
	authorized := make([]request_plugin_setting.Instance, 0, len(submitted))
	hasFilter := false
	for i, original := range saved {
		candidate := submitted[i]
		candidate.SensitiveWords = original.SensitiveWords
		if original.SensitiveWords && original.Plugin == "request-filter" {
			hasFilter = true
			before, err := normalizedSensitiveWordConfig(original.Config)
			if err != nil {
				return nil, err
			}
			after, err := normalizedSensitiveWordConfig(candidate.Config)
			if err != nil {
				return nil, err
			}
			if _, ok := after["keywords"].(string); !ok {
				return nil, common.NewMessage("Invalid parameters")
			}
			after["keywords"] = before["keywords"]
			left, err := common.Marshal(before)
			if err != nil {
				return nil, err
			}
			right, err := common.Marshal(after)
			if err != nil {
				return nil, err
			}
			if string(left) != string(right) {
				return nil, common.NewMessage("Invalid parameters")
			}
			comparison := candidate
			comparison.Config, comparison.Enabled = original.Config, original.Enabled
			left, err = common.Marshal(original)
			if err != nil {
				return nil, err
			}
			right, err = common.Marshal(comparison)
			if err != nil {
				return nil, err
			}
			if string(left) != string(right) {
				return nil, common.NewMessage("Invalid parameters")
			}
			authorized = append(authorized, candidate)
		} else {
			if len(candidate.Config) > 0 && string(candidate.Config) != "null" {
				return nil, common.NewMessage("Invalid parameters")
			}
			comparison := original
			comparison.Config = nil
			candidate.Config = nil
			left, err := common.Marshal(comparison)
			if err != nil {
				return nil, err
			}
			right, err := common.Marshal(candidate)
			if err != nil {
				return nil, err
			}
			if string(left) != string(right) {
				return nil, common.NewMessage("Invalid parameters")
			}
			authorized = append(authorized, original)
		}
	}
	if len(submitted) > len(saved) {
		candidate := submitted[len(saved)]
		if hasFilter || candidate.MediaReadHash != "" || candidate.Plugin != "request-filter" || !candidate.Global || len(candidate.Groups) != 0 || len(candidate.Models) != 0 || candidate.PluginScope != nil {
			return nil, common.NewMessage("Invalid parameters")
		}
		config, err := normalizedSensitiveWordConfig(candidate.Config)
		if err != nil {
			return nil, err
		}
		rules, ok := config["rules"].([]any)
		if !ok || len(rules) != 0 || config["keywordsCaseSensitive"] != false || config["replies"] != false || config["message"] != "" {
			return nil, common.NewMessage("Invalid parameters")
		}
		if _, ok := config["keywords"].(string); !ok {
			return nil, common.NewMessage("Invalid parameters")
		}
		candidate.ID = "rp_" + strings.ToLower(rand.Text()[:8])
		candidate.SensitiveWords = true
		authorized = append(authorized, candidate)
	}
	return authorized, nil
}

// Apply the plugin's own defaults before checking field permissions. The
// official editor omits empty optional strings, including the default message.
func normalizedSensitiveWordConfig(raw json.RawMessage) (map[string]any, error) {
	plugin, ok := jsplugin.DefaultRegistry.GetIgnoringMasterSwitch("request-filter")
	if !ok {
		return nil, common.NewMessage("Invalid parameters")
	}
	validated, err := plugin.ValidateConfig(raw)
	if err != nil {
		return nil, common.NewMessage("Invalid parameters")
	}
	var config map[string]any
	if err := common.Unmarshal(validated, &config); err != nil {
		return nil, err
	}
	return config, nil
}
