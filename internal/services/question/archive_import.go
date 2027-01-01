package question

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"patreonoj/internal/graphcache"
	"patreonoj/internal/models"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ArchiveStore 抽象对象存储的上传与删除能力，供同步导入与异步导入服务复用
type ArchiveStore interface {
	UploadFile(context.Context, string, string, io.Reader, int64, string) (minio.UploadInfo, error)
	DeleteFile(context.Context, string, string) error
}

// ArchiveError 表示题包格式、语义或重号校验错误
type ArchiveError struct {
	Message  string
	Conflict bool
}

func (e *ArchiveError) Error() string { return e.Message }

// ErrArchiveStorage 表示对象存储不可用或上传失败
var ErrArchiveStorage = errors.New("题包存储不可用，请检查对象存储配置或稍后重试")

// resolvePackageConcepts 按各题的自动归类开关校验或匹配已审核知识概念
func resolvePackageConcepts(db *gorm.DB, problems []packageProblem) error {
	nameSet := make(map[string]struct{})
	var names []string
	collectName := func(raw string) {
		norm := models.NormalizeSkill(raw)
		if norm == "" {
			return
		}
		if _, ok := nameSet[norm]; !ok {
			nameSet[norm] = struct{}{}
			names = append(names, norm)
		}
	}
	for _, p := range problems {
		for _, name := range p.rawConcepts {
			collectName(name)
		}
		if p.summary.AutoConcepts {
			for _, tag := range p.summary.Tags {
				collectName(tag)
			}
		}
	}

	type match struct {
		Alias, Name string
		ID          uint
	}
	lookup := make(map[string]match)
	if len(names) > 0 {
		var matches []match
		if err := db.Table("knowledge_concept_alias a").Select("a.name AS alias, c.name, c.id").
			Joins("JOIN knowledge_concept c ON c.id = a.concept_id").
			Where("a.name IN ? AND c.review_status = 'approved'", names).Scan(&matches).Error; err != nil {
			return err
		}
		for _, m := range matches {
			lookup[m.Alias] = m
		}
	}

	for i := range problems {
		p := &problems[i]
		canonical := []string{}
		seenConcept := map[uint]bool{}
		if p.summary.AutoConcepts {
			// 自动模式：合并 concepts 与 tags 写入标签，已命中概念回显于 preview 的 concepts 中，未命中项不拒绝整包
			mergedTags := make([]string, 0, len(p.summary.Tags)+len(p.rawConcepts))
			seenTag := make(map[string]struct{}, len(p.summary.Tags)+len(p.rawConcepts))
			appendMerged := func(raw string) {
				trimmed := strings.TrimSpace(raw)
				if trimmed == "" {
					return
				}
				norm := models.NormalizeSkill(trimmed)
				if norm == "" {
					return
				}
				if _, ok := seenTag[norm]; !ok {
					seenTag[norm] = struct{}{}
					mergedTags = append(mergedTags, trimmed)
				}
				if m, ok := lookup[norm]; ok && !seenConcept[m.ID] {
					seenConcept[m.ID] = true
					canonical = append(canonical, m.Name)
				}
			}
			for _, c := range p.rawConcepts {
				appendMerged(c)
			}
			for _, tag := range p.summary.Tags {
				appendMerged(tag)
			}
			p.summary.Tags = mergedTags
			p.summary.Concepts = canonical
			p.ids = nil
			continue
		}

		// 手动锁定模式（v1 默认或 v2 显式设置 auto_concepts=false）：严格校验每个概念均已存在于已审核知识目录中
		p.ids = models.IDSelection{}
		for _, name := range p.rawConcepts {
			m, ok := lookup[models.NormalizeSkill(name)]
			if !ok {
				return &ArchiveError{Message: fmt.Sprintf("%s 的知识分类“%s”不存在，请核对目录或将普通标签放入 tags", p.summary.QuestionID, name)}
			}
			if !seenConcept[m.ID] {
				seenConcept[m.ID] = true
				canonical = append(canonical, m.Name)
				p.ids = append(p.ids, m.ID)
			}
		}
		p.summary.Concepts = canonical
	}
	return nil
}

func checkPackage(db *gorm.DB, problems []packageProblem, apply bool) error {
	var numbers []string
	for _, p := range problems {
		numbers = append(numbers, p.summary.QuestionID)
	}
	var conflicts []string
	query := db.Model(&models.Question{}).Where("question_id IN ?", numbers)
	if apply {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := query.Pluck("question_id", &conflicts).Error; err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return &ArchiveError{Message: "以下题号已存在，请修改后重新上传：" + strings.Join(conflicts, "、"), Conflict: true}
	}
	return resolvePackageConcepts(db, problems)
}

// ImportArchive 保留同步预览与同步导入接口，完全兼容 v1 题包，同时支持 v2 题包直接导入
func (s *QuestionService) ImportArchive(ctx context.Context, src io.ReaderAt, size int64, status string, store ArchiveStore, bucket string) ([]PackageSummary, error) {
	if status != "" && status != "draft" && status != "published" {
		return nil, &ArchiveError{Message: "请选择草稿或直接发布"}
	}
	pkg, err := readPackageArchive(src, size)
	if err != nil {
		return nil, &ArchiveError{Message: err.Error()}
	}
	problems := pkg.Problems
	db := s.db.WithContext(ctx)
	if status == "" {
		if err := checkPackage(db, problems, false); err != nil {
			return nil, err
		}
	} else {
		if store == nil || bucket == "" {
			return nil, ErrArchiveStorage
		}
		if err := applyPackage(ctx, db, pkg, status, store, bucket); err != nil {
			return nil, err
		}
		graphcache.Invalidate()
	}
	summaries := make([]PackageSummary, len(problems))
	for i, p := range problems {
		summaries[i] = p.summary
	}
	return summaries, nil
}

func applyPackage(ctx context.Context, db *gorm.DB, pkg *parsedPackage, status string, store ArchiveStore, bucket string) error {
	// 与常规题目写操作共享同一把互斥锁，并在事务内重新检测重号冲突
	mutationMu.Lock()
	defer mutationMu.Unlock()
	var keys []string
	readyToCommit := false
	problems := pkg.Problems
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := checkPackage(tx, problems, true); err != nil {
			return err
		}
		for i := range problems {
			p := &problems[i]
			meta := &p.summary
			row := models.Question{
				QuestionId:     meta.QuestionID,
				Title:          meta.Title,
				Content:        meta.Statement,
				Difficulty:     meta.Difficulty,
				TimeLimit:      meta.TimeLimit,
				MemoryLimit:    meta.MemoryLimit,
				Tags:           strings.Join(meta.Tags, ","),
				ManualConcepts: !meta.AutoConcepts,
				Status:         status,
			}
			if err := validateQuestion(row); err != nil {
				return err
			}
			if err := insertQuestion(tx, &row, p.editorial, p.ids); err != nil {
				return err
			}
			meta.ID = row.Id
			// 若附带参考标程源码，一并持久化并触发三源四维坐标提取，确保新题零孤岛入图
			if strings.TrimSpace(p.solutionCode) != "" {
				refRecord := models.QuestionReference{
					QuestionID:   row.Id,
					Editorial:    p.editorial,
					SolutionCode: p.solutionCode,
					SolutionLang: p.solutionLang,
					Revision:     1,
				}
				if err := tx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "question_id"}},
					DoUpdates: clause.AssignmentColumns([]string{"editorial", "solution_code", "solution_lang", "revision", "updated_at"}),
				}).Create(&refRecord).Error; err != nil {
					return err
				}
				if _, err := models.SyncQuestionCoordinate(tx, row, &refRecord); err != nil {
					return err
				}
			}
			// 若包含 v2 题面插图，上传并重写题面中的图片链接
			if len(p.assets) > 0 {
				for _, asset := range p.assets {
					if _, err := store.UploadFile(ctx, bucket, asset.objectKey, bytes.NewReader(asset.data), int64(len(asset.data)), asset.contentType); err != nil {
						return fmt.Errorf("%w: %w", ErrArchiveStorage, err)
					}
				}
				rewritten := rewriteStatementAssets(meta.Statement, row.Id, p.assets)
				if rewritten != row.Content {
					row.Content = rewritten
					meta.Statement = rewritten
					if err := tx.Model(&row).Update("content", rewritten).Error; err != nil {
						return err
					}
				}
			}
			prefix := fmt.Sprintf("problems/%d/import-%s/", row.Id, uuid.NewString())
			cases := make([]models.TestCase, 0, len(p.cases))
			for j, pair := range p.cases {
				key := fmt.Sprintf("%s%03d", prefix, j+1)
				for _, part := range []struct {
					name string
					data []byte
				}{{key + ".in", pair.input}, {key + ".out", pair.output}} {
					keys = append(keys, part.name)
					if _, err := store.UploadFile(ctx, bucket, part.name, bytes.NewReader(part.data), int64(len(part.data)), "text/plain; charset=utf-8"); err != nil {
						return fmt.Errorf("%w: %w", ErrArchiveStorage, err)
					}
				}
				cases = append(cases, models.TestCase{
					QuestionID: row.Id,
					Ordinal:    pair.ordinal,
					Name:       pair.name,
					Note:       pair.note,
					InputKey:   key + ".in",
					OutputKey:  key + ".out",
					InputSize:  int64(len(pair.input)),
					OutputSize: int64(len(pair.output)),
					IsHidden:   pair.hidden,
				})
			}
			if err := tx.Create(&cases).Error; err != nil {
				return err
			}
		}
		if pkg.Manifest != nil && len(pkg.Manifest.Edges) > 0 {
			if err := insertPackageEdges(tx, pkg.Manifest.Edges); err != nil {
				return err
			}
		}
		readyToCommit = true
		return nil
	})
	// 提交确认丢失属于不确定状态，仅在确定未提交成功时清理本次上传的测试点对象
	if err != nil && !readyToCommit && len(keys) > 0 {
		cleanup, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		for i, key := range keys {
			if deleteErr := store.DeleteFile(cleanup, bucket, key); deleteErr != nil {
				log.Printf("题包回滚清理对象 %s 失败: %v", key, deleteErr)
				if cleanup.Err() != nil {
					log.Printf("题包回滚超时，剩余 %d 个对象待核查", len(keys)-i)
					break
				}
			}
		}
	}
	return err
}

// insertPackageEdges 为两端题号均已入库的显式关系边幂等写入人工已审核记录
func insertPackageEdges(tx *gorm.DB, edges []packageEdge) error {
	if len(edges) == 0 {
		return nil
	}
	idSet := make(map[string]struct{}, len(edges)*2)
	ids := make([]string, 0, len(edges)*2)
	for _, e := range edges {
		if _, ok := idSet[e.From]; !ok {
			idSet[e.From] = struct{}{}
			ids = append(ids, e.From)
		}
		if _, ok := idSet[e.To]; !ok {
			idSet[e.To] = struct{}{}
			ids = append(ids, e.To)
		}
	}
	var existing []string
	if err := tx.Model(&models.Question{}).Where("question_id IN ?", ids).Distinct("question_id").Pluck("question_id", &existing).Error; err != nil {
		return err
	}
	exists := make(map[string]bool, len(existing))
	for _, id := range existing {
		exists[id] = true
	}
	records := make([]models.QuestionRelationEdge, 0, len(edges))
	for _, e := range edges {
		if !exists[e.From] || !exists[e.To] {
			continue
		}
		records = append(records, models.QuestionRelationEdge{
			FromQuestionID: e.From,
			ToQuestionID:   e.To,
			EdgeType:       e.Type,
			Source:         "manual",
			Confidence:     1,
			ReviewStatus:   "approved",
		})
	}
	if len(records) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&records).Error
}
