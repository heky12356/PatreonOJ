package learning

import (
	"encoding/json"
	"errors"
	"gorm.io/gorm"
	"patreonoj/internal/models"
	qsvc "patreonoj/internal/services/question"
	"strings"
	"testing"
)

func TestPracticeCatalogLifecycle(t *testing.T) {
	db := newLearningServiceTestDB(t)
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	legacy, e := models.ResolveConcept(db, "广度优先搜索")
	check(e)
	check(models.InstallPracticeMap(db))
	check(models.InstallPracticeMap(db))
	s := NewLearningService(db)
	q := qsvc.NewQuestionService(db)
	var bfs, dfs, graph, walk, math models.KnowledgeConcept
	check(db.First(&bfs, legacy.ID).Error)
	for c, k := range map[*models.KnowledgeConcept]string{&dfs: "dfs", &graph: "graph", &walk: "graph-traversal", &math: "math"} {
		check(db.Where("`key`=?", k).First(c).Error)
	}
	create := func(name, tags string) *models.Question {
		r, e := q.Create(qsvc.QuestionCreateInput{QuestionID: name, Title: name, Tags: tags, Difficulty: "简单", Status: "published", Editorial: "private"})
		check(e)
		return r
	}
	a := create("A", "BFS,DFS,广度优先搜索")
	b := create("B", "DFS")
	check(db.Create(&models.UserSolvedQuestion{QuestionID: a.Id, UserUUID: "first"}).Error)
	var queries int
	db.Callback().Query().Before("gorm:query").Register("test:count", func(tx *gorm.DB) {
		if !tx.DryRun {
			queries++
		}
	})
	m, e := s.UserMap("first")
	check(e)
	if queries > 5 || m.TotalQuestions != 2 || *m.SolvedCount != 1 {
		t.Fatalf("queries=%d, total=%d", queries, m.TotalQuestions)
	}
	for _, n := range m.Nodes {
		if want := map[uint]int{bfs.ID: 1, dfs.ID: 2, graph.ID: 2, walk.ID: 2}[n.ID]; want > 0 && (n.QuestionCount != want || *n.SolvedCount != 1) {
			t.Fatal(n)
		}
	}
	guest, e := s.GlobalMap()
	check(e)
	body, _ := json.Marshal(guest)
	if strings.Contains(string(body), "solved_count") {
		t.Fatal("guest")
	}
	second, e := s.UserMap("second")
	check(e)
	if *second.SolvedCount != 0 {
		t.Fatal("leaked progress")
	}
	r, e := s.FilteredBranch("graph", 1, 20, "first", "简单", "unsolved")
	check(e)
	items := r["items"].([]PracticeQuestion)
	if len(items) != 1 || items[0].ID != b.Id || items[0].Solved == nil || *items[0].Solved {
		t.Fatal(items)
	}
	if _, e = s.BranchQuestions("absent", 1, 20); !errors.Is(e, gorm.ErrRecordNotFound) {
		t.Fatal(e)
	}
	create("C", "图论")
	draft := "draft"
	_, e = q.UpdateFieldsByID(b.Id, qsvc.QuestionUpdateInput{Status: &draft})
	check(e)
	if _, e = s.QuestionLocation(b.Id); !errors.Is(e, gorm.ErrRecordNotFound) {
		t.Fatal("draft visible")
	}
	for k, n := range map[string]int64{"graph": 2, "graph-traversal": 1} {
		r, e := s.BranchQuestions(k, 1, 20)
		check(e)
		if r["total"] != n {
			t.Fatal(r)
		}
	}
	_, e = s.SaveConcept(bfs.ID, ConceptInput{Name: "宽度优先搜索", ParentIDs: models.IDSelection{walk.ID, math.ID}})
	check(e)
	m, e = s.UserMap("first")
	check(e)
	if m.TotalQuestions != 2 {
		t.Fatal("double count")
	}
	_, e = s.SaveConcept(graph.ID, ConceptInput{Name: "错误", ParentIDs: models.IDSelection{bfs.ID}})
	if !errors.Is(e, ErrConceptInput) {
		t.Fatal("cycle allowed")
	}
	check(db.First(&graph, graph.ID).Error)
	if graph.Name != "图论" {
		t.Fatal("failed edit persisted")
	}
	_, e = s.SaveConcept(bfs.ID, ConceptInput{Name: "宽度优先搜索", ParentIDs: models.IDSelection{walk.ID}})
	check(e)
	r, e = s.BranchQuestions("math", 1, 20)
	check(e)
	if r["total"] != int64(0) {
		t.Fatal("old edge")
	}
	ids, e := q.Selection(a.Id)
	check(e)
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	check(s.AlignQuestion(models.QuestionConcept{QuestionID: a.Id, ConceptID: bfs.ID, Role: "assesses", Weight: .7, Confidence: 1}))
	for i := 0; i < 2; i++ {
		_, e = q.UpdateFieldsByID(a.Id, qsvc.QuestionUpdateInput{ConceptIDs: models.IDSelection{bfs.ID, bfs.ID}})
		check(e)
	}
	var link models.QuestionConcept
	check(db.Where("question_id=? AND concept_id=?", a.Id, bfs.ID).First(&link).Error)
	if link.Role != "assesses" || link.Weight != .7 {
		t.Fatal(link)
	}
	title := "bad"
	_, e = q.UpdateFieldsByID(a.Id, qsvc.QuestionUpdateInput{Title: &title, ConceptIDs: models.IDSelection{999999}})
	if e == nil {
		t.Fatal("invalid selection accepted")
	}
	a, e = q.GetByID(a.Id)
	check(e)
	if a.Title != "A" {
		t.Fatal("partial commit")
	}
	_, e = q.UpdateFieldsByID(a.Id, qsvc.QuestionUpdateInput{ConceptIDs: models.IDSelection{}})
	check(e)
	_, e = q.UpdateFieldsByID(a.Id, qsvc.QuestionUpdateInput{Tags: &a.Tags})
	check(e)
	ids, e = q.Selection(a.Id)
	check(e)
	if len(ids) != 0 {
		t.Fatal("revived")
	}
	_, e = q.UpdateFieldsByID(a.Id, qsvc.QuestionUpdateInput{AutoConcepts: true})
	check(e)
	ids, e = q.Selection(a.Id)
	check(e)
	if len(ids) != 2 {
		t.Fatal("auto reset failed", ids)
	}
	var count int64
	check(db.Model(&models.QuestionAnalysisJob{}).Count(&count).Error)
	if count != 0 {
		t.Fatal("analysis queued")
	}
	var input qsvc.QuestionUpdateInput
	if json.Unmarshal([]byte(`{"concept_ids":null}`), &input) == nil {
		t.Fatal("null accepted")
	}
	for _, v := range []map[string]any{{"source": "model"}, {"source": "manual", "role": "requires"}, {"role": "practice", "review_status": "pending"}, {"review_status": "rejected"}} {
		check(db.Model(&models.QuestionConcept{}).Where("question_id=?", a.Id).Updates(v).Error)
		loc, e := s.QuestionLocation(a.Id)
		check(e)
		if len(loc) != 0 {
			t.Fatal(loc)
		}
	}
}
