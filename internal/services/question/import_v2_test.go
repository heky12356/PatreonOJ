package question

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"patreonoj/internal/models"

	"github.com/minio/minio-go/v7"
)

// makeTestPNG 生成合法的最小 PNG 图片字节，供 v2 插图解析与上传单测使用
func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("生成测试 PNG 失败: %v", err)
	}
	return buf.Bytes()
}

// zipBytesFixture 将文本与二进制条目打包为内存 ZIP，支持 v2 插图测试
func zipBytesFixture(t *testing.T, files map[string][]byte) []byte {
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

type memoryArchiveStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemoryArchiveStore() *memoryArchiveStore {
	return &memoryArchiveStore{objects: make(map[string][]byte)}
}

func (s *memoryArchiveStore) UploadFile(_ context.Context, _, key string, r io.Reader, size int64, _ string) (minio.UploadInfo, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return minio.UploadInfo{}, err
	}
	if int64(len(data)) != size {
		return minio.UploadInfo{}, errors.New("上传长度不一致")
	}
	s.mu.Lock()
	s.objects[key] = data
	s.mu.Unlock()
	return minio.UploadInfo{Size: size}, nil
}

func (s *memoryArchiveStore) DeleteFile(_ context.Context, _, key string) error {
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	return nil
}

func (s *memoryArchiveStore) GetObjectBytes(_ context.Context, _, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, errors.New("对象不存在")
	}
	return append([]byte(nil), data...), nil
}

type mockSolutionVerifier struct {
	mu      sync.Mutex
	results map[int]SolutionVerifyResult
	byCode  map[string]SolutionVerifyResult
	calls   int
}

func (m *mockSolutionVerifier) VerifySolution(_ context.Context, _ string, questionPK int, code, _ string) (SolutionVerifyResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if res, ok := m.byCode[strings.TrimSpace(code)]; ok {
		return res, nil
	}
	if res, ok := m.results[questionPK]; ok {
		return res, nil
	}
	return SolutionVerifyResult{Verdict: "AC", PassedCases: 2, TotalCases: 2}, nil
}

func waitForImportJobDone(t *testing.T, svc *ImportJobService, jobID string) *ImportJobDetail {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		detail, err := svc.GetJob(context.Background(), jobID)
		if err != nil {
			t.Fatalf("查询任务失败: %v", err)
		}
		if detail.Job.State == "completed" || detail.Job.State == "failed" {
			return detail
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待异步导入任务 %s 完成超时", jobID)
	return nil
}

func TestReadPackageV2_AssetsSolutionsCasesAndManifest(t *testing.T) {
	pngBytes := makeTestPNG(t, 16, 16)
	rawZip := zipBytesFixture(t, map[string][]byte{
		"package.json": []byte(`{
			"format_version": 2,
			"pack_id": "lq-test",
			"default_tags": ["蓝桥杯", "2023"],
			"edges": [{"from": "LQ1001", "to": "LQ1002", "type": "PREREQUISITE"}]
		}`),
		"LQ1001/problem.json": []byte(`{
			"format_version": 2,
			"question_id": "LQ1001",
			"title": "插图与标程测试",
			"difficulty": "中等",
			"time_limit": 2000,
			"memory_limit": 256,
			"concepts": ["BFS", "未录入概念词"],
			"tags": ["省赛"],
			"verify_solution": "solutions/ac.cpp",
			"source": {"contest": "蓝桥杯"}
		}`),
		"LQ1001/statement.md":     []byte("## 题面\n\n![图1](assets/fig1.png)\n![图2](./assets/fig1.png)\n"),
		"LQ1001/editorial.md":     []byte("私有题解"),
		"LQ1001/assets/fig1.png":  pngBytes,
		"LQ1001/samples/01.in":    []byte("1 2\r\n"),
		"LQ1001/samples/01.out":   []byte("3\r\n"),
		"LQ1001/tests/cases.json": []byte(`[{"name":"01","note":"最小边界"},{"name":"02","purpose":"随机压力测试"}]`),
		"LQ1001/tests/01.in":      []byte("10 20\r\n"),
		"LQ1001/tests/01.out":     []byte("30\r\n"),
		"LQ1001/tests/02.in":      []byte("100 200\r\n"),
		"LQ1001/tests/02.ans":     []byte("300\r\n"),
		"LQ1001/solutions/ac.cpp": []byte("#include <iostream>\nint main(){return 0;}\n"),
	})

	pkg, err := readPackageArchive(bytes.NewReader(rawZip), int64(len(rawZip)))
	if err != nil {
		t.Fatalf("解析合法 v2 题包失败: %v", err)
	}
	if pkg.FormatVersion != 2 || len(pkg.Problems) != 1 {
		t.Fatalf("版本或题数异常: ver=%d len=%d", pkg.FormatVersion, len(pkg.Problems))
	}
	p := pkg.Problems[0]
	if !p.summary.AutoConcepts || p.summary.Assets != 1 || !p.summary.HasSolution || p.summary.SolutionLang != "cpp" {
		t.Fatalf("v2 摘要字段异常: %+v", p.summary)
	}
	if len(p.cases) != 3 || p.cases[0].ordinal != 1 || p.cases[1].ordinal != 2 || p.cases[2].ordinal != 3 {
		t.Fatalf("测试点序号异常: %+v", p.cases)
	}
	if p.cases[1].note != "最小边界" || p.cases[2].note != "随机压力测试" {
		t.Fatalf("测试点说明未正确读取: %+v", p.cases)
	}
	if bytes.Contains(p.cases[0].input, []byte("\r\n")) || bytes.Contains(p.cases[1].output, []byte("\r\n")) {
		t.Fatalf("v2 测试点未规范化 CRLF 换行符")
	}

	// 校验拦截非法图片格式（如 SVG）
	badZip := zipBytesFixture(t, map[string][]byte{
		"problem.json":    []byte(`{"format_version":2,"question_id":"BAD1","title":"非法图"}`),
		"statement.md":    []byte("body"),
		"assets/evil.svg": []byte(`<svg></svg>`),
		"samples/01.in":   []byte("1\n"),
		"samples/01.out":  []byte("1\n"),
		"tests/01.in":     []byte("2\n"),
		"tests/01.out":    []byte("2\n"),
	})
	if _, err := readPackageArchive(bytes.NewReader(badZip), int64(len(badZip))); err == nil {
		t.Fatalf("应拒绝 SVG 格式插图")
	}
}

func TestImportJobService_PreviewVerifyConflictAndPolicies(t *testing.T) {
	db := newQuestionServiceTestDB(t)
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	if err := models.InstallPracticeMap(db); err != nil {
		t.Fatal(err)
	}

	// 预置一道已发布的 LQ2003，用于验证重号自动降级为独立草稿 conflict_draft
	existingPub := models.Question{
		QuestionId: "LQ2003",
		Title:      "线上已有正式版",
		Content:    "old",
		Difficulty: "简单",
		Status:     "published",
	}
	if err := db.Create(&existingPub).Error; err != nil {
		t.Fatal(err)
	}

	store := newMemoryArchiveStore()
	verifier := &mockSolutionVerifier{
		byCode: map[string]SolutionVerifyResult{
			"// ac-code": {Verdict: "AC", PassedCases: 2, TotalCases: 2},
			"// wa-code": {Verdict: "WA", PassedCases: 1, TotalCases: 2, Message: "第 2 组输出不匹配"},
		},
	}
	jobSvc := NewImportJobService(db, store, "test-bucket", verifier)
	jobSvc.SetStagingDir(t.TempDir())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = jobSvc.Shutdown(ctx)
	}()

	pngBytes := makeTestPNG(t, 8, 8)
	rawZip := zipBytesFixture(t, map[string][]byte{
		"package.json": []byte(`{
			"format_version": 2,
			"default_tags": ["蓝桥杯"],
			"edges": [{"from":"LQ2001","to":"LQ2003","type":"PREREQUISITE"}]
		}`),
		"LQ2001/problem.json":     []byte(`{"format_version":2,"question_id":"LQ2001","title":"自检通过题","difficulty":"中等","concepts":["BFS","未录入词"],"tags":["省赛"]}`),
		"LQ2001/statement.md":     []byte("题面插图 ![pic](assets/fig.png)"),
		"LQ2001/assets/fig.png":   pngBytes,
		"LQ2001/samples/01.in":    []byte("1\r\n"),
		"LQ2001/samples/01.out":   []byte("1\r\n"),
		"LQ2001/tests/01.in":      []byte("2\r\n"),
		"LQ2001/tests/01.out":     []byte("2\r\n"),
		"LQ2001/solutions/ac.cpp": []byte("// ac-code"),

		"LQ2002/problem.json":     []byte(`{"format_version":2,"question_id":"LQ2002","title":"自检失败题","difficulty":"困难"}`),
		"LQ2002/statement.md":     []byte("WA 题面"),
		"LQ2002/samples/01.in":    []byte("1\n"),
		"LQ2002/samples/01.out":   []byte("1\n"),
		"LQ2002/tests/01.in":      []byte("2\n"),
		"LQ2002/tests/01.out":     []byte("2\n"),
		"LQ2002/solutions/wa.cpp": []byte("// wa-code"),

		"LQ2003/problem.json":     []byte(`{"format_version":2,"question_id":"LQ2003","title":"重号新版本","difficulty":"简单"}`),
		"LQ2003/statement.md":     []byte("重号题面"),
		"LQ2003/samples/01.in":    []byte("1\n"),
		"LQ2003/samples/01.out":   []byte("1\n"),
		"LQ2003/tests/01.in":      []byte("2\n"),
		"LQ2003/tests/01.out":     []byte("2\n"),
		"LQ2003/solutions/ac.cpp": []byte("// ac-code"),
	})

	writeTempZip := func(name string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, rawZip, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. 预览不应因 LQ2003 重号报错，且正确回传 duplicate_count 与 has_any_solution
	preview, err := jobSvc.CreatePreview(context.Background(), "admin-1", "batch.zip", writeTempZip("p1.zip"), int64(len(rawZip)))
	if err != nil {
		t.Fatalf("预览失败: %v", err)
	}
	if preview.FormatVersion != 2 || !preview.HasAnySolution || preview.DuplicateCount != 1 || len(preview.Problems) != 3 {
		t.Fatalf("预览结果异常: %+v", preview)
	}
	if preview.Problems[2].ExistingPublishedID != existingPub.Id {
		t.Fatalf("未识别已有已发布版本: %+v", preview.Problems[2])
	}

	// 2. 启动异步导入（目标发布 + 开启标程自检 + 重号另存为独立草稿）
	started, err := jobSvc.StartJob(context.Background(), "admin-1", StartImportJobInput{
		PreviewToken:    preview.PreviewToken,
		TargetStatus:    "published",
		DuplicatePolicy: "draft",
		VerifySolution:  true,
	})
	if err != nil {
		t.Fatalf("启动任务失败: %v", err)
	}
	detail := waitForImportJobDone(t, jobSvc, started.ID)
	if detail.Job.State != "completed" {
		t.Fatalf("任务未完成: %+v", detail.Job)
	}
	if detail.Job.CreatedCount != 3 || detail.Job.PublishedCount != 1 || detail.Job.DraftCount != 2 || detail.Job.FailedCount != 0 {
		t.Fatalf("任务计数异常: %+v", detail.Job)
	}

	actions := map[string]PackageSummary{}
	for _, item := range detail.Problems {
		actions[item.QuestionID] = item
	}
	if actions["LQ2001"].Action != "published" || actions["LQ2001"].Verdict != "AC" {
		t.Fatalf("LQ2001 应自检通过并自动发布: %+v", actions["LQ2001"])
	}
	if actions["LQ2002"].Action != "verify_failed_draft" || actions["LQ2002"].Verdict != "WA" || actions["LQ2002"].PassedCases != 1 {
		t.Fatalf("LQ2002 应因自检 WA 留存草稿: %+v", actions["LQ2002"])
	}
	if actions["LQ2003"].Action != "conflict_draft" {
		t.Fatalf("LQ2003 应因重号自动降级为独立草稿: %+v", actions["LQ2003"])
	}

	// 验证插图 URL 重写与 OSS 对象写入
	var q1 models.Question
	if err := db.First(&q1, actions["LQ2001"].ID).Error; err != nil {
		t.Fatal(err)
	}
	expectedPrefix := "/api/question/"
	if !strings.Contains(q1.Content, expectedPrefix) || strings.Contains(q1.Content, "(assets/fig.png)") {
		t.Fatalf("题面插图链接未重写: %s", q1.Content)
	}
	if q1.ManualConcepts {
		t.Fatalf("v2 默认 auto_concepts 应为自动模式（ManualConcepts=false）")
	}

	// 验证 package.json 关系边写入
	var edgeCount int64
	if err := db.Model(&models.QuestionRelationEdge{}).
		Where("from_question_id = ? AND to_question_id = ? AND source = ? AND review_status = ?", "LQ2001", "LQ2003", "manual", "approved").
		Count(&edgeCount).Error; err != nil || edgeCount != 1 {
		t.Fatalf("package.json 关系边未写入: count=%d err=%v", edgeCount, err)
	}

	// 3. 验证 duplicate_policy="abort" 在重号时返回 Conflict 错误
	previewAbort, err := jobSvc.CreatePreview(context.Background(), "admin-1", "abort.zip", writeTempZip("p2.zip"), int64(len(rawZip)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = jobSvc.StartJob(context.Background(), "admin-1", StartImportJobInput{
		PreviewToken:    previewAbort.PreviewToken,
		TargetStatus:    "draft",
		DuplicatePolicy: "abort",
	})
	var archiveErr *ArchiveError
	if !errors.As(err, &archiveErr) || !archiveErr.Conflict {
		t.Fatalf("abort 策略遇重号应返回 Conflict 错误，实际: %v", err)
	}

	// 4. 验证 duplicate_policy="skip" 跳过所有已存在题号
	previewSkip, err := jobSvc.CreatePreview(context.Background(), "admin-1", "skip.zip", writeTempZip("p3.zip"), int64(len(rawZip)))
	if err != nil {
		t.Fatal(err)
	}
	skipJob, err := jobSvc.StartJob(context.Background(), "admin-1", StartImportJobInput{
		PreviewToken:    previewSkip.PreviewToken,
		TargetStatus:    "draft",
		DuplicatePolicy: "skip",
	})
	if err != nil {
		t.Fatal(err)
	}
	skipDetail := waitForImportJobDone(t, jobSvc, skipJob.ID)
	if skipDetail.Job.SkippedCount != 3 || skipDetail.Job.CreatedCount != 0 {
		t.Fatalf("skip 策略计数异常: %+v", skipDetail.Job)
	}
}

func TestQuestionService_PublishedUniqueAndDuplicateFilter(t *testing.T) {
	db := newQuestionServiceTestDB(t)
	svc := NewQuestionService(db)

	pub, err := svc.Create(QuestionCreateInput{
		QuestionID: "DUP100",
		Title:      "正式版",
		Difficulty: "简单",
		Status:     "published",
	})
	if err != nil {
		t.Fatalf("创建首个已发布题失败: %v", err)
	}
	// 同题号允许创建草稿
	draft, err := svc.Create(QuestionCreateInput{
		QuestionID: "DUP100",
		Title:      "草稿修订版",
		Difficulty: "简单",
		Status:     "draft",
	})
	if err != nil {
		t.Fatalf("创建重号草稿应放行，实际报错: %v", err)
	}
	// 单独不重号的题目
	if _, err := svc.Create(QuestionCreateInput{
		QuestionID: "SOLO200",
		Title:      "唯一题",
		Difficulty: "简单",
		Status:     "published",
	}); err != nil {
		t.Fatal(err)
	}

	// 尝试直接新建第二个已发布同题号 -> 必须返回 DuplicatePublishedError
	_, err = svc.Create(QuestionCreateInput{
		QuestionID: "DUP100",
		Title:      "非法重复发布",
		Difficulty: "简单",
		Status:     "published",
	})
	var dupErr *DuplicatePublishedError
	if !errors.As(err, &dupErr) || dupErr.ConflictID != pub.Id {
		t.Fatalf("重复新建已发布题应被拦截，实际: %v", err)
	}

	// 尝试把重号草稿改为 published -> 必须返回 DuplicatePublishedError
	pubStatus := "published"
	_, err = svc.UpdateFieldsByID(draft.Id, QuestionUpdateInput{Status: &pubStatus})
	if !errors.As(err, &dupErr) || dupErr.ConflictID != pub.Id {
		t.Fatalf("重号草稿发布应被拦截，实际: %v", err)
	}

	// 后台筛选 duplicate=true：只返回 DUP100 的两条，且按 question_id ASC, id DESC 排列
	dupList, err := svc.Search(QuestionFilters{Duplicate: true}, true, 1, 20)
	if err != nil {
		t.Fatalf("筛选重号失败: %v", err)
	}
	if dupList.TotalCnt != 2 || len(dupList.Result) != 2 {
		t.Fatalf("重号筛选条数异常: %+v", dupList)
	}
	if dupList.Result[0].Id != draft.Id || dupList.Result[1].Id != pub.Id {
		t.Fatalf("重号排序应按 question_id ASC, id DESC，实际: %+v", dupList.Result)
	}
	if dupList.DuplicateCounts["DUP100"] != 2 {
		t.Fatalf("duplicate_counts 统计异常: %+v", dupList.DuplicateCounts)
	}
}
