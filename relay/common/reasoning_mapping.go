package common

import (
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

const CodexTurnMetadata = "X-Codex-Turn-Metadata"
const ReasoningMappingKey = "relay.reasoning_mapping"

// ReasoningMapping belongs to one upstream attempt, never the whole socket.
type ReasoningMapping struct {
	Targets   map[string]string
	Requested string
	Target    string
}

func CurrentReasoningMapping(c *gin.Context) *ReasoningMapping {
	if c == nil {
		return nil
	}
	raw, _ := c.Get(ReasoningMappingKey)
	mapping, _ := raw.(*ReasoningMapping)
	return mapping
}

func (m *ReasoningMapping) TurnMetadata(raw string) (string, error) {
	if m == nil || raw == "" {
		return raw, nil
	}
	doc := ojson.NewDocString(raw)
	value := doc.Get("reasoning_effort")
	if value.Type != ojson.String {
		return raw, nil
	}
	target := m.Target
	if target == "" {
		target = m.Targets[strings.ToLower(strings.TrimSpace(value.Str))]
	}
	if target == "" || target == value.Str {
		return raw, nil
	}
	if err := doc.Set("reasoning_effort", target); err != nil {
		return "", err
	}
	return string(doc.Bytes()), nil
}

// Run after header overrides, before signing. Preserve missing headers and
// keep the compact compatibility header separate from the richer body copy.
func MapReasoningHeaders(c *gin.Context, headers http.Header) error {
	mapping := CurrentReasoningMapping(c)
	if mapping == nil {
		return nil
	}
	for key, values := range headers {
		if !strings.EqualFold(key, CodexTurnMetadata) {
			continue
		}
		for i, raw := range values {
			value, err := mapping.TurnMetadata(raw)
			if err != nil {
				return err
			}
			values[i] = value
		}
	}
	return nil
}
