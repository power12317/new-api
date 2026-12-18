package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Store the whole disabled set under one key so concurrent changes cannot
// independently disable the last two levels. Supported is a hint for error
// messages, never an allowlist. Newly introduced levels remain enabled.
type ModelReasoningPolicy struct {
	ID          string `gorm:"size:64;primaryKey"`
	ModelName   string `gorm:"type:text;not null"`
	Disabled    string `gorm:"type:text;not null"`
	Supported   string `gorm:"type:text;not null"`
	UpdatedBy   int
	UpdatedTime int64
}

type ReasoningLevels struct {
	Supported []string `json:"supported_efforts"`
	Disabled  []string `json:"disabled_efforts"`
}

func (levels ReasoningLevels) Allowed() []string {
	allowed := make([]string, 0, len(levels.Supported))
	for _, effort := range levels.Supported {
		if !slices.Contains(levels.Disabled, effort) {
			allowed = append(allowed, effort)
		}
	}
	return allowed
}

func reasoningModelID(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// ReasoningModelNames follows the same alias chain as ModelMappedHelper.
func ReasoningModelNames(name string, aliases map[string]string) []string {
	var names []string
	visited := map[string]bool{}
	for name != "" && !visited[name] {
		visited[name] = true
		base := reasoning.BaseModelName(name)
		for _, key := range []string{name, base, ratio_setting.RoutingMatchModelName(name)} {
			if key != "" && !slices.Contains(names, key) {
				names = append(names, key)
			}
		}
		next := aliases[name]
		if next == "" {
			next = aliases[base]
		}
		name = next
	}
	return names
}

func LoadReasoningPolicies(ctx context.Context, names []string) (map[string]ReasoningLevels, error) {
	if DB == nil {
		return nil, errors.New("model database is unavailable")
	}
	result := make(map[string]ReasoningLevels)
	ids := make([]string, 0, len(names))
	for _, name := range names {
		ids = append(ids, reasoningModelID(name))
	}
	for batch := range slices.Chunk(ids, 500) {
		var rows []ModelReasoningPolicy
		if err := DB.WithContext(ctx).Where("id IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			var levels ReasoningLevels
			if err := common.UnmarshalJsonStr(row.Disabled, &levels.Disabled); err != nil {
				return nil, err
			}
			if err := common.UnmarshalJsonStr(row.Supported, &levels.Supported); err != nil {
				return nil, err
			}
			result[row.ModelName] = levels
		}
	}
	return result, nil
}

func EffectiveReasoningLevels(policies map[string]ReasoningLevels, names []string) ReasoningLevels {
	var result ReasoningLevels
	for _, name := range names {
		levels := policies[name]
		if len(result.Supported) == 0 {
			result.Supported = levels.Supported
		}
		for _, effort := range levels.Disabled {
			if !slices.Contains(result.Disabled, effort) {
				result.Disabled = append(result.Disabled, effort)
			}
		}
	}
	return result
}

func SetReasoningEffort(ctx context.Context, name, effort string, enabled bool, supported []string, actor int) error {
	if name == "" || len(name) > 2048 || strings.ContainsAny(name, "\x00\r\n") {
		return errors.New("Invalid model name")
	}
	id := reasoningModelID(name)
	if effort == "" && enabled {
		return DB.WithContext(ctx).Where("id = ?", id).Delete(&ModelReasoningPolicy{}).Error
	}
	if effort == "" || (!enabled && !slices.Contains(supported, effort)) {
		return errors.New("Invalid reasoning effort")
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := ModelReasoningPolicy{ID: id, ModelName: name, Disabled: "[]", Supported: "[]"}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
		if err := lockForUpdate(tx).First(&row, "id = ?", id).Error; err != nil {
			return err
		}
		levels := ReasoningLevels{Supported: supported}
		if err := common.UnmarshalJsonStr(row.Disabled, &levels.Disabled); err != nil {
			return err
		}
		if enabled {
			levels.Disabled = slices.DeleteFunc(levels.Disabled, func(s string) bool { return s == effort })
		} else if !slices.Contains(levels.Disabled, effort) {
			levels.Disabled = append(levels.Disabled, effort)
		}
		if len(levels.Disabled) == 0 {
			return tx.Delete(&row).Error
		}
		if !enabled && len(levels.Allowed()) == 0 {
			return errors.New("Keep at least one reasoning effort enabled")
		}
		disabledJSON, err := common.Marshal(levels.Disabled)
		if err != nil {
			return err
		}
		supportedJSON, err := common.Marshal(supported)
		if err != nil {
			return err
		}
		row.Disabled = string(disabledJSON)
		row.Supported = string(supportedJSON)
		row.UpdatedBy = actor
		row.UpdatedTime = common.GetTimestamp()
		return tx.Save(&row).Error
	})
}
