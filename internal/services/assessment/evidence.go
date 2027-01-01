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

// RecordSubmission 在终态判题与首次解题写入的同一事务中记录不可变学习证据；重复 AC 仅累计尝试次数与运行耗时，不虚增掌握度
func (s *AssessmentService) RecordSubmission(sub models.Submission, firstSolve bool) error {
	if s == nil || s.DB == nil || strings.TrimSpace(sub.ID) == "" || strings.TrimSpace(sub.UserID) == "" || sub.QuestionID <= 0 || sub.Verdict == "" || (firstSolve && sub.Verdict != "AC") {
		return errors.New("invalid learning evidence")
	}
	err := s.DB.Transaction(func(tx *gorm.DB) error {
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
		if err := tx.Where("question_id = ? AND role IN ? AND review_status = ?", q.Id, []string{"practice", "assesses"}, "approved").Find(&links).Error; err != nil {
			return err
		}
		if len(links) == 0 {
			return nil
		}

		// 预读取用户在当前题目涉及概念上的已有能力状态，用于多概念错误软归因分摊与难度分层封顶
		conceptIDs := make([]uint, 0, len(links))
		for _, l := range links {
			conceptIDs = append(conceptIDs, l.ConceptID)
		}
		existingMap := map[uint]models.UserSkillState{}
		var existingStates []models.UserSkillState
		if err := tx.Where("user_id = ? AND concept_id IN ?", sub.UserID, conceptIDs).Find(&existingStates).Error; err != nil {
			return err
		}
		for _, st := range existingStates {
			existingMap[st.ConceptID] = st
		}

		// 多概念题目发生 WA 时按各概念“未掌握缺口”归一化分配错误衰减信号，避免高阶综合题误伤已精通的基础概念
		blameScale := map[uint]float64{}
		if sub.Verdict == "WA" && len(links) > 1 {
			totalGap := 0.0
			for _, l := range links {
				cur := clamp01(existingMap[l.ConceptID].Mastery)
				gap := clamp01(l.Weight) * (1.05 - cur)
				blameScale[l.ConceptID] = gap
				totalGap += gap
			}
			avgGap := totalGap / float64(len(links))
			if avgGap > 1e-9 {
				for cid, gap := range blameScale {
					ratio := gap / avgGap
					if ratio < 0.25 {
						ratio = 0.25
					} else if ratio > 1.75 {
						ratio = 1.75
					}
					blameScale[cid] = ratio
				}
			} else {
				for _, l := range links {
					blameScale[l.ConceptID] = 1.0
				}
			}
		} else {
			for _, l := range links {
				blameScale[l.ConceptID] = 1.0
			}
		}

		easyInc, medInc, hardInc := int64(0), int64(0), int64(0)
		isEasyOnlyDifficulty := false
		if firstSolve {
			switch strings.ToLower(strings.TrimSpace(q.Difficulty)) {
			case "简单", "easy", "simple":
				easyInc = 1
				isEasyOnlyDifficulty = true
			case "困难", "hard":
				hardInc = 1
			default:
				medInc = 1
			}
		}

		for _, link := range links {
			gain, decay := 0.0, 0.0
			if sub.Verdict == "AC" && firstSolve {
				gain = clamp01(masteryLearningRate * difficultyFactor(q.Difficulty) * link.Weight)
			}
			// WA 视为存在知识障碍的证据；编译错误与系统异常不扣减知识掌握度
			if sub.Verdict == "WA" {
				decay = clamp01(0.05 * clamp01(link.Weight) * blameScale[link.ConceptID])
			}
			wrong, solved := int64(0), int64(0)
			if sub.Verdict == "WA" {
				wrong = 1
			}
			if firstSolve {
				solved = 1
			}

			// 难度分层上限：若某概念至今只通过了简单题，单靠刷简单题最高封顶 0.48，必须攻克中等/困难变式题才能突破高阶掌握度
			prev, hasPrev := existingMap[link.ConceptID]
			ceiling := 1.0
			if firstSolve && isEasyOnlyDifficulty && (prev.SolvedMedium+medInc) == 0 && (prev.SolvedHard+hardInc) == 0 {
				if prev.Mastery > 0.48 {
					ceiling = prev.Mastery
				} else {
					ceiling = 0.48
				}
			} else if firstSolve && (prev.SolvedHard+hardInc) == 0 && (prev.SolvedMedium+medInc) < 3 {
				if prev.Mastery > 0.88 {
					ceiling = prev.Mastery
				} else {
					ceiling = 0.88
				}
			}

			initialMastery := gain
			if initialMastery > ceiling {
				initialMastery = ceiling
			}
			_ = hasPrev

			state := models.UserSkillState{
				UserID:        sub.UserID,
				ConceptID:     link.ConceptID,
				Mastery:       initialMastery,
				Attempts:      1,
				WrongAttempts: wrong,
				SolvedCount:   solved,
				SolvedEasy:    easyInc,
				SolvedMedium:  medInc,
				SolvedHard:    hardInc,
				RuntimeMs:     sub.RuntimeMs,
				LastAttemptAt: e.OccurredAt,
			}
			err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "user_id"}, {Name: "concept_id"}},
				DoUpdates: clause.Assignments(map[string]interface{}{
					"mastery": gorm.Expr(
						"CASE WHEN mastery < 0 THEN ? WHEN mastery > 1 THEN 1 WHEN ((mastery + ? * (1 - mastery)) * ?) > ? THEN ? ELSE (mastery + ? * (1 - mastery)) * ? END",
						initialMastery, gain, 1-decay, ceiling, ceiling, gain, 1-decay,
					),
					"attempts":       gorm.Expr("attempts + 1"),
					"wrong_attempts": gorm.Expr("wrong_attempts + ?", wrong),
					"solved_count":   gorm.Expr("solved_count + ?", solved),
					"solved_easy":    gorm.Expr("solved_easy + ?", easyInc),
					"solved_medium":  gorm.Expr("solved_medium + ?", medInc),
					"solved_hard":    gorm.Expr("solved_hard + ?", hardInc),
					"runtime_ms":     gorm.Expr("runtime_ms + ?", sub.RuntimeMs),
					"last_attempt_at": gorm.Expr(
						"CASE WHEN last_attempt_at > ? THEN last_attempt_at ELSE ? END",
						e.OccurredAt, e.OccurredAt,
					),
					"updated_at": time.Now(),
				}),
			}).Create(&state).Error
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		models.BumpKnowledgeUserEpoch()
	}
	return err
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
