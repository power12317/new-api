package controller

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel/advancedcustom"
	"github.com/QuantumNous/new-api/relay/channel/codex"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
)

const catalogVia = "1.1 new-api-catalog"
const officialCodexURL = "https://raw.githubusercontent.com/openai/codex/main/codex-rs/models-manager/models.json"

type codexSource struct {
	channel  *model.Channel
	settings dto.ChannelSettings
	other    dto.ChannelOtherSettings
	aliases  map[string]string
	names    []string
	request  *http.Request
}

// Retain the authorized pairs. A model allowed on another channel is not a
// reason to read its metadata here, even when the credentials share a host.
func codexSources(ctx context.Context, names, groups []string, version string) ([]codexSource, error) {
	if len(names) == 0 || len(groups) == 0 {
		return nil, nil
	}
	policy, err := model.LoadModelChannelPolicy(ctx)
	if err != nil {
		return nil, err
	}
	connections, err := model.GetModelConnections()
	if err != nil {
		return nil, err
	}
	visible := make(map[string]bool, len(names))
	for _, name := range names {
		visible[name] = true
	}
	allowed := make(map[int][]string)
	var ids []int
	for _, conn := range connections {
		if !visible[conn.Model] || !slices.Contains(groups, conn.Group) || policy.Blocks(conn.ChannelId, conn.Model) {
			continue
		}
		// GetModelConnections is ordered by model, then channel. Auto groups
		// may enable the same pair more than once.
		list := allowed[conn.ChannelId]
		if len(list) == 0 {
			ids = append(ids, conn.ChannelId)
		} else if list[len(list)-1] == conn.Model {
			continue
		}
		allowed[conn.ChannelId] = append(list, conn.Model)
	}
	var sources []codexSource
	for batch := range slices.Chunk(ids, 500) {
		channels, err := model.GetChannelsByIds(batch)
		if err != nil {
			return nil, err
		}
		for _, ch := range channels {
			if ch.Status != common.ChannelStatusEnabled {
				continue
			}
			src := codexSource{channel: ch, names: allowed[ch.Id]}
			// GetSetting and GetOtherSettings can repair corrupt rows. Discovery
			// is read-only and must not change a channel or its polling cursor.
			if ch.Setting != nil && *ch.Setting != "" {
				_ = common.UnmarshalJsonStr(*ch.Setting, &src.settings)
			}
			if ch.OtherSettings != "" {
				_ = common.UnmarshalJsonStr(ch.OtherSettings, &src.other)
			}
			if preset := common.GetAdvancedCustomPreset(ch.Type); preset != nil {
				src.other.AdvancedCustom = preset
			}
			if ch.GetModelMapping() != "" {
				_ = common.UnmarshalJsonStr(ch.GetModelMapping(), &src.aliases)
			}
			src.request = src.modelRequest(version)
			sources = append(sources, src)
		}
	}
	slices.SortFunc(sources, func(a, b codexSource) int { return a.channel.Id - b.channel.Id })
	return sources, nil
}

// Match the name sent by PrepareResponsesRequest. The pass-through path
// reads the original body even though model mapping ran on the DTO copy.
func (s *codexSource) actualModel(name string) string {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || s.settings.PassThroughBodyEnabled {
		return name
	}
	if s.channel.Type == constant.ChannelTypeAdvancedCustom || s.channel.Type == constant.ChannelTypeTaskPlugin {
		if route, ok := s.other.AdvancedCustom.MatchPathForModel("/v1/responses", name); ok && route.PassThroughBodyEnabled {
			return name
		}
	}
	for range len(s.aliases) + 1 {
		base := reasoning.BaseModelName(name)
		next := s.aliases[name]
		if next == "" {
			next = s.aliases[base]
		}
		if next == "" || next == name {
			return base
		}
		name = next
	}
	return "" // invalid cyclic mapping
}

func (s *codexSource) modelRequest(version string) *http.Request {
	ch := s.channel
	base := strings.TrimRight(ch.GetBaseURL(), "/")
	if base == "" {
		base = constant.GetChannelBaseURL(ch.Type)
	}
	key := ch.Key
	if ch.ChannelInfo.IsMultiKey {
		key = ""
		for i, candidate := range ch.GetKeys() {
			status, ok := ch.ChannelInfo.MultiKeyStatusList[i]
			if (!ok || status == common.ChannelStatusEnabled) && strings.TrimSpace(candidate) != "" {
				key = candidate
				break
			}
		}
		if key == "" {
			return nil
		}
	}
	key = strings.TrimSpace(key)
	var endpoint string
	var headers http.Header
	var err error
	switch {
	case ch.Type == constant.ChannelTypeCodex:
		auth, parseErr := codex.ParseOAuthKey(key)
		if parseErr != nil || auth.AccessToken == "" || auth.AccountID == "" {
			return nil
		}
		endpoint = base + "/backend-api/codex/models"
		headers = GetAuthHeader(auth.AccessToken)
		headers.Set("ChatGPT-Account-Id", auth.AccountID)
		headers.Set("User-Agent", "codex-cli/"+version)
		err = applyFetchModelsHeaderOverrides(ch, auth.AccessToken, headers)
	case constant.IsAdvancedCustomChannel(ch.Type) || ch.Type == constant.ChannelTypeTaskPlugin:
		if ch.Type == constant.ChannelTypeTaskPlugin {
			plugin, ok := jsplugin.DefaultRegistry.Get(s.settings.TaskPluginKey)
			if !ok {
				return nil
			}
			s.other.AdvancedCustom = plugin.Meta.ChannelRelayConfig(plugin.ChannelConfigFor(s.other.PluginConfig), s.other.PluginRoutes)
			// Never trigger plugin sign-in, token exchange or a management mutation
			// on a client's GET. Static native discovery routes can be used directly.
			if _, credential := jsplugin.ParseCredential(key); credential || plugin.HasProviderHook("signRequest") || plugin.HasProviderHook("exchangeKey") {
				return nil
			}
		}
		info := &relaycommon.RelayInfo{RequestURLPath: dto.AdvancedCustomModelListPath, ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: ch.Type, ChannelBaseUrl: base, ApiKey: key, ChannelOtherSettings: s.other,
		}}
		endpoint, headers, err = (&advancedcustom.Adaptor{}).BuildModelListRequest(info)
		if err == nil {
			err = applyFetchModelsHeaderOverrides(ch, key, headers)
		}
	default:
		// Never send a structured provider credential as a bearer token.
		if strings.HasPrefix(key, "{") || strings.HasPrefix(key, "[") || strings.ContainsAny(key, "\r\n") {
			return nil
		}
		endpoint = channelModelListURL(ch.Type, base)
		switch ch.Type {
		case constant.ChannelTypeGemini, constant.ChannelTypeAzure:
			headers = make(http.Header)
			if ch.Type == constant.ChannelTypeGemini {
				headers.Set("x-goog-api-key", key)
			} else {
				headers.Set("api-key", key)
			}
			err = applyFetchModelsHeaderOverrides(ch, key, headers)
		default:
			headers, err = buildFetchModelsHeaders(ch, key)
			if err == nil && ch.Type == constant.ChannelTypeOpenAI && ch.OpenAIOrganization != nil && *ch.OpenAIOrganization != "" && headers.Get("OpenAI-Organization") == "" {
				headers.Set("OpenAI-Organization", *ch.OpenAIOrganization)
			}
		}
	}
	if err != nil {
		return nil
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil || req.URL.Host == "" || req.URL.User != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil
	}
	q := req.URL.Query()
	q.Set("client_version", version)
	req.URL.RawQuery = q.Encode()
	req.Header = headers
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Via", catalogVia)
	if host := headers.Get("Host"); host != "" {
		req.Host = host
	}
	return req
}

// The cache contains immutable per-source catalogs only. Hash the effective
// request (including auth, version and transport), not any caller identity.
type codexCatalogEntry struct {
	ready   chan struct{}
	expires time.Time
	models  codexIndex
	size    int
}

type codexCatalogCache struct {
	mu          sync.Mutex
	entries     map[[32]byte]*codexCatalogEntry
	bytes       int
	slots       chan struct{}
	officialURL string
}

var codexCatalogs = &codexCatalogCache{officialURL: officialCodexURL, slots: make(chan struct{}, 8)}

func (cache *codexCatalogCache) load(ctx context.Context, sources []codexSource, nested bool) map[int]codexIndex {
	// Zero denotes the public catalog. No channel URL, header or proxy is
	// ever used for this source. It cannot add a model to a user's list.
	public, _ := http.NewRequest(http.MethodGet, cache.officialURL, nil)
	pending := map[int]*codexCatalogEntry{}

	for i := -1; i < len(sources); i++ {
		id, req, settings := 0, public, dto.ChannelSettings{}
		if i >= 0 {
			src := &sources[i]
			id, req, settings = src.channel.Id, src.request, src.settings
		}
		if req == nil {
			continue
		}
		fingerprint, err := common.Marshal([]any{id, req.URL.String(), req.Header, settings})
		if err != nil {
			continue
		}
		key := sha256.Sum256(fingerprint)
		var entry *codexCatalogEntry
		// Check before waiting for a slot and again after acquiring it. A
		// concurrent client may already have started that same fetch.
		reserved := false
		for {
			cache.mu.Lock()
			entry = cache.entries[key]
			if entry != nil && (entry.expires.IsZero() || time.Now().Before(entry.expires)) {
				// A nested gateway discovery might point back at itself.
				// Never wait for a channel fetch that may be our caller.
				if !nested || id == 0 || !entry.expires.IsZero() {
					pending[id] = entry
				}
				cache.mu.Unlock()
				if reserved {
					<-cache.slots
				}
				break
			}
			if reserved {
				if cache.entries == nil {
					cache.entries = make(map[[32]byte]*codexCatalogEntry)
				}
				if entry != nil {
					cache.bytes -= entry.size
				}
				entry = &codexCatalogEntry{ready: make(chan struct{})}
				cache.entries[key] = entry
				cache.mu.Unlock()
				pending[id] = entry
				go cache.fetch(ctx, key, entry, req, settings, id == 0)
				break
			}
			cache.mu.Unlock()
			if ctx.Err() != nil {
				break
			}
			select {
			case cache.slots <- struct{}{}:
				reserved = true
			case <-ctx.Done():
			}
			if !reserved {
				break
			}
		}
	}
	result := make(map[int]codexIndex, len(pending))
	for id, entry := range pending {
		select {
		case <-entry.ready:
		case <-ctx.Done():
		}
		select {
		case <-entry.ready:
			result[id] = entry.models
		default:
		}
	}
	return result
}

func (cache *codexCatalogCache) fetch(ctx context.Context, key [32]byte, entry *codexCatalogEntry, req *http.Request, settings dto.ChannelSettings, public bool) {
	defer func() { <-cache.slots }()
	ttl := 30 * time.Second
	defer func() {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		entry.expires = time.Now().Add(ttl)
		close(entry.ready)
		if ctx.Err() != nil && len(entry.models) == 0 {
			delete(cache.entries, key)
			return
		}
		cache.bytes += entry.size
		for len(cache.entries) > 256 || cache.bytes > 32<<20 {
			var oldest [32]byte
			var expiry time.Time
			for k, e := range cache.entries {
				if !e.expires.IsZero() && (expiry.IsZero() || e.expires.Before(expiry)) {
					oldest, expiry = k, e.expires
				}
			}
			if expiry.IsZero() {
				break
			}
			cache.bytes -= cache.entries[oldest].size
			delete(cache.entries, oldest)
		}
	}()
	transport := http.DefaultTransport
	if !public {
		client, err := service.GetHttpClientWithProxySettings(settings.Proxy, settings)
		if err != nil {
			return
		}
		transport = client.Transport
	}
	// Do not follow redirects with channel-specific headers or use cookie jars.
	client := http.Client{Transport: transport, Timeout: 1500 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	const maxBody = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return
	}
	entry.models = parseCodexCatalog(raw)
	if len(entry.models) > 0 {
		entry.size = len(raw)
		ttl = 5 * time.Minute
	}
}
