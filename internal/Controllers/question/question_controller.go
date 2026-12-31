package question

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"patreonoj/internal/Controllers/shared"
	"patreonoj/internal/models"
	questionsvc "patreonoj/internal/services/question"
	"patreonoj/internal/util"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type QuestionController struct {
	service     *questionsvc.QuestionService
	edgeBuilder questionsvc.QuestionEdgeBuilder
}

func NewQuestionController(db *gorm.DB, edgeBuilder questionsvc.QuestionEdgeBuilder) *QuestionController {
	return &QuestionController{
		service:     questionsvc.NewQuestionService(db),
		edgeBuilder: edgeBuilder,
	}
}

// 解析并校验重复查询参数（如多个 tag 或多个 concept），限制单值长度与最大组合数量
func parseMultiQueryValues(values []string, maxCount int) ([]string, bool) {
	var cleaned []string
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		if len([]rune(item)) > 128 {
			return nil, false
		}
		if _, exists := seen[item]; !exists {
			seen[item] = struct{}{}
			cleaned = append(cleaned, item)
		}
	}
	if len(cleaned) > maxCount {
		return nil, false
	}
	return cleaned, true
}

func (con *QuestionController) Index(c *gin.Context) {
	pageIdx, pageSize, err := shared.ParsePageSizeQuery(c, "pageIdx", "pageSize", 1, 3, 100)
	if err != nil {
		shared.APIError(c, http.StatusBadRequest, err.Error())
		return
	}

	q := c.DefaultQuery("q", "%")
	difficult := c.DefaultQuery("difficult", "")
	tags, okTag := parseMultiQueryValues(c.QueryArray("tag"), 20)
	concepts, okConcept := parseMultiQueryValues(c.QueryArray("concept"), 20)
	if !okTag || !okConcept {
		shared.APIError(c, http.StatusBadRequest, "tag or concept is too long or too many")
		return
	}
	isAdmin := false
	user, ok := c.Get("currentUser")
	if ok {
		isAdmin = util.UserInstance.HasPermission(user.(models.User), "admin")
	}

	status := strings.TrimSpace(c.Query("status"))
	if status != "" && status != "published" && status != "draft" {
		shared.APIError(c, http.StatusBadRequest, "invalid question status")
		return
	}
	result, err := con.service.Search(questionsvc.QuestionFilters{
		Query: q, Difficulty: difficult, Tags: tags, Concepts: concepts,
		Status: status, Unclassified: c.Query("unclassified") == "true",
		Duplicate: c.Query("duplicate") == "true",
	}, isAdmin, pageIdx, pageSize)
	if err != nil {
		shared.APIError(c, http.StatusInternalServerError, "query question failed")
		return
	}

	shared.APIOK(c, http.StatusOK, "ok", gin.H{
		"result":           result.Result,
		"concept_ids":      result.ConceptIDs,
		"duplicate_counts": result.DuplicateCounts,
		"pageIdx":          result.PageIdx,
		"pageSize":         result.PageSize,
		"totalCnt":         result.TotalCnt,
	})
}

func (con *QuestionController) GetNewProblems(c *gin.Context) {
	pageIdx, pageSize, err := shared.ParsePageSizeQuery(c, "pageIdx", "pageSize", 1, 3, 100)
	if err != nil {
		shared.APIError(c, http.StatusBadRequest, err.Error())
		return
	}

	items, err := con.service.ListNewestPublished(pageIdx, pageSize)
	if err != nil {
		shared.APIError(c, http.StatusInternalServerError, "query question failed")
		return
	}

	shared.APIOK(c, http.StatusOK, "ok", gin.H{
		"result":   items,
		"pageIdx":  pageIdx,
		"pageSize": pageSize,
	})
}

// 新增题面
func (con *QuestionController) Store(c *gin.Context) {
	var request struct {
		ConceptIDs  models.IDSelection `json:"concept_ids"`
		Editorial   string             `json:"editorial"`
		QuestionID  string             `json:"question_id"`
		Title       string             `json:"title"`
		Content     string             `json:"content"`
		Difficulty  string             `json:"difficulty"`
		TimeLimit   int                `json:"time_limit"`
		MemoryLimit int                `json:"memory_limit"`
		Tags        string             `json:"tags"`
		Status      string             `json:"status"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		shared.APIError(c, http.StatusBadRequest, err.Error())
		return
	}

	question, err := con.service.Create(questionsvc.QuestionCreateInput{
		ConceptIDs: request.ConceptIDs, Editorial: request.Editorial,
		QuestionID:  strings.TrimSpace(request.QuestionID),
		Title:       request.Title,
		Content:     request.Content,
		Difficulty:  request.Difficulty,
		TimeLimit:   request.TimeLimit,
		MemoryLimit: request.MemoryLimit,
		Tags:        request.Tags,
		Status:      request.Status,
	})
	if errors.Is(err, questionsvc.ErrQuestionIDRequired) || errors.Is(err, questionsvc.ErrQuestionInvalidInput) {
		shared.APIError(c, http.StatusBadRequest, err.Error())
		return
	}
	var dupErr *questionsvc.DuplicatePublishedError
	if errors.As(err, &dupErr) {
		shared.APIError(c, http.StatusConflict, dupErr.Error())
		return
	}
	if err != nil {
		shared.APIError(c, http.StatusInternalServerError, "create question failed: "+err.Error())
		return
	}

	shared.APIOK(c, http.StatusCreated, "create question success", gin.H{"data": question})
}

func (con *QuestionController) Show(c *gin.Context) {
	idStr := c.Param("id")
	if idStr == "" {
		shared.APIError(c, http.StatusBadRequest, "missing question id")
		return
	}
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		shared.APIError(c, http.StatusBadRequest, "invalid question id")
		return
	}

	question, err := con.service.GetByID(id)
	if errors.Is(err, questionsvc.ErrQuestionRecordNotFound) {
		shared.APIError(c, http.StatusNotFound, "question not found")
		return
	}
	var dupErr *questionsvc.DuplicatePublishedError
	if errors.As(err, &dupErr) {
		shared.APIError(c, http.StatusConflict, dupErr.Error())
		return
	}
	if err != nil {
		shared.APIError(c, http.StatusInternalServerError, "query question failed")
		return
	}

	user, ok := c.Get("currentUser")
	isAdmin := false
	if ok {
		isAdmin = util.UserInstance.HasPermission(user.(models.User), "admin")
	}
	if !isAdmin && question.Status != "published" {
		shared.APIError(c, http.StatusForbidden, "没有权限")
		return
	}

	shared.APIOK(c, http.StatusOK, "ok", gin.H{"data": question})
}

// 更新题面
func (con *QuestionController) Update(c *gin.Context) {
	idStr := c.Param("id")
	if idStr == "" {
		shared.APIError(c, http.StatusBadRequest, "missing question id")
		return
	}
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		shared.APIError(c, http.StatusBadRequest, "invalid question id")
		return
	}

	var payload questionsvc.QuestionUpdateInput
	if err := c.ShouldBindJSON(&payload); err != nil {
		shared.APIError(c, http.StatusBadRequest, err.Error())
		return
	}

	question, err := con.service.UpdateFieldsByID(id, payload)
	if errors.Is(err, questionsvc.ErrQuestionInvalidInput) {
		shared.APIError(c, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, questionsvc.ErrQuestionRecordNotFound) {
		shared.APIError(c, http.StatusNotFound, "question not found")
		return
	}
	var dupErr *questionsvc.DuplicatePublishedError
	if errors.As(err, &dupErr) {
		shared.APIError(c, http.StatusConflict, dupErr.Error())
		return
	}
	if err != nil {
		shared.APIError(c, http.StatusInternalServerError, "update question failed: "+err.Error())
		return
	}

	shared.APIOK(c, http.StatusOK, "update question success", gin.H{"data": question})
}

type DeleteProblemRequest struct {
	ID   int    `json:"id"`
	UUID string `json:"uuid"`
}

// 删除题目
func (con *QuestionController) DeleteProblem(c *gin.Context) {
	var req DeleteProblemRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		shared.APIError(c, http.StatusBadRequest, err.Error())
		return
	}
	if req.ID <= 0 {
		shared.APIError(c, http.StatusBadRequest, "invalid question id")
		return
	}

	err := con.service.DeleteByID(req.ID)
	if errors.Is(err, questionsvc.ErrQuestionBusy) {
		shared.APIError(c, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, questionsvc.ErrQuestionRecordNotFound) {
		shared.APIError(c, http.StatusNotFound, "question not found")
		return
	}
	var dupErr *questionsvc.DuplicatePublishedError
	if errors.As(err, &dupErr) {
		shared.APIError(c, http.StatusConflict, dupErr.Error())
		return
	}
	if err != nil {
		shared.APIError(c, http.StatusInternalServerError, "delete question failed: "+err.Error())
		return
	}

	shared.APIOK(c, http.StatusOK, "delete question success", gin.H{})
}

func (con *QuestionController) Selection(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		shared.APIError(c, 400, "无效题目")
		return
	}
	ids, err := con.service.Selection(id)
	if errors.Is(err, questionsvc.ErrQuestionRecordNotFound) {
		shared.APIError(c, 404, "题目不存在")
		return
	}
	if err != nil {
		shared.APIError(c, 500, "读取知识点失败")
		return
	}
	c.Header("Cache-Control", "private, no-store")
	shared.APIOK(c, 200, "ok", gin.H{"data": ids})
}
