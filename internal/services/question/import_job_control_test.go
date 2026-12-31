package question

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"patreonoj/internal/models"

	"gorm.io/gorm"
)

// blockingSolutionVerifier 使用可控阻塞通道模拟标程沙箱评测耗时，便于精确测试并发暂停与取消
type blockingSolutionVerifier struct {
	db      *gorm.DB
	mu      sync.Mutex
	calls   int
	entered chan int
	release chan struct{}
}

func newBlockingSolutionVerifier(db *gorm.DB) *blockingSolutionVerifier {
	return &blockingSolutionVerifier{
		db:      db,
		entered: make(chan int, 16),
		release: make(chan struct{}, 16),
	}
}

func (v *blockingSolutionVerifier) VerifySolution(ctx context.Context, userID string, questionPK int, code, language string) (SolutionVerifyResult, error) {
	v.mu.Lock()
	v.calls++
	callIdx := v.calls
	v.mu.Unlock()

	// 写入一条模拟内部自检提交，用于校验取消回滚时能正确清理本次任务产生的内部提交
	if v.db != nil && v.db.Migrator().HasTable(&models.Submission{}) {
		sub := models.NewSubmission(userID, questionPK, code, language)
		sub.IsPublic = false
		sub.Status = "completed"
		sub.Verdict = "AC"
		_ = v.db.Select("*").Create(sub).Error
	}

	v.entered <- callIdx
	select {
	case <-v.release:
		return SolutionVerifyResult{Verdict: "AC", PassedCases: 2, TotalCases: 2}, nil
	case <-ctx.Done():
		return SolutionVerifyResult{Verdict: "SE", Message: "自检已取消"}, ctx.Err()
	}
}

func (v *blockingSolutionVerifier) callCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

// buildThreeProblemControlZip 构造包含 3 道自带标程题目的标准 v2 测试题包
func buildThreeProblemControlZip(t *testing.T) []byte {
	t.Helper()
	return zipBytesFixture(t, map[string][]byte{
		"P001/problem.json":     []byte(`{"format_version":2,"question_id":"CTL001","title":"控制测试题一","difficulty":"简单"}`),
		"P001/statement.md":     []byte("题面一"),
		"P001/editorial.md":     []byte("题解一"),
		"P001/samples/01.in":    []byte("1\n"),
		"P001/samples/01.out":   []byte("1\n"),
		"P001/tests/01.in":      []byte("2\n"),
		"P001/tests/01.out":     []byte("2\n"),
		"P001/solutions/ac.cpp": []byte("int main(){return 0;}\n"),

		"P002/problem.json":     []byte(`{"format_version":2,"question_id":"CTL002","title":"控制测试题二","difficulty":"中等"}`),
		"P002/statement.md":     []byte("题面二"),
		"P002/editorial.md":     []byte("题解二"),
		"P002/samples/01.in":    []byte("3\n"),
		"P002/samples/01.out":   []byte("3\n"),
		"P002/tests/01.in":      []byte("4\n"),
		"P002/tests/01.out":     []byte("4\n"),
		"P002/solutions/ac.cpp": []byte("int main(){return 0;}\n"),

		"P003/problem.json":     []byte(`{"format_version":2,"question_id":"CTL003","title":"控制测试题三","difficulty":"困难"}`),
		"P003/statement.md":     []byte("题面三"),
		"P003/editorial.md":     []byte("题解三"),
		"P003/samples/01.in":    []byte("5\n"),
		"P003/samples/01.out":   []byte("5\n"),
		"P003/tests/01.in":      []byte("6\n"),
		"P003/tests/01.out":     []byte("6\n"),
		"P003/solutions/ac.cpp": []byte("int main(){return 0;}\n"),
	})
}

func waitForImportJobState(t *testing.T, svc *ImportJobService, jobID, targetState string) *ImportJobDetail {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		detail, err := svc.GetJob(context.Background(), jobID)
		if err != nil {
			t.Fatalf("查询任务失败: %v", err)
		}
		if detail.Job.State == targetState {
			return detail
		}
		time.Sleep(15 * time.Millisecond)
	}
	detail, _ := svc.GetJob(context.Background(), jobID)
	t.Fatalf("等待任务 %s 进入状态 %s 超时，当前状态: %+v", jobID, targetState, detail.Job)
	return nil
}

func TestImportJobService_PauseAndResumeFromCheckpoint(t *testing.T) {
	db := newQuestionServiceTestDB(t)
	if err := db.AutoMigrate(&models.Submission{}); err != nil {
		t.Fatal(err)
	}
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	if err := models.InstallPracticeMap(db); err != nil {
		t.Fatal(err)
	}

	store := newMemoryArchiveStore()
	verifier := newBlockingSolutionVerifier(db)
	jobSvc := NewImportJobService(db, store, "test-bucket", verifier)
	jobSvc.SetStagingDir(t.TempDir())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = jobSvc.Shutdown(ctx)
	}()

	rawZip := buildThreeProblemControlZip(t)
	zipPath := filepath.Join(t.TempDir(), "pause-resume.zip")
	if err := os.WriteFile(zipPath, rawZip, 0o600); err != nil {
		t.Fatal(err)
	}

	preview, err := jobSvc.CreatePreview(context.Background(), "admin-1", "pause-resume.zip", zipPath, int64(len(rawZip)))
	if err != nil {
		t.Fatalf("创建预览失败: %v", err)
	}

	// 启动任务：初始目标为草稿且开启标程自检
	started, err := jobSvc.StartJob(context.Background(), "admin-1", StartImportJobInput{
		PreviewToken:    preview.PreviewToken,
		TargetStatus:    "draft",
		DuplicatePolicy: "draft",
		VerifySolution:  true,
	})
	if err != nil {
		t.Fatalf("启动任务失败: %v", err)
	}

	// 等待第 1 题进入沙箱自检阻塞点
	select {
	case callIdx := <-verifier.entered:
		if callIdx != 1 {
			t.Fatalf("预期第 1 题进入自检，实际为第 %d 次调用", callIdx)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待第 1 题进入标程自检超时")
	}

	// 运行中请求暂停：应先进入 pausing
	pausedReq, err := jobSvc.PauseJob(context.Background(), "admin-1", started.ID)
	if err != nil {
		t.Fatalf("请求暂停失败: %v", err)
	}
	if pausedReq.Job.State != "pausing" {
		t.Fatalf("运行中暂停应先进入 pausing，实际为 %s", pausedReq.Job.State)
	}

	// 放行第 1 题标程自检，使其收尾后精准停在 paused（ProcessedProblems == 1）
	verifier.release <- struct{}{}
	pausedDetail := waitForImportJobState(t, jobSvc, started.ID, "paused")
	if pausedDetail.Job.ProcessedProblems != 1 || pausedDetail.Job.CreatedCount != 1 || pausedDetail.Job.DraftCount != 1 {
		t.Fatalf("暂停断点统计异常: %+v", pausedDetail.Job)
	}
	if len(pausedDetail.Problems) != 1 || pausedDetail.Problems[0].QuestionID != "CTL001" {
		t.Fatalf("暂停时已完成题目结果异常: %+v", pausedDetail.Problems)
	}
	if pausedDetail.Job.ArchivePath == "" {
		t.Fatal("暂停后不应清空 ArchivePath")
	}
	if _, err := os.Stat(pausedDetail.Job.ArchivePath); err != nil {
		t.Fatalf("暂停后暂存 ZIP 文件应保留，实际读取失败: %v", err)
	}

	// 继续导入并动态调整配置：后续题目改为 published 且关闭标程自检
	verifyFalse := false
	resumed, err := jobSvc.ResumeJob(context.Background(), "admin-1", started.ID, ResumeImportJobInput{
		TargetStatus:   "published",
		VerifySolution: &verifyFalse,
	})
	if err != nil {
		t.Fatalf("继续导入失败: %v", err)
	}
	if resumed.Job.State != "queued" && resumed.Job.State != "running" && resumed.Job.State != "completed" {
		t.Fatalf("继续导入后状态异常: %s", resumed.Job.State)
	}

	finalDetail := waitForImportJobDone(t, jobSvc, started.ID)
	if finalDetail.Job.State != "completed" {
		t.Fatalf("续跑后任务未完成: %+v", finalDetail.Job)
	}
	if finalDetail.Job.ProcessedProblems != 3 || finalDetail.Job.CreatedCount != 3 || finalDetail.Job.DraftCount != 1 || finalDetail.Job.PublishedCount != 2 {
		t.Fatalf("续跑完成后统计异常: %+v", finalDetail.Job)
	}
	if len(finalDetail.Problems) != 3 {
		t.Fatalf("续跑完成后结果条数异常: %+v", finalDetail.Problems)
	}
	// 第 1 题绝不能重复创建，库内总计应恰好只有 3 题
	var totalQuestions int64
	if err := db.Model(&models.Question{}).Count(&totalQuestions).Error; err != nil || totalQuestions != 3 {
		t.Fatalf("库内题目总数应为 3，实际 %d (err=%v)", totalQuestions, err)
	}
	// 关闭标程自检后，第 2、3 题不应再调用标程评测，总调用次数仍为 1
	if verifier.callCount() != 1 {
		t.Fatalf("恢复后关闭标程自检，总自检调用次数应为 1，实际 %d", verifier.callCount())
	}
	// 终态完成后应清理暂存 ZIP 文件
	if _, err := os.Stat(pausedDetail.Job.ArchivePath); !os.IsNotExist(err) {
		t.Fatalf("任务完成后应删除暂存 ZIP 文件，实际 err=%v", err)
	}
}

func TestImportJobService_CancelReturnToPreviewWithRollbackAndRestart(t *testing.T) {
	db := newQuestionServiceTestDB(t)
	if err := db.AutoMigrate(&models.Submission{}); err != nil {
		t.Fatal(err)
	}
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	if err := models.InstallPracticeMap(db); err != nil {
		t.Fatal(err)
	}

	store := newMemoryArchiveStore()
	verifier := newBlockingSolutionVerifier(db)
	jobSvc := NewImportJobService(db, store, "test-bucket", verifier)
	jobSvc.SetStagingDir(t.TempDir())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = jobSvc.Shutdown(ctx)
	}()

	rawZip := buildThreeProblemControlZip(t)
	zipPath := filepath.Join(t.TempDir(), "cancel-preview.zip")
	if err := os.WriteFile(zipPath, rawZip, 0o600); err != nil {
		t.Fatal(err)
	}

	preview, err := jobSvc.CreatePreview(context.Background(), "admin-1", "cancel-preview.zip", zipPath, int64(len(rawZip)))
	if err != nil {
		t.Fatalf("创建预览失败: %v", err)
	}

	started, err := jobSvc.StartJob(context.Background(), "admin-1", StartImportJobInput{
		PreviewToken:    preview.PreviewToken,
		TargetStatus:    "published",
		DuplicatePolicy: "draft",
		VerifySolution:  true,
	})
	if err != nil {
		t.Fatalf("启动任务失败: %v", err)
	}

	// 放行第 1 题，等第 2 题阻塞在标程自检中
	<-verifier.entered
	verifier.release <- struct{}{}
	select {
	case callIdx := <-verifier.entered:
		if callIdx != 2 {
			t.Fatalf("预期第 2 题进入自检，实际为 %d", callIdx)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待第 2 题进入自检超时")
	}

	// 第 2 题运行半途中取消：要求退回解析预览并回滚已创建题目
	cancelRes, err := jobSvc.CancelJob(context.Background(), "admin-1", started.ID, CancelImportJobInput{
		ReturnTo:        "preview",
		RollbackCreated: true,
	})
	if err != nil {
		t.Fatalf("取消并退回预览失败: %v", err)
	}
	if cancelRes.Job.State != "previewed" || cancelRes.Job.ProcessedProblems != 0 || cancelRes.Job.CreatedCount != 0 {
		t.Fatalf("退回预览后任务状态未重置: %+v", cancelRes.Job)
	}
	if cancelRes.Preview == nil || cancelRes.Preview.PreviewToken != started.ID || cancelRes.Preview.DuplicateCount != 0 || len(cancelRes.Preview.Problems) != 3 {
		t.Fatalf("退回预览返回的 preview 数据异常: %+v", cancelRes.Preview)
	}
	if _, err := os.Stat(cancelRes.Job.ArchivePath); err != nil {
		t.Fatalf("退回预览后暂存 ZIP 必须保留: %v", err)
	}

	// 校验数据库与对象存储已彻底回滚（第 1 题已完成 + 第 2 题半成品均应被删除）
	var qCnt, tcCnt, refCnt, subCnt int64
	_ = db.Model(&models.Question{}).Count(&qCnt).Error
	_ = db.Model(&models.TestCase{}).Count(&tcCnt).Error
	_ = db.Model(&models.QuestionReference{}).Count(&refCnt).Error
	_ = db.Model(&models.Submission{}).Count(&subCnt).Error
	if qCnt != 0 || tcCnt != 0 || refCnt != 0 || subCnt != 0 {
		t.Fatalf("回滚后数据库仍有残留记录: q=%d tc=%d ref=%d sub=%d", qCnt, tcCnt, refCnt, subCnt)
	}
	store.mu.Lock()
	remainingObjs := len(store.objects)
	store.mu.Unlock()
	if remainingObjs != 0 {
		t.Fatalf("回滚后对象存储测试文件应全部清除，实际残留 %d 个", remainingObjs)
	}

	// 使用同一 preview_token 重新配置并再次启动导入（关闭自检以快速跑完）
	restarted, err := jobSvc.StartJob(context.Background(), "admin-1", StartImportJobInput{
		PreviewToken:    cancelRes.Preview.PreviewToken,
		TargetStatus:    "published",
		DuplicatePolicy: "draft",
		VerifySolution:  false,
	})
	if err != nil {
		t.Fatalf("退回预览后重新启动导入失败: %v", err)
	}
	finalDetail := waitForImportJobDone(t, jobSvc, restarted.ID)
	if finalDetail.Job.State != "completed" || finalDetail.Job.PublishedCount != 3 {
		t.Fatalf("重新导入未按预期全部发布: %+v", finalDetail.Job)
	}
}

func TestImportJobService_CancelDiscardKeepCreatedAndCancelPreviewed(t *testing.T) {
	db := newQuestionServiceTestDB(t)
	if err := db.AutoMigrate(&models.Submission{}); err != nil {
		t.Fatal(err)
	}
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	if err := models.InstallPracticeMap(db); err != nil {
		t.Fatal(err)
	}

	store := newMemoryArchiveStore()
	verifier := newBlockingSolutionVerifier(db)
	jobSvc := NewImportJobService(db, store, "test-bucket", verifier)
	jobSvc.SetStagingDir(t.TempDir())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = jobSvc.Shutdown(ctx)
	}()

	rawZip := buildThreeProblemControlZip(t)

	// 场景 1：暂停后彻底丢弃但不回滚已创建的第 1 题
	zipPath1 := filepath.Join(t.TempDir(), "discard-keep.zip")
	if err := os.WriteFile(zipPath1, rawZip, 0o600); err != nil {
		t.Fatal(err)
	}
	preview1, err := jobSvc.CreatePreview(context.Background(), "admin-1", "discard-keep.zip", zipPath1, int64(len(rawZip)))
	if err != nil {
		t.Fatal(err)
	}
	started1, err := jobSvc.StartJob(context.Background(), "admin-1", StartImportJobInput{
		PreviewToken:    preview1.PreviewToken,
		TargetStatus:    "draft",
		DuplicatePolicy: "draft",
		VerifySolution:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	<-verifier.entered
	if _, err := jobSvc.PauseJob(context.Background(), "admin-1", started1.ID); err != nil {
		t.Fatal(err)
	}
	verifier.release <- struct{}{}
	paused1 := waitForImportJobState(t, jobSvc, started1.ID, "paused")
	archiveToDelete := paused1.Job.ArchivePath

	cancelKeep, err := jobSvc.CancelJob(context.Background(), "admin-1", started1.ID, CancelImportJobInput{
		ReturnTo:        "discard",
		RollbackCreated: false,
	})
	if err != nil {
		t.Fatalf("彻底取消保留题目失败: %v", err)
	}
	if cancelKeep.Job.State != "canceled" || cancelKeep.Preview != nil || cancelKeep.Job.CreatedCount != 1 {
		t.Fatalf("取消保留结果异常: %+v", cancelKeep)
	}
	if _, err := os.Stat(archiveToDelete); !os.IsNotExist(err) {
		t.Fatalf("discard 取消后应立即物理删除暂存 ZIP 文件，实际 err=%v", err)
	}
	var qCnt int64
	if err := db.Model(&models.Question{}).Count(&qCnt).Error; err != nil || qCnt != 1 {
		t.Fatalf("未勾选回滚时应保留已创建的第 1 题，实际数量 %d", qCnt)
	}

	// 场景 2：预览阶段直接调用 cancel(discard)，物理删除暂存 ZIP 并置为 canceled
	zipPath2 := filepath.Join(t.TempDir(), "cancel-previewed.zip")
	if err := os.WriteFile(zipPath2, rawZip, 0o600); err != nil {
		t.Fatal(err)
	}
	preview2, err := jobSvc.CreatePreview(context.Background(), "admin-1", "cancel-previewed.zip", zipPath2, int64(len(rawZip)))
	if err != nil {
		t.Fatal(err)
	}
	cancelPreviewed, err := jobSvc.CancelJob(context.Background(), "admin-1", preview2.PreviewToken, CancelImportJobInput{
		ReturnTo: "discard",
	})
	if err != nil {
		t.Fatalf("预览阶段取消失败: %v", err)
	}
	if cancelPreviewed.Job.State != "canceled" || cancelPreviewed.Job.ArchivePath != "" {
		t.Fatalf("预览阶段取消后状态异常: %+v", cancelPreviewed.Job)
	}
	if _, err := os.Stat(zipPath2); !os.IsNotExist(err) {
		t.Fatalf("预览阶段取消后应删除暂存 ZIP 文件，实际 err=%v", err)
	}

	// 场景 3：验证 CleanupExpiredPreviews 清理过期的 paused 暂存文件
	zipPath3 := filepath.Join(t.TempDir(), "expired-paused.zip")
	if err := os.WriteFile(zipPath3, rawZip, 0o600); err != nil {
		t.Fatal(err)
	}
	expiredPaused := models.QuestionImportJob{
		ID:          "expired-paused-job",
		CreatedBy:   "admin-1",
		Filename:    "expired-paused.zip",
		ArchivePath: zipPath3,
		State:       "paused",
		ExpiresAt:   time.Now().Add(-time.Minute),
	}
	if err := db.Create(&expiredPaused).Error; err != nil {
		t.Fatal(err)
	}
	jobSvc.CleanupExpiredPreviews(context.Background())
	if _, err := os.Stat(zipPath3); !os.IsNotExist(err) {
		t.Fatalf("CleanupExpiredPreviews 应删除过期 paused 任务的暂存文件，实际 err=%v", err)
	}
	var refreshed models.QuestionImportJob
	if err := db.Where("id = ?", "expired-paused-job").First(&refreshed).Error; err != nil {
		t.Fatal(err)
	}
	if refreshed.State != "canceled" || refreshed.ArchivePath != "" {
		t.Fatalf("过期 paused 任务清理后状态异常: %+v", refreshed)
	}
}
