package wopan

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"sync"
	"time"
)

// DefaultResumeTTL bounds how long a persisted Upload2CState is reused.
// The server keeps chunks keyed by uniqueId; how long it retains an
// unfinished task is undocumented, so after this TTL we start a fresh
// task instead of appending to a possibly-collected one.
const DefaultResumeTTL = 2 * time.Hour

// defaultChunkRetries mirrors the reference web client's maxChunkRetries
// plus one extra attempt; each retry only costs a single 8MB chunk thanks
// to server-side idempotency (re-sending a received partIndex returns
// code 0000).
const defaultChunkRetries = 3

type Upload2CState struct {
	// UniqueID identifies the server-side chunk task. It MUST be reused
	// across retries of the same file: the server assembles the file from
	// chunks sharing a uniqueId, and re-sending received partIndex values
	// with the same uniqueId is idempotent (verified 2026-12-16).
	//
	// All fields are private and guarded by mu: the caller may keep the
	// state across goroutines (task retries racing an in-flight upload),
	// and a bare map here caused fatal concurrent-map-write crashes.
	mu        sync.Mutex
	uniqueID  string
	batchNo   string
	done      map[int64]bool
	fileSize  int64
	updatedAt time.Time
}

// Reusable reports whether the state can still be used to resume an
// upload of a file with the given size. Safe on a nil receiver.
func (s *Upload2CState) Reusable(fileSize int64) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uniqueID != "" && s.fileSize == fileSize &&
		s.batchNo != "" && s.done != nil &&
		time.Since(s.updatedAt) < DefaultResumeTTL
}

// Reset clears the state so the next call starts a fresh server task.
// Safe on a nil receiver.
func (s *Upload2CState) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uniqueID = ""
	s.batchNo = ""
	s.done = nil
	s.fileSize = 0
	s.updatedAt = time.Time{}
}

// Init seeds the state for a fresh task. Safe on a nil receiver.
func (s *Upload2CState) Init(uniqueID, batchNo string, fileSize int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uniqueID = uniqueID
	s.batchNo = batchNo
	s.done = map[int64]bool{}
	s.fileSize = fileSize
	s.updatedAt = time.Now()
}

// Identity returns the task identifiers to use for this upload.
// Safe on a nil receiver (returns empty strings).
func (s *Upload2CState) Identity() (uniqueID, batchNo string) {
	if s == nil {
		return "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uniqueID, s.batchNo
}

// MarkDone records a confirmed partIndex. Safe on a nil receiver.
func (s *Upload2CState) MarkDone(part int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done == nil {
		s.done = map[int64]bool{}
	}
	s.done[part] = true
	s.updatedAt = time.Now()
}

// IsDone reports whether a partIndex was already confirmed.
// Safe on a nil receiver.
func (s *Upload2CState) IsDone(part int64) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done[part]
}

// Touch refreshes the state's last-activity timestamp. Safe on a nil receiver.
func (s *Upload2CState) Touch() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updatedAt = time.Now()
}

type Upload2COption struct {
	OnProgress func(current, total int64)
	Ctx        context.Context
	// State, when non-nil, is updated in place as chunks confirm, so the
	// caller can persist it and resume after failures. See Upload2CState.
	State *Upload2CState
	// MaxChunkRetries is the number of retries per chunk (default 3).
	// Retries require ChunkReadAt (below) to rebuild the part reader.
	MaxChunkRetries int
	// RetryBaseDelay is the exponential backoff base (default 1s).
	RetryBaseDelay time.Duration
	// ChunkReadAt returns a fresh reader for [offset, offset+length) of
	// the file content. It enables chunk retries and resume (skipping
	// chunks already recorded in State.Done). When nil, the sequential
	// Content reader is consumed once: chunks already done are skipped
	// by discarding their bytes, and failed chunks are not retried
	// inline (the caller retries the whole upload with the same State).
	ChunkReadAt func(offset, length int64) (io.Reader, error)
}

type Upload2CFile struct {
	Name        string
	Size        int64
	Content     io.Reader
	ContentType string
}

type Upload2CResp struct {
	Code string `json:"code"`
	Data struct {
		Fid         string `json:"fid"`
		FileVersion string `json:"fileVersion"`
		WcFileId    string `json:"wcFileId"`
	} `json:"data"`
	Msg string `json:"msg"`
}

// newUniqueID matches the reference web client: millisecond timestamp plus
// a random suffix. The suffix is not cosmetic — two concurrent uploads
// starting in the same millisecond would otherwise share one server-side
// chunk task and corrupt each other.
func NewUniqueID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	suffix := make([]byte, 6)
	for i := range suffix {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			suffix[i] = alphabet[0]
			continue
		}
		suffix[i] = alphabet[n.Int64()]
	}
	return strconv.FormatInt(time.Now().UnixMilli(), 10) + "_" + string(suffix)
}

// CalcTotalPart returns the total part count exactly like the reference
// web client (flow.js): floor(size/partSize) clamped to at least one.
// The LAST part then absorbs the tail: its declared partSize is
// size-(total-1)*partSize, which may exceed partSize when the remainder
// is smaller than a full part (flow.js extends the final chunk to the
// end of the file instead of adding an extra part). Verified against a
// captured upload: fileSize=393543607 → totalPart=46, parts 1..45 are
// 8MiB and part 46 is 16056247 bytes.
func CalcTotalPart(size, partSize int64) int64 {
	if size <= 0 {
		return 1
	}
	total := size / partSize
	if total < 1 {
		total = 1
	}
	return total
}

func (w *WoClient) Upload2C(spaceType string, file Upload2CFile, targetDirId string, familyId string, opt Upload2COption) (string, error) {
	if file.Size == 0 {
		// The reference web client filters empty files before upload
		// ("已为您过滤无效空文件"); the server has no meaningful
		// representation for them.
		return "", errors.New("upload2C: wopan cannot store 0-byte files")
	}
	zoneURL := DefaultZoneURL
	w.zoneURLOnce.Do(func() {
		_ = w.InitZoneURL()
	})
	if w.ZoneURL != "" {
		zoneURL = w.ZoneURL
	}
	totalPart := CalcTotalPart(file.Size, DefaultPartSize)

	// Resolve task identity (uniqueId/batchNo). The state owns all book
	// keeping behind a mutex: two goroutines must never share a bare map.
	var uniqueID, batchNo string
	if opt.State.Reusable(file.Size) {
		uniqueID, batchNo = opt.State.Identity()
	} else {
		uniqueID = NewUniqueID()
		batchNo = time.Now().Format("20060102150405")
		opt.State.Init(uniqueID, batchNo, file.Size)
	}

	maxRetries := opt.MaxChunkRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	baseDelay := opt.RetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = time.Second
	}
	if maxRetries > 0 && opt.ChunkReadAt == nil {
		// Without ranged reads a failed chunk cannot be re-read safely.
		maxRetries = 0
	}

	uploadURL := zoneURL + "/openapi/client/" + KeyUpload2C
	var fid string
	var finishedSize int64 = 0
	var offset int64
	for partIndex := int64(1); partIndex <= totalPart; partIndex++ {
		if opt.Ctx != nil {
			select {
			case <-opt.Ctx.Done():
				return "", opt.Ctx.Err()
			default:
			}
		}
		partSize := DefaultPartSize
		if partIndex == totalPart {
			partSize = file.Size - offset
		}

		if opt.State.IsDone(partIndex) {
			// Already confirmed on the server. Skip it: with ranged
			// reads just jump ahead; with the sequential reader discard
			// the bytes so the stream stays aligned for the next part.
			if opt.ChunkReadAt != nil {
				offset += partSize
			} else {
				if _, err := io.CopyN(io.Discard, file.Content, partSize); err != nil {
					return "", fmt.Errorf("partIndex: %d, failed to skip uploaded part: %w", partIndex, err)
				}
			}
			finishedSize += partSize
			if opt.OnProgress != nil {
				opt.OnProgress(finishedSize, file.Size)
			}
			continue
		}

		// accessToken and fileInfo are rebuilt per part: both are bound
		// to the current token (fileInfo is AES-encrypted with
		// accessToken[:16]), and the SDK may refresh the token mid-upload
		// on long transfers.
		formData := map[string]string{
			"uniqueId":    uniqueID,
			"accessToken": w.accessToken,
			"fileName":    file.Name,
			"psToken":     "undefined",
			"fileSize":    strconv.FormatInt(file.Size, 10),
			"totalPart":   strconv.FormatInt(totalPart, 10),
			"partSize":    strconv.FormatInt(partSize, 10),
			"partIndex":   strconv.FormatInt(partIndex, 10),
			"channel":     ChannelWoCloud,
			"directoryId": targetDirId,
		}
		fileInfo := Json{
			"spaceType":   spaceType,
			"directoryId": targetDirId,
			"batchNo":     batchNo,
			"fileName":    file.Name,
			"fileSize":    file.Size,
			"fileType":    w.GetFileType(file.Name),
		}
		if spaceType == SpaceTypeFamily {
			fileInfo["familyId"] = familyId
		}
		fileInfoStr, err := w.EncryptParam(ChannelWoHome, fileInfo)
		if err != nil {
			return "", err
		}
		formData["fileInfo"] = fileInfoStr

		var resp Upload2CResp
		var lastErr error
		for attempt := 0; ; attempt++ {
			if opt.Ctx != nil {
				select {
				case <-opt.Ctx.Done():
					return "", opt.Ctx.Err()
				default:
				}
			}
			var partReader io.Reader
			if opt.ChunkReadAt != nil {
				rd, err := opt.ChunkReadAt(offset, partSize)
				if err != nil {
					return "", fmt.Errorf("partIndex: %d, failed to read part at offset %d: %w", partIndex, offset, err)
				}
				partReader = rd
			} else {
				partReader = io.LimitReader(file.Content, partSize)
			}

			req := w.NewRequest().
				SetResult(&resp).
				ForceContentType("application/json;charset=UTF-8").
				SetHeaders(map[string]string{
					"Origin":     "https://pan.wo.cn",
					"Referer":    "https://pan.wo.cn/",
					"User-Agent": w.ua,
				}).
				SetMultipartFormData(formData).
				SetMultipartField("file", file.Name, file.ContentType, partReader)
			if opt.Ctx != nil {
				req.SetContext(opt.Ctx)
			}
			res, err := req.Post(uploadURL)
			if err == nil && !res.IsError() && resp.Code == "0000" {
				lastErr = nil
				break
			}
			if err != nil {
				lastErr = err
			} else if res.IsError() {
				lastErr = fmt.Errorf("failed to upload2C with http status: %d, body: %s", res.StatusCode(), res.String())
				// Match the reference client's permanentErrors: these
				// statuses will not heal by retrying.
				switch res.StatusCode() {
				case 404, 415, 500, 501:
					return "", fmt.Errorf("partIndex: %d, %w", partIndex, lastErr)
				}
			} else {
				lastErr = fmt.Errorf("failed to upload2C with code: %s, msg: %s", resp.Code, resp.Msg)
			}
			if attempt >= maxRetries {
				return "", fmt.Errorf("partIndex: %d, %w", partIndex, lastErr)
			}
			delay := baseDelay << attempt
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			delay += time.Duration(randInt64n(int64(delay) / 4))
			if opt.Ctx != nil {
				timer := time.NewTimer(delay)
				select {
				case <-opt.Ctx.Done():
					timer.Stop()
					return "", opt.Ctx.Err()
				case <-timer.C:
				}
			} else {
				time.Sleep(delay)
			}
			resp = Upload2CResp{}
		}
		if resp.Data.Fid != "" {
			fid = resp.Data.Fid
		}
		opt.State.MarkDone(partIndex)
		offset += partSize
		finishedSize += partSize
		if opt.OnProgress != nil {
			opt.OnProgress(finishedSize, file.Size)
		}
	}
	return fid, nil
}

func randInt64n(n int64) int64 {
	if n <= 0 {
		return 0
	}
	r, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return 0
	}
	return r.Int64()
}

func (w *WoClient) Upload2CPersonal(file Upload2CFile, targetDirId string, opt Upload2COption) (string, error) {
	return w.Upload2C(SpaceTypePersonal, file, targetDirId, "", opt)
}

func (w *WoClient) Upload2CFamily(file Upload2CFile, targetDirId string, familyId string, opt Upload2COption) (string, error) {
	return w.Upload2C(SpaceTypeFamily, file, targetDirId, familyId, opt)
}
