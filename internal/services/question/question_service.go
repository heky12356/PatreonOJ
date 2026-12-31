package question

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"patreonoj/internal/graphcache"
	"patreonoj/internal/models"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var mutationMu sync.Mutex

var (
	ErrQuestionRecordNotFound = errors.New("question not found")
	ErrQuestionIDRequired     = errors.New("question_id is required")
	ErrQuestionInvalidInput   = errors.New("invalid question input")
	ErrQuestionBusy           = errors.New("question has unfinished submissions")
)

// DuplicatePublishedError 表示业务题号已存在已发布题目，禁止重复发布
type DuplicatePublishedError struct {
	QuestionID    string
	ConflictID    int
	ConflictTitle string
}

func (e *DuplicatePublishedError) Error() string {
	return fmt.Sprintf("题号 %s 已有已发布题目（#%d %s），请先将原题目改为隐藏或修改题号后再发布", e.QuestionID, e.ConflictID, e.ConflictTitle)
}

// checkPublishedConflict 在事务内加锁检查同一业务题号是否已存在其他已发布题目
func checkPublishedConflict(tx *gorm.DB, questionID string, excludeID int) error {
	var conflict models.Question
	query := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id, question_id, title").
		Where("question_id = ? AND status = ?", questionID, "published")
	if excludeID > 0 {
		query = query.Where("id <> ?", excludeID)
	}
	if err := query.Limit(1).Find(&conflict).Error; err != nil {
		return err
	}
	if conflict.Id != 0 {
		return &DuplicatePublishedError{
			QuestionID:    questionID,
			ConflictID:    conflict.Id,
			ConflictTitle: conflict.Title,
		}
	}
	return nil
}

type QuestionListResult struct {
	ConceptIDs      map[int][]uint    `json:"concept_ids"`
	DuplicateCounts map[string]int    `json:"duplicate_counts,omitempty"`
	Result          []models.Question `json:"result"`
	PageIdx         int               `json:"pageIdx"`
	PageSize        int               `json:"pageSize"`
	TotalCnt        int64             `json:"totalCnt"`
}

type QuestionCreateInput struct {
	ConceptIDs  models.IDSelection
	Editorial   string
	QuestionID  string
	Title       string
	Content     string
	Difficulty  string
	TimeLimit   int
	MemoryLimit int
	Tags        string
	Status      string
}

type QuestionUpdateInput struct {
	ConceptIDs   models.IDSelection `json:"concept_ids"`
	AutoConcepts bool               `json:"auto_concepts"`
	QuestionID   *string            `json:"question_id"`
	Title        *string            `json:"title"`
	Content      *string            `json:"content"`
	Difficulty   *string            `json:"difficulty"`
	TimeLimit    *int               `json:"time_limit"`
	MemoryLimit  *int               `json:"memory_limit"`
	Tags         *string            `json:"tags"`
	Status       *string            `json:"status"`
}

func validateQuestion(q models.Question) error {
	if strings.TrimSpace(q.QuestionId) == "" || strings.TrimSpace(q.Title) == "" {
		return ErrQuestionInvalidInput
	}
	if q.Status != "draft" && q.Status != "published" {
		return ErrQuestionInvalidInput
	}
	if q.TimeLimit <= 0 || q.TimeLimit > 600000 || q.MemoryLimit <= 0 || q.MemoryLimit > 8192 {
		return ErrQuestionInvalidInput
	}
	return nil
}

type QuestionService struct {
	db *gorm.DB
}

func NewQuestionService(db *gorm.DB) *QuestionService {
	return &QuestionService{db: db}
}

func (s *QuestionService) List(q, difficult string, isAdmin bool, pageIdx, pageSize int) (*QuestionListResult, error) {
	return s.ListFiltered(q, difficult, "", isAdmin, pageIdx, pageSize)
}

func (s *QuestionService) ListFiltered(q, difficult, tag string, isAdmin bool, pageIdx, pageSize int, unclassified ...bool) (*QuestionListResult, error) {
	return s.ListByCategory(q, difficult, tag, "", isAdmin, pageIdx, pageSize, len(unclassified) > 0 && unclassified[0])
}

func (s *QuestionService) ListByCategory(q, difficult, tag, concept string, isAdmin bool, pageIdx, pageSize int, unclassified bool) (*QuestionListResult, error) {
	return s.Search(QuestionFilters{
		Query: q, Difficulty: difficult, Tag: tag, Concept: concept, Unclassified: unclassified,
	}, isAdmin, pageIdx, pageSize)
}

type QuestionFilters struct {
	Query, Difficulty, Tag, Concept, Status string
	Tags, Concepts                          []string
	Unclassified                            bool
	Duplicate                               bool
}

// 合并单值与多值筛选切片并剔除空白重复项
func mergeFilterSlice(single string, list []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(list)+1)
	add := func(raw string) {
		v := strings.TrimSpace(raw)
		if v == "" {
			return
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	add(single)
	for _, item := range list {
		add(item)
	}
	return out
}

func (s *QuestionService) Search(filters QuestionFilters, isAdmin bool, pageIdx, pageSize int) (*QuestionListResult, error) {
	query := strings.TrimSpace(filters.Query)
	if query == "" {
		query = "%"
	}
	queryNumber := 0
	queryHasNumber := false
	if query != "%" {
		if n, err := strconv.Atoi(query); err == nil {
			queryHasNumber = true
			queryNumber = n
		}
	}
	if query != "%" {
		query = "%" + query + "%"
	}

	diff := strings.TrimSpace(filters.Difficulty)
	if diff == "" {
		diff = "%"
	}

	base := s.db.Model(&models.Question{}).Where("difficulty LIKE ?", diff)
	if !isAdmin {
		base = base.Where("status = ?", "published")
	}
	if filters.Status != "" {
		base = base.Where("status = ?", filters.Status)
	}
	for _, conceptKey := range mergeFilterSlice(filters.Concept, filters.Concepts) {
		ids, err := models.PracticeBranchIDs(s.db, conceptKey)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		aligned := models.PracticeLinks(s.db).Select("question_id").Where("concept_id IN ?", ids)
		base = base.Where("id IN (?)", aligned)
	}

	if isAdmin && filters.Unclassified {
		base = base.Where("id NOT IN (?)", models.PracticeLinks(s.db).Select("question_id"))
	}
	if isAdmin && filters.Duplicate {
		dupSubquery := s.db.Model(&models.Question{}).
			Select("question_id").
			Group("question_id").
			Having("COUNT(*) > 1")
		base = base.Where("question_id IN (?)", dupSubquery)
	}
	if query != "%" {
		if queryHasNumber {
			base = base.Where(
				"(title LIKE ? OR question_id LIKE ? OR tags LIKE ? OR content LIKE ? OR id = ?)",
				query,
				query,
				query,
				query,
				queryNumber,
			)
		} else {
			base = base.Where(
				"(title LIKE ? OR question_id LIKE ? OR tags LIKE ? OR content LIKE ?)",
				query,
				query,
				query,
				query,
			)
		}
	}

	orderClause := "id ASC"
	if isAdmin && filters.Duplicate {
		orderClause = "question_id ASC, id DESC"
	}

	var wantedTags []string
	seenNormalizedTag := make(map[string]struct{})
	for _, rawTag := range mergeFilterSlice(filters.Tag, filters.Tags) {
		normalized := models.NormalizeSkill(rawTag)
		if normalized == "" {
			continue
		}
		if _, exists := seenNormalizedTag[normalized]; !exists {
			seenNormalizedTag[normalized] = struct{}{}
			wantedTags = append(wantedTags, normalized)
		}
	}

	var total int64
	offset := pageSize * (pageIdx - 1)
	if len(wantedTags) > 0 {
		// 仅流式读取主键与标签，在两种数据库方言下精确匹配全部已选标签（交集）后再计数与分页，最后仅回表拉取本页数据
		rows, err := base.Session(&gorm.Session{}).Select("id, tags").Order(orderClause).Rows()
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []int
		for rows.Next() {
			var id int
			var raw *string
			if err := rows.Scan(&id, &raw); err != nil {
				return nil, err
			}
			if raw == nil {
				continue
			}
			rowTags := models.QuestionTags(*raw)
			matchedAll := true
			for _, wanted := range wantedTags {
				if !slices.Contains(rowTags, wanted) {
					matchedAll = false
					break
				}
			}
			if !matchedAll {
				continue
			}
			if total >= int64(offset) && len(ids) < pageSize {
				ids = append(ids, id)
			}
			total++
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		base = base.Where("id IN ?", ids)
	} else {
		if err := base.Count(&total).Error; err != nil {
			return nil, err
		}
		base = base.Limit(pageSize).Offset(offset)
	}
	items := make([]models.Question, 0, pageSize)
	if err := base.Order(orderClause).Find(&items).Error; err != nil {
		return nil, err
	}

	// 一次性批量查询本页题目直接关联的知识概念
	assignments := make(map[int][]uint)
	var dupCounts map[string]int
	if isAdmin {
		dupCounts = make(map[string]int)
	}
	if len(items) > 0 {
		pageIDs := make([]int, 0, len(items))
		qids := make([]string, 0, len(items))
		seenQID := make(map[string]struct{}, len(items))
		for _, item := range items {
			pageIDs = append(pageIDs, item.Id)
			if isAdmin {
				if _, ok := seenQID[item.QuestionId]; !ok {
					seenQID[item.QuestionId] = struct{}{}
					qids = append(qids, item.QuestionId)
				}
			}
		}
		var links []models.QuestionConcept
		if err := models.PracticeLinks(s.db).Select("question_id, concept_id").
			Where("question_id IN ?", pageIDs).Order("concept_id").Find(&links).Error; err != nil {
			return nil, err
		}
		for _, link := range links {
			assignments[link.QuestionID] = append(assignments[link.QuestionID], link.ConceptID)
		}
		// 管理员视角统计本页各题号在全表中的总记录数，用于标记重号题目
		if isAdmin && len(qids) > 0 {
			type dupRow struct {
				QuestionID string `gorm:"column:question_id"`
				Cnt        int    `gorm:"column:cnt"`
			}
			var rows []dupRow
			if err := s.db.Model(&models.Question{}).
				Select("question_id, COUNT(*) AS cnt").
				Where("question_id IN ?", qids).
				Group("question_id").
				Having("COUNT(*) > 1").
				Scan(&rows).Error; err != nil {
				return nil, err
			}
			for _, r := range rows {
				dupCounts[r.QuestionID] = r.Cnt
			}
		}
	}
	return &QuestionListResult{
		ConceptIDs:      assignments,
		DuplicateCounts: dupCounts,
		Result:          items,
		PageIdx:         pageIdx,
		PageSize:        pageSize,
		TotalCnt:        total,
	}, nil
}

func (s *QuestionService) ListNewestPublished(pageIdx, pageSize int) ([]models.Question, error) {
	items := make([]models.Question, 0, pageSize)
	if err := s.db.Where("status = ?", "published").Order("id DESC").Limit(pageSize).Offset(pageSize * (pageIdx - 1)).Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}

func (s *QuestionService) Create(input QuestionCreateInput) (*models.Question, error) {
	mutationMu.Lock()
	defer mutationMu.Unlock()
	questionID := strings.TrimSpace(input.QuestionID)
	if questionID == "" {
		return nil, ErrQuestionIDRequired
	}

	question := models.Question{
		ManualConcepts: input.ConceptIDs != nil, QuestionId: questionID,
		Title:       input.Title,
		Content:     input.Content,
		Difficulty:  input.Difficulty,
		TimeLimit:   input.TimeLimit,
		MemoryLimit: input.MemoryLimit,
		Tags:        input.Tags,
		Status:      input.Status,
	}

	if question.Status == "" {
		question.Status = "draft"
	}
	if question.TimeLimit == 0 {
		question.TimeLimit = 2000
	}
	if question.MemoryLimit == 0 {
		question.MemoryLimit = 256
	}

	if err := validateQuestion(question); err != nil {
		return nil, err
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if question.Status == "published" {
			if err := checkPublishedConflict(tx, question.QuestionId, 0); err != nil {
				return err
			}
		}
		if err := insertQuestion(tx, &question, input.Editorial, input.ConceptIDs); err != nil {
			return err
		}
		return refreshQuestionEdges(tx, question.Id)
	}); err != nil {
		return nil, err
	}

	graphcache.Invalidate()
	return &question, nil
}

func insertQuestion(tx *gorm.DB, question *models.Question, editorial string, ids models.IDSelection) error {
	if err := tx.Create(question).Error; err != nil {
		return err
	}
	if strings.TrimSpace(editorial) != "" {
		if err := tx.Create(&models.QuestionReference{QuestionID: question.Id, Editorial: editorial, Revision: 1}).Error; err != nil {
			return err
		}
	}
	return replaceSelection(tx, question.Id, ids)
}

func (s *QuestionService) GetByID(id int) (*models.Question, error) {
	var question models.Question
	if err := s.db.Where("id = ?", id).First(&question).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrQuestionRecordNotFound
		}
		return nil, err
	}
	return &question, nil
}

func (s *QuestionService) GetByNumber(questionNumber int) (*models.Question, error) {
	return s.GetByID(questionNumber)
}

func (s *QuestionService) UpdateByID(id int, payload models.Question) (*models.Question, error) {
	// Preserve callers of the old partial-struct API; HTTP requests use pointers
	// below so explicitly empty content or tags can be distinguished from omission.
	input := QuestionUpdateInput{}
	if payload.QuestionId != "" {
		input.QuestionID = &payload.QuestionId
	}
	if payload.Title != "" {
		input.Title = &payload.Title
	}
	if payload.Content != "" {
		input.Content = &payload.Content
	}
	if payload.Difficulty != "" {
		input.Difficulty = &payload.Difficulty
	}
	if payload.TimeLimit != 0 {
		input.TimeLimit = &payload.TimeLimit
	}
	if payload.MemoryLimit != 0 {
		input.MemoryLimit = &payload.MemoryLimit
	}
	if payload.Tags != "" {
		input.Tags = &payload.Tags
	}
	if payload.Status != "" {
		input.Status = &payload.Status
	}
	return s.UpdateFieldsByID(id, input)
}

func (s *QuestionService) UpdateFieldsByID(id int, input QuestionUpdateInput) (*models.Question, error) {
	mutationMu.Lock()
	defer mutationMu.Unlock()
	var existing models.Question
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", id).First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrQuestionRecordNotFound
			}
			return err
		}
		oldID := existing.QuestionId
		oldTags, oldDifficulty, oldStatus := existing.Tags, existing.Difficulty, existing.Status
		if input.QuestionID != nil {
			existing.QuestionId = strings.TrimSpace(*input.QuestionID)
		}
		if input.Title != nil {
			existing.Title = *input.Title
		}
		if input.Content != nil {
			existing.Content = *input.Content
		}
		if input.Difficulty != nil {
			existing.Difficulty = *input.Difficulty
		}
		if input.TimeLimit != nil {
			existing.TimeLimit = *input.TimeLimit
		}
		if input.MemoryLimit != nil {
			existing.MemoryLimit = *input.MemoryLimit
		}
		if input.Tags != nil {
			existing.Tags = *input.Tags
		}
		if input.Status != nil {
			existing.Status = strings.TrimSpace(*input.Status)
		}
		if err := validateQuestion(existing); err != nil {
			return err
		}
		if existing.Status == "published" {
			if err := checkPublishedConflict(tx, existing.QuestionId, existing.Id); err != nil {
				return err
			}
		}
		if input.AutoConcepts && input.ConceptIDs != nil {
			return ErrQuestionInvalidInput
		}
		if input.ConceptIDs != nil {
			existing.ManualConcepts = true
		}
		if input.AutoConcepts {
			existing.ManualConcepts = false
			if err := tx.Where("question_id = ? AND role IN ('practice','assesses') AND source IN ('tag','manual','auto_tag') AND review_status IN ('approved','rejected')", id).Delete(&models.QuestionConcept{}).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&existing).Select("manual_concepts", "question_id", "title", "content", "difficulty", "time_limit", "memory_limit", "tags", "status").Updates(existing).Error; err != nil {
			return err
		}
		if err := replaceSelection(tx, existing.Id, input.ConceptIDs); err != nil {
			return err
		}
		if oldID != existing.QuestionId {
			if err := deleteQuestionEdges(tx, oldID); err != nil {
				return err
			}
		}
		if oldID != existing.QuestionId || oldTags != existing.Tags || oldDifficulty != existing.Difficulty || oldStatus != existing.Status {
			return refreshQuestionEdges(tx, existing.Id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	graphcache.Invalidate()
	return &existing, nil
}

func (s *QuestionService) UpdateByNumber(questionNumber int, payload models.Question) (*models.Question, error) {
	return s.UpdateByID(questionNumber, payload)
}

func (s *QuestionService) DeleteByID(id int) error {
	mutationMu.Lock()
	defer mutationMu.Unlock()
	var question models.Question
	if err := s.db.Where("id = ?", id).First(&question).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrQuestionRecordNotFound
		}
		return err
	}

	err := s.db.Transaction(func(tx *gorm.DB) error {
		if tx.Migrator().HasTable(&models.Submission{}) {
			var pending int64
			if err := tx.Model(&models.Submission{}).Where("question_id = ? AND status IN ?", question.Id, []string{"pending", "processing"}).Count(&pending).Error; err != nil {
				return err
			}
			if pending > 0 {
				return ErrQuestionBusy
			}
		}
		if err := tx.Where("question_id = ?", question.Id).Delete(&models.TestCase{}).Error; err != nil {
			return err
		}
		if err := tx.Where("question_id = ?", question.Id).Delete(&models.QuestionTag{}).Error; err != nil {
			return err
		}
		if err := deleteQuestionEdges(tx, question.QuestionId); err != nil {
			return err
		}
		return tx.Delete(&question).Error
	})
	if err == nil {
		graphcache.Invalidate()
	}
	return err
}

func (s *QuestionService) DeleteByNumber(questionNumber int) error {
	return s.DeleteByID(questionNumber)
}
