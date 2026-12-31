package question

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"patreonoj/internal/models"

	"github.com/minio/minio-go/v7"
)

func zipFixture(t *testing.T, files map[string]string) *bytes.Reader {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, text := range files {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(buf.Bytes())
}

func samplePackage(id string) map[string]string {
	return map[string]string{
		"problem.json":  `{"question_id":"` + id + `","title":"走迷宫","concepts":["BFS","广度优先搜索","DFS"],"tags":["蓝桥杯","省赛"]}`,
		"statement.md":  "## 迷宫",
		"editorial.md":  "private editorial",
		"samples/01.in": "1\n", "samples/01.out": "2\n",
		"tests/01.in": "secret input", "tests/01.ans": "secret answer\n",
	}
}

func TestReadPackageRejectsInvalidData(t *testing.T) {
	for _, tc := range []struct{ file, value string }{
		{"../illegal", "bad"}, {"C:/case", "bad"}, {"extra.go", "bad"},
		{"problem.json", `{"question_id":"P","title":"题目","status":"published"}`},
		{"statement.md", "  "}, {"statement.md", strings.Repeat("a", 65536)},
		{"tests/02.in", "unpaired"}, {"tests/01.ans", ""}, {"tests/01.out", "conflicting"},
		{"samples/x.out", "stray"}, {"samples/01.in", strings.Repeat("1", 65537)},
		{"tests/01.in", "\xff"},
	} {
		files := samplePackage("A")
		files[tc.file] = tc.value
		r := zipFixture(t, files)
		if _, err := readPackage(r, r.Size()); err == nil {
			t.Errorf("accepted invalid %s", tc.file)
		}
	}
	if _, err := readPackage(bytes.NewReader([]byte("bad")), 3); err == nil {
		t.Error("accepted invalid zip")
	}
}

type archiveStoreStub struct {
	objects   map[string]string
	failAfter int
}

func (s *archiveStoreStub) UploadFile(_ context.Context, bucket, key string, r io.Reader, size int64, _ string) (minio.UploadInfo, error) {
	if s.failAfter > 0 && len(s.objects) >= s.failAfter {
		return minio.UploadInfo{}, errors.New("simulated failure")
	}
	data, err := io.ReadAll(r)
	if err != nil || int64(len(data)) != size || bucket != "private" || !strings.HasPrefix(key, "problems/") {
		return minio.UploadInfo{}, errors.New("unexpected object")
	}
	s.objects[key] = string(data)
	return minio.UploadInfo{Size: size}, nil
}
func (s *archiveStoreStub) DeleteFile(_ context.Context, bucket, key string) error {
	delete(s.objects, key)
	return nil
}

func TestPackagePreviewImportAndRollback(t *testing.T) {
	db := newQuestionServiceTestDB(t)
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	if err := models.InstallPracticeMap(db); err != nil {
		t.Fatal(err)
	}
	svc := NewQuestionService(db)
	store := &archiveStoreStub{objects: map[string]string{}}
	files := map[string]string{}
	for _, id := range []string{"A", "B"} {
		for name, data := range samplePackage(id) {
			files["pack/"+id+"/"+name] = data
		}
	}
	run := func(status string) ([]PackageSummary, error) {
		r := zipFixture(t, files)
		return svc.ImportArchive(context.Background(), r, r.Size(), status, store, "private")
	}
	count := func(model any, want int64) {
		t.Helper()
		var n int64
		if err := db.Model(model).Count(&n).Error; err != nil || n != want {
			t.Fatalf("%T got %d want %d: %v", model, n, want, err)
		}
	}
	preview, err := run("")
	if err != nil || len(preview) != 2 || preview[0].Samples != 1 || preview[1].Hidden != 1 || len(preview[0].Concepts) != 2 {
		t.Fatalf("preview: %+v %v", preview, err)
	}
	body, _ := json.Marshal(preview)
	if strings.Contains(string(body), "private editorial") || strings.Contains(string(body), "secret") || len(store.objects) > 0 {
		t.Fatal("preview leaked private data or uploaded objects")
	}
	count(&models.Question{}, 0)
	store.failAfter = 5
	if _, err := run("draft"); !errors.Is(err, ErrArchiveStorage) {
		t.Fatal(err)
	}
	count(&models.Question{}, 0)
	count(&models.QuestionConcept{}, 0)
	count(&models.QuestionReference{}, 0)
	count(&models.TestCase{}, 0)
	if len(store.objects) > 0 {
		t.Fatal("failed import left objects")
	}
	store.failAfter = 0
	result, err := run("draft")
	if err != nil || len(result) != 2 || len(store.objects) != 8 {
		t.Fatalf("import: %+v %v", result, err)
	}
	count(&models.QuestionConcept{}, 4)
	count(&models.QuestionReference{}, 2)
	count(&models.TestCase{}, 4)
	row, err := svc.GetByID(result[0].ID)
	if err != nil || !row.ManualConcepts || row.Status != "draft" || row.Tags != "蓝桥杯,省赛" || row.Content != "## 迷宫" {
		t.Fatalf("row: %+v %v", row, err)
	}
	var cases []models.TestCase
	if err := db.Where("question_id = ?", row.Id).Order("id").Find(&cases).Error; err != nil || len(cases) != 2 || cases[0].IsHidden || !cases[1].IsHidden || store.objects[cases[1].OutputKey] != "secret answer\n" {
		t.Fatal("wrong test data", cases, err)
	}
	var problemErr *ArchiveError
	if _, err := run("published"); !errors.As(err, &problemErr) || !problemErr.Conflict || len(store.objects) != 8 {
		t.Fatal("overwrite", err)
	}
	files = samplePackage("C")
	files["problem.json"] = `{"question_id":"C","title":"test","concepts":["蓝桥杯"]}`
	if _, err := run("published"); !errors.As(err, &problemErr) || problemErr.Conflict {
		t.Fatal("accepted unknown concept", err)
	}
	files["problem.json"] = `{"question_id":"C","title":"test","tags":["BFS","蓝桥杯"]}`
	if _, err := run("published"); err != nil {
		t.Fatal(err)
	}
	count(&models.QuestionConcept{}, 4)
	count(&models.Question{}, 3)
	var published models.Question
	if err := db.Where("question_id = ? AND status = ?", "C", "published").First(&published).Error; err != nil {
		t.Fatal(err)
	}
}

// Optional cross-repository check of the actual downloadable template.
func TestDownloadablePackage(t *testing.T) {
	file := os.Getenv("OJ_PACKAGE_TEMPLATE")
	if file == "" {
		t.Skip("set OJ_PACKAGE_TEMPLATE to the frontend sample ZIP")
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	db := newQuestionServiceTestDB(t)
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	if err := models.InstallPracticeMap(db); err != nil {
		t.Fatal(err)
	}
	store := &archiveStoreStub{objects: map[string]string{}}
	result, err := NewQuestionService(db).ImportArchive(context.Background(), f, info.Size(), "draft", store, "private")
	if err != nil || len(result) != 1 || result[0].Samples != 1 || result[0].Hidden != 2 || len(result[0].Concepts) != 2 || len(store.objects) != 6 {
		t.Fatalf("template: %+v %v", result, err)
	}
}
