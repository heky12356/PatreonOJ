package learning

import (
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"patreonoj/internal/Controllers/shared"
	"patreonoj/internal/graphcache"
	"patreonoj/internal/models"
	"strconv"
	"strings"
)

// All handlers are mounted exclusively behind admin authorization.
func (lc *LearningController) Analyze(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		shared.APIError(c, 400, "invalid question")
		return
	}
	var job models.QuestionAnalysisJob
	err = lc.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var err error
		job, err = models.QueueQuestionAnalysis(tx, id)
		if err != nil {
			return err
		}
		if job.State == "model_unavailable" || job.State == "failed" {
			return tx.Model(&job).Updates(map[string]interface{}{"state": "pending", "attempts": 0}).Error
		}
		return nil
	})
	if err != nil {
		conceptError(c, err)
		return
	}
	shared.APIOK(c, 202, "queued", gin.H{"data": job})
}
func (lc *LearningController) Analysis(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		shared.APIError(c, 400, "invalid question")
		return
	}
	var job models.QuestionAnalysisJob
	if err := lc.db.Where("question_id = ?", id).Order("updated_at DESC, id DESC").First(&job).Error; err != nil {
		conceptError(c, err)
		return
	}
	var rows []models.QuestionAnnotation
	if err := lc.db.Where("job_id = ?", job.ID).Find(&rows).Error; err != nil {
		conceptError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	shared.APIOK(c, 200, "ok", gin.H{"data": gin.H{"job": job, "predictions": rows}})
}
func (lc *LearningController) Reference(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	var input struct {
		Editorial string `json:"editorial"`
	}
	if err != nil || id <= 0 || c.ShouldBindJSON(&input) != nil || len(input.Editorial) > 100000 {
		shared.APIError(c, 400, "invalid reference")
		return
	}
	err = lc.db.Transaction(func(tx *gorm.DB) error {
		var q models.Question
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&q, id).Error; err != nil {
			return err
		}
		ref := models.QuestionReference{QuestionID: id, Editorial: strings.TrimSpace(input.Editorial), Revision: 1}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "question_id"}}, DoUpdates: clause.Assignments(map[string]interface{}{"editorial": ref.Editorial, "revision": gorm.Expr("revision + 1")})}).Create(&ref).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		conceptError(c, err)
		return
	}
	graphcache.Invalidate()
	shared.APIOK(c, 200, "saved", nil)
}
func (lc *LearningController) ConfirmAnalysis(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	var input struct {
		JobID      uint   `json:"job_id"`
		ConceptIDs []uint `json:"concept_ids"`
	}
	if err != nil || id <= 0 || c.ShouldBindJSON(&input) != nil || len(input.ConceptIDs) > 100 {
		shared.APIError(c, 400, "invalid confirmation")
		return
	}
	err = lc.db.Transaction(func(tx *gorm.DB) error {
		var q models.Question
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&q, id).Error; err != nil {
			return err
		}
		var job models.QuestionAnalysisJob
		if err := tx.Where("id = ? AND question_id = ?", input.JobID, id).First(&job).Error; err != nil {
			return err
		}
		_, _, hash, err := models.AnalysisInput(tx, id)
		if err != nil {
			return err
		}
		if hash != job.InputHash {
			return gorm.ErrRecordNotFound
		}
		if err := tx.Where("question_id = ? AND source = ?", id, "model").Delete(&models.QuestionConcept{}).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.QuestionAnnotation{}).Where("job_id = ?", job.ID).Update("review_decision", "rejected").Error; err != nil {
			return err
		}
		for _, cid := range input.ConceptIDs {
			if err := tx.Model(&models.QuestionAnnotation{}).Where("job_id = ? AND concept_id = ?", job.ID, cid).Update("review_decision", "confirmed").Error; err != nil {
				return err
			}
			var concept models.KnowledgeConcept
			if err := tx.Where("id = ? AND review_status = ?", cid, "approved").First(&concept).Error; err != nil {
				return err
			}
			link := models.QuestionConcept{QuestionID: id, ConceptID: cid, Role: "practice", Weight: 1, Source: "manual", Confidence: 1, ReviewStatus: "approved"}
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "question_id"}, {Name: "concept_id"}}, DoUpdates: clause.AssignmentColumns([]string{"source", "review_status", "confidence", "weight", "role"})}).Create(&link).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&job).Update("state", "reviewed").Error; err != nil {
			return err
		}
		return models.EnqueueKnowledgeProjection(tx)
	})
	if err != nil {
		conceptError(c, err)
		return
	}
	graphcache.Invalidate()
	shared.APIOK(c, 200, "reviewed", nil)
}
