package controller

import (
	"cmp"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

var videoUploadSlots = make(chan struct{}, 4)

func videoFileError(c *gin.Context, status int, message string) {
	c.Header("Cache-Control", "private, no-store")
	c.JSON(status, gin.H{"error": gin.H{"type": "invalid_request_error", "message": message}})
}

func UploadVideoFile(c *gin.Context) {
	select {
	case videoUploadSlots <- struct{}{}:
		defer func() { <-videoUploadSlots }()
	default:
		videoFileError(c, http.StatusTooManyRequests, "Video upload capacity reached")
		return
	}
	const maxFile = 32 << 20
	const maxBody = maxFile + 64<<10
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBody)
	reader, err := c.Request.MultipartReader()
	if err != nil {
		videoFileError(c, http.StatusBadRequest, "Expected multipart/form-data")
		return
	}
	var data []byte
	var filename, purpose string
	for {
		part, readErr := reader.NextPart()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			err = readErr
			break
		}
		switch {
		case part.FormName() == "purpose" && purpose == "" && part.FileName() == "":
			var value []byte
			value, err = io.ReadAll(io.LimitReader(part, 32))
			purpose = string(value)
			if err == nil && purpose != "user_data" {
				err = errors.New("invalid purpose")
			}
		case part.FormName() == "file" && filename == "" && part.FileName() != "":
			filename = filepath.Base(strings.ReplaceAll(part.FileName(), "\\", "/"))
			data, err = io.ReadAll(io.LimitReader(part, maxFile+1))
		default:
			err = errors.New("unexpected form field")
		}
		if err != nil || len(data) > maxFile {
			break
		}
	}
	var tooLarge *http.MaxBytesError
	if len(data) > maxFile || errors.As(err, &tooLarge) || c.Request.ContentLength > maxBody {
		videoFileError(c, http.StatusRequestEntityTooLarge, "Video file exceeds 32 MiB")
		return
	}
	if err != nil || purpose != "user_data" || len(filename) > 255 || !strings.EqualFold(filepath.Ext(filename), ".mp4") || !isMP4(data) {
		videoFileError(c, http.StatusBadRequest, "Expected one MP4 file and purpose=user_data")
		return
	}
	if c.Request.Context().Err() != nil {
		return
	}
	file, ok := service.StageVideoFile(c, filename, data)
	if !ok {
		videoFileError(c, http.StatusTooManyRequests, "Video storage capacity reached")
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, file)
}

// A zero size extends to the end of the containing box. Validate extended
// sizes before slicing, including on platforms where int is narrower.
func nextMP4Box(data []byte) (kind string, body, rest []byte) {
	if len(data) < 8 {
		return "", nil, nil
	}
	for _, b := range data[4:8] {
		if b < 0x20 || b > 0x7e {
			return "", nil, nil
		}
	}
	size, header := uint64(binary.BigEndian.Uint32(data)), 8
	switch size {
	case 0:
		size = uint64(len(data))
	case 1:
		if len(data) < 16 {
			return "", nil, nil
		}
		size, header = binary.BigEndian.Uint64(data[8:16]), 16
	}
	if size < uint64(header) || size > uint64(len(data)) {
		return "", nil, nil
	}
	return string(data[4:8]), data[header:size], data[size:]
}

// Match the major brand or any compatible brand accepted by CPA. The
// second four-byte field is a minor version, never a compatible brand.
func hasMP4Brand(ftyp []byte) bool {
	if len(ftyp) < 8 || len(ftyp)%4 != 0 {
		return false
	}
	for i := 0; i < len(ftyp); i += 4 {
		if i == 4 {
			continue
		}
		switch string(ftyp[i : i+4]) {
		case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "iso7", "iso8", "iso9", "mp41", "mp42", "avc1", "M4V ", "dash":
			return true
		}
	}
	return false
}

func isMP4(data []byte) bool {
	kind, ftyp, rest := nextMP4Box(data)
	if kind != "ftyp" || !hasMP4Brand(ftyp) {
		return false
	}
	var video, media bool
	for count := 1; len(rest) > 0; count++ {
		if count >= 4096 {
			return false
		}
		var payload []byte
		kind, payload, rest = nextMP4Box(rest)
		switch kind {
		case "", "ftyp":
			return false
		case "mdat":
			media = media || len(payload) > 0
		case "moov":
			video = video || hasVideoHandler(payload, "trak", "mdia", "hdlr")
		}
	}
	return video && media
}

// Follow only the fixed-depth track path, without decoding frames or
// allocating a box tree from untrusted data.
func hasVideoHandler(data []byte, path ...string) bool {
	for len(data) > 0 {
		kind, body, rest := nextMP4Box(data)
		if kind == "" {
			return false
		}
		data = rest
		if kind != path[0] {
			continue
		}
		if len(path) > 1 {
			if hasVideoHandler(body, path[1:]...) {
				return true
			}
		} else if len(body) >= 12 && string(body[8:12]) == "vide" {
			return true
		}
	}
	return false
}

func ListVideoFiles(c *gin.Context) {
	files := service.ListVideoFiles(c)
	if purpose := c.Query("purpose"); purpose != "" && purpose != "user_data" {
		files = files[:0]
	}
	slices.SortFunc(files, func(a, b service.VideoFile) int {
		return cmp.Or(cmp.Compare(b.CreatedAt, a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, gin.H{"object": "list", "data": files, "has_more": false})
}

func GetVideoFile(c *gin.Context) {
	file, _, ok := service.LookupVideoFile(c, "file-"+c.Param("id"))
	if !ok {
		videoFileError(c, http.StatusNotFound, "File not found")
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, file)
}

func GetVideoContent(c *gin.Context) {
	_, data, ok := service.LookupVideoFile(c, "file-"+c.Param("id"))
	if !ok {
		videoFileError(c, http.StatusNotFound, "File not found")
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Disposition", "attachment; filename=video.mp4")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, "video/mp4", data)
}

func DeleteVideoFile(c *gin.Context) {
	id := c.Param("id")
	if !service.DeleteVideoFile(c, id) {
		videoFileError(c, http.StatusNotFound, "File not found")
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, gin.H{"id": id, "object": "file", "deleted": true})
}
