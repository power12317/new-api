package router

import (
	"encoding/binary"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const sampleMP4 = "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp42" +
	"\x00\x00\x00\x2cmoov\x00\x00\x00\x24trak\x00\x00\x00\x1cmdia" +
	"\x00\x00\x00\x14hdlr\x00\x00\x00\x00\x00\x00\x00\x00vide\x00\x00\x00\x0cmdatdata"
const hostedVideoBody = `{ "model":"` + relayTestModel + `", "tools":[{"type":"video_read","execution":"server"}], "input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"%s"},{"type":"input_text","text":"inspect this clip"}]}] }`
const videoReply = `{"id":"%s","object":"response","status":"completed","model":"` + relayTestModel + `","output":[{"type":"video_read_call","execution":"server","file_id":"file-remote123"}],"usage":{"input_tokens":1000,"output_tokens":2000,"total_tokens":3000}}`

func (h *relayHarness) videoRequest(t *testing.T, method, path, token, data string, want int) string {
	t.Helper()
	req, err := http.NewRequest(method, h.gateway.URL+path, strings.NewReader(data))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, "%s", body)
	return string(body)
}

func (h *relayHarness) stageVideo(t *testing.T) string {
	t.Helper()
	contentType, body := multipartRequest(t, map[string]string{"purpose": "user_data"}, formFile{"file", "private.mp4", "video/mp4", []byte(sampleMP4)})
	out := h.send(t, "/v1/files", contentType, body)
	require.Equal(t, http.StatusOK, out.status, out.body)
	require.Zero(t, out.quota)
	id := gjson.Get(out.body, "id").String()
	require.True(t, strings.HasPrefix(id, "file-"))
	assert.Equal(t, int64(900), gjson.Get(out.body, "expires_at").Int()-gjson.Get(out.body, "created_at").Int())
	return id
}

func TestVideoMP4FileTypes(t *testing.T) {
	h := newRelayHarness(t)
	tracks := sampleMP4[24:]
	const minor = "\x00\x00\x02\x00"
	const extended = "\x00\x00\x00\x01ftyp"
	longBrands := "test" + minor + strings.Repeat("test", 125) + "iso9"
	type fileCase struct {
		name, data string
		want       int
	}
	cases := []fileCase{
		{"compatible only", "\x00\x00\x00\x18ftyptest" + minor + "abcdiso4" + tracks, 200},
		{"extended size", extended + string(binary.BigEndian.AppendUint64(nil, 28)) + "test" + minor + "dash" + tracks, 200},
		{"brand beyond MIME sniff window", string(binary.BigEndian.AppendUint32(nil, uint32(8+len(longBrands)))) + "ftyp" + longBrands + tracks, 200},
		{"media extends to EOF", sampleMP4[:len(sampleMP4)-12] + "\x00\x00\x00\x00mdatdata", 200},
		{"file type consumes all remaining data", "\x00\x00\x00\x00" + sampleMP4[4:], 400},
		{"duplicate file type", sampleMP4[:24] + sampleMP4, 400},
		{"too many top level boxes", sampleMP4[:24] + strings.Repeat("\x00\x00\x00\x08free", 4094) + tracks, 400},
		{"minor version is not a brand", "\x00\x00\x00\x10ftyptestisom" + tracks, 400},
		{"unknown mp4 prefix", "\x00\x00\x00\x10ftypmp49" + minor + tracks, 400},
		{"misaligned brands", "\x00\x00\x00\x11ftypisom" + minor + "a" + tracks, 400},
		{"truncated extended header", extended + "short", 400},
		{"undersized extended box", extended + string(binary.BigEndian.AppendUint64(nil, 12)) + tracks, 400},
		{"oversized extended box", extended + string(binary.BigEndian.AppendUint64(nil, ^uint64(0))) + tracks, 400},
		{"no minor version", "\x00\x00\x00\x0cftypiso3" + tracks, 400},
		{"invalid box type", sampleMP4[:24] + "\x00\x00\x00\x08bad\x00" + tracks, 400},
		{"missing media", sampleMP4[:len(sampleMP4)-12], 400},
	}
	// No compatible brands: only the major brand can qualify.
	for _, brand := range []string{"isom", "iso2", "iso3", "iso4", "iso5", "iso6", "iso7", "iso8", "iso9", "mp41", "mp42", "avc1", "M4V ", "dash"} {
		cases = append(cases, fileCase{brand, "\x00\x00\x00\x10ftyp" + brand + minor + tracks, 200})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ct, body := multipartRequest(t, map[string]string{"purpose": "user_data"}, formFile{"file", "clip.mp4", "video/mp4", []byte(tc.data)})
			out := h.send(t, "/v1/files", ct, body)
			require.Equal(t, tc.want, out.status, out.body)
			if tc.want == http.StatusOK {
				path := "/v1/files/" + gjson.Get(out.body, "id").Str
				assert.Equal(t, tc.data, h.videoRequest(t, "GET", path+"/content", relayTestToken, "", http.StatusOK))
				h.videoRequest(t, "DELETE", path, relayTestToken, "", http.StatusOK)
			}
		})
	}
	assert.Empty(t, h.upstream.captured())
}

func TestVideoFilesIsolationAndValidation(t *testing.T) {
	h := newRelayHarness(t)
	for _, tc := range []struct{ purpose, filename, data string }{
		{"assistants", "clip.mp4", sampleMP4}, {"user_data", "clip.mp4", "not-video"}, {"user_data", "clip.txt", sampleMP4},
		{"user_data", "clip.mp4", strings.Replace(sampleMP4, "vide", "soun", 1)}, {"user_data", "clip.mp4", sampleMP4[:24]},
	} {
		ct, body := multipartRequest(t, map[string]string{"purpose": tc.purpose}, formFile{"file", tc.filename, "video/mp4", []byte(tc.data)})
		assert.Equal(t, 400, h.send(t, "/v1/files", ct, body).status)
	}
	id := h.stageVideo(t)
	path := "/v1/files/" + id
	info := h.videoRequest(t, "GET", path, relayTestToken, "", 200)
	assert.Equal(t, "private.mp4", gjson.Get(info, "filename").String())
	assert.Equal(t, sampleMP4, h.videoRequest(t, "GET", path+"/content", relayTestToken, "", 200))
	assert.Contains(t, h.videoRequest(t, "GET", "/v1/files", relayTestToken, "", 200), id)
	other := model.Token{UserId: h.userID, Key: "othervideotoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000000, Group: "default"}
	require.NoError(t, model.DB.Create(&other).Error)
	assert.NotContains(t, h.videoRequest(t, "GET", "/v1/files", other.Key, "", 200), id)
	h.videoRequest(t, "GET", path, other.Key, "", 404)
	h.videoRequest(t, "GET", path+"/content", other.Key, "", 404)
	h.videoRequest(t, "DELETE", path, other.Key, "", 404)
	h.videoRequest(t, "POST", "/v1/responses", other.Key, fmt.Sprintf(hostedVideoBody, id), 404)
	duplicate := strings.Replace(fmt.Sprintf(hostedVideoBody, id), `"file_id":`, `"file_id":"file-ambiguous","file_id":`, 1)
	h.videoRequest(t, "POST", "/v1/responses", relayTestToken, duplicate, 400)
	h.videoRequest(t, "DELETE", path, relayTestToken, "", 200)
	h.videoRequest(t, "GET", path, relayTestToken, "", 404)
	h.videoRequest(t, "POST", "/v1/responses", relayTestToken, fmt.Sprintf(hostedVideoBody, id), 404)
	h.waitIdle(t)
	assert.Empty(t, h.upstream.captured())
}

func TestVideoResponsesRoundTrip(t *testing.T) {
	for _, pass := range []bool{false, true} {
		t.Run(fmt.Sprintf("passthrough=%t", pass), func(t *testing.T) {
			h := newRelayHarness(t)
			channel := h.newChannel(constant.ChannelTypeOpenAI, "key-one\nkey-two")
			channel.ChannelInfo = model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}
			channel.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: pass})
			h.install(t, channel)
			id := h.stageVideo(t)
			require.Empty(t, h.upstream.captured())
			firstID, secondID := "resp_first_"+id, "resp_second_"+id
			h.upstream.respond = func(w http.ResponseWriter, attempt int, request capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case request.URL == "/v1/files":
					_, _ = io.WriteString(w, `{"id":"file-remote123"}`)
				case request.Method == "DELETE":
					_, _ = io.WriteString(w, `{"deleted":true}`)
				case gjson.Get(request.Body, "stream").Bool():
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", fmt.Sprintf(videoReply, secondID))
				default:
					_, _ = io.WriteString(w, fmt.Sprintf(videoReply, firstID))
				}
			}
			body := fmt.Sprintf(hostedVideoBody, id)
			if pass {
				body = strings.Replace(body, `"tools"`, `"extension": [false, 9007199254740993, 0.0], "tools"`, 1)
			}
			out := h.post(t, "/v1/responses", body)
			require.Equal(t, 200, out.status, out.body)
			assert.NotContains(t, out.body, "file-remote123")
			assert.Equal(t, id, gjson.Get(out.body, "output.0.file_id").String())
			assert.Equal(t, 1000, out.log.PromptTokens)
			assert.Equal(t, 2000, out.log.CompletionTokens)
			assert.Positive(t, out.quota)
			requests := h.upstream.captured()
			require.Len(t, requests, 2)
			require.Equal(t, "/v1/files", requests[0].URL)
			assert.Empty(t, requests[0].Header.Get("X-Client-Trace"))
			_, parameters, err := mime.ParseMediaType(requests[0].Header.Get("Content-Type"))
			require.NoError(t, err)
			reader := multipart.NewReader(strings.NewReader(requests[0].Body), parameters["boundary"])
			form, err := reader.ReadForm(1024)
			require.NoError(t, err)
			defer form.RemoveAll()
			assert.Equal(t, []string{"user_data"}, form.Value["purpose"])
			require.Len(t, form.File["file"], 1)
			video, err := form.File["file"][0].Open()
			require.NoError(t, err)
			defer video.Close()
			content, err := io.ReadAll(video)
			require.NoError(t, err)
			assert.Equal(t, sampleMP4, string(content))
			assert.NotContains(t, requests[0].Body, "private.mp4")
			require.Equal(t, "/v1/responses", requests[1].URL)
			assert.Equal(t, "identity", requests[1].Header.Get("Accept-Encoding"))
			assert.Equal(t, "file-remote123", gjson.Get(requests[1].Body, "input.0.content.0.file_id").String())
			if pass {
				assert.Equal(t, strings.Replace(body, id, "file-remote123", 1), requests[1].Body)
			}
			// A higher priority competing channel must not take the next turn.
			other := h.newChannel(constant.ChannelTypeOpenAI, "other-key")
			other.Priority = common.GetPointer(int64(10))
			require.NoError(t, other.Insert())
			model.InitChannelCache()
			follow := fmt.Sprintf(`{"model":"%s","previous_response_id":"%s","input":"more","stream":true}`, relayTestModel, firstID)
			otherToken := model.Token{UserId: h.userID, Key: "videopeer", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000000, Group: "default"}
			require.NoError(t, model.DB.Create(&otherToken).Error)
			h.videoRequest(t, "POST", "/v1/responses", otherToken.Key, follow, 404)
			stream := h.post(t, "/v1/responses", follow)
			require.Equal(t, 200, stream.status, stream.body)
			assert.Contains(t, stream.body, secondID)
			assert.NotContains(t, stream.body, "file-remote123")
			assert.Equal(t, out.quota, stream.quota)
			assert.Equal(t, "identity", h.upstream.captured()[2].Header.Get("Accept-Encoding"))
			assert.Equal(t, 200, h.post(t, "/v1/responses", body).status)
			require.NoError(t, model.DB.Model(channel).Update("key", "changed-1\nchanged-2").Error)
			model.InitChannelCache()
			rotated := h.post(t, "/v1/responses", body)
			assert.Equal(t, http.StatusConflict, rotated.status)
			assert.Zero(t, rotated.quota)
			h.videoRequest(t, "DELETE", "/v1/files/"+id, relayTestToken, "", 200)
			h.videoRequest(t, "POST", "/v1/responses", relayTestToken, follow, 404)
			requests = h.upstream.captured()
			require.Len(t, requests, 5)
			assert.Equal(t, "DELETE", requests[4].Method)
			assert.Equal(t, "/v1/files/file-remote123", requests[4].URL)
			selected := requests[0].Header.Get("Authorization")
			assert.Contains(t, []string{"Bearer key-one", "Bearer key-two"}, selected)
			for _, req := range requests {
				assert.Equal(t, selected, req.Header.Get("Authorization"))
			}
		})
	}
}

func TestVideoUploadAndInferenceErrors(t *testing.T) {
	settings := operation_setting.GetQuotaSetting()
	previous := settings.TrustQuotaUSD
	settings.TrustQuotaUSD = 0
	t.Cleanup(func() { settings.TrustQuotaUSD = previous })
	for _, stage := range []string{"upload", "inference", "history"} {
		t.Run(stage, func(t *testing.T) {
			h := newRelayHarness(t)
			h.install(t, h.newChannel(constant.ChannelTypeOpenAI, "key-one"))
			h.upstream.respond = func(w http.ResponseWriter, _ int, req capturedRequest) {
				if stage != "upload" && req.URL == "/v1/files" {
					_, _ = io.WriteString(w, `{"id":"file-remote123"}`)
					return
				}
				if stage == "history" {
					w.WriteHeader(409)
					_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"Video requires the complete conversation history without previous_response_id"}}`)
					return
				}
				w.WriteHeader(503)
				_, _ = io.WriteString(w, `{"error":{"message":"file-remote123 secret diagnostic"}}`)
			}
			id := h.stageVideo(t)
			out := h.post(t, "/v1/responses", fmt.Sprintf(hostedVideoBody, id))
			if stage == "history" {
				require.Equal(t, http.StatusConflict, out.status)
				assert.Equal(t, "Video requires the complete conversation history without previous_response_id", gjson.Get(out.body, "error.message").Str)
			} else {
				require.GreaterOrEqual(t, out.status, 500, out.body)
			}
			assert.NotContains(t, out.body, "secret diagnostic")
			assert.NotContains(t, out.body, "file-remote123")
			assert.Zero(t, out.quota)
			assert.Zero(t, out.log.Quota)
			want := 1
			if stage != "upload" {
				want = 2
			}
			assert.Len(t, h.upstream.captured(), want)
			h.videoRequest(t, "DELETE", "/v1/files/"+id, relayTestToken, "", 200)
		})
	}
}

func TestVideoClientExecution(t *testing.T) {
	h := newRelayHarness(t)
	h.install(t, h.newChannel(constant.ChannelTypeOpenAI, "key-one"))
	h.upstream.respond = respondWith(200, "application/json", fmt.Sprintf(videoReply, "resp_client"))
	body := `{"model":"` + relayTestModel + `","tools":[{"type":"video_read","execution":"client"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"client","video_id":"private-video"}]},{"type":"video_read_call_output","execution":"client","call_id":"read-1","output":{"frames":[{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,AQID"}],"audio":{"start_seconds":0,"audio_url":"data:audio/wav;base64,AQID"}}}]}`
	out := h.post(t, "/v1/responses", body)
	require.Equal(t, 200, out.status, out.body)
	requests := h.upstream.captured()
	require.Len(t, requests, 1)
	assert.JSONEq(t, body, requests[0].Body)
	assert.Equal(t, "identity", requests[0].Header.Get("Accept-Encoding"))
}

func TestVideoWebSocket(t *testing.T) {
	for _, cancelUpload := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancelUpload=%t", cancelUpload), func(t *testing.T) {
			h := newRelayHarness(t)
			settings := operation_setting.GetQuotaSetting()
			previous := settings.TrustQuotaUSD
			settings.TrustQuotaUSD = 0
			t.Cleanup(func() { settings.TrustQuotaUSD = previous })
			id := h.stageVideo(t)
			started := make(chan struct{})
			stopped := make(chan struct{})
			h.upstream.respond = respondWith(200, "application/json", `{"id":"file-remote123"}`)
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer video-key", r.Header.Get("Authorization"))
				if !websocket.IsWebSocketUpgrade(r) {
					if cancelUpload && r.Method == "POST" {
						_, _ = io.Copy(io.Discard, r.Body)
						close(started)
						select {
						case <-r.Context().Done():
						case <-time.After(5 * time.Second):
							t.Error("upstream upload was not cancelled")
						}
						close(stopped)
						return
					}
					h.upstream.Config.Handler.ServeHTTP(w, r)
					return
				}
				if cancelUpload {
					t.Error("cancelled upload initiated a model call")
					w.WriteHeader(400)
					return
				}
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if !assert.NoError(t, err) {
					return
				}
				defer ws.Close()
				_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
				_, raw, err := ws.ReadMessage()
				if !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, "response.create", gjson.GetBytes(raw, "type").String())
				assert.Equal(t, "file-remote123", gjson.GetBytes(raw, "input.0.content.0.file_id").String())
				assert.Equal(t, "server", gjson.GetBytes(raw, "tools.0.execution").String())
				first := "resp_ws_" + id
				reply := fmt.Sprintf(`{"type":"response.completed","response":%s}`, fmt.Sprintf(videoReply, first))
				if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(reply))) {
					return
				}
				_, raw, err = ws.ReadMessage()
				if !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, first, gjson.GetBytes(raw, "previous_response_id").String())
				_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active-clip"}}`))
				_, raw, err = ws.ReadMessage()
				if !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, "response.cancel", gjson.GetBytes(raw, "type").String())
				_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancelled","response":{"id":"active-clip","status":"cancelled","usage":{"input_tokens":100,"output_tokens":50,"total_tokens":150}}}`))
				_, _, _ = ws.ReadMessage()
			}))
			defer remote.Close()
			channel := h.newChannel(constant.ChannelTypeOpenAI, "video-key")
			channel.BaseURL = &remote.URL
			channel.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true, PassThroughBodyEnabled: true})
			h.install(t, channel)
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.gateway.URL, "http")+"/v1/responses", http.Header{"Authorization": {"Bearer " + relayTestToken}})
			require.NoError(t, err)
			defer ws.Close()
			require.NoError(t, ws.SetReadDeadline(time.Now().Add(10*time.Second)))
			first := fmt.Sprintf(`{"type":"response.create","response":%s}`, fmt.Sprintf(hostedVideoBody, id))
			require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(first)))
			if cancelUpload {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("upload missing")
				}
				require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel"}`)))
				_, raw, err := ws.ReadMessage()
				require.NoError(t, err)
				assert.Equal(t, "error", gjson.GetBytes(raw, "type").String())
				select {
				case <-stopped:
				case <-time.After(5 * time.Second):
					t.Fatal("pending upload not released")
				}
			} else {
				_, raw, err := ws.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, "response.completed", gjson.GetBytes(raw, "type").String(), string(raw))
				assert.Equal(t, id, gjson.GetBytes(raw, "response.output.0.file_id").String())
				next := fmt.Sprintf(`{"type":"response.create","model":"%s","input":"next","previous_response_id":"resp_ws_%s"}`, relayTestModel, id)
				require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(next)))
				_, raw, err = ws.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, "response.created", gjson.GetBytes(raw, "type").String(), string(raw))
				require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"active-clip"}`)))
				_, raw, err = ws.ReadMessage()
				require.NoError(t, err)
				assert.Equal(t, "response.cancelled", gjson.GetBytes(raw, "type").String())
				assert.Len(t, h.upstream.captured(), 1)
			}
			ws.Close()
			h.waitIdle(t)
			h.videoRequest(t, "DELETE", "/v1/files/"+id, relayTestToken, "", 200)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id ASC").Find(&logs).Error)
			var token model.Token
			require.NoError(t, model.DB.First(&token, h.tokenID).Error)
			if cancelUpload {
				assert.Empty(t, logs)
				assert.Equal(t, 100_000_000, token.RemainQuota)
			} else {
				require.Len(t, logs, 2)
				assert.Equal(t, 1000, logs[0].PromptTokens)
				assert.Equal(t, 50, logs[1].CompletionTokens)
				assert.Equal(t, logs[0].Quota+logs[1].Quota, 100_000_000-token.RemainQuota)
			}
		})
	}
}

func TestVideoExpiryAndCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Set("id", 9001)
		c.Set("token_id", 1234)
		c.Set("token_key", "expiry-test")
		file, ok := service.StageVideoFile(c, "test.mp4", []byte(sampleMP4))
		require.True(t, ok)
		c.Set("id", 9002)
		_, _, ok = service.LookupVideoFile(c, file.ID)
		require.False(t, ok)
		c.Set("id", 9001)
		for range 15 {
			_, ok = service.StageVideoFile(c, "test.mp4", []byte(sampleMP4))
			require.True(t, ok)
		}
		_, ok = service.StageVideoFile(c, "test.mp4", []byte(sampleMP4))
		assert.False(t, ok)
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		assert.Empty(t, service.ListVideoFiles(c))
		apiErr := service.PlanVideoRequest(c, []byte(fmt.Sprintf(hostedVideoBody, file.ID)))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
	})
}

func TestVideoNativeRouteAndRepeatedReferences(t *testing.T) {
	h := newRelayHarness(t)
	channel := h.newChannel(constant.ChannelTypeAdvancedCustom, "native-video")
	channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{
		{IncomingPath: "/v1/responses", UpstreamPath: "/provider/v1/responses"},
	}}})
	h.install(t, channel)
	id := h.stageVideo(t)
	h.upstream.respond = func(w http.ResponseWriter, _ int, req capturedRequest) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL == "/provider/v1/files" {
			_, _ = io.WriteString(w, `{"id":"file-remote123"}`)
			return
		}
		w.Header().Set("X-File", "file-remote123")
		_, _ = io.WriteString(w, fmt.Sprintf(videoReply, "resp_native_"+id))
	}
	ref := fmt.Sprintf(`{"type":"input_video_reference","execution":"server","file_id":%q}`, id)
	body := fmt.Sprintf(`{"model":%q,"input":[{"role":"user","content":[%s,%s,{"type":"input_text","text":%q}]}]}`, relayTestModel, ref, ref, id)
	out := h.post(t, "/v1/responses", body)
	require.Equal(t, 200, out.status, out.body)
	assert.Equal(t, id, out.header.Get("X-File"))
	requests := h.upstream.captured()
	require.Len(t, requests, 2)
	assert.Equal(t, "/provider/v1/files", requests[0].URL)
	assert.Equal(t, "/provider/v1/responses", requests[1].URL)
	assert.Equal(t, 2, strings.Count(requests[1].Body, "file-remote123"))
	assert.Equal(t, id, gjson.Get(requests[1].Body, "input.0.content.2.text").String())
	h.videoRequest(t, "DELETE", "/v1/files/"+id, relayTestToken, "", 200)
}
