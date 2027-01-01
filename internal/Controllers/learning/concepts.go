package learning

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"patreonoj/internal/Controllers/shared"
	"patreonoj/internal/models"
	learningsvc "patreonoj/internal/services/learning"
	"patreonoj/internal/util"
)

func conceptID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		shared.APIError(c, 400, "概念 ID 无效")
		return 0, false
	}
	return uint(id), true
}

func conceptError(c *gin.Context, err error) {
	if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, learningsvc.ErrLearningQuestionNotFound) {
		shared.APIError(c, 404, "概念或题目不存在")
	} else if errors.Is(err, learningsvc.ErrConceptInput) {
		shared.APIError(c, 400, err.Error())
	} else {
		shared.APIError(c, 500, "概念操作失败")
	}
}

func (lc *LearningController) Concepts(c *gin.Context) {
	page, size, err := shared.ParsePageSizeQuery(c, "page", "page_size", 1, 120, 120)
	if err != nil || page > 100000 || len([]rune(c.Query("q"))) > 128 {
		shared.APIError(c, 400, "查询参数无效")
		return
	}
	result, err := lc.service.ConceptCatalog(c.Query("q"), page, size)
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": result})
}

func (lc *LearningController) Concept(c *gin.Context) {
	id, ok := conceptID(c)
	if !ok {
		return
	}
	page, size, err := shared.ParsePageSizeQuery(c, "page", "page_size", 1, 20, 120)
	if err != nil || page > 100000 || len([]rune(c.Query("q"))) > 200 {
		shared.APIError(c, 400, "查询参数无效")
		return
	}
	userID := ""
	if value, ok := c.Get("currentUser"); ok {
		if user, ok := value.(models.User); ok {
			userID = user.UUID
		}
	}
	// 个性化掌握度状态不放入共享公共响应缓存
	result, err := lc.service.ConceptDetail(id, userID, c.Query("q"), page, size)
	if err != nil {
		conceptError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	shared.APIOK(c, 200, "ok", gin.H{"data": result})
}

func (lc *LearningController) AdminCatalog(c *gin.Context) {
	result, err := lc.service.AdminCatalog()
	if err != nil {
		conceptError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	shared.APIOK(c, 200, "ok", gin.H{"data": result})
}

func (lc *LearningController) BatchConcepts(c *gin.Context) {
	var input learningsvc.ConceptBatch
	if c.ShouldBindJSON(&input) != nil {
		shared.APIError(c, 400, "批量操作参数无效")
		return
	}
	if err := lc.service.BatchConcepts(input); err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": gin.H{"count": len(input.Items)}})
}

func (lc *LearningController) SaveConcept(c *gin.Context) {
	id := uint(0)
	if c.Param("id") != "" {
		var ok bool
		id, ok = conceptID(c)
		if !ok {
			return
		}
	}
	// Reject old clients' name-only conversion requests before they overwrite a definition.
	var input struct {
		learningsvc.ConceptInput
		LegacyTagOnly bool `json:"tag_only"`
	}
	if c.ShouldBindJSON(&input) != nil {
		shared.APIError(c, 400, "概念参数无效")
		return
	}
	if input.LegacyTagOnly {
		shared.APIError(c, 400, "该操作已移除，请刷新页面")
		return
	}
	result, err := lc.service.SaveConcept(id, input.ConceptInput)
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": result})
}

func (lc *LearningController) SaveConceptEdge(c *gin.Context) {
	var edge models.KnowledgeConceptEdge
	if c.ShouldBindJSON(&edge) != nil {
		shared.APIError(c, 400, "关系参数无效")
		return
	}
	if err := lc.service.SaveConceptEdge(edge); err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", nil)
}

func (lc *LearningController) AlignQuestion(c *gin.Context) {
	id, ok := conceptID(c)
	if !ok {
		return
	}
	var link models.QuestionConcept
	if c.ShouldBindJSON(&link) != nil {
		shared.APIError(c, 400, "对齐参数无效")
		return
	}
	link.ConceptID = id
	if err := lc.service.AlignQuestion(link); err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", nil)
}

// MapTopology 返回纯公共知识地图拓扑结构，支持 ETag / If-None-Match 零 SQL 304 协商缓存
func (lc *LearningController) MapTopology(c *gin.Context) {
	raw, etag, err := lc.service.TopologySnapshotRaw()
	if err != nil {
		conceptError(c, err)
		return
	}
	c.Header("ETag", etag)
	c.Header("Cache-Control", "public, max-age=30, stale-while-revalidate=300")
	if match := strings.TrimSpace(c.GetHeader("If-None-Match")); match != "" && match == etag {
		c.Status(http.StatusNotModified)
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", raw)
}

func (lc *LearningController) GlobalMap(c *gin.Context) {
	user := currentUserUUID(c)
	if user == "" {
		raw, etag, err := lc.service.TopologySnapshotRaw()
		if err != nil {
			conceptError(c, err)
			return
		}
		c.Header("ETag", etag)
		c.Header("Cache-Control", "private, no-cache")
		if match := strings.TrimSpace(c.GetHeader("If-None-Match")); match != "" && match == etag {
			c.Status(http.StatusNotModified)
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", raw)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	r, err := lc.service.UserMap(user)
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": r})
}

func (lc *LearningController) BranchQuestions(c *gin.Context) {
	page, size, err := shared.ParsePageSizeQuery(c, "page", "page_size", 1, 20, 100)
	if err != nil || page > 100000 {
		shared.APIError(c, 400, "分页参数无效")
		return
	}
	user := mapUser(c)
	status := c.DefaultQuery("status", "all")
	if status != "all" && status != "solved" && status != "unsolved" {
		shared.APIError(c, 400, "状态无效")
		return
	}
	if status != "all" && user == "" {
		shared.APIError(c, 401, "请先登录")
		return
	}
	stage := 0
	if rawStage := strings.TrimSpace(c.Query("stage")); rawStage != "" {
		parsedStage, sErr := strconv.Atoi(rawStage)
		if sErr != nil || parsedStage < 0 || parsedStage > 3 {
			shared.APIError(c, 400, "阶梯参数无效")
			return
		}
		stage = parsedStage
	}
	r, err := lc.service.FilteredBranchWithStage(c.Param("key"), page, size, user, c.Query("difficulty"), status, stage)
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": r})
}

func currentUserUUID(c *gin.Context) string {
	u, _ := c.Get("currentUser")
	user, _ := u.(models.User)
	return user.UUID
}

func canIncludeDrafts(c *gin.Context) bool {
	if value, ok := c.Get("currentUser"); ok {
		if user, valid := value.(models.User); valid {
			return util.UserInstance.HasPermission(user, "admin")
		}
	}
	return false
}

func mapUser(c *gin.Context) string {
	c.Header("Cache-Control", "private, no-store")
	return currentUserUUID(c)
}

func (lc *LearningController) MapBranch(c *gin.Context) {
	page, size, err := shared.ParsePageSizeQuery(c, "page", "page_size", 1, 60, 120)
	if err != nil || page > 100000 {
		shared.APIError(c, 400, "分页参数无效")
		return
	}
	r, err := lc.service.MapBranch(c.Param("key"), page, size)
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": r})
}

func (lc *LearningController) QuestionLocation(c *gin.Context) {
	id, ok := conceptID(c)
	if !ok {
		return
	}
	r, err := lc.service.QuestionLocation(int(id))
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": r})
}

// QuestionNavigation 返回单题四维坐标「卡壳垫脚石 / 同级变式 / 通关进阶」动态引导结果
func (lc *LearningController) QuestionNavigation(c *gin.Context) {
	user := mapUser(c)
	limit := 4
	if rawLim := strings.TrimSpace(c.Query("limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 10 {
			limit = n
		}
	}
	svc := lc.service
	if canIncludeDrafts(c) {
		svc = lc.service.WithDrafts(true)
	}
	res, err := svc.QuestionNavigation(c.Param("id"), user, limit)
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": res})
}

// UnmappedTags 返回全库未归入知识地图的高频标签列表与智能归并建议
func (lc *LearningController) UnmappedTags(c *gin.Context) {
	res, err := lc.service.UnmappedTags()
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": res})
}

// ResolveUnmappedTags 批量将未归类标签合并为已有概念别名或晋升为新知识节点
func (lc *LearningController) ResolveUnmappedTags(c *gin.Context) {
	var input learningsvc.ResolveUnmappedTagsInput
	if err := c.ShouldBindJSON(&input); err != nil {
		shared.APIError(c, 400, "标签归并参数无效")
		return
	}
	res, err := lc.service.ResolveUnmappedTags(input)
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": res})
}

// RebuildCoordinates 一键扫描全库题面与标程重算四维知识坐标
func (lc *LearningController) RebuildCoordinates(c *gin.Context) {
	res, err := lc.service.RebuildCoordinates()
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": res})
}

// CoordinateInbox 分页获取四维坐标与智能标注收件箱列表
func (lc *LearningController) CoordinateInbox(c *gin.Context) {
	page, size, err := shared.ParsePageSizeQuery(c, "page", "page_size", 1, 20, 100)
	if err != nil || page > 100000 || len([]rune(c.Query("q"))) > 200 {
		shared.APIError(c, 400, "查询参数无效")
		return
	}
	filter := strings.TrimSpace(c.DefaultQuery("filter", "all"))
	if filter != "all" && filter != "review_needed" {
		shared.APIError(c, 400, "筛选模式无效")
		return
	}
	res, err := lc.service.CoordinateInbox(page, size, filter, c.Query("q"))
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": res})
}

// ConfirmCoordinateInbox 批量确认或修改题目的概念关联与教学阶梯坐标
func (lc *LearningController) ConfirmCoordinateInbox(c *gin.Context) {
	var input learningsvc.ConfirmCoordinateInput
	if err := c.ShouldBindJSON(&input); err != nil {
		shared.APIError(c, 400, "确认参数无效")
		return
	}
	confirmed, err := lc.service.ConfirmCoordinateInbox(input)
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 200, "ok", gin.H{"data": gin.H{"confirmed": confirmed}})
}
