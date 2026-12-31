package question

import "testing"

func TestSearchStatusBeforePagination(t *testing.T) {
	db := newQuestionServiceTestDB(t)
	seedQuestionSvc(t, db, 1, "Sum A", "published")
	seedQuestionSvc(t, db, 2, "Sum B", "draft")
	seedQuestionSvc(t, db, 3, "Other", "draft")
	seedQuestionSvc(t, db, 4, "Sum C", "draft")
	svc := NewQuestionService(db)
	filter := QuestionFilters{Query: "Sum", Difficulty: "Easy", Unclassified: true, Status: "draft"}
	page, err := svc.Search(filter, true, 2, 1)
	if err != nil || page.TotalCnt != 2 || len(page.Result) != 1 || page.Result[0].Id != 4 {
		t.Fatalf("admin drafts: %+v %v", page, err)
	}
	page, err = svc.Search(filter, false, 1, 10)
	if err != nil || page.TotalCnt != 0 || len(page.Result) != 0 {
		t.Fatalf("drafts must remain private: %+v %v", page, err)
	}
	filter.Status = "published"
	page, err = svc.Search(filter, true, 1, 10)
	if err != nil || page.TotalCnt != 1 || len(page.Result) != 1 || page.Result[0].Id != 1 {
		t.Fatalf("admin published: %+v %v", page, err)
	}
}
