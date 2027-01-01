package learning

import (
	"fmt"
	"gorm.io/gorm"
	"patreonoj/internal/models"
)

// RecommendedMapQuestion 描述地图主线或分支节点智能选出的最佳切入题目
type RecommendedMapQuestion struct {
	ID          int    `json:"id"`
	QuestionID  string `json:"question_id"`
	Title       string `json:"title"`
	Difficulty  string `json:"difficulty"`
	Stage       int    `json:"stage"`
	StageLabel  string `json:"stage_label"`
	ConceptKey  string `json:"concept_key,omitempty"`
	ConceptName string `json:"concept_name,omitempty"`
	Reason      string `json:"reason"`
}

// MapNode 描述知识地图中的单个概念节点及其掌握度、解锁状态与三阶题量分布
type MapNode struct {
	models.KnowledgeConcept
	Aliases             []string       `json:"aliases,omitempty"`
	SolvedCount         *int           `json:"solved_count,omitempty"`
	QuestionCount       int            `json:"question_count"`
	DirectQuestionCount int            `json:"direct_question_count"`
	StageCounts         map[string]int `json:"stage_counts,omitempty"`
	Mastery             *float64       `json:"mastery,omitempty"`
	EffectiveMastery    *float64       `json:"effective_mastery,omitempty"`
	Attempts            *int64         `json:"attempts,omitempty"`
	WrongAttempts       *int64         `json:"wrong_attempts,omitempty"`
	Unlocked            bool           `json:"unlocked"`
	LearningStatus      string         `json:"learning_status,omitempty"`
	PrerequisiteIDs     []uint         `json:"prerequisite_ids,omitempty"`
}

// GlobalMap 封装完整知识地图响应：edges 严格保持为 BROADER 层级边，prerequisite_edges 承载先修依赖 DAG
type GlobalMap struct {
	Revision              uint64                        `json:"revision"`
	Nodes                 []MapNode                     `json:"nodes"`
	Edges                 []models.KnowledgeConceptEdge `json:"edges"`
	PrerequisiteEdges     []models.KnowledgeConceptEdge `json:"prerequisite_edges"`
	RelatedEdges          []models.KnowledgeConceptEdge `json:"related_edges,omitempty"`
	SolvedCount           *int                          `json:"solved_count,omitempty"`
	TotalQuestions        int                           `json:"total_questions"`
	DisplayDirection      string                        `json:"display_direction"`
	RecommendedConceptKey string                        `json:"recommended_concept_key,omitempty"`
	RecommendedQuestion   *RecommendedMapQuestion       `json:"recommended_question,omitempty"`
}

// PracticeQuestion 表示概念分支题单中的单道练习题目及其阶梯坐标元数据
type PracticeQuestion struct {
	ID                   int      `json:"id"`
	QuestionID           string   `json:"question_id"`
	Title                string   `json:"title"`
	Difficulty           string   `json:"difficulty"`
	Solved               *bool    `json:"solved,omitempty"`
	Stage                int      `json:"stage"`
	StageLabel           string   `json:"stage_label"`
	Purity               float64  `json:"purity"`
	CalibratedDifficulty float64  `json:"calibrated_difficulty"`
	ConceptNames         []string `json:"concept_names,omitempty"`
	Signals              string   `json:"signals,omitempty"`
}

// QuestionLocation 查询单道已发布题目直接归属的知识概念列表
func (s *LearningService) QuestionLocation(id int) ([]MapNode, error) {
	var q models.Question
	if err := s.db.Select("id").Where("id = ? AND status = ?", id, "published").First(&q).Error; err != nil {
		return nil, err
	}
	snap, err := s.loadTopologySnapshot()
	if err != nil {
		return nil, err
	}
	out := []MapNode{}
	if dIdx, ok := snap.QuestionDenseByPK[id]; ok {
		cq := snap.Questions[dIdx]
		for _, cid := range cq.PrimaryConceptIDs {
			if nIdx, exists := snap.NodeIndexByID[cid]; exists {
				out = append(out, MapNode{KnowledgeConcept: snap.Nodes[nIdx].Concept})
			}
		}
		return out, nil
	}
	return out, nil
}

// MapBranch 返回指定概念节点及其全部下级子节点的局部目录切片
func (s *LearningService) MapBranch(key string, page, size int) (map[string]interface{}, error) {
	snap, err := s.loadTopologySnapshot()
	if err != nil {
		return nil, err
	}
	rootIdx, ok := snap.NodeIndexByKey[key]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	selected := map[uint]bool{}
	for _, cid := range snap.Nodes[rootIdx].DescendantIDs {
		selected[cid] = true
	}
	nodes := make([]MapNode, 0, len(selected))
	for _, n := range snap.GuestGlobalMap.Nodes {
		if selected[n.ID] {
			nodes = append(nodes, n)
		}
	}
	page = max(1, page)
	size = min(120, max(1, size))
	start := min(len(nodes), (page-1)*size)
	end := min(len(nodes), start+size)
	return map[string]interface{}{
		"nodes":             nodes[start:end],
		"total":             len(nodes),
		"page":              page,
		"page_size":         size,
		"truncated":         end < len(nodes),
		"display_direction": snap.GuestGlobalMap.DisplayDirection,
	}, nil
}

// GlobalMap 返回未带个人状态的公共知识地图（直接命中内存快照，零 SQL）
func (s *LearningService) GlobalMap() (*GlobalMap, error) {
	snap, err := s.loadTopologySnapshot()
	if err != nil {
		return nil, err
	}
	return snap.GuestGlobalMap, nil
}

// TopologySnapshotRaw 返回预序列化的公共知识地图字节流与 ETag，供 HTTP 304 协商与零分配直出
func (s *LearningService) TopologySnapshotRaw() ([]byte, string, error) {
	snap, err := s.loadTopologySnapshot()
	if err != nil {
		return nil, "", err
	}
	return snap.GuestMapJSON, snap.RevisionTag, nil
}

// UserMap 基于内存不可变拓扑快照与用户位图 POPCNT 微秒级合成个性化知识地图
func (s *LearningService) UserMap(user string) (*GlobalMap, error) {
	snap, err := s.loadTopologySnapshot()
	if err != nil {
		return nil, err
	}
	if user == "" {
		return snap.GuestGlobalMap, nil
	}
	prog, err := s.loadUserProgress(snap, user)
	if err != nil {
		return nil, err
	}
	revNumber := (snap.TopoEpoch << 16) ^ snap.GraphRevision
	return buildGlobalMapFromSnapshot(snap, prog, revNumber), nil
}

// BranchQuestions 返回指定概念分支下的默认第一页阶梯题单
func (s *LearningService) BranchQuestions(key string, page, size int) (map[string]interface{}, error) {
	return s.FilteredBranchWithStage(key, page, size, "", "", "", 0)
}

// FilteredBranch 按难度与完成状态筛选概念分支下的三阶有序题单
func (s *LearningService) FilteredBranch(key string, page, size int, user, difficulty, status string) (map[string]interface{}, error) {
	return s.FilteredBranchWithStage(key, page, size, user, difficulty, status, 0)
}

// FilteredBranchWithStage 完全基于内存闭包快照与用户位图掩码高速执行三阶题单过滤、排序与下一题推荐
func (s *LearningService) FilteredBranchWithStage(key string, page, size int, user, difficulty, status string, stage int) (map[string]interface{}, error) {
	snap, err := s.loadTopologySnapshot()
	if err != nil {
		return nil, err
	}
	cIdx, ok := snap.NodeIndexByKey[key]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	entry := &snap.Nodes[cIdx]

	var prog *UserProgressEntry
	if user != "" {
		prog, err = s.loadUserProgress(snap, user)
		if err != nil {
			return nil, err
		}
	}

	stageTotals := map[string]int{"1": 0, "2": 0, "3": 0}
	matchedDense := make([]int, 0, len(entry.OrderedBranchDense))

	for _, dIdx := range entry.OrderedBranchDense {
		cq := snap.Questions[dIdx]
		if difficulty != "" && cq.Difficulty != difficulty {
			continue
		}
		solved := prog != nil && hasBit(prog.SolvedBits, dIdx)
		if status == "solved" && !solved {
			continue
		}
		if status == "unsolved" && solved {
			continue
		}
		stageTotals[fmt.Sprintf("%d", cq.Stage)]++
		if stage >= 1 && stage <= 3 && cq.Stage != stage {
			continue
		}
		matchedDense = append(matchedDense, dIdx)
	}

	total := int64(len(matchedDense))
	page = max(1, page)
	size = min(100, max(1, size))
	start := min(len(matchedDense), (page-1)*size)
	end := min(len(matchedDense), start+size)

	items := make([]PracticeQuestion, 0, end-start)
	for _, dIdx := range matchedDense[start:end] {
		cq := snap.Questions[dIdx]
		pq := PracticeQuestion{
			ID:                   cq.ID,
			QuestionID:           cq.QuestionID,
			Title:                cq.Title,
			Difficulty:           cq.Difficulty,
			Stage:                cq.Stage,
			StageLabel:           cq.StageLabel,
			Purity:               cq.Purity,
			CalibratedDifficulty: cq.CalibratedDifficulty,
			ConceptNames:         cq.ConceptNames,
			Signals:              cq.Signals,
		}
		if prog != nil {
			sv := hasBit(prog.SolvedBits, dIdx)
			pq.Solved = &sv
		}
		items = append(items, pq)
	}

	effMastery := 0.0
	if prog != nil {
		if st, exists := prog.SkillStates[entry.Concept.ID]; exists {
			effMastery = st.Mastery
		}
	}
	nextRec := pickNextBestQuestionInBranch(snap, entry, prog, effMastery)

	return map[string]interface{}{
		"items":            items,
		"total":            total,
		"page":             page,
		"page_size":        size,
		"stage_totals":     stageTotals,
		"next_recommended": nextRec,
	}, nil
}
