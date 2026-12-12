package question

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"patreonoj/internal/models"
)

func (s *QuestionService) Selection(id int) ([]uint, error) {
	if _, err := s.GetByID(id); err != nil {
		return nil, err
	}
	ids := []uint{}
	err := models.PracticeLinks(s.db).Where("question_id = ?", id).Order("concept_id").Pluck("concept_id", &ids).Error
	return ids, err
}
func replaceSelection(tx *gorm.DB, id int, ids models.IDSelection) error {
	if ids == nil {
		return nil
	}
	wanted := map[uint]bool{}
	for _, cid := range ids {
		wanted[cid] = true
	}
	if len(wanted) > 0 {
		var count int64
		if err := tx.Model(&models.KnowledgeConcept{}).Where("id IN ? AND review_status = 'approved'", []uint(ids)).Count(&count).Error; err != nil {
			return err
		}
		if int(count) != len(wanted) {
			return ErrQuestionInvalidInput
		}
	}
	var current []models.QuestionConcept
	if err := models.PracticeLinks(tx).Where("question_id = ?", id).Find(&current).Error; err != nil {
		return err
	}
	var removed []uint
	for _, l := range current {
		if wanted[l.ConceptID] {
			delete(wanted, l.ConceptID)
		} else {
			removed = append(removed, l.ConceptID)
		}
	}
	if len(removed) > 0 {
		if err := tx.Model(&models.QuestionConcept{}).Where("question_id = ? AND concept_id IN ?", id, removed).Update("review_status", "rejected").Error; err != nil {
			return err
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	add := make([]models.QuestionConcept, 0, len(wanted))
	keys := make([]uint, 0, len(wanted))
	for cid := range wanted {
		keys = append(keys, cid)
		add = append(add, models.QuestionConcept{QuestionID: id, ConceptID: cid, Source: "manual", ReviewStatus: "approved", Role: "practice", Weight: 1, Confidence: 1})
	}
	var conflicts int64
	if err := tx.Model(&models.QuestionConcept{}).Where("question_id = ? AND concept_id IN ? AND role NOT IN ('practice','assesses')", id, keys).Count(&conflicts).Error; err != nil {
		return err
	}
	if conflicts > 0 {
		return ErrQuestionInvalidInput
	}
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "question_id"}, {Name: "concept_id"}}, DoUpdates: clause.AssignmentColumns([]string{"role", "weight", "source", "confidence", "review_status", "analysis_id"})}).Create(&add).Error
}
