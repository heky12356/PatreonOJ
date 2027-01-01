package question

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"patreonoj/internal/models"

	"github.com/google/uuid"
)

const UploadPartSize int64 = 8 << 20

var ErrUploadTooLarge = errors.New("题包或分片超过上传限制")

type UploadProgress struct {
	ID        string `json:"upload_id"`
	Size      int64  `json:"size"`
	ChunkSize int64  `json:"chunk_size"`
	Uploaded  int64  `json:"uploaded_bytes"`
	Next      int    `json:"next_index"`
	Received  []int  `json:"received_parts"`
}

type uploadRegistry struct {
	mu    sync.Mutex
	items map[string]*archiveUpload
}

type archiveUpload struct {
	mu                sync.Mutex
	owner, name, path string
	progress          UploadProgress
	hashes            map[int]string
	expires           time.Time
	token             string // 生成预览后，文件由预览任务接管
}

// 只在持有任务锁时修改文件和进度。清扫时跳过正在写入或解析的任务。
func (r *uploadRegistry) prune(now time.Time, shutdown bool) {
	for id, u := range r.items {
		if shutdown {
			u.mu.Lock()
		} else if !u.mu.TryLock() {
			continue
		}
		if shutdown || !now.Before(u.expires) {
			if u.token == "" {
				_ = os.Remove(u.path)
			}
			u.expires = time.Time{}
			delete(r.items, id)
		}
		u.mu.Unlock()
	}
}

func (s *ImportJobService) expireUploads() {
	defer s.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			s.uploads.mu.Lock()
			s.uploads.prune(now, false)
			s.uploads.mu.Unlock()
		case <-s.ctx.Done():
			s.uploads.mu.Lock()
			s.uploads.prune(time.Now(), true)
			s.uploads.mu.Unlock()
			return
		}
	}
}

func (s *ImportJobService) CreateUpload(owner, id, name string, size int64) (UploadProgress, error) {
	var empty UploadProgress
	if owner == "" {
		return empty, ErrImportJobForbidden
	}
	if size > CurrentMaxArchiveSizeV2() {
		return empty, ErrUploadTooLarge
	}
	if id == "" {
		id = uuid.NewString()
	}
	if uuid.Validate(id) != nil || size <= 0 || len(name) > 1024 || !strings.HasSuffix(strings.ToLower(name), ".zip") {
		return empty, &ArchiveError{Message: "请提供有效的上传编号和非空 ZIP 题包"}
	}
	r := &s.uploads
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.ctx.Err() != nil {
		return empty, s.ctx.Err()
	}
	r.prune(time.Now(), false)
	if u := r.items[id]; u != nil {
		if u.owner != owner {
			return empty, ErrImportJobForbidden
		}
		if !u.mu.TryLock() {
			return empty, ErrImportJobInvalidState
		}
		defer u.mu.Unlock()
		if u.name != name || u.progress.Size != size {
			return empty, ErrImportJobInvalidState
		}
		return u.progress, nil
	}
	active := 0
	for _, u := range r.items {
		if u.owner != owner {
			continue
		}
		if !u.mu.TryLock() {
			active++
			continue
		}
		if u.token == "" {
			active++
		}
		u.mu.Unlock()
	}
	if active >= 2 {
		return empty, &ArchiveError{Message: "最多同时上传两个题包，请取消已有上传或等待 30 分钟过期", Conflict: true}
	}
	dir, err := s.StagingDir()
	if err != nil {
		return empty, err
	}
	f, err := os.CreateTemp(dir, "upload-*.zip")
	if err != nil {
		return empty, err
	}
	if err = f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return empty, err
	}
	p := UploadProgress{ID: id, Size: size, ChunkSize: UploadPartSize, Received: []int{}}
	r.items[id] = &archiveUpload{owner: owner, name: name, path: f.Name(), progress: p, hashes: make(map[int]string), expires: time.Now().Add(importPreviewTTL)}
	return p, nil
}

// 返回时已锁定该任务，调用方负责解锁。
func (s *ImportJobService) lockUpload(owner, id string) (*archiveUpload, error) {
	s.uploads.mu.Lock()
	u := s.uploads.items[id]
	s.uploads.mu.Unlock()
	if u == nil {
		return nil, ErrImportJobNotFound
	}
	if u.owner != owner {
		return nil, ErrImportJobForbidden
	}
	u.mu.Lock()
	if !time.Now().Before(u.expires) {
		u.mu.Unlock()
		return nil, ErrImportJobNotFound
	}
	if u.token == "" {
		u.expires = time.Now().Add(importPreviewTTL)
	}
	return u, nil
}

func (s *ImportJobService) UploadStatus(owner, id string) (UploadProgress, error) {
	u, err := s.lockUpload(owner, id)
	if err != nil {
		return UploadProgress{}, err
	}
	defer u.mu.Unlock()
	return u.progress, nil
}

func (s *ImportJobService) WriteUploadPart(owner, id string, index int, digest string, body io.Reader) (UploadProgress, error) {
	var empty UploadProgress
	task, err := s.lockUpload(owner, id)
	if err != nil {
		return empty, err
	}
	size := task.progress.Size
	task.mu.Unlock()
	if index < 0 || int64(index) > (size-1)/UploadPartSize {
		return empty, &ArchiveError{Message: "分片序号超出范围"}
	}
	offset := int64(index) * UploadPartSize
	length := min(UploadPartSize, size-offset)
	// 网络读取期间不持锁，取消操作无需等待慢连接。
	data := make([]byte, length+1)
	n, err := io.ReadFull(body, data)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return empty, err
	}
	if int64(n) > length {
		return empty, ErrUploadTooLarge
	}
	data = data[:n]
	if int64(n) != length || digest != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return empty, &ArchiveError{Message: "分片长度或 SHA-256 校验失败"}
	}
	u, err := s.lockUpload(owner, id)
	if err != nil {
		return empty, err
	}
	defer u.mu.Unlock()
	if u != task || u.token != "" {
		return empty, ErrImportJobInvalidState
	}
	if previous, ok := u.hashes[index]; ok {
		if previous != digest {
			return empty, &ArchiveError{Message: "分片内容与已接收的数据不一致", Conflict: true}
		}
		return u.progress, nil
	}
	f, err := os.OpenFile(u.path, os.O_WRONLY, 0)
	if err != nil {
		return empty, err
	}
	_, writeErr := f.WriteAt(data, offset)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		return empty, err
	}
	u.hashes[index] = digest
	// 已返回的切片可能仍在序列化，仅追加新编号，不原地排序或覆盖。
	u.progress.Received = append(u.progress.Received, index)
	for u.hashes[u.progress.Next] != "" {
		u.progress.Next++
	}
	u.progress.Uploaded += length
	return u.progress, nil
}

func (s *ImportJobService) CompleteUpload(owner, id string) (*PreviewImportResult, error) {
	u, err := s.lockUpload(owner, id)
	if err != nil {
		return nil, err
	}
	defer u.mu.Unlock()
	if u.progress.Uploaded != u.progress.Size || u.progress.Next != len(u.hashes) {
		return nil, &ArchiveError{Message: "仍有分片未上传", Conflict: true}
	}
	// 响应丢失时允许重取同一个预览，不能创建第二个导入任务。
	if u.token != "" {
		var count int64
		db := s.db.WithContext(s.ctx)
		if err = db.Model(&models.QuestionImportJob{}).Where("id = ? AND state = ? AND expires_at > ?", u.token, "previewed", time.Now()).Count(&count).Error; err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, ErrImportJobInvalidState
		}
		result, _, err := s.buildPreviewFromArchive(db, u.path, u.token, u.progress.Size)
		return result, err
	}
	info, err := os.Stat(u.path)
	if err != nil {
		return nil, err
	}
	if info.Size() != u.progress.Size {
		return nil, &ArchiveError{Message: "暂存题包长度异常，请重新上传"}
	}
	result, err := s.CreatePreview(s.ctx, owner, u.name, u.path, info.Size())
	if err != nil {
		u.expires = time.Time{}
		return nil, err
	}
	u.token = result.PreviewToken
	u.expires = time.Now().Add(importPreviewTTL)
	return result, nil
}

func (s *ImportJobService) CancelUpload(ctx context.Context, owner, id string) error {
	u, err := s.lockUpload(owner, id)
	if errors.Is(err, ErrImportJobNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer u.mu.Unlock()
	// 取消与解析同时发生时，只能撤销尚未启动的预览。
	if u.token != "" {
		res := s.db.WithContext(ctx).Where("id = ? AND state = ?", u.token, "previewed").Delete(&models.QuestionImportJob{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrImportJobInvalidState
		}
		u.token = ""
	}
	if err = os.Remove(u.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	u.expires = time.Time{}
	return nil
}
