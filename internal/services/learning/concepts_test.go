package learning

import (
	"errors"
	"patreonoj/internal/models"
	"strings"
	"testing"
)

func TestConceptRenameAliasesAndManualAlignment(t *testing.T) {
	db := newLearningServiceTestDB(t)
	s := NewLearningService(db)
	q := models.Question{QuestionId: "A", Title: "A", Tags: "数组", Status: "published"}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	var c models.KnowledgeConcept
	db.First(&c)
	saved, err := s.SaveConcept(c.ID, ConceptInput{Name: "数组与序列", Definition: "按位置组织的数据集合", Aliases: []string{"array"}})
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID != c.ID || saved.Key != "数组" {
		t.Fatal("rename changed stable identity")
	}
	if err := db.Model(&q).Update("tags", "ARRAY").Error; err != nil {
		t.Fatal(err)
	}
	var links []models.QuestionConcept
	db.Find(&links)
	if len(links) != 1 || links[0].ConceptID != c.ID {
		t.Fatalf("alias created another concept: %+v", links)
	}
	if err := s.AlignQuestion(models.QuestionConcept{QuestionID: q.Id, ConceptID: c.ID, Role: "assesses", Weight: 0.8, Confidence: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&q).Update("tags", "").Error; err != nil {
		t.Fatal(err)
	}
	db.Find(&links)
	if len(links) != 1 || links[0].Source != "manual" || links[0].Weight != 0.8 {
		t.Fatal("tag edit replaced manual alignment")
	}
	cat, err := s.ConceptCatalog("array", 1, 120)
	if err != nil || cat.Total != 1 || cat.Items[0].ID != c.ID || cat.Items[0].QuestionCount != 1 {
		t.Fatalf("alias catalog: %+v %v", cat, err)
	}
	detail, err := s.ConceptDetail(c.ID, "", "", 1, 20)
	if err != nil || len(detail.Questions) != 1 || detail.State != nil || detail.Concept.Definition == "" {
		t.Fatalf("detail: %+v %v", detail, err)
	}
	other, err := s.SaveConcept(0, ConceptInput{Name: "链表"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveConcept(other.ID, ConceptInput{Name: "冲突", Aliases: []string{"array"}}); !errors.Is(err, ErrConceptInput) {
		t.Fatal("alias collision allowed")
	}
}

func TestOnlyReviewedPrerequisitesProduceLearningPaths(t *testing.T) {
	db := newLearningServiceTestDB(t)
	s := NewLearningService(db)
	a, err := s.SaveConcept(0, ConceptInput{Name: "数组"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.SaveConcept(0, ConceptInput{Name: "动态规划"})
	if err != nil {
		t.Fatal(err)
	}
	edge := models.KnowledgeConceptEdge{FromConceptID: a.ID, ToConceptID: b.ID, EdgeType: "PREREQUISITE", Source: "auto", ReviewStatus: "approved", Confidence: 0.9}
	if err := s.SaveConceptEdge(edge); !errors.Is(err, ErrConceptInput) {
		t.Fatal("automatic prerequisite allowed")
	}
	edge.Source = "manual"
	edge.ReviewStatus = "pending"
	if err := s.SaveConceptEdge(edge); !errors.Is(err, ErrConceptInput) {
		t.Fatal("unreviewed prerequisite allowed")
	}
	edge.ReviewStatus = "approved"
	if err := s.SaveConceptEdge(edge); err != nil {
		t.Fatal(err)
	}
	edge.FromConceptID, edge.ToConceptID = b.ID, a.ID
	if err := s.SaveConceptEdge(edge); !errors.Is(err, ErrConceptInput) {
		t.Fatal("prerequisite cycle allowed")
	}
	qa := models.Question{QuestionId: "base", Title: "base", Tags: "数组", Status: "published"}
	qb := models.Question{QuestionId: "next", Title: "next", Tags: "动态规划", Status: "published"}
	db.Create(&qa)
	db.Create(&qb)
	prior, err := s.collectCandidates(LearningStateChallenged, qb.QuestionId, 5)
	if err != nil || len(prior) != 1 || prior[0].questionID != "base" {
		t.Fatalf("reverse prerequisite: %+v %v", prior, err)
	}
	next, err := s.collectCandidates(LearningStateMastered, qa.QuestionId, 5)
	if err != nil || len(next) != 1 || next[0].questionID != "next" {
		t.Fatalf("forward prerequisite: %+v %v", next, err)
	}
	// No NEXT_LEVEL copy is needed for either query direction.
	var count int64
	db.Model(&models.KnowledgeConceptEdge{}).Where("edge_type = ?", "PREREQUISITE").Count(&count)
	if count != 1 {
		t.Fatal("duplicated prerequisite")
	}
	edge.FromConceptID, edge.ToConceptID = a.ID, b.ID
	edge.ReviewStatus = "rejected"
	if err := s.SaveConceptEdge(edge); err != nil {
		t.Fatal(err)
	}
	next, err = s.collectCandidates(LearningStateMastered, qa.QuestionId, 5)
	if err != nil || len(next) != 0 {
		t.Fatal("withdrawn prerequisite still produces a path")
	}

}

func TestRecommendationsUseExactConceptTokens(t *testing.T) {
	db := newLearningServiceTestDB(t)
	s := NewLearningService(db)
	for _, tag := range []string{"数组", "二维数组", "后缀数组", "数组；二分", "literal%_tag", "literalXXtag"} {
		q := models.Question{QuestionId: tag, Title: tag, Tags: tag, Status: "published"}
		if err := db.Create(&q).Error; err != nil {
			t.Fatal(err)
		}
	}
	qs, err := s.questionsForSkills(s.uniqueVisibleQuestions(), []string{"数组"})
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 2 {
		t.Fatalf("substring matching: %+v", qs)
	}
	qs, err = s.questionsForSkills(s.uniqueVisibleQuestions(), []string{"literal%_tag"})
	if err != nil || len(qs) != 1 || qs[0].Tags != "literal%_tag" {
		t.Fatal("wildcards were not literal")
	}
	if strings.Contains(buildFeedbackQuestionReason("后缀数组", []string{"数组"}), "薄弱知识点") {
		t.Fatal("reason claimed a substring match")
	}
	var current models.Question
	db.Where("question_id = ?", "数组").First(&current)
	recs, err := s.buildTagFallbackRecommendations(current, map[string]struct{}{}, map[string]struct{}{}, 5)
	if err != nil || len(recs) != 1 || recs[0].QuestionID != "数组；二分" {
		t.Fatalf("fallback: %+v %v", recs, err)
	}
}

func TestPendingAndSystemFailuresDoNotImplyLearningDifficulty(t *testing.T) {
	db := newLearningServiceTestDB(t)
	seedLearningUser(t, db, "u")
	q := models.Question{QuestionId: "A", Title: "A", Tags: "数组", Status: "published"}
	db.Create(&q)
	for _, sub := range []models.Submission{{ID: "pending", UserID: "u", QuestionID: q.Id, Status: "pending"}, {ID: "running", UserID: "u", QuestionID: q.Id, Status: "processing"}, {ID: "system", UserID: "u", QuestionID: q.Id, Status: "error", Verdict: "SE"}} {
		if err := db.Create(&sub).Error; err != nil {
			t.Fatal(err)
		}
	}
	got, err := NewLearningService(db).RecommendNextQuestions("u", q.Id, 5)
	if err != nil || got.State != LearningStateNew || got.Attempts != 0 {
		t.Fatalf("infrastructure became learning evidence: %+v %v", got, err)
	}
}
