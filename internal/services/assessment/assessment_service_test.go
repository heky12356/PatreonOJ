package assessment

import (
	"fmt"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"math"
	"patreonoj/internal/models"
	"patreonoj/internal/testcatalog"
	"testing"
	"time"
)

func newAssessmentTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.QuestionReference{}, &models.QuestionAnalysisJob{}, &models.QuestionAnnotation{}, &models.KnowledgeOutbox{}, &models.KnowledgeProjectionLock{}, &models.KnowledgeConcept{}, &models.KnowledgeConceptAlias{}, &models.KnowledgeConceptEdge{}, &models.QuestionConcept{}, &models.UserSkillState{}, &models.LearningEvidence{}, &models.KnowledgeMigration{}, &models.Question{}, &models.Submission{}, &models.UserSolvedQuestion{}, &models.QuestionRelationEdge{}, &models.UserSkillMastery{}); err != nil {
		t.Fatal(err)
	}
	sql, _ := db.DB()
	t.Cleanup(func() { sql.Close() })
	testcatalog.Install(t, db)
	return db
}

func TestEvidenceRepeatedACAndWorkerRetry(t *testing.T) {
	db := newAssessmentTestDB(t)
	q := models.Question{QuestionId: "A", Tags: "Array，array; DP", Difficulty: "中等"}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewAssessmentService(db)
	sub := models.Submission{ID: "first", UserID: "u", QuestionID: q.Id, Verdict: "AC", RuntimeMs: 7, UpdatedAt: time.Now()}
	if err := svc.RecordSubmission(sub, true); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordSubmission(sub, true); err != nil {
		t.Fatal(err)
	}
	sub.ID = "repeat"
	if err := svc.RecordSubmission(sub, false); err != nil {
		t.Fatal(err)
	}
	var states []models.UserSkillState
	if err := db.Find(&states).Error; err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 {
		t.Fatalf("unique concepts: %+v", states)
	}
	for _, state := range states {
		if math.Abs(state.Mastery-0.16) > 1e-9 || state.Attempts != 2 || state.SolvedCount != 1 || state.RuntimeMs != 14 {
			t.Fatalf("inflated evidence: %+v", state)
		}
	}
}

func TestEvidenceWAThenACAndRename(t *testing.T) {
	db := newAssessmentTestDB(t)
	q := models.Question{QuestionId: "A", Tags: "数组", Difficulty: "简单"}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewAssessmentService(db)
	sub := models.Submission{ID: "wa", UserID: "u", QuestionID: q.Id, Verdict: "WA", UpdatedAt: time.Now()}
	if err := svc.RecordSubmission(sub, false); err != nil {
		t.Fatal(err)
	}
	var state models.UserSkillState
	db.First(&state)
	if state.Mastery != 0 || state.Attempts != 1 || state.WrongAttempts != 1 {
		t.Fatalf("missing WA: %+v", state)
	}
	sub.ID = "ac"
	sub.Verdict = "AC"
	if err := svc.RecordSubmission(sub, true); err != nil {
		t.Fatal(err)
	}
	sub.ID = "wa-after"
	sub.Verdict = "WA"
	if err := svc.RecordSubmission(sub, false); err != nil {
		t.Fatal(err)
	}
	db.First(&state)
	if math.Abs(state.Mastery-0.095) > 1e-9 || state.Attempts != 3 || state.WrongAttempts != 2 || state.SolvedCount != 1 {
		t.Fatalf("WA/AC state: %+v", state)
	}
	if err := db.Model(&models.KnowledgeConcept{}).Where("id = ?", state.ConceptID).Update("name", "数组与序列").Error; err != nil {
		t.Fatal(err)
	}
	var after models.UserSkillState
	db.First(&after)
	if after.ConceptID != state.ConceptID || after.Mastery != state.Mastery {
		t.Fatal("rename moved history")
	}
}

func TestKnowledgeMigrationRebuildsDistinctSolvesAndIsIdempotent(t *testing.T) {
	db := newAssessmentTestDB(t)
	q := models.Question{QuestionId: "A", Tags: "数组", Difficulty: "简单"}
	db.Create(&q)
	db.Create(&models.UserSkillMastery{UserID: "u", SkillKey: "数组", Mastery: 0.999})
	for _, s := range []models.Submission{{ID: "1", UserID: "u", QuestionID: q.Id, Status: "completed", Verdict: "WA"}, {ID: "2", UserID: "u", QuestionID: q.Id, Status: "completed", Verdict: "AC"}, {ID: "3", UserID: "u", QuestionID: q.Id, Status: "completed", Verdict: "AC"}} {
		db.Create(&s)
	}
	db.Create(&models.UserSolvedQuestion{UserUUID: "u", QuestionID: q.Id, SolvedAt: time.Now()})
	db.Create(&models.UserSolvedQuestion{UserUUID: "legacy", QuestionID: q.Id, SolvedAt: time.Now()})
	db.Create(&models.QuestionRelationEdge{FromQuestionID: "A", ToQuestionID: "B", EdgeType: models.QuestionRelationEdgeTypePrerequisite, Source: "auto"})
	for i := 0; i < 2; i++ {
		if err := MigrateKnowledge(db); err != nil {
			t.Fatal(err)
		}
	}
	var state models.UserSkillState
	db.Where("user_id = ?", "u").First(&state)
	if math.Abs(state.Mastery-0.1) > 1e-9 || state.Attempts != 3 || state.SolvedCount != 1 {
		t.Fatalf("migration trusted inflated score or repeated AC: %+v", state)
	}
	var legacy models.UserSkillState
	db.Where("user_id = ?", "legacy").First(&legacy)
	if legacy.SolvedCount != 1 {
		t.Fatal("historical solve lost")
	}
	var n int64
	db.Model(&models.QuestionRelationEdge{}).Count(&n)
	if n != 0 {
		t.Fatal("automatic prerequisite survived")
	}
}
