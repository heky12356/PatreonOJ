package learning

import (
	"errors"
	"testing"

	"patreonoj/internal/models"
	qsvc "patreonoj/internal/services/question"
)

func TestClassificationAndTagsAreIndependent(t *testing.T) {
	db := newLearningServiceTestDB(t)
	// Exercise the actual ingestion hooks, without automatic fixture approval.
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(models.InstallPracticeMap(db))
	s := NewLearningService(db)
	q := qsvc.NewQuestionService(db)
	var bfs, dfs models.KnowledgeConcept
	check(db.Where("name = ?", "BFS").First(&bfs).Error)
	check(db.Where("name = ?", "DFS").First(&dfs).Error)
	a, err := q.Create(qsvc.QuestionCreateInput{
		QuestionID: "one", Title: "one", Tags: "蓝桥杯，省赛", Status: "published",
		ConceptIDs: models.IDSelection{bfs.ID, dfs.ID, bfs.ID},
	})
	check(err)
	b, err := q.Create(qsvc.QuestionCreateInput{
		QuestionID: "two", Title: "two", Tags: "广度优先搜索；BFS、校赛", Status: "published",
	})
	check(err)
	_, err = q.Create(qsvc.QuestionCreateInput{
		QuestionID: "three", Title: "three", Tags: "蓝桥杯", Status: "published",
	})
	check(err)
	check(db.Create(&models.UserSolvedQuestion{UserUUID: "u", QuestionID: a.Id}).Error)
	m, err := s.UserMap("u")
	check(err)
	if m.TotalQuestions != 2 || *m.SolvedCount != 1 {
		t.Fatal("incorrect totals")
	}
	for _, n := range m.Nodes {
		if n.Name == "蓝桥杯" || n.Name == "省赛" || n.Name == "校赛" {
			t.Fatal(n)
		}
		if n.Key == "graph-traversal" && (n.QuestionCount != 2 || *n.SolvedCount != 1) {
			t.Fatal(n)
		}
	}
	for _, tc := range []struct {
		key, tag string
		total    int64
	}{
		{"graph", "蓝桥杯", 1}, {"graph-traversal", "", 2}, {"dfs", "", 1}, {"bfs", "", 2},
		{"", "蓝桥杯", 2}, {"dfs", "校赛", 0}, {"", "蓝桥", 0}, {"missing", "", 0},
	} {
		page, err := q.ListByCategory("", "", tc.tag, tc.key, false, 1, 10, false)
		check(err)
		if page.TotalCnt != tc.total || int64(len(page.Result)) != tc.total {
			t.Fatalf("%+v: %+v", tc, page)
		}
		if tc.key == "graph" && len(page.ConceptIDs[a.Id]) != 2 {
			t.Fatal(page.ConceptIDs)
		}
	}
	labels := "校赛"
	_, err = q.UpdateFieldsByID(a.Id, qsvc.QuestionUpdateInput{Tags: &labels})
	check(err)
	ids, err := q.Selection(a.Id)
	check(err)
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	ids, err = q.Selection(b.Id)
	check(err)
	if len(ids) != 1 || ids[0] != bfs.ID {
		t.Fatal(ids)
	}

	// Simulate a legacy top-level node created by the old publish hook.
	legacy, err := s.SaveConcept(0, ConceptInput{Name: "蓝桥杯"})
	check(err)
	labels = "蓝桥杯, BFS"
	_, err = q.UpdateFieldsByID(b.Id, qsvc.QuestionUpdateInput{Tags: &labels})
	check(err)
	ids, err = q.Selection(b.Id)
	check(err)
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	_, err = s.SaveConcept(legacy.ID, ConceptInput{Name: legacy.Name, TagOnly: true})
	check(err)
	_, err = q.UpdateFieldsByID(b.Id, qsvc.QuestionUpdateInput{Tags: &labels})
	check(err)
	loc, err := s.QuestionLocation(b.Id)
	check(err)
	if len(loc) != 1 || loc[0].ID != bfs.ID {
		t.Fatal(loc)
	}
	page, err := q.ListByCategory("", "", "蓝桥杯", "bfs", false, 1, 10, false)
	check(err)
	if page.TotalCnt != 1 || page.Result[0].Id != b.Id {
		t.Fatal(page)
	}
	if _, err := s.SaveConcept(bfs.ID, ConceptInput{Name: bfs.Name, TagOnly: true}); !errors.Is(err, ErrConceptInput) {
		t.Fatal("converted a linked concept")
	}
	restored, err := s.SaveConcept(0, ConceptInput{Name: legacy.Name})
	check(err)
	if restored.ID != legacy.ID {
		t.Fatal(restored)
	}
	check(s.AlignQuestion(models.QuestionConcept{ConceptID: restored.ID, QuestionID: a.Id, Weight: 1, Role: "practice"}))
	if _, err := s.SaveConcept(restored.ID, ConceptInput{Name: restored.Name, TagOnly: true}); !errors.Is(err, ErrConceptInput) {
		t.Fatal("converted an explicit assignment")
	}
}
