package testcase

import (
	"errors"
	"testing"

	"patreonoj/internal/models"
)

func TestTestCaseService_DraftIsolationAndOrdinalOrdering(t *testing.T) {
	db := newTestCaseServiceDB(t)

	draft := models.Question{QuestionId: "TC100", Title: "草稿", Difficulty: "简单", Status: "draft"}
	pub := models.Question{QuestionId: "TC100", Title: "正式版", Difficulty: "简单", Status: "published"}
	if err := db.Create(&draft).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&pub).Error; err != nil {
		t.Fatal(err)
	}

	// 故意逆序插入 Ordinal，验证按 ordinal ASC, id ASC 排序
	cases := []models.TestCase{
		{QuestionID: pub.Id, Ordinal: 2, Name: "test01", Note: "隐藏点", InputKey: "in2", OutputKey: "out2", IsHidden: true},
		{QuestionID: pub.Id, Ordinal: 1, Name: "sample01", Note: "样例", InputKey: "in1", OutputKey: "out1", IsHidden: false},
	}
	if err := db.Create(&cases).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewTestCaseService(db, nil)
	got, err := svc.ListByBusinessID("TC100")
	if err != nil {
		t.Fatalf("存在同题号草稿时查询正式题用例失败: %v", err)
	}
	if len(got) != 2 || got[0].Ordinal != 1 || got[1].Ordinal != 2 || got[0].Name != "sample01" {
		t.Fatalf("测试用例未按 ordinal ASC 排序: %+v", got)
	}

	// 若存在两条已发布同题号，仍应报歧义错误
	pub2 := models.Question{QuestionId: "TC100", Title: "重复发布", Difficulty: "简单", Status: "published"}
	if err := db.Create(&pub2).Error; err != nil {
		t.Fatal(err)
	}
	_, err = svc.ListByBusinessID("TC100")
	if !errors.Is(err, ErrTestCaseQuestionAmbiguous) {
		t.Fatalf("存在两条已发布同题号时应返回 ErrTestCaseQuestionAmbiguous，实际: %v", err)
	}
}
