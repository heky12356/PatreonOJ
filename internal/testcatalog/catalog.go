package testcatalog

import (
	"gorm.io/gorm"
	"patreonoj/internal/models"
	"strings"
	"testing"
)

// Install supplies explicitly approved curriculum fixtures for legacy service tests.
// Production ingestion must never perform this test-only approval.
func Install(t *testing.T, db *gorm.DB) {
	t.Helper()
	db.Callback().Create().Before("gorm:create").Register("fixture:catalog", func(tx *gorm.DB) {
		if tx.Statement.Table != "question" {
			return
		}
		var qs []models.Question
		switch q := tx.Statement.Dest.(type) {
		case *models.Question:
			qs = []models.Question{*q}
		case *[]models.Question:
			qs = *q
		case []models.Question:
			qs = q
		}
		for _, q := range qs {
			for _, tag := range strings.FieldsFunc(q.Tags, func(r rune) bool { return strings.ContainsRune(",，;；|/\\", r) }) {
				c, err := models.ResolveConcept(tx.Session(&gorm.Session{NewDB: true}), tag)
				if err != nil {
					tx.AddError(err)
					return
				}
				tx.Session(&gorm.Session{NewDB: true}).Model(&c).Update("review_status", "approved")
			}
		}
	})
	db.Callback().Create().After("gorm:after_create").Register("fixture:alignment", func(tx *gorm.DB) {
		if tx.Statement.Table == "question" {
			tx.Session(&gorm.Session{NewDB: true}).Model(&models.QuestionConcept{}).Where("source = ?", "tag").Update("review_status", "approved")
		}
	})
}
