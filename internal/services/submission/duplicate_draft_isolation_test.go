package submission

import (
	"errors"
	"testing"

	"patreonoj/internal/models"
)

func TestSubmissionCommandService_SubmitByQuestionIDIgnoresDuplicateDrafts(t *testing.T) {
	db := newSubmissionCommandTestDB(t)
	seedSubmissionCommandUser(t, db, "u-dup", "active")

	// 故意先插入两份草稿，再插入唯一已发布题，确保不会受 Limit(2) 截断影响
	draft1 := models.Question{QuestionId: "LQ9001", Title: "草稿1", Difficulty: "简单", Status: "draft"}
	draft2 := models.Question{QuestionId: "LQ9001", Title: "草稿2", Difficulty: "简单", Status: "draft"}
	pub := models.Question{QuestionId: "LQ9001", Title: "正式题", Difficulty: "简单", Status: "published"}
	for _, q := range []*models.Question{&draft1, &draft2, &pub} {
		if err := db.Create(q).Error; err != nil {
			t.Fatal(err)
		}
	}

	svc := NewSubmissionCommandService(db, nil)
	res, err := svc.CreateSubmissionByQuestionID("u-dup", "LQ9001", "package main\nfunc main(){}")
	if err != nil {
		t.Fatalf("同题号存在草稿时按题号提交不应报错: %v", err)
	}
	if res.QuestionPK != pub.Id {
		t.Fatalf("应命中唯一已发布题目 #%d，实际命中 #%d", pub.Id, res.QuestionPK)
	}

	// 当存在两条已发布同题号时，仍应返回歧义错误
	pub2 := models.Question{QuestionId: "LQ9001", Title: "重复发布题", Difficulty: "简单", Status: "published"}
	if err := db.Create(&pub2).Error; err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreateSubmissionByQuestionID("u-dup", "LQ9001", "package main\nfunc main(){}")
	if !errors.Is(err, ErrSubmissionQuestionAmbiguous) {
		t.Fatalf("存在两条已发布同题号时应返回 ErrSubmissionQuestionAmbiguous，实际: %v", err)
	}
}
