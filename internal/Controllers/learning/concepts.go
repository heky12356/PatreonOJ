package learning

import (
	"errors"
	"strconv"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"patreonoj/internal/Controllers/shared"
	"patreonoj/internal/models"
	learningsvc "patreonoj/internal/services/learning"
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
	if errors.Is(err, gorm.ErrRecordNotFound) {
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
	// Personalized state is never placed in the shared graph cache.
	result, err := lc.service.ConceptDetail(id, userID, c.Query("q"), page, size)
	if err != nil {
		conceptError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	shared.APIOK(c, 200, "ok", gin.H{"data": result})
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
	var input learningsvc.ConceptInput
	if c.ShouldBindJSON(&input) != nil {
		shared.APIError(c, 400, "概念参数无效")
		return
	}
	result, err := lc.service.SaveConcept(id, input)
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
