package question

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"patreonoj/internal/Controllers/shared"
	questionsvc "patreonoj/internal/services/question"

	"github.com/gin-gonic/gin"
)

func uploadResponse(c *gin.Context, data any, err error) {
	if errors.Is(err, questionsvc.ErrUploadTooLarge) {
		shared.APIError(c, http.StatusRequestEntityTooLarge, err.Error())
	} else if err != nil {
		handleImportJobError(c, err, "题包分片上传失败", "题包上传失败，请稍后重试")
	} else {
		shared.APIOK(c, http.StatusOK, "ok", gin.H{"data": data})
	}
}

// 多个分片共享上行带宽，只为管理员上传放宽默认的 30 秒读写截止时间。
func extendUploadDeadline(c *gin.Context) {
	rc := http.NewResponseController(c.Writer)
	deadline := time.Now().Add(10 * time.Minute)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline.Add(30 * time.Second))
}

func (con *QuestionController) RegisterUploadRoutes(admin *gin.RouterGroup, svc *questionsvc.ImportJobService) {
	// 每个请求最多暂存 8 MiB，限制单实例同时读取的分片数量。
	slots := make(chan struct{}, 16)
	group := admin.Group("/import/uploads", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if extractAdminUUID(c) == "" {
			shared.APIError(c, http.StatusForbidden, "需要管理员身份")
			c.Abort()
		}
	})
	group.POST("", func(c *gin.Context) {
		var req struct {
			ID       string `json:"upload_id"`
			Filename string `json:"filename"`
			Size     int64  `json:"size"`
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
		if c.ShouldBindJSON(&req) != nil {
			shared.APIError(c, 400, "上传参数无效")
			return
		}
		data, err := svc.CreateUpload(extractAdminUUID(c), req.ID, req.Filename, req.Size)
		uploadResponse(c, data, err)
	})
	group.GET("/:id", func(c *gin.Context) {
		data, err := svc.UploadStatus(extractAdminUUID(c), c.Param("id"))
		uploadResponse(c, data, err)
	})
	group.PUT("/:id/parts/:index", func(c *gin.Context) {
		index, err := strconv.Atoi(c.Param("index"))
		if err != nil || index < 0 {
			shared.APIError(c, 400, "分片序号无效")
			return
		}
		if c.Request.ContentLength > questionsvc.UploadPartSize {
			uploadResponse(c, nil, questionsvc.ErrUploadTooLarge)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			shared.APIError(c, http.StatusTooManyRequests, "当前上传繁忙，请稍后重试")
			return
		}
		extendUploadDeadline(c)
		data, err := svc.WriteUploadPart(extractAdminUUID(c), c.Param("id"), index, c.GetHeader("X-Chunk-SHA256"), c.Request.Body)
		uploadResponse(c, data, err)
	})
	group.POST("/:id/complete", func(c *gin.Context) {
		data, err := svc.CompleteUpload(extractAdminUUID(c), c.Param("id"))
		uploadResponse(c, data, err)
	})
	group.DELETE("/:id", func(c *gin.Context) {
		err := svc.CancelUpload(c.Request.Context(), extractAdminUUID(c), c.Param("id"))
		uploadResponse(c, gin.H{"canceled": true}, err)
	})
}
