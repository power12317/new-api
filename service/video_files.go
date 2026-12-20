package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
)

const videoLifetime = 15 * time.Minute

type VideoFile struct {
	ID        string `json:"id"`
	Object    string `json:"object"`
	Filename  string `json:"filename"`
	Purpose   string `json:"purpose"`
	Bytes     int    `json:"bytes"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at"`
	Status    string `json:"status"`
}

type videoOwner struct {
	user, token int
	key         [32]byte
}

func videoIdentity(c *gin.Context) videoOwner {
	return videoOwner{
		user:  common.GetContextKeyInt(c, constant.ContextKeyUserId),
		token: common.GetContextKeyInt(c, constant.ContextKeyTokenId),
		key:   sha256.Sum256([]byte(common.GetContextKeyString(c, constant.ContextKeyTokenKey))),
	}
}

type videoTarget struct {
	channel, keyIndex                    int
	endpoint, key, project, organization string
}

type stagedVideo struct {
	VideoFile
	owner     videoOwner
	data      []byte
	expiry    *time.Timer
	target    videoTarget
	client    *http.Client
	remoteID  string
	uploading chan struct{}
	cancel    context.CancelFunc
}

// No request or Gin context survives a call. The catalog lock protects bindings
// as well as capacity accounting, and is never held during upstream I/O.
var videos = struct {
	sync.Mutex
	files map[string]*stagedVideo
	turns map[string]videoTurn
}{files: make(map[string]*stagedVideo), turns: make(map[string]videoTurn)}

func StageVideoFile(c *gin.Context, name string, data []byte) (VideoFile, bool) {
	owner := videoIdentity(c)
	videos.Lock()
	defer videos.Unlock()
	if owner.user <= 0 || owner.token <= 0 || len(videos.files) >= 256 {
		return VideoFile{}, false
	}
	total, userBytes, count := len(data), len(data), 1
	for _, f := range videos.files {
		total += f.Bytes
		if f.owner.user == owner.user {
			userBytes += f.Bytes
			count++
		}
	}
	if total > 256<<20 || userBytes > 64<<20 || count > 16 {
		return VideoFile{}, false
	}
	now := time.Now()
	file := VideoFile{ID: "file-" + rand.Text(), Object: "file", Filename: name, Purpose: "user_data",
		Bytes: len(data), CreatedAt: now.Unix(), ExpiresAt: now.Add(videoLifetime).Unix(), Status: "processed"}
	f := &stagedVideo{VideoFile: file, owner: owner, data: data}
	videos.files[file.ID] = f
	f.expiry = time.AfterFunc(videoLifetime, func() { removeVideo(owner, file.ID) })
	return file, true
}

func (f *stagedVideo) available(owner videoOwner) bool {
	return f != nil && f.owner == owner && time.Now().Unix() < f.ExpiresAt
}

func ListVideoFiles(c *gin.Context) []VideoFile {
	owner := videoIdentity(c)
	videos.Lock()
	defer videos.Unlock()
	files := make([]VideoFile, 0)
	for _, f := range videos.files {
		if f.available(owner) {
			files = append(files, f.VideoFile)
		}
	}
	return files
}

func LookupVideoFile(c *gin.Context, id string) (VideoFile, []byte, bool) {
	videos.Lock()
	defer videos.Unlock()
	f := videos.files[id]
	if !f.available(videoIdentity(c)) {
		return VideoFile{}, nil, false
	}
	return f.VideoFile, f.data, true
}

func DeleteVideoFile(c *gin.Context, id string) bool {
	return removeVideo(videoIdentity(c), id)
}

func removeVideo(owner videoOwner, id string) bool {
	videos.Lock()
	f := videos.files[id]
	if f == nil || f.owner != owner {
		videos.Unlock()
		return false
	}
	delete(videos.files, id)
	f.expiry.Stop()
	if f.cancel != nil {
		f.cancel()
	}
	available := f.available(owner)
	remoteID := f.remoteID
	videos.Unlock()
	if remoteID != "" {
		f.target.delete(f.client, remoteID)
	}
	return available
}

func (target videoTarget) authorize(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+target.key)
	if target.project != "" {
		req.Header.Set("OpenAI-Project", target.project)
	}
	if target.organization != "" {
		req.Header.Set("OpenAI-Organization", target.organization)
	}
}

func (target videoTarget) delete(client *http.Client, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target.endpoint+"/"+id, nil)
	if err != nil {
		return
	}
	target.authorize(req)
	if resp, err := client.Do(req); err == nil {
		resp.Body.Close()
	}
}

func (target videoTarget) upload(ctx context.Context, client *http.Client, data []byte) string {
	// Stream the immutable file between the multipart headers and boundary
	// without allocating another copy or disclosing the user's local filename.
	var envelope bytes.Buffer
	writer := multipart.NewWriter(&envelope)
	if writer.WriteField("purpose", "user_data") != nil {
		return ""
	}
	_, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {multipart.FileContentDisposition("file", "video.mp4")},
		"Content-Type":        {"video/mp4"},
	})
	prefix := envelope.Len()
	if err != nil || writer.Close() != nil {
		return ""
	}
	body := io.MultiReader(bytes.NewReader(envelope.Bytes()[:prefix]), bytes.NewReader(data), bytes.NewReader(envelope.Bytes()[prefix:]))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.endpoint, body)
	if err != nil {
		return ""
	}
	req.ContentLength = int64(envelope.Len() + len(data))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	target.authorize(req)
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var reply struct {
		ID string `json:"id"`
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit || resp.StatusCode/100 != 2 || common.Unmarshal(raw, &reply) != nil || len(reply.ID) <= 5 || len(reply.ID) > 256 {
		return ""
	}
	if !strings.HasPrefix(reply.ID, "file-") && !strings.HasPrefix(reply.ID, "file_") {
		return ""
	}
	for _, ch := range reply.ID {
		if !(ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-_", ch)) {
			return ""
		}
	}
	return reply.ID
}

// Only the first request uploads. Concurrent requests may wait for that same
// account, but a failed or ambiguous upload never moves to another account.
func ensureVideoUploaded(ctx context.Context, owner videoOwner, id string, target videoTarget, client *http.Client) string {
	videos.Lock()
	f := videos.files[id]
	if !f.available(owner) || f.target != target || ctx.Err() != nil {
		videos.Unlock()
		return ""
	}
	if ready := f.uploading; ready != nil {
		videos.Unlock()
		select {
		case <-ctx.Done():
			return ""
		case <-ready:
		}
		videos.Lock()
		defer videos.Unlock()
		if videos.files[id] != f || !f.available(owner) {
			return ""
		}
		return f.remoteID
	}
	if f.remoteID != "" {
		videos.Unlock()
		return f.remoteID
	}
	uploadCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	f.uploading, f.cancel = make(chan struct{}), cancel
	videos.Unlock()

	remote := target.upload(uploadCtx, client, f.data)
	cancel()
	videos.Lock()
	close(f.uploading)
	f.uploading, f.cancel = nil, nil
	if videos.files[id] != f || !f.available(owner) {
		videos.Unlock()
		if remote != "" {
			target.delete(client, remote)
		}
		return ""
	}
	f.remoteID, f.client = remote, client
	videos.Unlock()
	return remote
}
