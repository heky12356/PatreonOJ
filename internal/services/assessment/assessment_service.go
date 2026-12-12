package assessment

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"patreonoj/internal/models"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const masteryLearningRate = 0.2

// AssessmentService updates user skill mastery from judging results.
type AssessmentService struct {
	DB *gorm.DB
}

func NewAssessmentService(db *gorm.DB) *AssessmentService {
	return &AssessmentService{DB: db}
}

// Deprecated: compatibility for local demo callers without a submission ID.
// Production judging uses RecordSubmission to preserve WA and attempt evidence.
func (s *AssessmentService) UpdateUserMasteryBasedOnResult(userID string, questionID int, isCorrect bool) error {
	if !isCorrect {
		return errors.New("a submission ID is required for incorrect-result evidence")
	}
	userID = strings.TrimSpace(userID)
	if s == nil || s.DB == nil || userID == "" || questionID <= 0 {
		return errors.New("invalid assessment input")
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		var q models.Question
		if err := tx.First(&q, questionID).Error; err != nil {
			return err
		}
		solve := models.UserSolvedQuestion{UserUUID: userID, QuestionID: questionID, SolvedAt: time.Now()}
		inserted := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&solve)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 0 {
			return nil
		}
		return NewAssessmentService(tx).RecordSubmission(models.Submission{ID: fmt.Sprintf("legacy-api:%s:%d", userID, questionID), UserID: userID, QuestionID: questionID, Verdict: "AC", UpdatedAt: solve.SolvedAt}, true)
	})
}

func difficultyFactor(difficulty string) float64 {
	switch strings.ToLower(strings.TrimSpace(difficulty)) {
	case "简单", "easy", "simple":
		return 0.5
	case "中等", "medium":
		return 0.8
	case "困难", "hard":
		return 1.2
	default:
		return 0.6
	}
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
