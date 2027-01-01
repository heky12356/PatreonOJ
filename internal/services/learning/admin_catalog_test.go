package learning

import (
	"errors"
	"testing"

	"gorm.io/gorm"
	"patreonoj/internal/models"
)

func TestCatalogBatchVisibility(t *testing.T) {
	db := newLearningServiceTestDB(t)
	s := NewLearningService(db)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	create := func(name string, parents ...uint) ConceptTarget {
		t.Helper()
		c, err := s.SaveConcept(0, ConceptInput{Name: name, ParentIDs: parents})
		check(err)
		return ConceptTarget{ID: c.ID, Name: c.Name}
	}
	root := create("搜索")
	child := create("广搜", root.ID)
	a, b, manual := create("蓝桥杯"), create("省赛"), create("模拟")
	q := models.Question{QuestionId: "test", Title: "test", Tags: "蓝桥杯,省赛,广搜", Status: "published"}
	check(db.Create(&q).Error)
	check(s.AlignQuestion(models.QuestionConcept{ConceptID: manual.ID, QuestionID: q.Id, Weight: 1, Role: "practice"}))
	batch := func(action string, items ...ConceptTarget) error {
		return s.BatchConcepts(ConceptBatch{Action: action, Items: items})
	}
	view := func(nodes, edges int) {
		t.Helper()
		m, err := s.GlobalMap()
		check(err)
		if len(m.Nodes) != nodes || len(m.Edges) != edges {
			t.Fatalf("public map has %d nodes and %d edges", len(m.Nodes), len(m.Edges))
		}
	}
	view(5, 1)
	check(batch("hide", child, a))
	view(3, 0)
	_, err := s.ConceptDetail(child.ID, "", "", 1, 10)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal("hidden concept is accessible")
	}
	detail, err := s.ConceptDetail(root.ID, "", "", 1, 10)
	check(err)
	if len(detail.Edges) != 0 || len(detail.Nodes) != 1 {
		t.Fatal("hidden neighbor leaked")
	}
	admin, err := s.AdminCatalog()
	check(err)
	if len(admin.Nodes) != 5 || len(admin.Edges) != 1 {
		t.Fatal("incomplete admin catalog")
	}
	for _, n := range admin.Nodes {
		if n.HiddenOnMap != (n.ID == child.ID || n.ID == a.ID) {
			t.Fatalf("wrong visibility: %+v", n)
		}
	}
	check(batch("show", child, a))
	view(5, 1)
	refreshed, err := s.AdminCatalog()
	check(err)
	for _, n := range refreshed.Nodes {
		if n.HiddenOnMap {
			t.Fatal("admin catalog still contains a hidden node after restoring all")
		}
	}
	for _, bad := range []ConceptBatch{
		{Action: "hide"}, {Action: "invalid", Items: []ConceptTarget{a}},
		{Action: "hide", Items: []ConceptTarget{a, a}},
		{Action: "hide", Items: []ConceptTarget{a, {ID: b.ID, Name: "old"}}},
		{Action: "tag_only", Items: []ConceptTarget{a, b}},
	} {
		if err := s.BatchConcepts(bad); !errors.Is(err, ErrConceptInput) {
			t.Fatalf("accepted invalid batch %+v: %v", bad, err)
		}
	}
	view(5, 1)
	var count int64
	check(db.Model(&models.QuestionConcept{}).Where("question_id = ?", q.Id).Count(&count).Error)
	if count != 4 {
		t.Fatalf("got %d links, want 4", count)
	}
	var stored models.Question
	check(db.First(&stored, q.Id).Error)
	if stored.Tags != q.Tags {
		t.Fatal("original tags changed")
	}
}

func TestBatchParents(t *testing.T) {
	db := newLearningServiceTestDB(t)
	s := NewLearningService(db)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	makeNode := func(name string, parents ...uint) ConceptTarget {
		t.Helper()
		c, err := s.SaveConcept(0, ConceptInput{Name: name, ParentIDs: parents})
		check(err)
		return ConceptTarget{ID: c.ID, Name: c.Name}
	}
	old := makeNode("图论")
	parent := makeNode("搜索")
	a := makeNode("广搜", old.ID)
	b := makeNode("深搜")
	leaf := makeNode("双向广搜", a.ID)
	check(s.SaveConceptEdge(models.KnowledgeConceptEdge{
		FromConceptID: a.ID, ToConceptID: b.ID, EdgeType: "PREREQUISITE",
		Source: "manual", ReviewStatus: "approved", Confidence: 1,
	}))
	apply := func(action string, target *ConceptTarget, nodes ...ConceptTarget) error {
		return s.BatchConcepts(ConceptBatch{Action: action, Parent: target, Items: nodes})
	}
	verify := func(hasOld, hasNew bool) {
		t.Helper()
		for _, load := range []func() (*GlobalMap, error){s.GlobalMap, s.AdminCatalog} {
			m, err := load()
			check(err)
			want := map[[2]uint]bool{{leaf.ID, a.ID}: true}
			if hasOld {
				want[[2]uint{a.ID, old.ID}] = true
			}
			if hasNew {
				want[[2]uint{a.ID, parent.ID}] = true
				want[[2]uint{b.ID, parent.ID}] = true
			}
			for _, e := range m.Edges {
				key := [2]uint{e.FromConceptID, e.ToConceptID}
				if !want[key] {
					t.Fatalf("unexpected edge %v", key)
				}
				delete(want, key)
			}
			if len(want) != 0 || len(m.PrerequisiteEdges) != 1 {
				t.Fatalf("missing edges %v or lost prerequisite", want)
			}
		}
	}
	verify(true, false)
	check(apply("add_parent", &parent, a, b))
	check(apply("add_parent", &parent, a, b))
	verify(true, true)
	for _, invalid := range []*ConceptTarget{nil, &a, &leaf, {ID: parent.ID, Name: "旧名称"}, {ID: 999, Name: "不存在"}} {
		if !errors.Is(apply("set_parent", invalid, b, a), ErrConceptInput) {
			t.Fatalf("accepted invalid parent %+v", invalid)
		}
	}
	if !errors.Is(apply("add_parent", &leaf, b, old), ErrConceptInput) {
		t.Fatal("accepted transitive cycle")
	}
	verify(true, true)
	check(apply("set_parent", &parent, a, b))
	verify(false, true)
	check(apply("add_parent", &old, a))
	verify(true, true)
}

func TestCatalogDeleteSelectedNodesOnly(t *testing.T) {
	db := newLearningServiceTestDB(t)
	s := NewLearningService(db)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	create := func(input ConceptInput) ConceptTarget {
		t.Helper()
		c, err := s.SaveConcept(0, input)
		check(err)
		return ConceptTarget{ID: c.ID, Name: c.Name}
	}
	check(db.AutoMigrate(&models.QuestionCoordinate{}))
	parent := create(ConceptInput{Name: "搜索", Aliases: []string{"search"}})
	pre := create(ConceptInput{Name: "队列"})
	child := create(ConceptInput{Name: "广搜", ParentIDs: []uint{parent.ID}, PrerequisiteIDs: []uint{pre.ID}})
	other := create(ConceptInput{Name: "其他"})
	q := models.Question{QuestionId: "test", Title: "test", Tags: "搜索,广搜", Status: "published"}
	check(db.Create(&q).Error)
	check(s.AlignQuestion(models.QuestionConcept{ConceptID: pre.ID, QuestionID: q.Id, Weight: 1, Role: "practice"}))
	check(db.Model(&models.QuestionCoordinate{}).Where("question_id = ?", q.Id).
		Update("fingerprint_json", `{"concept:搜索":0.6,"scale:1e9":0.8}`).Error)
	check(db.Create(&models.LearningEvidence{SubmissionID: "sub", UserID: "u", QuestionID: q.Id, Verdict: "AC"}).Error)
	for _, id := range []uint{child.ID, pre.ID} {
		check(db.Create(&models.UserSkillState{UserID: "u", ConceptID: id}).Error)
		check(db.Create(&models.QuestionAnnotation{JobID: 1, ConceptID: id}).Error)
	}
	check(s.BatchConcepts(ConceptBatch{Action: "hide", Items: []ConceptTarget{pre}}))
	remove := func(items ...ConceptTarget) error {
		return s.BatchConcepts(ConceptBatch{Action: "delete", Items: items})
	}
	check(remove(other))
	if !errors.Is(remove(parent, other), ErrConceptInput) ||
		!errors.Is(remove(parent, ConceptTarget{ID: pre.ID, Name: "old"}), ErrConceptInput) {
		t.Fatal("accepted a stale delete request")
	}
	before, err := s.AdminCatalog()
	check(err)
	if len(before.Nodes) != 3 || len(before.Edges) != 1 || len(before.PrerequisiteEdges) != 1 {
		t.Fatal("unexpected catalog before batch delete")
	}
	_, err = s.GlobalMap()
	check(err)
	// Force the last write to fail and check that earlier cleanup rolls back too.
	outbox := db.NamingStrategy.TableName("KnowledgeOutbox")
	check(db.Exec("CREATE TRIGGER fail_publish BEFORE INSERT ON " + outbox + " BEGIN SELECT RAISE(ABORT, 'failed'); END").Error)
	if remove(parent, pre) == nil {
		t.Fatal("ignored projection error")
	}
	check(db.Exec("DROP TRIGGER fail_publish").Error)
	var links int64
	check(db.Model(&models.QuestionConcept{}).Count(&links).Error)
	if links != 3 {
		t.Fatal("partial delete after rollback")
	}
	check(remove(parent, pre))
	snap, err := s.loadTopologySnapshot()
	check(err)
	fp := snap.Questions[snap.QuestionDenseByPK[q.Id]].Fingerprint
	if fp["concept:搜索"] != 0 || fp["scale:1e9"] == 0 || fp["concept:广搜"] == 0 {
		t.Fatalf("stale or incomplete question fingerprint: %v", fp)
	}
	for _, load := range []func() (*GlobalMap, error){s.AdminCatalog, s.GlobalMap} {
		m, err := load()
		check(err)
		if len(m.Nodes) != 1 || m.Nodes[0].ID != child.ID || len(m.Edges)+len(m.PrerequisiteEdges) != 0 {
			t.Fatal("child removed or stale graph")
		}
	}
	for _, model := range []any{&models.KnowledgeConceptAlias{}, &models.QuestionConcept{}, &models.UserSkillState{}, &models.QuestionAnnotation{}} {
		var total, kept int64
		check(db.Model(model).Count(&total).Error)
		check(db.Model(model).Where("concept_id = ?", child.ID).Count(&kept).Error)
		if total != kept || kept == 0 {
			t.Fatalf("%T: total %d, child %d", model, total, kept)
		}
	}
	var original models.Question
	check(db.First(&original, q.Id).Error)
	check(db.Where("submission_id = ?", "sub").First(&models.LearningEvidence{}).Error)
	if original.Tags != q.Tags {
		t.Fatal("original tags changed")
	}
	create(ConceptInput{Name: "搜索", Aliases: []string{"search"}})
}
