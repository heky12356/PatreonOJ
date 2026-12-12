package submission

import (
	"context"
	"patreonoj/internal/models"
	"patreonoj/internal/services/judge"
	"testing"
	"time"
)

type compileFailureRunner struct{}

func (compileFailureRunner) JudgeCodeContext(context.Context, *models.Submission) error {
	return &judge.CompileError{Message: "compile failed"}
}

func TestCompilationFailureIsOneAttemptWithoutMasteryPenalty(t *testing.T) {
	db := newSubmissionCommandTestDB(t)
	q := models.Question{QuestionId: "A", Tags: "数组", Status: "published"}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	sub := models.NewSubmission("u", q.Id, "invalid", "cpp")
	sub.Status = "processing"
	sub.Attempts = 1
	if err := db.Create(sub).Error; err != nil {
		t.Fatal(err)
	}
	worker := &SubmissionWorker{db: db, judge: compileFailureRunner{}, deadline: time.Second}
	worker.process(context.Background(), sub)
	worker.process(context.Background(), sub)
	var state models.UserSkillState
	if err := db.First(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Attempts != 1 || state.Mastery != 0 || state.WrongAttempts != 0 || state.SolvedCount != 0 {
		t.Fatalf("incorrect CE evidence: %+v", state)
	}
	var events int64
	db.Model(&models.LearningEvidence{}).Count(&events)
	if events != 1 {
		t.Fatal("worker retry duplicated CE")
	}
}
