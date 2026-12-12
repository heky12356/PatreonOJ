package assessment

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"patreonoj/internal/models"
)

// RecordSubmission runs inside the same transaction that finalizes judging and
// inserts the unique solved record. Repeated AC records attempts but adds no mastery.
func (s *AssessmentService) RecordSubmission(sub models.Submission, firstSolve bool) error {
	if s == nil || s.DB == nil || strings.TrimSpace(sub.ID) == "" || strings.TrimSpace(sub.UserID) == "" || sub.QuestionID <= 0 || sub.Verdict == "" || (firstSolve && sub.Verdict != "AC") {
		return errors.New("invalid learning evidence")
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		e := models.LearningEvidence{SubmissionID: sub.ID, UserID: sub.UserID, QuestionID: sub.QuestionID, Verdict: sub.Verdict, FirstSolve: firstSolve, RuntimeMs: sub.RuntimeMs, OccurredAt: sub.UpdatedAt}
		if e.OccurredAt.IsZero() {
			e.OccurredAt = time.Now()
		}
		inserted := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&e)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 0 {
			return nil
		}
		var q models.Question
		if err := tx.First(&q, sub.QuestionID).Error; err != nil {
			return err
		}
		var links []models.QuestionConcept
		if err := tx.Where("question_id = ? AND role IN ? AND review_status <> ?", q.Id, []string{"practice", "assesses"}, "rejected").Find(&links).Error; err != nil {
			return err
		}
		for _, link := range links {
			gain, decay := 0.0, 0.0
			if sub.Verdict == "AC" && firstSolve {
				gain = clamp01(masteryLearningRate * difficultyFactor(q.Difficulty) * link.Weight)
			}
			// WA is evidence of a difficulty; compile/system errors do not measure knowledge.
			if sub.Verdict == "WA" {
				decay = 0.05 * clamp01(link.Weight)
			}
			wrong, solved := int64(0), int64(0)
			if sub.Verdict == "WA" {
				wrong = 1
			}
			if firstSolve {
				solved = 1
			}
			state := models.UserSkillState{UserID: sub.UserID, ConceptID: link.ConceptID, Mastery: gain, Attempts: 1, WrongAttempts: wrong, SolvedCount: solved, RuntimeMs: sub.RuntimeMs, LastAttemptAt: e.OccurredAt}
			err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "user_id"}, {Name: "concept_id"}},
				DoUpdates: clause.Assignments(map[string]interface{}{
					"mastery":  gorm.Expr("CASE WHEN mastery < 0 THEN ? WHEN mastery > 1 THEN 1 ELSE (mastery + ? * (1 - mastery)) * ? END", gain, gain, 1-decay),
					"attempts": gorm.Expr("attempts + 1"), "wrong_attempts": gorm.Expr("wrong_attempts + ?", wrong), "solved_count": gorm.Expr("solved_count + ?", solved),
					"runtime_ms": gorm.Expr("runtime_ms + ?", sub.RuntimeMs), "last_attempt_at": gorm.Expr("CASE WHEN last_attempt_at > ? THEN last_attempt_at ELSE ? END", e.OccurredAt, e.OccurredAt), "updated_at": time.Now(),
				}),
			}).Create(&state).Error
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// MigrateKnowledge is restart-safe and deliberately rebuilds state from distinct
// solves and finalized submissions, never from the inflated legacy skill scores.
func MigrateKnowledge(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		marker := models.KnowledgeMigration{Key: "concept-evidence-v1"}
		created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&marker)
		if created.Error != nil {
			return created.Error
		}
		if created.RowsAffected == 0 {
			return nil
		}
		var qs []models.Question
		if err := tx.Find(&qs).Error; err != nil {
			return err
		}
		for _, q := range qs {
			if err := models.SyncQuestionConcepts(tx, q); err != nil {
				return err
			}
		}
		// These are disposable projections. Preserve manual and unclassified history.
		if err := tx.Where("source = ?", "auto").Delete(&models.QuestionRelationEdge{}).Error; err != nil {
			return err
		}
		var subs []models.Submission
		if err := tx.Where("status = ? OR (status = ? AND verdict = ?)", "completed", "error", "CE").Order("updated_at ASC, id ASC").Find(&subs).Error; err != nil {
			return err
		}
		known := map[int]bool{}
		for _, q := range qs {
			known[q.Id] = true
		}
		seen := map[string]bool{}
		svc := NewAssessmentService(tx)
		for _, sub := range subs {
			if !known[sub.QuestionID] || strings.TrimSpace(sub.UserID) == "" {
				continue
			}
			if strings.TrimSpace(sub.Verdict) == "" {
				continue
			}
			key := fmt.Sprintf("%s:%d", sub.UserID, sub.QuestionID)
			first := sub.Verdict == "AC" && !seen[key]
			if first {
				seen[key] = true
			}
			if err := svc.RecordSubmission(sub, first); err != nil {
				return err
			}
		}
		var solves []models.UserSolvedQuestion
		if err := tx.Order("solved_at ASC").Find(&solves).Error; err != nil {
			return err
		}
		for _, solve := range solves {
			key := fmt.Sprintf("%s:%d", solve.UserUUID, solve.QuestionID)
			if seen[key] || !known[solve.QuestionID] {
				continue
			}
			seen[key] = true
			sub := models.Submission{ID: "legacy-solve:" + key, UserID: solve.UserUUID, QuestionID: solve.QuestionID, Verdict: "AC", UpdatedAt: solve.SolvedAt}
			if err := svc.RecordSubmission(sub, true); err != nil {
				return err
			}
		}
		return models.EnqueueKnowledgeProjection(tx)
	})
}
