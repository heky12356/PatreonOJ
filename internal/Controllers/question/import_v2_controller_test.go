package question

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"patreonoj/internal/models"
	questionsvc "patreonoj/internal/services/question"
	"patreonoj/internal/testcatalog"

	"github.com/gin-gonic/gin"
	"github.com/minio/minio-go/v7"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type controllerMemoryStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (s *controllerMemoryStore) UploadFile(_ context.Context, _, key string, r io.Reader, size int64, _ string) (minio.UploadInfo, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return minio.UploadInfo{}, err
	}
	s.mu.Lock()
	s.objects[key] = data
	s.mu.Unlock()
	return minio.UploadInfo{Size: size}, nil
}

func (s *controllerMemoryStore) DeleteFile(_ context.Context, _, key string) error {
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	return nil
}

func (s *controllerMemoryStore) GetObjectBytes(_ context.Context, _, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, errors.New("not found")
	}
	return append([]byte(nil), data...), nil
}

type stubControllerVerifier struct {
	result questionsvc.SolutionVerifyResult
}

func (v *stubControllerVerifier) VerifySolution(_ context.Context, _ string, _ int, _, _ string) (questionsvc.SolutionVerifyResult, error) {
	return v.result, nil
}

func buildTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 99, G: 88, B: 77, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildTestZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newControllerV2DB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	_ = db.Exec("PRAGMA busy_timeout = 5000").Error
	if err := db.AutoMigrate(
		&models.QuestionReference{},
		&models.QuestionAnalysisJob{},
		&models.QuestionAnnotation{},
		&models.QuestionImportJob{},
		&models.KnowledgeOutbox{},
		&models.KnowledgeProjectionLock{},
		&models.KnowledgeConcept{},
		&models.KnowledgeConceptAlias{},
		&models.KnowledgeConceptEdge{},
		&models.QuestionConcept{},
		&models.UserSkillState{},
		&models.LearningEvidence{},
		&models.KnowledgeMigration{},
		&models.Question{},
		&models.TestCase{},
		&models.QuestionRelationEdge{},
	); err != nil {
		t.Fatal(err)
	}
	testcatalog.Install(t, db)
	return db
}

func TestController_AsyncImportAndAssetPermissionProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newControllerV2DB(t)
	store := &controllerMemoryStore{objects: make(map[string][]byte)}
	verifier := &stubControllerVerifier{
		result: questionsvc.SolutionVerifyResult{Verdict: "AC", PassedCases: 2, TotalCases: 2},
	}
	jobSvc := questionsvc.NewImportJobService(db, store, "bucket", verifier)
	jobSvc.SetStagingDir(t.TempDir())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = jobSvc.Shutdown(ctx)
	}()

	ctrl := NewQuestionController(db, nil)
	adminUser := models.User{UUID: "admin-uuid", Username: "admin", Permissions: "admin"}
	normalUser := models.User{UUID: "user-uuid", Username: "user"}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		switch c.GetHeader("X-Test-Role") {
		case "admin":
			c.Set("currentUser", adminUser)
		case "user":
			c.Set("currentUser", normalUser)
		}
		c.Next()
	})
	r.GET("/question/", ctrl.Index)
	r.GET("/question/:id/assets/:name", ctrl.AssetHandler(store, "bucket"))
	r.POST("/question/", ctrl.Store)
	r.POST("/question/:id", ctrl.Update)
	r.POST("/question/import/preview", ctrl.PreviewImportHandler(jobSvc))
	r.GET("/question/import/limits", ctrl.ImportLimitsHandler())
	r.POST("/question/import/jobs", ctrl.StartImportJobHandler(jobSvc))
	r.GET("/question/import/jobs/:id", ctrl.GetImportJobHandler(jobSvc))

	pngBytes := buildTestPNG(t)
	zipBytes := buildTestZip(t, map[string][]byte{
		"problem.json":     []byte(`{"format_version":2,"question_id":"V2IMG","title":"带图草稿题","difficulty":"简单"}`),
		"statement.md":     []byte("图示：![图](assets/pic.png)"),
		"assets/pic.png":   pngBytes,
		"samples/01.in":    []byte("1\n"),
		"samples/01.out":   []byte("1\n"),
		"tests/01.in":      []byte("2\n"),
		"tests/01.out":     []byte("2\n"),
		"solutions/ac.cpp": []byte("int main(){return 0;}"),
	})

	// 1. 上传预览 POST /question/import/preview
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "v2.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(zipBytes); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/question/import/preview", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Test-Role", "admin")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("预览接口失败: %d %s", w.Code, w.Body.String())
	}
	var previewResp struct {
		Data struct {
			PreviewToken   string                       `json:"preview_token"`
			FormatVersion  int                          `json:"format_version"`
			HasAnySolution bool                         `json:"has_any_solution"`
			DuplicateCount int                          `json:"duplicate_count"`
			Problems       []questionsvc.PackageSummary `json:"problems"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &previewResp); err != nil {
		t.Fatal(err)
	}
	if previewResp.Data.PreviewToken == "" || previewResp.Data.FormatVersion != 2 || !previewResp.Data.HasAnySolution {
		t.Fatalf("预览响应异常: %+v", previewResp.Data)
	}

	// 2. 启动异步导入（先导为 draft，以便测试草稿插图权限隔离）
	startReq := httptest.NewRequest(http.MethodPost, "/question/import/jobs", strings.NewReader(fmt.Sprintf(
		`{"preview_token":"%s","target_status":"draft","duplicate_policy":"draft","verify_solution":true}`,
		previewResp.Data.PreviewToken,
	)))
	startReq.Header.Set("Content-Type", "application/json")
	startReq.Header.Set("X-Test-Role", "admin")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, startReq)
	if w.Code != http.StatusAccepted {
		t.Fatalf("启动任务应返回 202，实际: %d %s", w.Code, w.Body.String())
	}
	var startResp struct {
		Data models.QuestionImportJob `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}

	// 3. 轮询 GET /question/import/jobs/:id 直至完成
	var createdPK int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pollReq := httptest.NewRequest(http.MethodGet, "/question/import/jobs/"+startResp.Data.ID, nil)
		pollReq.Header.Set("X-Test-Role", "admin")
		pw := httptest.NewRecorder()
		r.ServeHTTP(pw, pollReq)
		if pw.Code != http.StatusOK {
			t.Fatalf("轮询接口失败: %d %s", pw.Code, pw.Body.String())
		}
		var pollResp struct {
			Data struct {
				Job      models.QuestionImportJob     `json:"job"`
				Problems []questionsvc.PackageSummary `json:"problems"`
			} `json:"data"`
		}
		if err := json.Unmarshal(pw.Body.Bytes(), &pollResp); err != nil {
			t.Fatal(err)
		}
		if pollResp.Data.Job.State == "completed" {
			createdPK = pollResp.Data.Problems[0].ID
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if createdPK <= 0 {
		t.Fatalf("未获取到新建题目主键")
	}

	// 提取重写后的插图路径
	var q models.Question
	if err := db.First(&q, createdPK).Error; err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("/api/question/%d/assets/", createdPK)
	idx := strings.Index(q.Content, prefix)
	if idx < 0 {
		t.Fatalf("题面未包含代理图片路径: %s", q.Content)
	}
	assetPath := strings.TrimPrefix(q.Content[idx:strings.Index(q.Content[idx:], ")")+idx], "/api")

	// 4. 草稿态插图权限隔离：匿名与普通用户返回 403，管理员返回 200 且 no-store
	for _, role := range []string{"", "user"} {
		imgReq := httptest.NewRequest(http.MethodGet, assetPath, nil)
		if role != "" {
			imgReq.Header.Set("X-Test-Role", role)
		}
		iw := httptest.NewRecorder()
		r.ServeHTTP(iw, imgReq)
		if iw.Code != http.StatusForbidden {
			t.Fatalf("草稿插图对角色 %q 应返回 403，实际 %d", role, iw.Code)
		}
	}
	adminImgReq := httptest.NewRequest(http.MethodGet, assetPath, nil)
	adminImgReq.Header.Set("X-Test-Role", "admin")
	aiw := httptest.NewRecorder()
	r.ServeHTTP(aiw, adminImgReq)
	if aiw.Code != http.StatusOK || !bytes.Equal(aiw.Body.Bytes(), pngBytes) {
		t.Fatalf("管理员读取草稿插图失败: %d len=%d", aiw.Code, aiw.Body.Len())
	}
	if aiw.Header().Get("Cache-Control") != "private, no-store" || aiw.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("草稿插图响应头异常: %v", aiw.Header())
	}

	// 5. 发布该题目后，匿名用户公开读取返回 200 + 强缓存，带 If-None-Match 返回 304
	pubReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/question/%d", createdPK), strings.NewReader(`{"status":"published"}`))
	pubReq.Header.Set("Content-Type", "application/json")
	pubReq.Header.Set("X-Test-Role", "admin")
	pw := httptest.NewRecorder()
	r.ServeHTTP(pw, pubReq)
	if pw.Code != http.StatusOK {
		t.Fatalf("发布题目失败: %d %s", pw.Code, pw.Body.String())
	}

	pubImgReq := httptest.NewRequest(http.MethodGet, assetPath, nil)
	piw := httptest.NewRecorder()
	r.ServeHTTP(piw, pubImgReq)
	if piw.Code != http.StatusOK || !strings.Contains(piw.Header().Get("Cache-Control"), "public") {
		t.Fatalf("已发布插图公开访问异常: %d %v", piw.Code, piw.Header())
	}
	etag := piw.Header().Get("ETag")
	condReq := httptest.NewRequest(http.MethodGet, assetPath, nil)
	condReq.Header.Set("If-None-Match", etag)
	ciw := httptest.NewRecorder()
	r.ServeHTTP(ciw, condReq)
	if ciw.Code != http.StatusNotModified {
		t.Fatalf("携带相同 ETag 应返回 304，实际 %d", ciw.Code)
	}

	// 6. 再创建一条同题号 V2IMG 的草稿，验证 duplicate=true 筛选及发布冲突 409
	dupDraftReq := httptest.NewRequest(http.MethodPost, "/question/", strings.NewReader(`{"question_id":"V2IMG","title":"重号草稿","difficulty":"简单","status":"draft"}`))
	dupDraftReq.Header.Set("Content-Type", "application/json")
	dupDraftReq.Header.Set("X-Test-Role", "admin")
	ddw := httptest.NewRecorder()
	r.ServeHTTP(ddw, dupDraftReq)
	if ddw.Code != http.StatusCreated {
		t.Fatalf("创建重号草稿失败: %d %s", ddw.Code, ddw.Body.String())
	}
	var dupDraftResp struct {
		Data models.Question `json:"data"`
	}
	_ = json.Unmarshal(ddw.Body.Bytes(), &dupDraftResp)

	// 尝试把重号草稿发布 -> 409 Conflict
	conflictReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/question/%d", dupDraftResp.Data.Id), strings.NewReader(`{"status":"published"}`))
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictReq.Header.Set("X-Test-Role", "admin")
	cw := httptest.NewRecorder()
	r.ServeHTTP(cw, conflictReq)
	if cw.Code != http.StatusConflict {
		t.Fatalf("发布重号草稿应返回 409，实际 %d %s", cw.Code, cw.Body.String())
	}

	// 尝试直接新建重号已发布题 -> 409 Conflict
	storeConflictReq := httptest.NewRequest(http.MethodPost, "/question/", strings.NewReader(`{"question_id":"V2IMG","title":"非法重号发布","difficulty":"简单","status":"published"}`))
	storeConflictReq.Header.Set("Content-Type", "application/json")
	storeConflictReq.Header.Set("X-Test-Role", "admin")
	scw := httptest.NewRecorder()
	r.ServeHTTP(scw, storeConflictReq)
	if scw.Code != http.StatusConflict {
		t.Fatalf("新建重号已发布题应返回 409，实际 %d %s", scw.Code, scw.Body.String())
	}

	// 管理员筛选 GET /question/?duplicate=true 返回重号题与 duplicate_counts
	listReq := httptest.NewRequest(http.MethodGet, "/question/?duplicate=true&pageIdx=1&pageSize=20", nil)
	listReq.Header.Set("X-Test-Role", "admin")
	lw := httptest.NewRecorder()
	r.ServeHTTP(lw, listReq)
	if lw.Code != http.StatusOK {
		t.Fatalf("筛选重号列表失败: %d %s", lw.Code, lw.Body.String())
	}
	var listResp struct {
		Total           int               `json:"totalCnt"`
		Result          []models.Question `json:"result"`
		DuplicateCounts map[string]int    `json:"duplicate_counts"`
	}
	if err := json.Unmarshal(lw.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Total != 2 || len(listResp.Result) != 2 || listResp.DuplicateCounts["V2IMG"] != 2 {
		t.Fatalf("重号筛选响应异常: %+v", listResp)
	}

	// 7. 校验 GET /question/import/limits 返回当前生效容量上限
	limitsReq := httptest.NewRequest(http.MethodGet, "/question/import/limits", nil)
	limitsReq.Header.Set("X-Test-Role", "admin")
	limW := httptest.NewRecorder()
	r.ServeHTTP(limW, limitsReq)
	if limW.Code != http.StatusOK {
		t.Fatalf("获取导入容量上限接口失败: %d %s", limW.Code, limW.Body.String())
	}
	var limitsResp struct {
		Data struct {
			MaxArchiveMB    int `json:"max_archive_mb"`
			MaxExpandedMB   int `json:"max_expanded_mb"`
			MaxProblemIOMB  int `json:"max_problem_io_mb"`
			MaxSingleCaseMB int `json:"max_single_case_mb"`
			MaxProblems     int `json:"max_problems"`
		} `json:"data"`
	}
	if err := json.Unmarshal(limW.Body.Bytes(), &limitsResp); err != nil {
		t.Fatal(err)
	}
	if limitsResp.Data.MaxArchiveMB != 256 || limitsResp.Data.MaxExpandedMB != 512 || limitsResp.Data.MaxProblemIOMB != 256 || limitsResp.Data.MaxSingleCaseMB != 64 || limitsResp.Data.MaxProblems != 100 {
		t.Fatalf("导入容量上限响应不符合默认配置: %+v", limitsResp.Data)
	}
}

// TestController_ExternalV2PackageArchive 用于可选外部题包联调验收：设置 OJ_PACKAGE_V2_ARCHIVE 时加载外部 v2 ZIP 包验证完整异步导入链路
func TestController_ExternalV2PackageArchive(t *testing.T) {
	zipPath := os.Getenv("OJ_PACKAGE_V2_ARCHIVE")
	if zipPath == "" {
		t.Skip("未设置 OJ_PACKAGE_V2_ARCHIVE，跳过外部 v2 题包联调测试")
	}
	zipBytes, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatalf("读取外部题包失败: %v", err)
	}

	gin.SetMode(gin.TestMode)
	db := newControllerV2DB(t)
	store := &controllerMemoryStore{objects: make(map[string][]byte)}
	verifier := &stubControllerVerifier{
		result: questionsvc.SolutionVerifyResult{Verdict: "AC", PassedCases: 10, TotalCases: 10},
	}
	jobSvc := questionsvc.NewImportJobService(db, store, "bucket", verifier)
	jobSvc.SetStagingDir(t.TempDir())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = jobSvc.Shutdown(ctx)
	}()

	ctrl := NewQuestionController(db, nil)
	adminUser := models.User{UUID: "admin-uuid", Username: "admin", Permissions: "admin"}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("currentUser", adminUser)
		c.Next()
	})
	r.GET("/question/", ctrl.Index)
	r.GET("/question/:id/assets/:name", ctrl.AssetHandler(store, "bucket"))
	r.POST("/question/import/preview", ctrl.PreviewImportHandler(jobSvc))
	r.GET("/question/import/limits", ctrl.ImportLimitsHandler())
	r.POST("/question/import/jobs", ctrl.StartImportJobHandler(jobSvc))
	r.GET("/question/import/jobs/:id", ctrl.GetImportJobHandler(jobSvc))

	uploadAndRun := func(wantDup int) ([]questionsvc.PackageSummary, models.QuestionImportJob) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "package-v2.zip")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(zipBytes); err != nil {
			t.Fatal(err)
		}
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/question/import/preview", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("外部题包预览失败: %d %s", w.Code, w.Body.String())
		}
		var previewResp struct {
			Data struct {
				PreviewToken   string                       `json:"preview_token"`
				FormatVersion  int                          `json:"format_version"`
				HasAnySolution bool                         `json:"has_any_solution"`
				DuplicateCount int                          `json:"duplicate_count"`
				Problems       []questionsvc.PackageSummary `json:"problems"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &previewResp); err != nil {
			t.Fatal(err)
		}
		if previewResp.Data.FormatVersion != 2 || previewResp.Data.DuplicateCount != wantDup {
			t.Fatalf("预览元数据不符合预期: %+v", previewResp.Data)
		}

		startReq := httptest.NewRequest(http.MethodPost, "/question/import/jobs", strings.NewReader(fmt.Sprintf(
			`{"preview_token":"%s","target_status":"published","duplicate_policy":"draft","verify_solution":false}`,
			previewResp.Data.PreviewToken,
		)))
		startReq.Header.Set("Content-Type", "application/json")
		sw := httptest.NewRecorder()
		r.ServeHTTP(sw, startReq)
		if sw.Code != http.StatusAccepted {
			t.Fatalf("启动导入任务失败: %d %s", sw.Code, sw.Body.String())
		}
		var startResp struct {
			Data models.QuestionImportJob `json:"data"`
		}
		if err := json.Unmarshal(sw.Body.Bytes(), &startResp); err != nil {
			t.Fatal(err)
		}

		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			pw := httptest.NewRecorder()
			r.ServeHTTP(pw, httptest.NewRequest(http.MethodGet, "/question/import/jobs/"+startResp.Data.ID, nil))
			var pollResp struct {
				Data struct {
					Job      models.QuestionImportJob     `json:"job"`
					Problems []questionsvc.PackageSummary `json:"problems"`
				} `json:"data"`
			}
			if err := json.Unmarshal(pw.Body.Bytes(), &pollResp); err != nil {
				t.Fatal(err)
			}
			if pollResp.Data.Job.State == "completed" {
				return pollResp.Data.Problems, pollResp.Data.Job
			}
			if pollResp.Data.Job.State == "failed" {
				t.Fatalf("异步导入任务失败: %s", pollResp.Data.Job.ErrorMessage)
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal("等待异步导入完成超时")
		return nil, models.QuestionImportJob{}
	}

	firstItems, firstJob := uploadAndRun(0)
	n := len(firstItems)
	if n == 0 || firstJob.PublishedCount != n || firstJob.FailedCount != 0 {
		t.Fatalf("首次导入统计异常: job=%+v count=%d", firstJob, n)
	}

	secondItems, secondJob := uploadAndRun(n)
	if secondJob.DraftCount != n || secondJob.PublishedCount != 0 {
		t.Fatalf("二次重号导入应全部降级为草稿: job=%+v count=%d", secondJob, len(secondItems))
	}
	for _, item := range secondItems {
		if item.Action != "conflict_draft" {
			t.Fatalf("预期 action=conflict_draft，实际 %+v", item)
		}
	}
}
