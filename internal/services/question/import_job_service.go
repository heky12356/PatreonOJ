package question

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"patreonoj/internal/graphcache"
	"patreonoj/internal/models"
	judgesvc "patreonoj/internal/services/judge"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	importPreviewTTL       = 30 * time.Minute
	importUploadWorkers    = 6
	importJobQueueCapacity = 64
)

var (
	// ErrImportJobNotFound 表示导入任务或预览令牌不存在
	ErrImportJobNotFound = errors.New("导入任务或预览令牌不存在")
	// ErrImportJobForbidden 表示当前管理员无权操作该预览令牌
	ErrImportJobForbidden = errors.New("无权操作其他管理员创建的预览任务")
	// ErrImportPreviewExpired 表示暂存的预览题包已过期
	ErrImportPreviewExpired = errors.New("预览已过期，请重新上传题包预览")
	// ErrImportJobInvalidState 表示任务当前状态不允许该操作
	ErrImportJobInvalidState = errors.New("该导入任务已启动或已结束，请勿重复提交")
	// ErrImportQueueFull 表示后台导入队列已满或服务正在停机
	ErrImportQueueFull = errors.New("导入任务队列已满，请稍后重试")
)

// SolutionVerifyResult 记录参考标程在线沙箱自检结果
type SolutionVerifyResult struct {
	Verdict     string
	PassedCases int
	TotalCases  int
	Message     string
}

// SolutionVerifier 抽象参考标程沙箱评测能力，便于生产接入 JudgeService 与单测模拟
type SolutionVerifier interface {
	VerifySolution(ctx context.Context, userID string, questionPK int, code, language string) (SolutionVerifyResult, error)
}

// JudgeSolutionVerifier 使用后端判题服务无状态同步执行参考标程全测试点验收，不创建用户提交记录，也不写入个人解题进度
type JudgeSolutionVerifier struct {
	DB           *gorm.DB
	JudgeService *judgesvc.JudgeService
}

func (v *JudgeSolutionVerifier) VerifySolution(ctx context.Context, _ string, questionPK int, code, language string) (SolutionVerifyResult, error) {
	if v == nil || v.DB == nil || v.JudgeService == nil {
		return SolutionVerifyResult{Verdict: "SE", Message: "判题服务未配置"}, errors.New("判题服务未配置")
	}
	var totalCases int64
	_ = v.DB.WithContext(ctx).Model(&models.TestCase{}).Where("question_id = ?", questionPK).Count(&totalCases).Error

	results, verdict, err := v.JudgeService.VerifySolutionContext(ctx, questionPK, code, language)
	if err != nil {
		var compileErr *judgesvc.CompileError
		errVerdict := "SE"
		msg := err.Error()
		if errors.As(err, &compileErr) {
			errVerdict = "CE"
			msg = "标程编译失败：" + compileErr.Error()
		}
		return SolutionVerifyResult{
			Verdict:     errVerdict,
			PassedCases: 0,
			TotalCases:  int(totalCases),
			Message:     msg,
		}, nil
	}

	passed := 0
	for _, r := range results {
		if r.IsCorrect {
			passed++
		}
	}
	total := len(results)
	if total == 0 {
		total = int(totalCases)
	}
	if verdict == "" {
		verdict = "SE"
	}
	return SolutionVerifyResult{
		Verdict:     verdict,
		PassedCases: passed,
		TotalCases:  total,
	}, nil
}

// PreviewImportResult 为预览暂存接口返回的结构化结果
type PreviewImportResult struct {
	PreviewToken   string           `json:"preview_token"`
	FormatVersion  int              `json:"format_version"`
	HasAnySolution bool             `json:"has_any_solution"`
	DuplicateCount int              `json:"duplicate_count"`
	Problems       []PackageSummary `json:"problems"`
}

// StartImportJobInput 为启动异步导入任务的请求参数
type StartImportJobInput struct {
	PreviewToken    string `json:"preview_token"`
	TargetStatus    string `json:"target_status"`
	DuplicatePolicy string `json:"duplicate_policy"`
	VerifySolution  bool   `json:"verify_solution"`
}

// ResumeImportJobInput 为继续异步导入任务的可选配置更新参数
type ResumeImportJobInput struct {
	TargetStatus    string `json:"target_status"`
	DuplicatePolicy string `json:"duplicate_policy"`
	VerifySolution  *bool  `json:"verify_solution"`
}

// CancelImportJobInput 为取消异步导入任务的请求参数
type CancelImportJobInput struct {
	ReturnTo        string `json:"return_to"`        // 取消后去向："preview"（退回解析预览）或 "discard"（默认，彻底丢弃题包）
	RollbackCreated bool   `json:"rollback_created"` // 是否回滚删除本次任务已创建的题目与测试文件
}

// CancelImportJobResult 为取消异步导入任务返回的结果
type CancelImportJobResult struct {
	Job      models.QuestionImportJob `json:"job"`
	Problems []PackageSummary         `json:"problems"`
	Preview  *PreviewImportResult     `json:"preview,omitempty"`
}

// ImportJobDetail 为任务查询接口返回的任务元信息与逐题处理结果
type ImportJobDetail struct {
	Job      models.QuestionImportJob `json:"job"`
	Problems []PackageSummary         `json:"problems"`
}

// activeJobControl 维护单个正在执行的异步导入任务的暂停与取消并发控制信号
type activeJobControl struct {
	pauseRequested  atomic.Bool
	cancelRequested atomic.Bool
	cancelCtx       context.Context
	cancelFn        context.CancelFunc
	done            chan struct{}
}

// ImportJobService 管理题包预览暂存、后台异步导入队列、并发上传与标程自检
type ImportJobService struct {
	db         *gorm.DB
	store      ArchiveStore
	bucket     string
	verifier   SolutionVerifier
	stagingDir string

	ctx        context.Context
	cancel     context.CancelFunc
	queue      chan string
	wg         sync.WaitGroup
	stopMu     sync.Mutex
	stopped    bool
	activeMu   sync.Mutex
	activeJobs map[string]*activeJobControl
	uploads    uploadRegistry
}

// NewImportJobService 创建异步题包导入服务并启动后台单协程消费队列
func NewImportJobService(db *gorm.DB, store ArchiveStore, bucket string, verifier SolutionVerifier) *ImportJobService {
	ctx, cancel := context.WithCancel(context.Background())
	svc := &ImportJobService{
		db:         db,
		store:      store,
		bucket:     bucket,
		verifier:   verifier,
		stagingDir: filepath.Join(os.TempDir(), "patreonoj-import-staging"),
		ctx:        ctx,
		cancel:     cancel,
		queue:      make(chan string, importJobQueueCapacity),
		activeJobs: make(map[string]*activeJobControl),
	}
	svc.uploads.items = make(map[string]*archiveUpload)
	svc.wg.Add(2)
	go svc.expireUploads()
	go svc.workerLoop()
	return svc
}

// SetStagingDir 允许配置或测试指定暂存目录
func (s *ImportJobService) SetStagingDir(dir string) {
	if strings.TrimSpace(dir) != "" {
		s.stagingDir = dir
	}
}

// StagingDir 返回并确保暂存目录已创建
func (s *ImportJobService) StagingDir() (string, error) {
	if err := os.MkdirAll(s.stagingDir, 0o700); err != nil {
		return "", err
	}
	return s.stagingDir, nil
}

// Shutdown 优雅停止后台异步导入协程
func (s *ImportJobService) Shutdown(ctx context.Context) error {
	s.stopMu.Lock()
	if !s.stopped {
		s.stopped = true
		s.cancel()
	}
	s.stopMu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *ImportJobService) workerLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case jobID := <-s.queue:
			if jobID == "" {
				continue
			}
			s.processJob(jobID)
		}
	}
}

// CleanupExpiredPreviews 清理过期的预览及已暂停任务暂存文件与数据库记录
func (s *ImportJobService) CleanupExpiredPreviews(ctx context.Context) {
	if s.db == nil {
		return
	}
	var expired []models.QuestionImportJob
	if err := s.db.WithContext(ctx).
		Where("state IN ? AND expires_at < ?", []string{"previewed", "paused"}, time.Now()).
		Limit(100).
		Find(&expired).Error; err != nil {
		return
	}
	for _, job := range expired {
		if job.ArchivePath != "" {
			_ = os.Remove(job.ArchivePath)
		}
		if job.State == "paused" {
			_ = s.db.WithContext(ctx).Model(&models.QuestionImportJob{}).
				Where("id = ? AND state = ?", job.ID, "paused").
				Updates(map[string]any{
					"state":           "canceled",
					"archive_path":    "",
					"current_problem": "暂停超时，暂存题包已自动清理",
				}).Error
			continue
		}
		_ = s.db.WithContext(ctx).Delete(&models.QuestionImportJob{}, "id = ?", job.ID).Error
	}
}

// buildPreviewFromArchive 从已暂存的 ZIP 题包重新解析元数据并查询当前库内同题号分布
func (s *ImportJobService) buildPreviewFromArchive(db *gorm.DB, archivePath, token string, size int64) (*PreviewImportResult, []PackageSummary, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, nil, &ArchiveError{Message: "无法读取已上传的题包文件"}
	}
	if size <= 0 {
		info, statErr := f.Stat()
		if statErr != nil {
			f.Close()
			return nil, nil, &ArchiveError{Message: "无法获取题包文件大小"}
		}
		size = info.Size()
	}
	pkg, parseErr := readPackageArchiveMetaOnly(f, size)
	f.Close()
	if parseErr != nil {
		return nil, nil, &ArchiveError{Message: parseErr.Error()}
	}

	if err := resolvePackageConcepts(db, pkg.Problems); err != nil {
		return nil, nil, err
	}

	// 查询库内同业务题号的已发布题与草稿数量，预览阶段不因重号报错
	qids := make([]string, 0, len(pkg.Problems))
	for _, p := range pkg.Problems {
		qids = append(qids, p.summary.QuestionID)
	}
	type existingRow struct {
		ID         int    `gorm:"column:id"`
		QuestionID string `gorm:"column:question_id"`
		Status     string `gorm:"column:status"`
	}
	var existingRows []existingRow
	if len(qids) > 0 {
		if err := db.Model(&models.Question{}).
			Select("id, question_id, status").
			Where("question_id IN ?", qids).
			Order("id ASC").
			Scan(&existingRows).Error; err != nil {
			return nil, nil, err
		}
	}
	pubByQID := make(map[string]int)
	draftCountByQID := make(map[string]int)
	for _, row := range existingRows {
		if row.Status == "published" {
			if pubByQID[row.QuestionID] == 0 {
				pubByQID[row.QuestionID] = row.ID
			}
		} else {
			draftCountByQID[row.QuestionID]++
		}
	}

	summaries := make([]PackageSummary, len(pkg.Problems))
	leanSummaries := make([]PackageSummary, len(pkg.Problems))
	hasAnySolution := false
	duplicateCount := 0
	for i := range pkg.Problems {
		p := &pkg.Problems[i]
		p.summary.ExistingPublishedID = pubByQID[p.summary.QuestionID]
		p.summary.ExistingDraftCount = draftCountByQID[p.summary.QuestionID]
		if p.summary.ExistingPublishedID > 0 || p.summary.ExistingDraftCount > 0 {
			duplicateCount++
		}
		if p.summary.HasSolution {
			hasAnySolution = true
		}
		summaries[i] = p.summary
		lean := p.summary
		lean.Statement = ""
		leanSummaries[i] = lean
	}

	return &PreviewImportResult{
		PreviewToken:   token,
		FormatVersion:  pkg.FormatVersion,
		HasAnySolution: hasAnySolution,
		DuplicateCount: duplicateCount,
		Problems:       summaries,
	}, leanSummaries, nil
}

// CreatePreview 校验已暂存的 ZIP 题包、检测库内重号分布并创建 previewed 任务令牌
func (s *ImportJobService) CreatePreview(ctx context.Context, adminUUID, filename, archivePath string, size int64) (*PreviewImportResult, error) {
	removeOnErr := true
	defer func() {
		if removeOnErr && archivePath != "" {
			_ = os.Remove(archivePath)
		}
	}()

	s.CleanupExpiredPreviews(ctx)

	db := s.db.WithContext(ctx)
	token := uuid.NewString()
	previewRes, leanSummaries, err := s.buildPreviewFromArchive(db, archivePath, token, size)
	if err != nil {
		return nil, err
	}

	summaryBytes, err := json.Marshal(leanSummaries)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	job := models.QuestionImportJob{
		ID:              token,
		CreatedBy:       adminUUID,
		Filename:        truncateRunes(filepath.Base(strings.TrimSpace(filename)), 255),
		ArchivePath:     archivePath,
		FormatVersion:   previewRes.FormatVersion,
		State:           "previewed",
		TargetStatus:    "draft",
		DuplicatePolicy: "draft",
		TotalProblems:   len(leanSummaries),
		SummaryJSON:     string(summaryBytes),
		ExpiresAt:       now.Add(importPreviewTTL),
	}
	if err := db.Create(&job).Error; err != nil {
		return nil, err
	}
	removeOnErr = false

	return previewRes, nil
}

// StartJob 校验预览令牌并将任务原子推进为 queued，投递到后台异步 Worker
func (s *ImportJobService) StartJob(ctx context.Context, adminUUID string, input StartImportJobInput) (*models.QuestionImportJob, error) {
	token := strings.TrimSpace(input.PreviewToken)
	if token == "" {
		return nil, &ArchiveError{Message: "缺少 preview_token，请先上传题包预览"}
	}
	targetStatus := strings.TrimSpace(input.TargetStatus)
	if targetStatus == "" {
		targetStatus = "draft"
	}
	if targetStatus != "draft" && targetStatus != "published" {
		return nil, &ArchiveError{Message: "无效的目标状态，仅支持 draft 或 published"}
	}
	dupPolicy := strings.TrimSpace(input.DuplicatePolicy)
	if dupPolicy == "" {
		dupPolicy = "draft"
	}
	if dupPolicy != "draft" && dupPolicy != "skip" && dupPolicy != "abort" {
		return nil, &ArchiveError{Message: "无效的重号处理策略，仅支持 draft、skip 或 abort"}
	}
	if s.store == nil || s.bucket == "" {
		return nil, ErrArchiveStorage
	}

	db := s.db.WithContext(ctx)
	var job models.QuestionImportJob
	if err := db.Where("id = ?", token).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportJobNotFound
		}
		return nil, err
	}
	if job.CreatedBy != "" && adminUUID != "" && job.CreatedBy != adminUUID {
		return nil, ErrImportJobForbidden
	}
	if job.State != "previewed" {
		return nil, ErrImportJobInvalidState
	}
	if time.Now().After(job.ExpiresAt) {
		if job.ArchivePath != "" {
			_ = os.Remove(job.ArchivePath)
		}
		return nil, ErrImportPreviewExpired
	}
	if job.ArchivePath == "" {
		return nil, ErrImportPreviewExpired
	}
	if _, err := os.Stat(job.ArchivePath); err != nil {
		return nil, ErrImportPreviewExpired
	}

	// 若策略为 abort，在入队前检查题包题号是否与库内冲突，命中则立即返回 409
	if dupPolicy == "abort" {
		var previewItems []PackageSummary
		if job.SummaryJSON != "" {
			_ = json.Unmarshal([]byte(job.SummaryJSON), &previewItems)
		}
		qids := make([]string, 0, len(previewItems))
		for _, item := range previewItems {
			qids = append(qids, item.QuestionID)
		}
		if len(qids) > 0 {
			var conflicts []string
			if err := db.Model(&models.Question{}).
				Where("question_id IN ?", qids).
				Distinct("question_id").
				Pluck("question_id", &conflicts).Error; err != nil {
				return nil, err
			}
			if len(conflicts) > 0 {
				return nil, &ArchiveError{
					Message:  "以下题号已存在，已按策略中止导入：" + strings.Join(conflicts, "、"),
					Conflict: true,
				}
			}
		}
	}

	// 原子更新状态为 queued，防止同一预览令牌被并发重复提交
	updates := map[string]any{
		"state":            "queued",
		"target_status":    targetStatus,
		"duplicate_policy": dupPolicy,
		"verify_solution":  input.VerifySolution,
		"current_problem":  "已入队，等待后台导入执行",
		"error_message":    "",
	}
	res := db.Model(&models.QuestionImportJob{}).
		Where("id = ? AND state = ?", job.ID, "previewed").
		Updates(updates)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, ErrImportJobInvalidState
	}
	if err := db.Where("id = ?", job.ID).First(&job).Error; err != nil {
		return nil, err
	}

	s.stopMu.Lock()
	if s.stopped {
		s.stopMu.Unlock()
		_ = db.Model(&models.QuestionImportJob{}).Where("id = ? AND state = ?", job.ID, "queued").Update("state", "previewed").Error
		return nil, ErrImportQueueFull
	}
	select {
	case s.queue <- job.ID:
		s.stopMu.Unlock()
		return &job, nil
	default:
		s.stopMu.Unlock()
		_ = db.Model(&models.QuestionImportJob{}).Where("id = ? AND state = ?", job.ID, "queued").Update("state", "previewed").Error
		return nil, ErrImportQueueFull
	}
}

// GetJob 查询异步导入任务当前状态与逐题结果列表
func (s *ImportJobService) GetJob(ctx context.Context, jobID string) (*ImportJobDetail, error) {
	var job models.QuestionImportJob
	if err := s.db.WithContext(ctx).Where("id = ?", strings.TrimSpace(jobID)).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportJobNotFound
		}
		return nil, err
	}
	problems := make([]PackageSummary, 0)
	if strings.TrimSpace(job.SummaryJSON) != "" {
		_ = json.Unmarshal([]byte(job.SummaryJSON), &problems)
	}
	return &ImportJobDetail{
		Job:      job,
		Problems: problems,
	}, nil
}

// isCancelableImportState 判断任务当前状态是否允许执行取消操作
func isCancelableImportState(state string) bool {
	switch state {
	case "previewed", "queued", "running", "pausing", "paused":
		return true
	default:
		return false
	}
}

// PauseJob 请求暂停处于排队或运行中的异步导入任务，运行中会在当前题目完成后进入 paused 状态
func (s *ImportJobService) PauseJob(ctx context.Context, adminUUID, jobID string) (*ImportJobDetail, error) {
	id := strings.TrimSpace(jobID)
	if id == "" {
		return nil, ErrImportJobNotFound
	}
	db := s.db.WithContext(ctx)
	var job models.QuestionImportJob
	if err := db.Where("id = ?", id).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportJobNotFound
		}
		return nil, err
	}
	if job.CreatedBy != "" && adminUUID != "" && job.CreatedBy != adminUUID {
		return nil, ErrImportJobForbidden
	}

	s.activeMu.Lock()
	if err := db.Where("id = ?", id).First(&job).Error; err != nil {
		s.activeMu.Unlock()
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportJobNotFound
		}
		return nil, err
	}
	if ctrl, active := s.activeJobs[job.ID]; active {
		if ctrl.cancelRequested.Load() {
			s.activeMu.Unlock()
			return nil, fmt.Errorf("%w：任务正在取消中，无法暂停", ErrImportJobInvalidState)
		}
		ctrl.pauseRequested.Store(true)
		if job.State == "running" {
			_ = s.updateJobWhere(job.ID, "running", map[string]any{
				"state":           "pausing",
				"current_problem": "正在完成当前题目后暂停…",
			})
		}
		s.activeMu.Unlock()
		return s.GetJob(ctx, job.ID)
	}

	switch job.State {
	case "queued":
		res := db.Model(&models.QuestionImportJob{}).
			Where("id = ? AND state = ?", job.ID, "queued").
			Updates(map[string]any{
				"state":           "paused",
				"current_problem": fmt.Sprintf("已暂停（已处理 %d/%d 题）", job.ProcessedProblems, job.TotalProblems),
				"expires_at":      time.Now().Add(importPreviewTTL),
			})
		s.activeMu.Unlock()
		if res.Error != nil {
			return nil, res.Error
		}
		return s.GetJob(ctx, job.ID)
	case "paused", "pausing":
		s.activeMu.Unlock()
		return s.GetJob(ctx, job.ID)
	default:
		s.activeMu.Unlock()
		return nil, fmt.Errorf("%w：当前任务状态（%s）不支持暂停", ErrImportJobInvalidState, job.State)
	}
}

// ResumeJob 恢复已暂停的异步导入任务，支持可选更新导入配置并重新入队续跑剩余题目
func (s *ImportJobService) ResumeJob(ctx context.Context, adminUUID, jobID string, input ResumeImportJobInput) (*ImportJobDetail, error) {
	id := strings.TrimSpace(jobID)
	if id == "" {
		return nil, ErrImportJobNotFound
	}
	targetStatus := strings.TrimSpace(input.TargetStatus)
	if targetStatus != "" && targetStatus != "draft" && targetStatus != "published" {
		return nil, &ArchiveError{Message: "无效的目标状态，仅支持 draft 或 published"}
	}
	dupPolicy := strings.TrimSpace(input.DuplicatePolicy)
	if dupPolicy != "" && dupPolicy != "draft" && dupPolicy != "skip" && dupPolicy != "abort" {
		return nil, &ArchiveError{Message: "无效的重号处理策略，仅支持 draft、skip 或 abort"}
	}
	if s.store == nil || s.bucket == "" {
		return nil, ErrArchiveStorage
	}

	db := s.db.WithContext(ctx)
	var job models.QuestionImportJob
	if err := db.Where("id = ?", id).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportJobNotFound
		}
		return nil, err
	}
	if job.CreatedBy != "" && adminUUID != "" && job.CreatedBy != adminUUID {
		return nil, ErrImportJobForbidden
	}

	// 若任务尚处于 pausing 收尾阶段，短暂等待当前单题收尾并落稳为 paused
	s.activeMu.Lock()
	var waitDone chan struct{}
	if ctrl, active := s.activeJobs[job.ID]; active && ctrl.pauseRequested.Load() && !ctrl.cancelRequested.Load() {
		waitDone = ctrl.done
	}
	s.activeMu.Unlock()
	if waitDone != nil {
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-waitDone:
			timer.Stop()
		case <-timer.C:
			return nil, fmt.Errorf("%w：任务正在完成当前题目以暂停，请稍后重试", ErrImportJobInvalidState)
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		if err := db.Where("id = ?", id).First(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrImportJobNotFound
			}
			return nil, err
		}
	}

	if job.State != "paused" {
		return nil, fmt.Errorf("%w：仅已暂停的任务支持继续导入，当前状态为 %s", ErrImportJobInvalidState, job.State)
	}
	if job.ArchivePath == "" {
		return nil, ErrImportPreviewExpired
	}
	if time.Now().After(job.ExpiresAt) {
		_ = os.Remove(job.ArchivePath)
		return nil, ErrImportPreviewExpired
	}
	if _, err := os.Stat(job.ArchivePath); err != nil {
		return nil, ErrImportPreviewExpired
	}

	newTargetStatus := job.TargetStatus
	if targetStatus != "" {
		newTargetStatus = targetStatus
	}
	newDupPolicy := job.DuplicatePolicy
	if dupPolicy != "" {
		newDupPolicy = dupPolicy
	}
	newVerifySolution := job.VerifySolution
	if input.VerifySolution != nil {
		newVerifySolution = *input.VerifySolution
	}

	// 若恢复时选用 abort 策略，检查剩余未处理题目是否与库内重号
	if newDupPolicy == "abort" {
		f, err := os.Open(job.ArchivePath)
		if err != nil {
			return nil, ErrImportPreviewExpired
		}
		info, statErr := f.Stat()
		if statErr != nil {
			f.Close()
			return nil, ErrImportPreviewExpired
		}
		pkg, parseErr := readPackageArchiveMetaOnly(f, info.Size())
		f.Close()
		if parseErr != nil {
			return nil, &ArchiveError{Message: parseErr.Error()}
		}
		startIdx := job.ProcessedProblems
		if startIdx < 0 {
			startIdx = 0
		}
		if startIdx < len(pkg.Problems) {
			qids := make([]string, 0, len(pkg.Problems)-startIdx)
			for i := startIdx; i < len(pkg.Problems); i++ {
				qids = append(qids, pkg.Problems[i].summary.QuestionID)
			}
			var conflicts []string
			if err := db.Model(&models.Question{}).
				Where("question_id IN ?", qids).
				Distinct("question_id").
				Pluck("question_id", &conflicts).Error; err != nil {
				return nil, err
			}
			if len(conflicts) > 0 {
				return nil, &ArchiveError{
					Message:  "以下剩余题号已存在，已按策略中止继续导入：" + strings.Join(conflicts, "、"),
					Conflict: true,
				}
			}
		}
	}

	res := db.Model(&models.QuestionImportJob{}).
		Where("id = ? AND state = ?", job.ID, "paused").
		Updates(map[string]any{
			"state":            "queued",
			"target_status":    newTargetStatus,
			"duplicate_policy": newDupPolicy,
			"verify_solution":  newVerifySolution,
			"current_problem":  "已恢复入队，准备继续导入",
			"error_message":    "",
			"expires_at":       time.Now().Add(importPreviewTTL),
		})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, fmt.Errorf("%w：任务状态已变更，无法继续导入", ErrImportJobInvalidState)
	}

	s.stopMu.Lock()
	if s.stopped {
		s.stopMu.Unlock()
		_ = db.Model(&models.QuestionImportJob{}).Where("id = ? AND state = ?", job.ID, "queued").Update("state", "paused").Error
		return nil, ErrImportQueueFull
	}
	select {
	case s.queue <- job.ID:
		s.stopMu.Unlock()
	default:
		s.stopMu.Unlock()
		_ = db.Model(&models.QuestionImportJob{}).Where("id = ? AND state = ?", job.ID, "queued").Update("state", "paused").Error
		return nil, ErrImportQueueFull
	}

	return s.GetJob(ctx, job.ID)
}

// CancelJob 取消预览、排队、运行或暂停中的异步导入任务，支持可选回滚本次已导入题目，并按 return_to 退回解析预览或彻底丢弃题包
func (s *ImportJobService) CancelJob(ctx context.Context, adminUUID, jobID string, input CancelImportJobInput) (*CancelImportJobResult, error) {
	id := strings.TrimSpace(jobID)
	if id == "" {
		return nil, ErrImportJobNotFound
	}
	returnTo := strings.TrimSpace(input.ReturnTo)
	if returnTo == "" {
		returnTo = "discard"
	}
	if returnTo != "discard" && returnTo != "preview" {
		return nil, &ArchiveError{Message: "无效的取消目标，仅支持 preview 或 discard"}
	}

	db := s.db.WithContext(ctx)
	var job models.QuestionImportJob
	if err := db.Where("id = ?", id).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportJobNotFound
		}
		return nil, err
	}
	if job.CreatedBy != "" && adminUUID != "" && job.CreatedBy != adminUUID {
		return nil, ErrImportJobForbidden
	}

	// 在互斥锁保护下协调停止运行中的 Worker 或阻止尚未开始的排队任务启动
	s.activeMu.Lock()
	if err := db.Where("id = ?", id).First(&job).Error; err != nil {
		s.activeMu.Unlock()
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportJobNotFound
		}
		return nil, err
	}
	if !isCancelableImportState(job.State) {
		s.activeMu.Unlock()
		return nil, fmt.Errorf("%w：当前任务状态（%s）不支持取消", ErrImportJobInvalidState, job.State)
	}
	ctrl, active := s.activeJobs[job.ID]
	if returnTo == "preview" && !active {
		if job.ArchivePath == "" {
			s.activeMu.Unlock()
			return nil, ErrImportPreviewExpired
		}
		if _, err := os.Stat(job.ArchivePath); err != nil {
			s.activeMu.Unlock()
			return nil, ErrImportPreviewExpired
		}
	}
	var waitDone chan struct{}
	if active {
		if ctrl.cancelRequested.Swap(true) {
			s.activeMu.Unlock()
			return nil, fmt.Errorf("%w：任务正在取消处理中，请勿重复操作", ErrImportJobInvalidState)
		}
		ctrl.cancelFn()
		waitDone = ctrl.done
	} else if job.State == "queued" {
		// 先将排队任务原子迁出 queued 状态，避免后台 Worker 稍后取出并启动
		_ = db.Model(&models.QuestionImportJob{}).
			Where("id = ? AND state = ?", job.ID, "queued").
			Update("state", "canceling").Error
	}
	s.activeMu.Unlock()

	// 等待运行中的 Worker 彻底清理半成品并退出，杜绝并发写冲突
	if waitDone != nil {
		<-waitDone
	}

	// 重新加载 Worker 退出后的最新任务快照
	if err := db.Where("id = ?", id).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportJobNotFound
		}
		return nil, err
	}
	if job.State == "completed" || job.State == "failed" || job.State == "canceled" {
		return nil, fmt.Errorf("%w：任务已结束（%s），无法取消", ErrImportJobInvalidState, job.State)
	}

	problems := make([]PackageSummary, 0)
	if strings.TrimSpace(job.SummaryJSON) != "" {
		_ = json.Unmarshal([]byte(job.SummaryJSON), &problems)
	}

	// 可选回滚：删除本次任务已入库的题目、测试用例、关联知识概念、内部自检提交与对象存储测试文件
	if input.RollbackCreated {
		seenPK := make(map[int]struct{})
		createdPKs := make([]int, 0)
		for _, item := range problems {
			if item.ID > 0 {
				if _, exists := seenPK[item.ID]; !exists {
					seenPK[item.ID] = struct{}{}
					createdPKs = append(createdPKs, item.ID)
				}
			}
		}
		if err := s.rollbackCreatedProblems(ctx, createdPKs, job.CreatedBy, job.CreatedAt); err != nil {
			return nil, err
		}
	}

	if returnTo == "preview" {
		if job.ArchivePath == "" {
			return nil, ErrImportPreviewExpired
		}
		if _, err := os.Stat(job.ArchivePath); err != nil {
			return nil, ErrImportPreviewExpired
		}
		previewRes, leanSummaries, err := s.buildPreviewFromArchive(db, job.ArchivePath, job.ID, 0)
		if err != nil {
			return nil, err
		}
		summaryBytes, err := json.Marshal(leanSummaries)
		if err != nil {
			return nil, err
		}
		expiresAt := time.Now().Add(importPreviewTTL)
		if err := s.updateJobRecord(job.ID, map[string]any{
			"state":              "previewed",
			"format_version":     previewRes.FormatVersion,
			"total_problems":     len(leanSummaries),
			"processed_problems": 0,
			"created_count":      0,
			"published_count":    0,
			"draft_count":        0,
			"skipped_count":      0,
			"failed_count":       0,
			"current_problem":    "",
			"error_message":      "",
			"summary_json":       string(summaryBytes),
			"expires_at":         expiresAt,
		}); err != nil {
			return nil, err
		}
		if err := db.Where("id = ?", job.ID).First(&job).Error; err != nil {
			return nil, err
		}
		return &CancelImportJobResult{
			Job:      job,
			Problems: leanSummaries,
			Preview:  previewRes,
		}, nil
	}

	// 默认 discard：物理销毁暂存题包并标记任务彻底取消
	if job.ArchivePath != "" {
		_ = os.Remove(job.ArchivePath)
	}
	if input.RollbackCreated {
		job.CreatedCount = 0
		job.PublishedCount = 0
		job.DraftCount = 0
		for i := range problems {
			if problems[i].ID > 0 {
				problems[i].ID = 0
				problems[i].Action = "rolled_back"
				problems[i].Message = "取消导入时已回滚删除该题目及测试数据"
			}
		}
		if summaryBytes, err := json.Marshal(problems); err == nil {
			job.SummaryJSON = string(summaryBytes)
		}
	}
	if err := s.updateJobRecord(job.ID, map[string]any{
		"state":           "canceled",
		"archive_path":    "",
		"current_problem": "导入已取消",
		"error_message":   "",
		"created_count":   job.CreatedCount,
		"published_count": job.PublishedCount,
		"draft_count":     job.DraftCount,
		"summary_json":    job.SummaryJSON,
	}); err != nil {
		return nil, err
	}
	if err := db.Where("id = ?", job.ID).First(&job).Error; err != nil {
		return nil, err
	}
	return &CancelImportJobResult{
		Job:      job,
		Problems: problems,
	}, nil
}

// rollbackCreatedProblems 回滚删除本次导入任务已新建的题目记录、关联数据及对象存储中的测试数据文件
func (s *ImportJobService) rollbackCreatedProblems(ctx context.Context, pks []int, jobCreatedBy string, jobCreatedAt time.Time) error {
	if len(pks) == 0 {
		return nil
	}
	for _, pk := range pks {
		if pk <= 0 {
			continue
		}
		var cases []models.TestCase
		if err := s.db.WithContext(ctx).Where("question_id = ?", pk).Find(&cases).Error; err != nil {
			return err
		}
		if s.store != nil && s.bucket != "" && len(cases) > 0 {
			cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			for _, tc := range cases {
				if tc.InputKey != "" {
					if err := s.store.DeleteFile(cleanupCtx, s.bucket, tc.InputKey); err != nil {
						log.Printf("取消导入回滚删除测试输入对象 %s 失败: %v", tc.InputKey, err)
					}
				}
				if tc.OutputKey != "" {
					if err := s.store.DeleteFile(cleanupCtx, s.bucket, tc.OutputKey); err != nil {
						log.Printf("取消导入回滚删除测试输出对象 %s 失败: %v", tc.OutputKey, err)
					}
				}
			}
			cancel()
		}

		mutationMu.Lock()
		txErr := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("question_id = ?", pk).Delete(&models.TestCase{}).Error; err != nil {
				return err
			}
			if err := tx.Where("question_id = ?", pk).Delete(&models.QuestionReference{}).Error; err != nil {
				return err
			}
			if tx.Migrator().HasTable(&models.QuestionConcept{}) {
				if err := tx.Where("question_id = ?", pk).Delete(&models.QuestionConcept{}).Error; err != nil {
					return err
				}
			}
			if tx.Migrator().HasTable(&models.QuestionTag{}) {
				if err := tx.Where("question_id = ?", pk).Delete(&models.QuestionTag{}).Error; err != nil {
					return err
				}
			}
			if tx.Migrator().HasTable(&models.Submission{}) {
				subQuery := tx.Where("question_id = ?", pk)
				if jobCreatedBy != "" {
					subQuery = subQuery.Where("is_public = ? OR user_id = ?", false, jobCreatedBy)
				} else {
					subQuery = subQuery.Where("is_public = ?", false)
				}
				if !jobCreatedAt.IsZero() {
					subQuery = subQuery.Where("created_at >= ?", jobCreatedAt.Add(-time.Second))
				}
				if err := subQuery.Delete(&models.Submission{}).Error; err != nil {
					return err
				}
			}
			if err := tx.Delete(&models.Question{}, pk).Error; err != nil {
				return err
			}
			return models.EnqueueKnowledgeProjection(tx)
		})
		mutationMu.Unlock()
		if txErr != nil {
			return txErr
		}
	}
	graphcache.Invalidate()
	return nil
}

// updateJobRecord 更新导入任务记录，遇到 SQLite 瞬时忙/表锁时进行短暂退避重试，避免后台任务因并发轮询查询丢失状态更新
func (s *ImportJobService) updateJobRecord(jobID string, fields map[string]any) error {
	var lastErr error
	backoff := 10 * time.Millisecond
	for attempt := 0; attempt < 6; attempt++ {
		err := s.db.Model(&models.QuestionImportJob{}).Where("id = ?", jobID).Updates(fields).Error
		if err == nil {
			return nil
		}
		lastErr = err
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "locked") && !strings.Contains(msg, "busy") {
			return err
		}
		time.Sleep(backoff)
		backoff *= 2
	}
	return lastErr
}

// updateJobWhere 按前置状态条件更新导入任务记录，并在 SQLite 瞬时锁冲突时进行短暂退避重试
func (s *ImportJobService) updateJobWhere(jobID, expectedState string, fields map[string]any) error {
	var lastErr error
	backoff := 10 * time.Millisecond
	for attempt := 0; attempt < 6; attempt++ {
		err := s.db.Model(&models.QuestionImportJob{}).
			Where("id = ? AND state = ?", jobID, expectedState).
			Updates(fields).Error
		if err == nil {
			return nil
		}
		lastErr = err
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "locked") && !strings.Contains(msg, "busy") {
			return err
		}
		time.Sleep(backoff)
		backoff *= 2
	}
	return lastErr
}

func (s *ImportJobService) processJob(jobID string) {
	var job models.QuestionImportJob
	var ctrl *activeJobControl

	// 在互斥锁保护下完成 queued -> running 的原子接管并登记活动控制柄，避免与暂停/取消发生竞态
	s.activeMu.Lock()
	var loadErr error
	for attempt := 0; attempt < 5; attempt++ {
		loadErr = s.db.Where("id = ?", jobID).First(&job).Error
		if loadErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if loadErr != nil || job.State != "queued" {
		s.activeMu.Unlock()
		return
	}
	claimRes := s.db.Model(&models.QuestionImportJob{}).
		Where("id = ? AND state = ?", job.ID, "queued").
		Updates(map[string]any{
			"state":           "running",
			"current_problem": "正在解析题包文件",
		})
	if claimRes.Error != nil || claimRes.RowsAffected != 1 {
		s.activeMu.Unlock()
		return
	}
	job.State = "running"
	job.CurrentProblem = "正在解析题包文件"
	cancelCtx, cancelFn := context.WithCancel(s.ctx)
	ctrl = &activeJobControl{
		cancelCtx: cancelCtx,
		cancelFn:  cancelFn,
		done:      make(chan struct{}),
	}
	s.activeJobs[job.ID] = ctrl
	s.activeMu.Unlock()

	shouldRemoveArchive := false
	defer func() {
		if shouldRemoveArchive && job.ArchivePath != "" {
			_ = os.Remove(job.ArchivePath)
		}
		ctrl.cancelFn()
		s.activeMu.Lock()
		delete(s.activeJobs, job.ID)
		s.activeMu.Unlock()
		close(ctrl.done)
	}()

	failJob := func(msg string) {
		shouldRemoveArchive = true
		job.State = "failed"
		job.CurrentProblem = ""
		job.ErrorMessage = msg
		_ = s.updateJobRecord(job.ID, map[string]any{
			"state":           job.State,
			"current_problem": job.CurrentProblem,
			"error_message":   job.ErrorMessage,
		})
	}

	pauseJobAndExit := func() {
		shouldRemoveArchive = false
		expiresAt := time.Now().Add(importPreviewTTL)
		job.State = "paused"
		job.CurrentProblem = fmt.Sprintf("已暂停（已处理 %d/%d 题）", job.ProcessedProblems, job.TotalProblems)
		job.ExpiresAt = expiresAt
		_ = s.updateJobRecord(job.ID, map[string]any{
			"state":           job.State,
			"current_problem": job.CurrentProblem,
			"expires_at":      job.ExpiresAt,
		})
	}

	if ctrl.cancelRequested.Load() {
		return
	}

	f, err := os.Open(job.ArchivePath)
	if err != nil {
		if ctrl.cancelRequested.Load() {
			return
		}
		failJob("无法读取暂存题包文件：" + err.Error())
		return
	}
	info, statErr := f.Stat()
	if statErr != nil {
		f.Close()
		if ctrl.cancelRequested.Load() {
			return
		}
		failJob("无法获取暂存题包大小：" + statErr.Error())
		return
	}
	pkg, parseErr := readPackageArchive(f, info.Size())
	f.Close()
	if parseErr != nil {
		if ctrl.cancelRequested.Load() {
			return
		}
		failJob("题包解析失败：" + parseErr.Error())
		return
	}

	if err := resolvePackageConcepts(s.db, pkg.Problems); err != nil {
		if ctrl.cancelRequested.Load() {
			return
		}
		failJob("知识分类校验失败：" + err.Error())
		return
	}

	job.TotalProblems = len(pkg.Problems)
	results := make([]PackageSummary, 0, len(pkg.Problems))
	startIdx := 0
	// 断点续跑：若此前已处理部分题目，从 SummaryJSON 恢复已完成题目的结果并跳过已处理区间
	if job.ProcessedProblems > 0 {
		var prevResults []PackageSummary
		if strings.TrimSpace(job.SummaryJSON) != "" {
			_ = json.Unmarshal([]byte(job.SummaryJSON), &prevResults)
		}
		startIdx = job.ProcessedProblems
		if startIdx > len(pkg.Problems) {
			startIdx = len(pkg.Problems)
		}
		if len(prevResults) > startIdx {
			prevResults = prevResults[:startIdx]
		}
		results = append(results, prevResults...)
		// 断点续跑跳过已处理区间时立即释放其大测试点与插图内存
		for idx := 0; idx < startIdx; idx++ {
			pkg.Problems[idx].cases = nil
			pkg.Problems[idx].assets = nil
		}
	}

	persistProgress := func(current string) {
		if ctrl.cancelRequested.Load() {
			return
		}
		if ctrl.pauseRequested.Load() {
			current = "正在完成当前题目后暂停…"
		}
		job.CurrentProblem = current
		summaryBytes, _ := json.Marshal(results)
		job.SummaryJSON = string(summaryBytes)
		_ = s.updateJobRecord(job.ID, map[string]any{
			"total_problems":     job.TotalProblems,
			"processed_problems": job.ProcessedProblems,
			"created_count":      job.CreatedCount,
			"published_count":    job.PublishedCount,
			"draft_count":        job.DraftCount,
			"skipped_count":      job.SkippedCount,
			"failed_count":       job.FailedCount,
			"current_problem":    job.CurrentProblem,
			"summary_json":       job.SummaryJSON,
		})
	}

	for i := startIdx; i < len(pkg.Problems); i++ {
		if ctrl.cancelRequested.Load() {
			return
		}
		if ctrl.pauseRequested.Load() {
			pauseJobAndExit()
			return
		}
		if s.ctx.Err() != nil {
			failJob("服务正在停机，导入任务已中断")
			return
		}

		p := &pkg.Problems[i]
		res := p.summary
		res.Statement = ""

		persistProgress(p.summary.QuestionID + " · 正在准备导入")

		// 策略 skip：若库内已存在任意状态的同业务题号则直接跳过
		if job.DuplicatePolicy == "skip" {
			var existingCount int64
			if err := s.db.Model(&models.Question{}).Where("question_id = ?", p.summary.QuestionID).Count(&existingCount).Error; err != nil {
				if ctrl.cancelRequested.Load() {
					return
				}
				res.Action = "failed"
				res.Message = "查询题号是否重复失败：" + err.Error()
				job.FailedCount++
				job.ProcessedProblems++
				results = append(results, res)
				persistProgress(p.summary.QuestionID + " · 查询失败")
				continue
			}
			if existingCount > 0 {
				res.Action = "skipped"
				res.Message = "题号已存在，已按策略跳过"
				job.SkippedCount++
				job.ProcessedProblems++
				results = append(results, res)
				persistProgress(p.summary.QuestionID + " · 已跳过")
				continue
			}
		}

		// 短事务 1：预创建 draft 占位题目，快速获取独立自增物理主键 pk 后释放数据库锁
		row := models.Question{
			QuestionId:     p.summary.QuestionID,
			Title:          p.summary.Title,
			Content:        p.summary.Statement,
			Difficulty:     p.summary.Difficulty,
			TimeLimit:      p.summary.TimeLimit,
			MemoryLimit:    p.summary.MemoryLimit,
			Tags:           strings.Join(p.summary.Tags, ","),
			ManualConcepts: true,
			Status:         "draft",
		}
		if err := validateQuestion(row); err != nil {
			res.Action = "failed"
			res.Message = "题目字段校验失败：" + err.Error()
			job.FailedCount++
			job.ProcessedProblems++
			results = append(results, res)
			persistProgress(p.summary.QuestionID + " · 字段无效")
			continue
		}

		var tx1Err error
		mutationMu.Lock()
		tx1Err = s.db.Transaction(func(tx *gorm.DB) error {
			return tx.Create(&row).Error
		})
		mutationMu.Unlock()
		if tx1Err != nil {
			if ctrl.cancelRequested.Load() {
				return
			}
			res.Action = "failed"
			res.Message = "创建草稿题目失败：" + tx1Err.Error()
			job.FailedCount++
			job.ProcessedProblems++
			results = append(results, res)
			persistProgress(p.summary.QuestionID + " · 创建失败")
			continue
		}
		pk := row.Id

		// 步骤 2：不持有数据库事务锁，限流并发上传题面插图与测试用例到对象存储
		persistProgress(p.summary.QuestionID + " · 正在上传插图与测试数据")
		casePrefix := fmt.Sprintf("problems/%d/import-%s/", pk, job.ID)
		casesToInsert := make([]models.TestCase, len(p.cases))
		var uploadedKeysMu sync.Mutex
		uploadedCaseKeys := make([]string, 0, len(p.cases)*2)

		tasks := make([]func(context.Context) error, 0, len(p.assets)+len(p.cases)*2)
		for _, asset := range p.assets {
			a := asset
			tasks = append(tasks, func(uCtx context.Context) error {
				_, err := s.store.UploadFile(uCtx, s.bucket, a.objectKey, bytes.NewReader(a.data), int64(len(a.data)), a.contentType)
				return err
			})
		}
		for j, pair := range p.cases {
			idx := j
			tc := pair
			keyBase := fmt.Sprintf("%s%03d", casePrefix, idx+1)
			inKey := keyBase + ".in"
			outKey := keyBase + ".out"
			casesToInsert[idx] = models.TestCase{
				QuestionID: pk,
				Ordinal:    tc.ordinal,
				Name:       tc.name,
				Note:       tc.note,
				InputKey:   inKey,
				OutputKey:  outKey,
				InputSize:  int64(len(tc.input)),
				OutputSize: int64(len(tc.output)),
				IsHidden:   tc.hidden,
			}
			tasks = append(tasks, func(uCtx context.Context) error {
				if _, err := s.store.UploadFile(uCtx, s.bucket, inKey, bytes.NewReader(tc.input), int64(len(tc.input)), "text/plain; charset=utf-8"); err != nil {
					return err
				}
				uploadedKeysMu.Lock()
				uploadedCaseKeys = append(uploadedCaseKeys, inKey)
				uploadedKeysMu.Unlock()
				return nil
			})
			tasks = append(tasks, func(uCtx context.Context) error {
				if _, err := s.store.UploadFile(uCtx, s.bucket, outKey, bytes.NewReader(tc.output), int64(len(tc.output)), "text/plain; charset=utf-8"); err != nil {
					return err
				}
				uploadedKeysMu.Lock()
				uploadedCaseKeys = append(uploadedCaseKeys, outKey)
				uploadedKeysMu.Unlock()
				return nil
			})
		}

		uploadErr := runBoundedTasks(cancelCtx, importUploadWorkers, tasks)
		if uploadErr != nil {
			s.cleanupFailedProblem(pk, uploadedCaseKeys)
			if ctrl.cancelRequested.Load() {
				return
			}
			res.Action = "failed"
			res.Message = "上传测试数据或插图失败：" + uploadErr.Error()
			job.FailedCount++
			job.ProcessedProblems++
			results = append(results, res)
			persistProgress(p.summary.QuestionID + " · 上传失败")
			continue
		}
		if ctrl.cancelRequested.Load() {
			s.cleanupFailedProblem(pk, uploadedCaseKeys)
			return
		}

		// 短事务 2：写入重写插图链接后的题面、私有题解、测试用例记录并同步知识概念
		rewrittenContent := rewriteStatementAssets(p.summary.Statement, pk, p.assets)
		var tx2Err error
		mutationMu.Lock()
		tx2Err = s.db.Transaction(func(tx *gorm.DB) error {
			row.Content = rewrittenContent
			row.ManualConcepts = !p.summary.AutoConcepts
			// 使用 map 显式更新布尔字段，彻底杜绝 GORM 结构体零值跳过导致 manual_concepts 残留为 true 的隐患
			if err := tx.Model(&row).Updates(map[string]any{
				"content":         rewrittenContent,
				"manual_concepts": !p.summary.AutoConcepts,
			}).Error; err != nil {
				return err
			}
			var refPtr *models.QuestionReference
			if strings.TrimSpace(p.editorial) != "" || strings.TrimSpace(p.solutionCode) != "" {
				refRecord := models.QuestionReference{
					QuestionID:   pk,
					Editorial:    p.editorial,
					SolutionCode: p.solutionCode,
					SolutionLang: p.solutionLang,
					Revision:     1,
				}
				if err := tx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "question_id"}},
					DoUpdates: clause.AssignmentColumns([]string{"editorial", "solution_code", "solution_lang", "revision", "updated_at"}),
				}).Create(&refRecord).Error; err != nil {
					return err
				}
				refPtr = &refRecord
			}
			if len(casesToInsert) > 0 {
				if err := tx.Create(&casesToInsert).Error; err != nil {
					return err
				}
			}
			if p.summary.AutoConcepts {
				if err := models.SyncQuestionConcepts(tx, row); err != nil {
					return err
				}
			} else {
				if err := replaceSelection(tx, pk, p.ids); err != nil {
					return err
				}
			}
			if _, err := models.SyncQuestionCoordinate(tx, row, refPtr); err != nil {
				return err
			}
			return models.EnqueueKnowledgeProjection(tx)
		})
		mutationMu.Unlock()
		if tx2Err != nil {
			s.cleanupFailedProblem(pk, uploadedCaseKeys)
			if ctrl.cancelRequested.Load() {
				return
			}
			res.Action = "failed"
			res.Message = "保存题目与测试数据记录失败：" + tx2Err.Error()
			job.FailedCount++
			job.ProcessedProblems++
			results = append(results, res)
			persistProgress(p.summary.QuestionID + " · 入库失败")
			continue
		}
		if ctrl.cancelRequested.Load() {
			s.cleanupFailedProblem(pk, uploadedCaseKeys)
			return
		}

		res.ID = pk

		// 步骤 4：可选参考标程在线沙箱自检
		verifyFailed := false
		if job.VerifySolution && p.summary.HasSolution {
			persistProgress(p.summary.QuestionID + " · 正在沙箱评测参考标程")
			if s.verifier == nil {
				verifyFailed = true
				res.Verdict = "SE"
				res.Action = "verify_failed_draft"
				res.Message = "标程自检失败：判题服务未配置，已保留为草稿"
			} else {
				verifyRes, verifyErr := s.verifier.VerifySolution(cancelCtx, job.CreatedBy, pk, p.solutionCode, p.solutionLang)
				if ctrl.cancelRequested.Load() {
					// 被外部取消中断的半成品题目直接清理，不计入已完成题目
					s.cleanupFailedProblem(pk, uploadedCaseKeys)
					return
				}
				res.Verdict = verifyRes.Verdict
				res.PassedCases = verifyRes.PassedCases
				res.TotalCases = verifyRes.TotalCases
				if verifyErr != nil {
					verifyFailed = true
					if res.Verdict == "" {
						res.Verdict = "SE"
					}
					res.Action = "verify_failed_draft"
					res.Message = fmt.Sprintf("标程自检异常（%s），已保留为草稿", verifyErr.Error())
				} else if verifyRes.Verdict != "AC" || verifyRes.PassedCases != verifyRes.TotalCases || verifyRes.TotalCases == 0 {
					verifyFailed = true
					res.Action = "verify_failed_draft"
					res.Message = fmt.Sprintf("标程自检未通过（%s %d/%d），已保留为草稿", verifyRes.Verdict, verifyRes.PassedCases, verifyRes.TotalCases)
					if strings.TrimSpace(verifyRes.Message) != "" {
						res.Message += "：" + strings.TrimSpace(verifyRes.Message)
					}
				}
			}
		}

		if ctrl.cancelRequested.Load() {
			s.cleanupFailedProblem(pk, uploadedCaseKeys)
			return
		}

		if verifyFailed {
			job.DraftCount++
			job.CreatedCount++
			job.ProcessedProblems++
			results = append(results, res)
			persistProgress(p.summary.QuestionID + " · 标程自检未通过，已保留草稿")
			continue
		}

		// 步骤 5：目标状态推进（若目标为 published，则加锁检查同题号是否已有正式版，有冲突自动安全降级为独立草稿）
		if job.TargetStatus == "published" {
			var conflictID int
			var promoteErr error
			mutationMu.Lock()
			promoteErr = s.db.Transaction(func(tx *gorm.DB) error {
				if err := checkPublishedConflict(tx, p.summary.QuestionID, pk); err != nil {
					var dupErr *DuplicatePublishedError
					if errors.As(err, &dupErr) {
						conflictID = dupErr.ConflictID
						return nil
					}
					return err
				}
				if err := tx.Model(&models.Question{}).Where("id = ?", pk).Update("status", "published").Error; err != nil {
					return err
				}
				return models.EnqueueKnowledgeProjection(tx)
			})
			mutationMu.Unlock()

			if promoteErr != nil {
				res.Action = "draft"
				res.Message = "发布状态更新失败，已保留为草稿：" + promoteErr.Error()
				job.DraftCount++
				job.CreatedCount++
			} else if conflictID > 0 {
				res.Action = "conflict_draft"
				res.Message = fmt.Sprintf("题号已有已发布版本（#%d），已自动存为独立草稿待后台审校", conflictID)
				job.DraftCount++
				job.CreatedCount++
			} else {
				res.Action = "published"
				job.PublishedCount++
				job.CreatedCount++
			}
		} else {
			res.Action = "draft"
			job.DraftCount++
			job.CreatedCount++
		}

		job.ProcessedProblems++
		results = append(results, res)
		// 当前题目已完成入库与自检，释放该题测试点与插图字节切片以降低大包处理内存占用
		p.cases = nil
		p.assets = nil
		persistProgress(p.summary.QuestionID + " · 处理完成")
	}

	if ctrl.cancelRequested.Load() {
		return
	}

	// 整包收尾：写入 package.json 显式题目关系边、刷新图谱缓存并标记任务完成
	if pkg.Manifest != nil && len(pkg.Manifest.Edges) > 0 {
		mutationMu.Lock()
		_ = s.db.Transaction(func(tx *gorm.DB) error {
			return insertPackageEdges(tx, pkg.Manifest.Edges)
		})
		mutationMu.Unlock()
	}

	graphcache.Invalidate()

	shouldRemoveArchive = true
	summaryBytes, _ := json.Marshal(results)
	job.State = "completed"
	job.CurrentProblem = ""
	job.SummaryJSON = string(summaryBytes)
	_ = s.updateJobRecord(job.ID, map[string]any{
		"state":              job.State,
		"total_problems":     job.TotalProblems,
		"processed_problems": job.ProcessedProblems,
		"created_count":      job.CreatedCount,
		"published_count":    job.PublishedCount,
		"draft_count":        job.DraftCount,
		"skipped_count":      job.SkippedCount,
		"failed_count":       job.FailedCount,
		"current_problem":    job.CurrentProblem,
		"summary_json":       job.SummaryJSON,
	})
}

func (s *ImportJobService) cleanupFailedProblem(pk int, uploadedCaseKeys []string) {
	if s.store != nil && s.bucket != "" && len(uploadedCaseKeys) > 0 {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		for _, key := range uploadedCaseKeys {
			if err := s.store.DeleteFile(cleanupCtx, s.bucket, key); err != nil {
				log.Printf("异步导入回滚清理对象 %s 失败: %v", key, err)
				if cleanupCtx.Err() != nil {
					break
				}
			}
		}
	}
	if pk > 0 {
		mutationMu.Lock()
		_ = s.db.Transaction(func(tx *gorm.DB) error {
			_ = tx.Where("question_id = ?", pk).Delete(&models.TestCase{}).Error
			_ = tx.Where("question_id = ?", pk).Delete(&models.QuestionReference{}).Error
			if tx.Migrator().HasTable(&models.QuestionConcept{}) {
				_ = tx.Where("question_id = ?", pk).Delete(&models.QuestionConcept{}).Error
			}
			if tx.Migrator().HasTable(&models.QuestionTag{}) {
				_ = tx.Where("question_id = ?", pk).Delete(&models.QuestionTag{}).Error
			}
			if tx.Migrator().HasTable(&models.Submission{}) {
				_ = tx.Where("question_id = ?", pk).Delete(&models.Submission{}).Error
			}
			if err := tx.Delete(&models.Question{}, pk).Error; err != nil {
				return err
			}
			return models.EnqueueKnowledgeProjection(tx)
		})
		mutationMu.Unlock()
	}
}

// runBoundedTasks 使用标准库并发执行任务列表并限制最大并发数，任一任务失败后立即取消其余任务
func runBoundedTasks(ctx context.Context, limit int, tasks []func(context.Context) error) error {
	if len(tasks) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 1
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, limit)
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
loop:
	for _, fn := range tasks {
		select {
		case <-runCtx.Done():
			break loop
		case sem <- struct{}{}:
		}
		if runCtx.Err() != nil {
			<-sem
			break loop
		}
		task := fn
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := task(runCtx); err != nil {
				errOnce.Do(func() {
					firstErr = err
					cancel()
				})
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}
