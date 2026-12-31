package learning

import (
	"errors"
	"testing"

	"patreonoj/internal/models"
)

func TestLearningService_DraftCopiesDoNotBreakPublishedGraph(t *testing.T) {
	db := newLearningServiceTestDB(t)

	pub := models.Question{QuestionId: "P5001", Title: "正式题", Difficulty: "中等", Tags: "dp", Status: "published"}
	draft1 := models.Question{QuestionId: "P5001", Title: "草稿版1", Difficulty: "中等", Tags: "dp", Status: "draft"}
	draft2 := models.Question{QuestionId: "P5001", Title: "草稿版2", Difficulty: "中等", Tags: "dp", Status: "draft"}
	next := models.Question{QuestionId: "P5002", Title: "进阶题", Difficulty: "困难", Tags: "dp", Status: "published"}
	for _, q := range []*models.Question{&pub, &draft1, &draft2, &next} {
		if err := db.Create(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&models.QuestionRelationEdge{
		FromQuestionID: "P5001",
		ToQuestionID:   "P5002",
		EdgeType:       models.QuestionRelationEdgeTypePrerequisite,
		Source:         "manual",
		ReviewStatus:   "approved",
		Confidence:     1,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 普通用户视角与管理员视角下，存在同题号草稿均不应导致已发布题报歧义或消失
	for _, allowDrafts := range []bool{false, true} {
		svc := NewLearningService(db).WithDrafts(allowDrafts)
		graph, err := svc.BuildQuestionGraphLimited(pub.Id, 2, 64, 100)
		if err != nil {
			t.Fatalf("allowDrafts=%v 时查询正式题图谱失败: %v", allowDrafts, err)
		}
		if graph.RootQuestionPK != pub.Id || len(graph.Nodes) != 2 || len(graph.Edges) != 1 {
			t.Fatalf("allowDrafts=%v 图谱节点或边异常: %+v", allowDrafts, graph)
		}
	}

	// 若数据库历史脏数据存在两条同题号已发布题目，仍应继续拦截返回 ErrLearningAmbiguousQuestion
	pubDup := models.Question{QuestionId: "P5001", Title: "重复已发布", Difficulty: "中等", Tags: "dp", Status: "published"}
	if err := db.Create(&pubDup).Error; err != nil {
		t.Fatal(err)
	}
	_, err := NewLearningService(db).BuildQuestionGraphLimited(pub.Id, 2, 64, 100)
	if !errors.Is(err, ErrLearningAmbiguousQuestion) {
		t.Fatalf("存在两条已发布同题号时应返回 ErrLearningAmbiguousQuestion，实际: %v", err)
	}
}
