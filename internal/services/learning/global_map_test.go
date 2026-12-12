package learning

import (
	"patreonoj/internal/models"
	"testing"
)

func TestGlobalMapDeduplicatesDAGAndExcludesUnapproved(t *testing.T) {
	db := newLearningServiceTestDB(t)
	s := NewLearningService(db)
	cs := []models.KnowledgeConcept{{Key: "root", Name: "领域", Kind: "domain", ReviewStatus: "approved"}, {Key: "a", Name: "分支A", ReviewStatus: "approved"}, {Key: "b", Name: "分支B", ReviewStatus: "approved"}, {Key: "pending", Name: "未审核", ReviewStatus: "pending"}}
	db.Create(&cs)
	for _, child := range cs[1:3] {
		db.Create(&models.KnowledgeConceptEdge{FromConceptID: child.ID, ToConceptID: cs[0].ID, EdgeType: "BROADER", Source: "manual", ReviewStatus: "approved"})
	}
	q := models.Question{QuestionId: "p", Title: "公开", Content: "题面", Status: "published"}
	db.Create(&q)
	draft := models.Question{QuestionId: "d", Title: "草稿", Status: "draft"}
	db.Create(&draft)
	for _, id := range []uint{cs[1].ID, cs[2].ID} {
		db.Create(&models.QuestionConcept{QuestionID: q.Id, ConceptID: id, Role: "practice", ReviewStatus: "approved", Source: "manual"})
		db.Create(&models.QuestionConcept{QuestionID: draft.Id, ConceptID: id, Role: "practice", ReviewStatus: "approved", Source: "manual"})
	}
	m, err := s.GlobalMap()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Nodes) != 3 || m.TotalQuestions != 1 || m.Nodes[0].QuestionCount != 1 {
		t.Fatalf("%+v", m)
	}
	r, err := s.BranchQuestions("root", 1, 20)
	if err != nil || r["total"] != int64(1) {
		t.Fatalf("%+v %v", r, err)
	}
}
