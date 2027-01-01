package question

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"patreonoj/internal/Controllers/shared"
	"patreonoj/internal/config"
	"patreonoj/internal/models"
	questionsvc "patreonoj/internal/services/question"
	"patreonoj/internal/util"

	"github.com/gin-gonic/gin"
)

// AssetReader 抽象题面插图字节读取能力，便于生产接入对象存储与单元测试模拟
type AssetReader interface {
	GetObjectBytes(ctx context.Context, bucket, key string) ([]byte, error)
}

var problemAssetNamePattern = regexp.MustCompile(`^[0-9a-f]{32}\.(jpg|png|gif)$`)

// ArchiveHandler 保留同步预览与同步导入接口（挂载于管理员鉴权路由组）
func (con *QuestionController) ArchiveHandler(preview bool, store questionsvc.ArchiveStore, bucket string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		status := ""
		if !preview {
			status = c.DefaultQuery("status", "draft")
			if status != "draft" && status != "published" {
				shared.APIError(c, 400, "无效的发布状态")
				return
			}
		}
		maxArchiveBytes := questionsvc.CurrentMaxArchiveSizeV2()
		tooLargeMsg := fmt.Sprintf("ZIP 不能超过 %d MiB", questionsvc.CurrentMaxArchiveMBV2())
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxArchiveBytes+(1<<20))
		file, header, err := c.Request.FormFile("file")
		if c.Request.MultipartForm != nil {
			defer c.Request.MultipartForm.RemoveAll()
		}
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				shared.APIError(c, 413, tooLargeMsg)
				return
			}
			shared.APIError(c, 400, "请上传一个 ZIP 题包")
			return
		}
		defer file.Close()
		if header.Size > maxArchiveBytes {
			shared.APIError(c, 413, tooLargeMsg)
			return
		}
		if len(c.Request.MultipartForm.File) != 1 || len(c.Request.MultipartForm.File["file"]) != 1 {
			shared.APIError(c, 400, "每次只能上传一个 ZIP 题包")
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 24*time.Second)
		defer cancel()
		result, err := con.service.ImportArchive(ctx, file, header.Size, status, store, bucket)
		if err != nil {
			var invalid *questionsvc.ArchiveError
			switch {
			case errors.As(err, &invalid):
				code := 400
				if invalid.Conflict {
					code = 409
				}
				shared.APIError(c, code, invalid.Error())
			case errors.Is(err, context.DeadlineExceeded):
				shared.APIError(c, 504, "导入超时，请核对题目管理后拆分题包重试")
			case errors.Is(err, questionsvc.ErrArchiveStorage):
				log.Printf("题包对象存储异常: %v", err)
				shared.APIError(c, 503, questionsvc.ErrArchiveStorage.Error())
			default:
				log.Printf("题包处理异常: %v", err)
				shared.APIError(c, 500, "题包处理失败，请核对题目管理后重试")
			}
			return
		}
		code := http.StatusOK
		if !preview {
			code = http.StatusCreated
		}
		shared.APIOK(c, code, "ok", gin.H{"data": gin.H{"problems": result, "status": status}})
	}
}

// PreviewImportHandler 处理 POST /question/import/preview：流式暂存大题包、校验元数据与重号分布并返回 preview_token
func (con *QuestionController) PreviewImportHandler(jobSvc *questionsvc.ImportJobService) gin.HandlerFunc {
	return func(c *gin.Context) {
		extendUploadDeadline(c)
		c.Header("Cache-Control", "no-store")
		if jobSvc == nil {
			shared.APIError(c, http.StatusServiceUnavailable, "异步导入服务暂不可用")
			return
		}
		maxArchiveBytes := questionsvc.CurrentMaxArchiveSizeV2()
		tooLargeMsg := fmt.Sprintf("ZIP 不能超过 %d MiB", questionsvc.CurrentMaxArchiveMBV2())
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxArchiveBytes+(1<<20))
		file, header, err := c.Request.FormFile("file")
		if c.Request.MultipartForm != nil {
			defer c.Request.MultipartForm.RemoveAll()
		}
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				shared.APIError(c, http.StatusRequestEntityTooLarge, tooLargeMsg)
				return
			}
			shared.APIError(c, http.StatusBadRequest, "请上传一个 ZIP 题包")
			return
		}
		defer file.Close()
		if len(c.Request.MultipartForm.File) != 1 || len(c.Request.MultipartForm.File["file"]) != 1 {
			shared.APIError(c, http.StatusBadRequest, "每次只能上传一个 ZIP 题包")
			return
		}

		stagingDir, err := jobSvc.StagingDir()
		if err != nil {
			log.Printf("创建题包暂存目录失败: %v", err)
			shared.APIError(c, http.StatusInternalServerError, "服务端暂存目录不可用")
			return
		}
		tmpFile, err := os.CreateTemp(stagingDir, "preview-*.zip")
		if err != nil {
			log.Printf("创建题包暂存文件失败: %v", err)
			shared.APIError(c, http.StatusInternalServerError, "服务端暂存题包失败")
			return
		}
		tmpPath := tmpFile.Name()
		written, copyErr := io.Copy(tmpFile, io.LimitReader(file, maxArchiveBytes+1))
		closeErr := tmpFile.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(tmpPath)
			var limit *http.MaxBytesError
			if errors.As(copyErr, &limit) {
				shared.APIError(c, http.StatusRequestEntityTooLarge, tooLargeMsg)
				return
			}
			shared.APIError(c, http.StatusBadRequest, "读取上传的 ZIP 题包失败")
			return
		}
		if written <= 0 {
			_ = os.Remove(tmpPath)
			shared.APIError(c, http.StatusBadRequest, "ZIP 题包为空")
			return
		}
		if written > maxArchiveBytes {
			_ = os.Remove(tmpPath)
			shared.APIError(c, http.StatusRequestEntityTooLarge, tooLargeMsg)
			return
		}

		adminUUID := ""
		if currentUser, ok := c.Get("currentUser"); ok {
			if u, valid := currentUser.(models.User); valid {
				adminUUID = u.UUID
			}
		}

		result, err := jobSvc.CreatePreview(c.Request.Context(), adminUUID, header.Filename, tmpPath, written)
		if err != nil {
			var invalid *questionsvc.ArchiveError
			if errors.As(err, &invalid) {
				code := http.StatusBadRequest
				if invalid.Conflict {
					code = http.StatusConflict
				}
				shared.APIError(c, code, invalid.Error())
				return
			}
			log.Printf("预览解析题包失败: %v", err)
			shared.APIError(c, http.StatusInternalServerError, "题包预览失败，请检查文件格式后重试")
			return
		}

		shared.APIOK(c, http.StatusOK, "ok", gin.H{
			"data": gin.H{
				"preview_token":    result.PreviewToken,
				"format_version":   result.FormatVersion,
				"has_any_solution": result.HasAnySolution,
				"duplicate_count":  result.DuplicateCount,
				"problems":         result.Problems,
			},
		})
	}
}

// ImportLimitsHandler 处理 GET /question/import/limits：返回当前后端生效的题包导入容量上限配置
func (con *QuestionController) ImportLimitsHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		limits := config.GetImportConfig()
		shared.APIOK(c, http.StatusOK, "ok", gin.H{
			"data": gin.H{
				"max_archive_mb":     limits.MaxArchiveMB,
				"max_expanded_mb":    limits.MaxExpandedMB,
				"max_problem_io_mb":  limits.MaxProblemIOMB,
				"max_single_case_mb": limits.MaxSingleCaseMB,
				"max_problems":       questionsvc.MaxProblemsV2,
			},
		})
	}
}

// StartImportJobHandler 处理 POST /question/import/jobs：根据预览令牌启动后台异步导入任务
func (con *QuestionController) StartImportJobHandler(jobSvc *questionsvc.ImportJobService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if jobSvc == nil {
			shared.APIError(c, http.StatusServiceUnavailable, "异步导入服务暂不可用")
			return
		}
		var req questionsvc.StartImportJobInput
		if err := c.ShouldBindJSON(&req); err != nil {
			shared.APIError(c, http.StatusBadRequest, "导入参数格式无效")
			return
		}
		adminUUID := ""
		if currentUser, ok := c.Get("currentUser"); ok {
			if u, valid := currentUser.(models.User); valid {
				adminUUID = u.UUID
			}
		}

		job, err := jobSvc.StartJob(c.Request.Context(), adminUUID, req)
		if err != nil {
			var invalid *questionsvc.ArchiveError
			switch {
			case errors.As(err, &invalid):
				code := http.StatusBadRequest
				if invalid.Conflict {
					code = http.StatusConflict
				}
				shared.APIError(c, code, invalid.Error())
			case errors.Is(err, questionsvc.ErrImportJobNotFound):
				shared.APIError(c, http.StatusNotFound, err.Error())
			case errors.Is(err, questionsvc.ErrImportJobForbidden):
				shared.APIError(c, http.StatusForbidden, err.Error())
			case errors.Is(err, questionsvc.ErrImportPreviewExpired):
				shared.APIError(c, http.StatusBadRequest, err.Error())
			case errors.Is(err, questionsvc.ErrImportJobInvalidState):
				shared.APIError(c, http.StatusConflict, err.Error())
			case errors.Is(err, questionsvc.ErrArchiveStorage), errors.Is(err, questionsvc.ErrImportQueueFull):
				shared.APIError(c, http.StatusServiceUnavailable, err.Error())
			default:
				log.Printf("启动异步导入任务失败: %v", err)
				shared.APIError(c, http.StatusInternalServerError, "启动导入任务失败，请稍后重试")
			}
			return
		}

		shared.APIOK(c, http.StatusAccepted, "queued", gin.H{"data": job})
	}
}

// handleImportJobError 统一映射异步导入任务控制接口的业务错误与 HTTP 状态码
func handleImportJobError(c *gin.Context, err error, logPrefix, fallbackMsg string) {
	var invalid *questionsvc.ArchiveError
	switch {
	case errors.As(err, &invalid):
		code := http.StatusBadRequest
		if invalid.Conflict {
			code = http.StatusConflict
		}
		shared.APIError(c, code, invalid.Error())
	case errors.Is(err, questionsvc.ErrImportJobNotFound):
		shared.APIError(c, http.StatusNotFound, err.Error())
	case errors.Is(err, questionsvc.ErrImportJobForbidden):
		shared.APIError(c, http.StatusForbidden, err.Error())
	case errors.Is(err, questionsvc.ErrImportPreviewExpired):
		shared.APIError(c, http.StatusBadRequest, err.Error())
	case errors.Is(err, questionsvc.ErrImportJobInvalidState):
		shared.APIError(c, http.StatusConflict, err.Error())
	case errors.Is(err, questionsvc.ErrArchiveStorage), errors.Is(err, questionsvc.ErrImportQueueFull):
		shared.APIError(c, http.StatusServiceUnavailable, err.Error())
	default:
		log.Printf("%s: %v", logPrefix, err)
		shared.APIError(c, http.StatusInternalServerError, fallbackMsg)
	}
}

// extractAdminUUID 从请求上下文中提取当前登录管理员 UUID
func extractAdminUUID(c *gin.Context) string {
	if currentUser, ok := c.Get("currentUser"); ok {
		if u, valid := currentUser.(models.User); valid {
			return u.UUID
		}
	}
	return ""
}

// GetImportJobHandler 处理 GET /question/import/jobs/:id：查询异步导入任务进度与逐题报告
func (con *QuestionController) GetImportJobHandler(jobSvc *questionsvc.ImportJobService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if jobSvc == nil {
			shared.APIError(c, http.StatusServiceUnavailable, "异步导入服务暂不可用")
			return
		}
		detail, err := jobSvc.GetJob(c.Request.Context(), c.Param("id"))
		if err != nil {
			if errors.Is(err, questionsvc.ErrImportJobNotFound) {
				shared.APIError(c, http.StatusNotFound, err.Error())
				return
			}
			log.Printf("查询异步导入任务失败: %v", err)
			shared.APIError(c, http.StatusInternalServerError, "查询导入任务状态失败")
			return
		}
		shared.APIOK(c, http.StatusOK, "ok", gin.H{
			"data": gin.H{
				"job":      detail.Job,
				"problems": detail.Problems,
			},
		})
	}
}

// PauseImportJobHandler 处理 POST /question/import/jobs/:id/pause：请求暂停正在排队或运行中的异步导入任务
func (con *QuestionController) PauseImportJobHandler(jobSvc *questionsvc.ImportJobService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if jobSvc == nil {
			shared.APIError(c, http.StatusServiceUnavailable, "异步导入服务暂不可用")
			return
		}
		detail, err := jobSvc.PauseJob(c.Request.Context(), extractAdminUUID(c), c.Param("id"))
		if err != nil {
			handleImportJobError(c, err, "暂停异步导入任务失败", "暂停导入任务失败，请稍后重试")
			return
		}
		shared.APIOK(c, http.StatusOK, "ok", gin.H{
			"data": gin.H{
				"job":      detail.Job,
				"problems": detail.Problems,
			},
		})
	}
}

// ResumeImportJobHandler 处理 POST /question/import/jobs/:id/resume：恢复已暂停的异步导入任务并可选更新导入配置
func (con *QuestionController) ResumeImportJobHandler(jobSvc *questionsvc.ImportJobService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if jobSvc == nil {
			shared.APIError(c, http.StatusServiceUnavailable, "异步导入服务暂不可用")
			return
		}
		var req questionsvc.ResumeImportJobInput
		if c.Request.Body != nil && c.Request.ContentLength != 0 {
			if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
				shared.APIError(c, http.StatusBadRequest, "继续导入参数格式无效")
				return
			}
		}
		detail, err := jobSvc.ResumeJob(c.Request.Context(), extractAdminUUID(c), c.Param("id"), req)
		if err != nil {
			handleImportJobError(c, err, "继续异步导入任务失败", "继续导入任务失败，请稍后重试")
			return
		}
		shared.APIOK(c, http.StatusOK, "ok", gin.H{
			"data": gin.H{
				"job":      detail.Job,
				"problems": detail.Problems,
			},
		})
	}
}

// CancelImportJobHandler 处理 POST /question/import/jobs/:id/cancel：取消导入任务，支持退回解析预览或彻底丢弃，并可选回滚已导入题目
func (con *QuestionController) CancelImportJobHandler(jobSvc *questionsvc.ImportJobService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if jobSvc == nil {
			shared.APIError(c, http.StatusServiceUnavailable, "异步导入服务暂不可用")
			return
		}
		var req questionsvc.CancelImportJobInput
		if c.Request.Body != nil && c.Request.ContentLength != 0 {
			if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
				shared.APIError(c, http.StatusBadRequest, "取消导入参数格式无效")
				return
			}
		}
		res, err := jobSvc.CancelJob(c.Request.Context(), extractAdminUUID(c), c.Param("id"), req)
		if err != nil {
			handleImportJobError(c, err, "取消异步导入任务失败", "取消导入任务失败，请稍后重试")
			return
		}
		shared.APIOK(c, http.StatusOK, "ok", gin.H{
			"data": gin.H{
				"job":      res.Job,
				"problems": res.Problems,
				"preview":  res.Preview,
			},
		})
	}
}

// AssetHandler 处理 GET /question/:id/assets/:name：受控代理读取题面插图，草稿仅管理员可见，已发布公开强缓存
func (con *QuestionController) AssetHandler(reader AssetReader, bucket string) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := strconv.Atoi(strings.TrimSpace(c.Param("id")))
		if err != nil || id <= 0 {
			shared.APIError(c, http.StatusBadRequest, "无效的题目编号")
			return
		}
		q, err := con.service.GetByID(id)
		if errors.Is(err, questionsvc.ErrQuestionRecordNotFound) {
			shared.APIError(c, http.StatusNotFound, "题目不存在")
			return
		}
		if err != nil {
			shared.APIError(c, http.StatusInternalServerError, "查询题目失败")
			return
		}
		if q.Status != "published" {
			isAdmin := false
			if currentUser, ok := c.Get("currentUser"); ok {
				if u, valid := currentUser.(models.User); valid {
					isAdmin = util.UserInstance.HasPermission(u, "admin")
				}
			}
			if !isAdmin {
				shared.APIError(c, http.StatusForbidden, "没有权限查看未发布题目的插图")
				return
			}
		}

		name := strings.TrimSpace(c.Param("name"))
		if !problemAssetNamePattern.MatchString(name) || reader == nil || bucket == "" {
			c.Status(http.StatusNotFound)
			return
		}
		ext := strings.TrimPrefix(strings.ToLower(path.Ext(name)), ".")
		contentType := map[string]string{
			"jpg": "image/jpeg",
			"png": "image/png",
			"gif": "image/gif",
		}[ext]
		if contentType == "" {
			c.Status(http.StatusNotFound)
			return
		}

		body, err := reader.GetObjectBytes(c.Request.Context(), bucket, "problem-assets/"+name)
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}

		etag := fmt.Sprintf("\"%x\"", sha256.Sum256(body))
		c.Header("ETag", etag)
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
		if q.Status == "published" {
			c.Header("Cache-Control", "public, max-age=86400, immutable")
			if c.GetHeader("If-None-Match") == etag {
				c.Status(http.StatusNotModified)
				return
			}
		} else {
			c.Header("Cache-Control", "private, no-store")
		}
		c.Data(http.StatusOK, contentType, body)
	}
}
