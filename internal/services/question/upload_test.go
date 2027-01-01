package question

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestUploadParts(t *testing.T) {
	s := NewImportJobService(newQuestionServiceTestDB(t), nil, "", nil)
	s.SetStagingDir(t.TempDir())
	defer s.Shutdown(context.Background())
	if _, err := s.CreateUpload("a", "", "test.zip", CurrentMaxArchiveSizeV2()+1); !errors.Is(err, ErrUploadTooLarge) {
		t.Fatal(err)
	}
	p, err := s.CreateUpload("a", "", "test.zip", UploadPartSize+1)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.CreateUpload("a", p.ID, "test.zip", p.Size); err != nil || again != p {
		t.Fatal(again, err)
	}
	if _, err := s.UploadStatus("b", p.ID); !errors.Is(err, ErrImportJobForbidden) {
		t.Fatal(err)
	}
	if _, err := s.CompleteUpload("a", p.ID); err == nil {
		t.Fatal("incomplete upload")
	}
	write := func(i int, b []byte) (UploadProgress, error) {
		return s.WriteUploadPart("a", p.ID, i, fmt.Sprintf("%x", sha256.Sum256(b)), bytes.NewReader(b))
	}
	if _, err := write(1, []byte{1}); err == nil {
		t.Fatal("out of order")
	}
	part := make([]byte, UploadPartSize)
	if _, err := s.WriteUploadPart("a", p.ID, 0, "invalid", bytes.NewReader(part)); err == nil {
		t.Fatal("checksum")
	}
	for i := 0; i < 2; i++ {
		if got, err := write(0, part); err != nil || got.Uploaded != UploadPartSize || got.Next != 1 {
			t.Fatal(got, err)
		}
	}
	part[0] = 1
	if _, err := write(0, part); err == nil {
		t.Fatal("changed duplicate")
	}
	if _, err := write(1, []byte{1, 2}); !errors.Is(err, ErrUploadTooLarge) {
		t.Fatal(err)
	}
	if got, err := write(1, []byte{7}); err != nil || got.Uploaded != p.Size {
		t.Fatal(got, err)
	}
	path := s.uploads.items[p.ID].path
	if buf, err := os.ReadFile(path); err != nil || int64(len(buf)) != p.Size || buf[0] != 0 || buf[UploadPartSize] != 7 {
		t.Fatal("wrong file", err)
	}
	if err := s.CancelUpload(context.Background(), "b", p.ID); !errors.Is(err, ErrImportJobForbidden) {
		t.Fatal(err)
	}
	if err := s.CancelUpload(context.Background(), "a", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file not removed")
	}
	for i := 0; i < 2; i++ {
		if _, err := s.CreateUpload("a", "", "test.zip", 256<<20); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateUpload("a", "", "test.zip", 1); err == nil {
		t.Fatal("quota")
	}
	s.uploads.mu.Lock()
	s.uploads.prune(time.Now().Add(31*time.Minute), false)
	s.uploads.mu.Unlock()
	if entries, err := os.ReadDir(s.stagingDir); err != nil || len(entries) > 0 {
		t.Fatal(entries, err)
	}
}

func TestUploadPreviewReplay(t *testing.T) {
	s := NewImportJobService(newQuestionServiceTestDB(t), nil, "", nil)
	s.SetStagingDir(t.TempDir())
	defer s.Shutdown(context.Background())
	data := buildThreeProblemControlZip(t)
	p, err := s.CreateUpload("a", "", "archive.zip", int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.WriteUploadPart("a", p.ID, 0, fmt.Sprintf("%x", sha256.Sum256(data)), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	preview, err := s.CompleteUpload("a", p.ID)
	if err != nil || len(preview.Problems) != 3 {
		t.Fatal(err)
	}
	again, err := s.CompleteUpload("a", p.ID)
	if err != nil || again.PreviewToken != preview.PreviewToken {
		t.Fatal("duplicate preview", err)
	}
	if err = s.CancelUpload(context.Background(), "a", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.GetJob(context.Background(), preview.PreviewToken); !errors.Is(err, ErrImportJobNotFound) {
		t.Fatal(err)
	}
}
