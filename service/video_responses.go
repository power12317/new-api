package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const videoPlanKey = "responses_video_plan"
const clientVideoKey = "responses_client_video"

type videoTurn struct {
	owner videoOwner
	files []string
}

type videoPlan struct {
	videoTurn
	target      videoTarget
	references  []ojson.Result
	redact      *strings.Replacer
	clientVideo bool
}

func videoError(status int, message string) *types.NewAPIError {
	return types.NewErrorWithStatusCode(errors.New(message), types.ErrorCodeInvalidRequest, status, types.ErrOptionWithSkipRetry())
}

func videoRequest(c *gin.Context) *videoPlan {
	if c == nil {
		return nil
	}
	value, _ := c.Get(videoPlanKey)
	plan, _ := value.(*videoPlan)
	return plan
}

func HasHostedVideo(c *gin.Context) bool {
	return videoRequest(c) != nil
}

func IsVideoRequest(c *gin.Context) bool {
	return c != nil && (HasHostedVideo(c) || c.GetBool(clientVideoKey))
}

// Reject duplicate routing fields: a different parser at the far end must
// never be able to select a different file or execution mode.
func videoFields(obj ojson.Result, names ...string) ([]ojson.Result, bool) {
	values := make([]ojson.Result, len(names))
	valid := true
	obj.ForEach(func(key, value ojson.Result) bool {
		if index := slices.Index(names, key.Str); index >= 0 {
			if values[index].Exists() {
				valid = false
				return false
			}
			values[index] = value
		}
		return true
	})
	return values, valid
}

// Inspect only input items and message content, never arbitrary tool arguments.
func (plan *videoPlan) inspect(item ojson.Result, message bool) bool {
	fields, ok := videoFields(item, "type", "execution", "file_id", "content")
	if !ok {
		return false
	}
	kind, execution, id, content := fields[0], fields[1], fields[2], fields[3]
	if execution.Str == "client" && (kind.Str == "video_read_call_output" || kind.Str == "video_metadata_call_output") {
		plan.clientVideo = true
	}
	if kind.Str != "input_video_reference" {
		if message && content.IsArray() {
			content.ForEach(func(_, part ojson.Result) bool {
				ok = plan.inspect(part, false)
				return ok
			})
		}
		return ok
	}
	if execution.Str == "client" {
		plan.clientVideo = true
		return !id.Exists()
	}
	if execution.Str != "server" || !strings.HasPrefix(id.Str, "file-") || len(id.Str) > 128 || len(plan.references) >= 128 {
		return false
	}
	plan.references = append(plan.references, id)
	if !slices.Contains(plan.files, id.Str) {
		plan.files = append(plan.files, strings.Clone(id.Str))
	}
	return len(plan.files) <= 16
}

// PlanVideoRequest runs before selection and again on the final outbound
// bytes. A filter preserves group, model, token and channel policy checks.
func PlanVideoRequest(c *gin.Context, body []byte) *types.NewAPIError {
	alreadyPlanned := HasHostedVideo(c)
	hasReference := bytes.Contains(body, []byte("video_")) || bytes.Contains(body, []byte(`\u`))
	if !alreadyPlanned && !hasReference && !bytes.Contains(body, []byte("previous_response_id")) {
		return nil
	}
	fields, valid := videoFields(ojson.GetBytesNoCopy(body, "@this"), "input", "previous_response_id")
	input, previous := fields[0], fields[1].Str
	plan := &videoPlan{videoTurn: videoTurn{owner: videoIdentity(c)}}
	if valid && hasReference && input.IsArray() {
		input.ForEach(func(_, item ojson.Result) bool {
			valid = plan.inspect(item, true)
			return valid
		})
	}
	if !valid {
		return videoError(http.StatusBadRequest, "Invalid video reference")
	}
	if plan.clientVideo {
		c.Set(clientVideoKey, true)
	}
	videos.Lock()
	defer videos.Unlock()
	if turn, exists := videos.turns[previous]; exists {
		if turn.owner != plan.owner {
			return videoError(http.StatusNotFound, "Video response not found")
		}
		for _, id := range turn.files {
			if !slices.Contains(plan.files, id) {
				plan.files = append(plan.files, id)
			}
		}
	}
	if len(plan.files) == 0 {
		if alreadyPlanned {
			return videoError(http.StatusBadRequest, "Video reference removed by request conversion")
		}
		return nil
	}
	if len(videos.turns) >= 16384 {
		return videoError(http.StatusTooManyRequests, "Video session capacity reached")
	}
	for _, id := range plan.files {
		f := videos.files[id]
		if !f.available(plan.owner) {
			return videoError(http.StatusNotFound, "Video file not found")
		}
		if f.target.channel != 0 {
			if plan.target.channel != 0 && plan.target != f.target {
				return videoError(http.StatusConflict, "Video files belong to different upstream accounts")
			}
			plan.target = f.target
		}
	}
	if !alreadyPlanned {
		GetChannelConstraints(c).AddFilter(dto.ChannelFilter{Kind: dto.FilterHostedVideo, VideoChannelID: plan.target.channel, RequestPath: common.NormalizeRelayPath(c.Request.URL.Path)})
	}
	c.Set(videoPlanKey, plan)
	return nil
}

// Reuse the selected key without consuming another round-robin slot.
func SelectRelayKey(c *gin.Context, channel *model.Channel) (string, int, *types.NewAPIError) {
	plan := videoRequest(c)
	if plan == nil || plan.target.channel == 0 {
		return channel.GetNextEnabledKey()
	}
	target := plan.target
	enabled := channel.Key == target.key
	if channel.ChannelInfo.IsMultiKey {
		keys := channel.GetKeys()
		lock := model.GetChannelPollingLock(channel.Id)
		lock.Lock()
		status, exists := channel.ChannelInfo.MultiKeyStatusList[target.keyIndex]
		lock.Unlock()
		enabled = target.keyIndex >= 0 && target.keyIndex < len(keys) && keys[target.keyIndex] == target.key && (!exists || status == common.ChannelStatusEnabled)
	}
	if channel.Id != target.channel || !enabled {
		return "", 0, videoError(http.StatusConflict, "Video account unavailable")
	}
	return target.key, target.keyIndex, nil
}

// Bind every reference atomically before the first upload. No subsequent
// attempt may switch the channel, key, Files endpoint or project.
func BindVideoRequest(ctx context.Context, c *gin.Context, info *relaycommon.RelayInfo, endpoint string, header http.Header, body []byte) ([]byte, *types.NewAPIError) {
	plan := videoRequest(c)
	target := videoTarget{channel: info.ChannelId, keyIndex: info.ChannelMultiKeyIndex, key: info.ApiKey, endpoint: endpoint,
		project: header.Get("OpenAI-Project"), organization: header.Get("OpenAI-Organization")}
	if target.key == "" || header.Get("Authorization") != "Bearer "+target.key {
		return nil, videoError(http.StatusBadRequest, "Video requires the selected channel credential")
	}
	client, err := GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
	if err != nil {
		return nil, videoError(http.StatusBadGateway, "Video upstream unavailable")
	}
	filesClient := *client
	filesClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	videos.Lock()
	for _, id := range plan.files {
		f := videos.files[id]
		if !f.available(plan.owner) || (f.target.channel != 0 && f.target != target) {
			videos.Unlock()
			return nil, videoError(http.StatusConflict, "Video account unavailable")
		}
	}
	for _, id := range plan.files {
		videos.files[id].target = target
	}
	videos.Unlock()
	remote := make(map[string]string, len(plan.files))
	var replacements []string
	for _, id := range plan.files {
		upstream := ensureVideoUploaded(ctx, plan.owner, id, target, &filesClient)
		if ctx.Err() != nil {
			return nil, videoError(http.StatusRequestTimeout, "Video request cancelled")
		}
		if upstream == "" {
			return nil, videoError(http.StatusBadGateway, "Video upload failed")
		}
		remote[id] = upstream
		replacements = append(replacements, upstream, id)
	}
	// A delete or expiry can race another file's upload.
	videos.Lock()
	for _, id := range plan.files {
		if !videos.files[id].available(plan.owner) {
			videos.Unlock()
			return nil, videoError(http.StatusNotFound, "Video file not found")
		}
	}
	videos.Unlock()
	plan.redact = strings.NewReplacer(replacements...)
	if len(plan.references) == 0 {
		return body, nil
	}
	// Splice just the quoted string tokens, retaining whitespace, unknown
	// extensions, numeric precision and explicit zeros in passthrough mode.
	var out bytes.Buffer
	offset := 0
	for _, ref := range plan.references {
		if ref.Index < offset || ref.Index+len(ref.Raw) > len(body) || string(body[ref.Index:ref.Index+len(ref.Raw)]) != ref.Raw {
			return nil, videoError(http.StatusBadRequest, "Invalid video reference")
		}
		out.Write(body[offset:ref.Index])
		out.WriteByte('"')
		out.WriteString(remote[ref.Str])
		out.WriteByte('"')
		offset = ref.Index + len(ref.Raw)
	}
	out.Write(body[offset:])
	return out.Bytes(), nil
}

// Restore gateway IDs before handing the reply to clients, error handlers or
// plugins. Never store upstream errors, filenames or file contents in a turn.
func VideoResponse(c *gin.Context, data []byte) []byte {
	plan := videoRequest(c)
	if plan == nil || plan.redact == nil {
		return data
	}
	return []byte(plan.redact.Replace(string(data)))
}

func RememberVideoResponse(c *gin.Context, id string) {
	plan := videoRequest(c)
	if plan == nil || id == "" || len(id) > 256 {
		return
	}
	videos.Lock()
	defer videos.Unlock()
	if _, exists := videos.turns[id]; exists || len(videos.turns) >= 16384 {
		return
	}
	id = strings.Clone(id)
	videos.turns[id] = plan.videoTurn
	// Keep a tombstone after removal so a stale follow-up cannot
	// immediately fall through to an unrelated account.
	time.AfterFunc(2*videoLifetime, func() {
		videos.Lock()
		delete(videos.turns, id)
		videos.Unlock()
	})
}
