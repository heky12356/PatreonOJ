package question

import (
	"log"
	"strings"

	"patreonoj/internal/models"

	"gorm.io/gorm"
)

// QuestionEdgeBuilder retains the legacy refresh API for normalized alignment.
type QuestionEdgeBuilder interface {
	Enqueue(questionNumber int)
}

// AsyncQuestionEdgeBuilder preserves the existing API. Rebuilding is synchronous
// so accepted edits cannot leave volatile background work behind on shutdown.
type AsyncQuestionEdgeBuilder struct {
	db *gorm.DB
}

// NewAsyncQuestionEdgeBuilder keeps the legacy constructor signature.
func NewAsyncQuestionEdgeBuilder(db *gorm.DB, queueSize int) QuestionEdgeBuilder {
	if db == nil {
		return nil
	}
	return &AsyncQuestionEdgeBuilder{db: db}
}

func (b *AsyncQuestionEdgeBuilder) Enqueue(questionNumber int) {
	if questionNumber <= 0 {
		return
	}
	if err := b.buildForQuestion(questionNumber); err != nil {
		log.Printf("question edge builder failed(question_number=%d): %v", questionNumber, err)
	}
}

func (b *AsyncQuestionEdgeBuilder) buildForQuestion(questionNumber int) error {
	mutationMu.Lock()
	defer mutationMu.Unlock()
	return b.db.Transaction(func(tx *gorm.DB) error { return refreshQuestionEdges(tx, questionNumber) })
}

// Similarity is derived from concept alignment at query time, not persisted as
// pairwise question edges. Only explicit reviewed relations express prerequisites.
func refreshQuestionEdges(db *gorm.DB, questionNumber int) error {
	var current models.Question
	if err := db.First(&current, questionNumber).Error; err != nil {
		return err
	}
	if err := models.SyncQuestionConcepts(db, current); err != nil {
		return err
	}
	return db.Where("source = ? AND (from_question_id = ? OR to_question_id = ?)", "auto", current.QuestionId, current.QuestionId).Delete(&models.QuestionRelationEdge{}).Error
}

func deleteQuestionEdges(db *gorm.DB, questionID string) error {
	return db.Where("from_question_id = ? OR to_question_id = ?", questionID, questionID).Delete(&models.QuestionRelationEdge{}).Error
}

func parseTagSet(tags string) map[string]struct{} {
	set := make(map[string]struct{})
	if strings.TrimSpace(tags) == "" {
		return set
	}

	for _, tag := range models.SkillTokens(tags) {
		set[tag] = struct{}{}
	}

	return set
}

func isStrictSubset(a, b map[string]struct{}) bool {
	if len(a) == 0 || len(a) >= len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func hasIntersection(a, b map[string]struct{}) bool {
	for k := range a {
		if _, ok := b[k]; ok {
			return true
		}
	}
	return false
}
