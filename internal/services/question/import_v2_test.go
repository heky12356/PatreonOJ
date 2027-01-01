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

	"patreonoj/internal/config"
	"patreonoj/internal/models"
	"patreonoj/internal/services/learning"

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

func TestReadPackageV2_DynamicImportLimitsAndMetaOnlyMemoryRelease(t *testing.T) {
	previous := config.GlobalConfig
	t.Cleanup(func() {
		config.GlobalConfig = previous
	})

	// 构造单题测试点总大小约 1.2 MiB 的合法 v2 题包
	largeInput := bytes.Repeat([]byte("a"), 700<<10)
	largeOutput := bytes.Repeat([]byte("b"), 600<<10)
	pngBytes := makeTestPNG(t, 8, 8)
	rawZip := zipBytesFixture(t, map[string][]byte{
		"P1/problem.json":   []byte(`{"format_version":2,"question_id":"BIG01","title":"大测试点容量测试","difficulty":"中等"}`),
		"P1/statement.md":   []byte("题面 ![图](assets/fig.png)"),
		"P1/assets/fig.png": pngBytes,
		"P1/samples/01.in":  []byte("1\n"),
		"P1/samples/01.out": []byte("1\n"),
		"P1/tests/01.in":    largeInput,
		"P1/tests/01.out":   largeOutput,
	})

	// 将配置下调为 1 MiB 时，应按动态配置拦截并在错误信息中提示 1 MiB
	config.GlobalConfig = &config.Config{
		Import: config.ImportConfig{
			MaxArchiveMB:    256,
			MaxExpandedMB:   512,
			MaxProblemIOMB:  1,
			MaxSingleCaseMB: 64,
		},
	}
	_, err := readPackageArchive(bytes.NewReader(rawZip), int64(len(rawZip)))
	if err == nil || !strings.Contains(err.Error(), "单题所有测试用例输入输出总大小不能超过 1 MiB") {
		t.Fatalf("期望按动态配置 1 MiB 拦截超限单题，实际错误: %v", err)
	}

	// 恢复默认 256 MiB 配置后，全量解析与仅元数据预览均应通过，且仅元数据预览释放大字节载荷
	config.GlobalConfig = nil
	metaPkg, err := readPackageArchiveMetaOnly(bytes.NewReader(rawZip), int64(len(rawZip)))
	if err != nil {
		t.Fatalf("默认 256 MiB 配置下预览解析失败: %v", err)
	}
	if len(metaPkg.Problems) != 1 || metaPkg.Problems[0].summary.Hidden != 1 || metaPkg.Problems[0].summary.Assets != 1 {
		t.Fatalf("预览摘要计数异常: %+v", metaPkg.Problems)
	}
	if len(metaPkg.Problems[0].cases) != 0 || len(metaPkg.Problems[0].assets) != 0 {
		t.Fatalf("仅元数据预览模式应释放测试点与插图字节载荷以降低内存峰值")
	}
}

// TestReadPackageV2_ExternalArchiveDir 用于可选外部题包目录全量校验：设置 OJ_PACKAGE_V2_DIR 时遍历校验目录下所有 ZIP 分包
func TestReadPackageV2_ExternalArchiveDir(t *testing.T) {
	dir := strings.TrimSpace(os.Getenv("OJ_PACKAGE_V2_DIR"))
	if dir == "" {
		t.Skip("未设置 OJ_PACKAGE_V2_DIR，跳过外部题包目录批量校验")
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.zip"))
	if err != nil {
		t.Fatalf("扫描目录失败: %v", err)
	}
	if len(matches) == 0 {
		t.Fatalf("目录 %s 下未找到任何 .zip 题包", dir)
	}
	for _, zipPath := range matches {
		name := filepath.Base(zipPath)
		f, err := os.Open(zipPath)
		if err != nil {
			t.Fatalf("打开题包 %s 失败: %v", name, err)
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			t.Fatalf("读取题包 %s 大小失败: %v", name, err)
		}
		metaPkg, err := readPackageArchiveMetaOnly(f, info.Size())
		if err != nil {
			f.Close()
			t.Fatalf("题包 %s 预览解析失败: %v", name, err)
		}
		fullPkg, err := readPackageArchive(f, info.Size())
		f.Close()
		if err != nil {
			t.Fatalf("题包 %s 全量解析失败: %v", name, err)
		}
		if len(metaPkg.Problems) != len(fullPkg.Problems) {
			t.Fatalf("题包 %s 预览与全量解析题数不一致: meta=%d full=%d", name, len(metaPkg.Problems), len(fullPkg.Problems))
		}
		var maxProblemIO, maxCaseFile, totalIO int64
		maxProblemID := ""
		totalCases := 0
		for _, p := range fullPkg.Problems {
			var pIO int64
			for _, tc := range p.cases {
				inLen := int64(len(tc.input))
				outLen := int64(len(tc.output))
				pIO += inLen + outLen
				totalCases++
				if inLen > maxCaseFile {
					maxCaseFile = inLen
				}
				if outLen > maxCaseFile {
					maxCaseFile = outLen
				}
			}
			totalIO += pIO
			if pIO > maxProblemIO {
				maxProblemIO = pIO
				maxProblemID = p.summary.QuestionID
			}
		}
		t.Logf("通过校验 %s：格式=v%d，ZIP=%.2f MiB，题数=%d，总测试点=%d，测试数据总计=%.2f MiB，最大单题=%s(%.2f MiB)，最大单文件=%.2f MiB",
			name,
			fullPkg.FormatVersion,
			float64(info.Size())/(1024*1024),
			len(fullPkg.Problems),
			totalCases,
			float64(totalIO)/(1024*1024),
			maxProblemID,
			float64(maxProblemIO)/(1024*1024),
			float64(maxCaseFile)/(1024*1024),
		)
	}
}

func TestImportJobAutoConceptsSetsManualFalseAndRebuildsCoordinates(t *testing.T) {
	db := newQuestionServiceTestDB(t)
	if err := db.AutoMigrate(&models.QuestionImportJob{}, &models.QuestionCoordinate{}, &models.QuestionRelationEdge{}); err != nil {
		t.Fatalf("迁移异步导入与四维坐标表失败: %v", err)
	}
	sqlDB, _ := db.DB()
	models.ClearMissingCoordTable(sqlDB)
	if err := models.InstallPracticeMap(db); err != nil {
		t.Fatalf("安装基础知识目录失败: %v", err)
	}
	if err := models.InstallPrerequisiteSeeds(db); err != nil {
		t.Fatalf("安装先修依赖种子失败: %v", err)
	}
	if err := models.InstallExtendedCatalogV2(db); err != nil {
		t.Fatalf("安装蓝桥杯扩展目录 v2 失败: %v", err)
	}

	store := newMemoryArchiveStore()
	jobSvc := NewImportJobService(db, store, "test-bucket", &mockSolutionVerifier{})
	jobSvc.SetStagingDir(t.TempDir())
	defer func() { _ = jobSvc.Shutdown(context.Background()) }()

	rawZip := zipBytesFixture(t, map[string][]byte{
		"package.json": []byte(`{"format_version": 2, "pack_id": "lq-auto-test", "default_tags": ["蓝桥杯", "C++B组"]}`),
		"LQ1878/problem.json": []byte(`{
			"format_version": 2,
			"question_id": "LQ1878",
			"title": "青蛙跳杯子",
			"difficulty": "中等",
			"time_limit": 2000,
			"memory_limit": 256,
			"auto_concepts": true,
			"tags": ["BFS 状态搜索"],
			"verify_solution": "solutions/ac.cpp"
		}`),
		"LQ1878/statement.md":   []byte("给定初始杯子状态与目标状态，求最少跳跃次数。"),
		"LQ1878/samples/01.in":  []byte("*WWBB\nWWBB*\n"),
		"LQ1878/samples/01.out": []byte("2\n"),
		"LQ1878/tests/01.in":    []byte("*W B\nW B*\n"),
		"LQ1878/tests/01.out":   []byte("1\n"),
		"LQ1878/solutions/ac.cpp": []byte(`
#include <bits/stdc++.h>
using namespace std;
int main() {
    queue<string> q;
    unordered_map<string, int> dist;
    string s = "init";
    q.push(s);
    dist[s] = 0;
    while (!q.empty()) {
        string cur = q.front();
        q.pop();
    }
    return 0;
}
`),
	})

	archivePath := filepath.Join(t.TempDir(), "lq-auto-test.zip")
	if err := os.WriteFile(archivePath, rawZip, 0o600); err != nil {
		t.Fatalf("写入临时题包失败: %v", err)
	}

	preview, err := jobSvc.CreatePreview(context.Background(), "admin-1", "lq-auto-test.zip", archivePath, int64(len(rawZip)))
	if err != nil {
		t.Fatalf("创建导入预览失败: %v", err)
	}
	if _, err := jobSvc.StartJob(context.Background(), "admin-1", StartImportJobInput{
		PreviewToken:    preview.PreviewToken,
		TargetStatus:    "published",
		DuplicatePolicy: "draft",
		VerifySolution:  false,
	}); err != nil {
		t.Fatalf("启动异步导入任务失败: %v", err)
	}

	detail := waitForImportJobDone(t, jobSvc, preview.PreviewToken)
	if detail.Job.State != "completed" || detail.Job.PublishedCount != 1 {
		t.Fatalf("异步导入任务未正常完成: %+v", detail.Job)
	}

	// 核实落库题目 manual_concepts 确实为 false（彻底消除 GORM 零值更新跳过隐患）
	var q models.Question
	if err := db.Where("question_id = ?", "LQ1878").First(&q).Error; err != nil {
		t.Fatalf("查询导入题目失败: %v", err)
	}
	if q.ManualConcepts {
		t.Fatalf("auto_concepts=true 的题目导入后 manual_concepts 必须为 false，实际为 true")
	}

	// 调用全库四维坐标重算并验证自动识别标程与短语标签成功入图
	learnSvc := learning.NewLearningService(db)
	summary, err := learnSvc.RebuildCoordinates()
	if err != nil {
		t.Fatalf("重算四维坐标失败: %v", err)
	}
	if summary.ReviewNeededQuestions != 0 || summary.AutoLinkedQuestions < 1 {
		t.Fatalf("期望导入题目自动提取标程与短语特征入图，实际 summary=%+v", summary)
	}
	inbox, err := learnSvc.CoordinateInbox(1, 10, "all", "LQ1878")
	if err != nil || len(inbox.Items) != 1 {
		t.Fatalf("收件箱查询导入题目失败: %+v %v", inbox, err)
	}
	if inbox.Items[0].ReviewNeeded || inbox.Items[0].IsManual || len(inbox.Items[0].Concepts) == 0 {
		t.Fatalf("导入题目应处于已自动入图状态（review_needed=false, is_manual=false 且含概念）: %+v", inbox.Items[0])
	}
}
