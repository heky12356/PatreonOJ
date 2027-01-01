package learning

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"patreonoj/internal/graphcache"
	"patreonoj/internal/models"
)

// CompactQuestion 缓存已发布题目的四维知识坐标与紧凑元数据，支撑微秒级内存分页与动态路由
type CompactQuestion struct {
	DenseIdx             int
	ID                   int
	QuestionID           string
	Title                string
	Difficulty           string
	DiffBucket           string // easy / medium / hard / unknown
	Stage                int
	StageLabel           string
	PriorDifficulty      float64
	CalibratedDifficulty float64
	Purity               float64
	PrimaryConceptIDs    []uint
	RequiresConceptIDs   []uint
	ConceptNames         []string
	Signals              string
	Fingerprint          map[string]float64
}

// ConceptSnapshotEntry 保存单个已审核概念节点的预计算闭包位图与三阶有序题目索引
type ConceptSnapshotEntry struct {
	Concept            models.KnowledgeConcept
	Aliases            []string
	PrerequisiteIDs    []uint
	DependentIDs       []uint
	DescendantIDs      []uint
	DirectBits         []uint64
	ClosureBits        []uint64
	DirectCount        int
	ClosureCount       int
	StageCounts        map[string]int
	OrderedBranchDense []int // 按 (Stage ASC, CalibratedDifficulty ASC, Purity DESC, ID ASC) 预排序
}

// TopologySnapshot 是不可变的进程内公共知识拓扑与位图快照（读路径零锁、零 SQL、零重复 BFS）
type TopologySnapshot struct {
	TopoEpoch          uint64
	GraphRevision      uint64
	RevisionTag        string
	BitWords           int
	Nodes              []ConceptSnapshotEntry
	NodeIndexByID      map[uint]int
	NodeIndexByKey     map[string]int
	BroaderEdges       []models.KnowledgeConceptEdge
	PrerequisiteEdges  []models.KnowledgeConceptEdge
	RelatedEdges       []models.KnowledgeConceptEdge
	Questions          []CompactQuestion
	QuestionDenseByPK  map[int]int
	QuestionDenseByQID map[string]int
	AllCategorizedBits []uint64
	TotalCategorized   int
	EasyBits           []uint64
	MediumBits         []uint64
	HardBits           []uint64
	StageBits          [4][]uint64
	GuestGlobalMap     *GlobalMap
	GuestMapJSON       []byte
}

// UserProgressEntry 缓存单个登录用户的紧凑解题位图与概念能力状态
type UserProgressEntry struct {
	UserEpoch   uint64
	BitWords    int
	TopoEpoch   uint64
	SolvedBits  []uint64
	SolvedPKSet map[int]bool
	SkillStates map[uint]models.UserSkillState
}

type dbSnapshotStore struct {
	mu            sync.RWMutex
	buildMu       sync.Mutex
	snapshot      *TopologySnapshot
	usersMu       sync.RWMutex
	users         map[string]*UserProgressEntry
	adminMu       sync.Mutex
	adminMap      *GlobalMap
	adminEpoch    uint64
	adminGraphRev uint64
}

var (
	snapshotRegistryMu sync.Mutex
	snapshotRegistry   = map[*sql.DB]*dbSnapshotStore{}
	snapshotOrder      []*sql.DB
)

func getDBSnapshotStore(db *gorm.DB) *dbSnapshotStore {
	models.RegisterEpochCallbacks(db)
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return &dbSnapshotStore{users: map[string]*UserProgressEntry{}}
	}
	snapshotRegistryMu.Lock()
	defer snapshotRegistryMu.Unlock()
	if st, ok := snapshotRegistry[sqlDB]; ok {
		return st
	}
	// 控制最大保留的数据库句柄数，避免大量并行单元测试造成缓存堆积
	if len(snapshotOrder) >= 48 {
		evict := snapshotOrder[0]
		snapshotOrder = snapshotOrder[1:]
		delete(snapshotRegistry, evict)
	}
	st := &dbSnapshotStore{users: map[string]*UserProgressEntry{}}
	snapshotRegistry[sqlDB] = st
	snapshotOrder = append(snapshotOrder, sqlDB)
	return st
}

// InvalidateAllSnapshots 主动推进知识拓扑与用户状态世代号，使所有快照平滑失效
func InvalidateAllSnapshots() {
	models.BumpKnowledgeTopoEpoch()
	models.BumpKnowledgeUserEpoch()
	graphcache.Invalidate()
}

func setBit(bitsSlice []uint64, idx int) {
	bitsSlice[idx>>6] |= 1 << uint(idx&63)
}

func hasBit(bitsSlice []uint64, idx int) bool {
	w := idx >> 6
	if w >= len(bitsSlice) {
		return false
	}
	return (bitsSlice[w] & (1 << uint(idx&63))) != 0
}

func orBits(dst, src []uint64) {
	for i := range dst {
		dst[i] |= src[i]
	}
}

func popCountBits(a []uint64) int {
	n := 0
	for _, w := range a {
		n += bits.OnesCount64(w)
	}
	return n
}

func popCountAnd(a, b []uint64) int {
	n := 0
	limit := min(len(a), len(b))
	for i := 0; i < limit; i++ {
		n += bits.OnesCount64(a[i] & b[i])
	}
	return n
}

// loadTopologySnapshot 获取当前最新公共知识拓扑快照；命中时零 SQL 直接返回
func (s *LearningService) loadTopologySnapshot() (*TopologySnapshot, error) {
	store := getDBSnapshotStore(s.db)
	curTopo := models.KnowledgeTopoEpoch()
	curRev := graphcache.Revision()

	store.mu.RLock()
	snap := store.snapshot
	store.mu.RUnlock()
	if snap != nil && snap.TopoEpoch == curTopo && snap.GraphRevision == curRev {
		return snap, nil
	}

	store.buildMu.Lock()
	defer store.buildMu.Unlock()

	curTopo = models.KnowledgeTopoEpoch()
	curRev = graphcache.Revision()
	store.mu.RLock()
	snap = store.snapshot
	store.mu.RUnlock()
	if snap != nil && snap.TopoEpoch == curTopo && snap.GraphRevision == curRev {
		return snap, nil
	}

	built, err := buildTopologySnapshot(s.db, curTopo, curRev, false)
	if err != nil {
		return nil, err
	}
	store.mu.Lock()
	store.snapshot = built
	store.mu.Unlock()
	return built, nil
}

// Stored coordinates can predate a catalog deletion. Only use concept features
// that still exist in this view, keeping independent code and scale features.
func catalogFingerprint(raw string, byKey map[string]int) map[string]float64 {
	var fp map[string]float64
	if raw == "" || json.Unmarshal([]byte(raw), &fp) != nil {
		return nil
	}
	for feature := range fp {
		if key, ok := strings.CutPrefix(feature, "concept:"); ok {
			if _, exists := byKey[key]; !exists {
				delete(fp, feature)
			}
		}
	}
	return fp
}

// buildTopologySnapshot 最多执行 4 条紧凑 SQL 构建全站不可变拓扑与位图快照（严格满足冷启动总查询数 <= 5 的性能预算）
func buildTopologySnapshot(db *gorm.DB, topoEpoch, graphRev uint64, includeHidden bool) (*TopologySnapshot, error) {
	sqlDB, _ := db.DB()

	// 先过滤节点，后续关系、题量和推荐都只使用当前视图可见的节点。
	var concepts []models.KnowledgeConcept
	query := db.Where("review_status = ?", "approved")
	if !includeHidden {
		query = query.Where("hidden_on_map = ?", false)
	}
	if err := query.Order("sort_order, id").Find(&concepts).Error; err != nil {
		return nil, err
	}
	validConcept := make(map[uint]bool, len(concepts))
	nodeIdxByID := make(map[uint]int, len(concepts))
	nodeIdxByKey := make(map[string]int, len(concepts))
	for i, c := range concepts {
		validConcept[c.ID] = true
		nodeIdxByID[c.ID] = i
		nodeIdxByKey[c.Key] = i
	}

	aliasesByConcept := make(map[uint][]string, len(concepts))
	var aliasRows []models.KnowledgeConceptAlias
	if len(concepts) > 0 {
		if err := db.Order("name").Find(&aliasRows).Error; err != nil {
			return nil, err
		}
		for _, a := range aliasRows {
			if validConcept[a.ConceptID] {
				aliasesByConcept[a.ConceptID] = append(aliasesByConcept[a.ConceptID], a.Name)
			}
		}
	}

	// 查询 2：一次性读取全部已审核概念关系边（同时涵盖 BROADER、PREREQUISITE、RELATED）
	var allEdges []models.KnowledgeConceptEdge
	if len(concepts) > 0 && !models.IsMissingEdgeTable(sqlDB) {
		if err := db.Where("review_status = ? AND edge_type IN ?", "approved", []string{"BROADER", "PREREQUISITE", "RELATED"}).
			Order("id ASC").Find(&allEdges).Error; err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "no such table") {
				models.MarkMissingEdgeTable(sqlDB)
			} else {
				return nil, err
			}
		}
	}

	broaderEdges := make([]models.KnowledgeConceptEdge, 0)
	prereqEdges := make([]models.KnowledgeConceptEdge, 0)
	relatedEdges := make([]models.KnowledgeConceptEdge, 0)
	childrenByID := make(map[uint][]uint, len(concepts))
	prereqsByID := make(map[uint][]uint, len(concepts))
	dependentsByID := make(map[uint][]uint, len(concepts))

	for _, e := range allEdges {
		if !validConcept[e.FromConceptID] || !validConcept[e.ToConceptID] {
			continue
		}
		switch e.EdgeType {
		case "BROADER":
			if e.Source == "manual" {
				broaderEdges = append(broaderEdges, e)
				childrenByID[e.ToConceptID] = append(childrenByID[e.ToConceptID], e.FromConceptID)
			}
		case "PREREQUISITE":
			if e.Source == "manual" {
				prereqEdges = append(prereqEdges, e)
				prereqsByID[e.ToConceptID] = append(prereqsByID[e.ToConceptID], e.FromConceptID)
				dependentsByID[e.FromConceptID] = append(dependentsByID[e.FromConceptID], e.ToConceptID)
			}
		case "RELATED":
			relatedEdges = append(relatedEdges, e)
		}
	}

	// 查询 3：单条联查读取全部已发布题目的有效概念关联与可选四维坐标（LEFT JOIN 坐标表避免额外 SQL 往返）
	type joinedLinkRow struct {
		QPK             int     `gorm:"column:q_pk"`
		QBusinessID     string  `gorm:"column:q_business_id"`
		Title           string  `gorm:"column:title"`
		Difficulty      string  `gorm:"column:difficulty"`
		ConceptID       uint    `gorm:"column:concept_id"`
		Role            string  `gorm:"column:role"`
		Source          string  `gorm:"column:source"`
		LinkStage       int     `gorm:"column:link_stage"`
		CoordStage      int     `gorm:"column:coord_stage"`
		PriorDifficulty float64 `gorm:"column:prior_difficulty"`
		Purity          float64 `gorm:"column:purity"`
		FingerprintJSON string  `gorm:"column:fingerprint_json"`
		DetectedSignals string  `gorm:"column:detected_signals"`
	}

	var rows []joinedLinkRow
	if len(concepts) > 0 {
		queryJoined := func(withCoord bool) error {
			q := db.Table("question_concept qc").
				Joins("JOIN question qu ON qu.id = qc.question_id")
			selectCols := "qu.id AS q_pk, qu.question_id AS q_business_id, qu.title, qu.difficulty, qc.concept_id, qc.role, qc.source, qc.stage AS link_stage"
			if withCoord {
				q = q.Joins("LEFT JOIN question_coordinate qco ON qco.question_id = qu.id")
				selectCols += ", COALESCE(qco.stage, 0) AS coord_stage, COALESCE(qco.prior_difficulty, 0) AS prior_difficulty, COALESCE(qco.purity, 0) AS purity, COALESCE(qco.fingerprint_json, '') AS fingerprint_json, COALESCE(qco.detected_signals, '') AS detected_signals"
			}
			return q.Select(selectCols).
				Where("qu.status = ? AND qc.review_status = 'approved' AND qc.source IN ('manual','tag','auto_tag','code_ast') AND qc.role IN ('practice','assesses','requires')", "published").
				Order("qu.id ASC, qc.concept_id ASC").
				Scan(&rows).Error
		}

		useCoord := !models.IsMissingCoordTable(sqlDB)
		if err := queryJoined(useCoord); err != nil {
			if useCoord && (strings.Contains(strings.ToLower(err.Error()), "no such table") || strings.Contains(strings.ToLower(err.Error()), "doesn't exist")) {
				models.MarkMissingCoordTable(sqlDB)
				rows = nil
				if retryErr := queryJoined(false); retryErr != nil {
					return nil, retryErr
				}
			} else {
				return nil, err
			}
		}
	}

	// 组装密集编号题目切片
	questions := make([]CompactQuestion, 0, 128)
	denseByPK := make(map[int]int, 128)
	denseByQID := make(map[string]int, 128)
	directPracticeByConcept := make(map[uint][]int, len(concepts))

	for _, r := range rows {
		if !validConcept[r.ConceptID] {
			continue
		}
		dIdx, exists := denseByPK[r.QPK]
		if !exists {
			dIdx = len(questions)
			denseByPK[r.QPK] = dIdx
			if r.QBusinessID != "" {
				if _, dup := denseByQID[r.QBusinessID]; !dup {
					denseByQID[r.QBusinessID] = dIdx
				}
			}
			bucket := "unknown"
			defaultDiff := 0.48
			switch strings.ToLower(strings.TrimSpace(r.Difficulty)) {
			case "简单", "easy", "simple":
				bucket = "easy"
				defaultDiff = 0.25
			case "中等", "medium":
				bucket = "medium"
				defaultDiff = 0.55
			case "困难", "hard":
				bucket = "hard"
				defaultDiff = 0.82
			}
			prior := r.PriorDifficulty
			if prior <= 0 {
				prior = defaultDiff
			}
			purity := r.Purity
			if purity <= 0 {
				purity = 1.0
			}
			questions = append(questions, CompactQuestion{
				DenseIdx:             dIdx,
				ID:                   r.QPK,
				QuestionID:           r.QBusinessID,
				Title:                r.Title,
				Difficulty:           r.Difficulty,
				DiffBucket:           bucket,
				Stage:                r.CoordStage,
				PriorDifficulty:      prior,
				CalibratedDifficulty: prior,
				Purity:               purity,
				Signals:              r.DetectedSignals,
				Fingerprint:          catalogFingerprint(r.FingerprintJSON, nodeIdxByKey),
			})
		}

		cq := &questions[dIdx]
		cName := concepts[nodeIdxByID[r.ConceptID]].Name
		cKey := concepts[nodeIdxByID[r.ConceptID]].Key
		if r.Role == "requires" {
			if !containsUint(cq.RequiresConceptIDs, r.ConceptID) {
				cq.RequiresConceptIDs = append(cq.RequiresConceptIDs, r.ConceptID)
			}
		} else {
			if !containsUint(cq.PrimaryConceptIDs, r.ConceptID) {
				cq.PrimaryConceptIDs = append(cq.PrimaryConceptIDs, r.ConceptID)
				cq.ConceptNames = append(cq.ConceptNames, cName)
				directPracticeByConcept[r.ConceptID] = append(directPracticeByConcept[r.ConceptID], dIdx)
			}
			if cq.Stage == 0 && r.LinkStage > 0 {
				cq.Stage = r.LinkStage
			}
		}
		if cq.Fingerprint == nil {
			cq.Fingerprint = map[string]float64{}
		}
		if r.Role == "requires" {
			if cq.Fingerprint["concept:"+cKey] < 0.45 {
				cq.Fingerprint["concept:"+cKey] = 0.45
			}
		} else {
			cq.Fingerprint["concept:"+cKey] = 1.0
		}
	}

	// 为尚未显式持久化坐标的题目补齐默认 Stage、Purity 与归一化特征指纹
	for i := range questions {
		cq := &questions[i]
		kPrimary := len(cq.PrimaryConceptIDs)
		if kPrimary > 1 && cq.Purity >= 0.999 {
			cq.Purity = math.Round((1.0/math.Sqrt(float64(kPrimary)))*100) / 100
		}
		if cq.Stage < 1 || cq.Stage > 3 {
			switch {
			case cq.DiffBucket == "hard" || (kPrimary >= 2 && len(cq.RequiresConceptIDs) >= 1) || kPrimary >= 3:
				cq.Stage = 3
			case kPrimary <= 1 && len(cq.RequiresConceptIDs) == 0 && (cq.DiffBucket == "easy" || cq.DiffBucket == "unknown"):
				cq.Stage = 1
			default:
				cq.Stage = 2
			}
		}
		cq.StageLabel = models.StageLabel(cq.Stage)
		// 归一化兜底指纹，使任意题目都支持余弦相似度计算
		sumSq := 0.0
		for _, v := range cq.Fingerprint {
			sumSq += v * v
		}
		if sumSq > 1e-12 {
			norm := math.Sqrt(sumSq)
			for k, v := range cq.Fingerprint {
				cq.Fingerprint[k] = v / norm
			}
		}
	}

	bitWords := (len(questions) + 63) / 64
	if bitWords == 0 {
		bitWords = 1
	}

	easyBits := make([]uint64, bitWords)
	medBits := make([]uint64, bitWords)
	hardBits := make([]uint64, bitWords)
	var stageBits [4][]uint64
	for st := 1; st <= 3; st++ {
		stageBits[st] = make([]uint64, bitWords)
	}
	for i, cq := range questions {
		switch cq.DiffBucket {
		case "easy":
			setBit(easyBits, i)
		case "medium":
			setBit(medBits, i)
		case "hard":
			setBit(hardBits, i)
		}
		if cq.Stage >= 1 && cq.Stage <= 3 {
			setBit(stageBits[cq.Stage], i)
		}
	}

	// 构建每个概念的直属位图、BROADER 子孙传递闭包位图以及预排好三阶顺序的分支题目列表
	entries := make([]ConceptSnapshotEntry, len(concepts))
	allCategorizedBits := make([]uint64, bitWords)

	for i, c := range concepts {
		direct := make([]uint64, bitWords)
		for _, dIdx := range directPracticeByConcept[c.ID] {
			setBit(direct, dIdx)
			setBit(allCategorizedBits, dIdx)
		}
		entries[i] = ConceptSnapshotEntry{
			Concept:         c,
			Aliases:         aliasesByConcept[c.ID],
			PrerequisiteIDs: prereqsByID[c.ID],
			DependentIDs:    dependentsByID[c.ID],
			DirectBits:      direct,
			DirectCount:     popCountBits(direct),
		}
	}

	for i, c := range concepts {
		desc := []uint{c.ID}
		seen := map[uint]bool{c.ID: true}
		for head := 0; head < len(desc); head++ {
			for _, childID := range childrenByID[desc[head]] {
				if !seen[childID] {
					seen[childID] = true
					desc = append(desc, childID)
				}
			}
		}
		closure := make([]uint64, bitWords)
		for _, cid := range desc {
			cIdx := nodeIdxByID[cid]
			orBits(closure, entries[cIdx].DirectBits)
		}

		ordered := make([]int, 0, popCountBits(closure))
		stCounts := map[string]int{"1": 0, "2": 0, "3": 0}
		for wIdx, word := range closure {
			for word != 0 {
				bit := bits.TrailingZeros64(word)
				dIdx := (wIdx << 6) + bit
				if dIdx < len(questions) {
					ordered = append(ordered, dIdx)
					stKey := fmt.Sprintf("%d", questions[dIdx].Stage)
					stCounts[stKey]++
				}
				word &= word - 1
			}
		}
		sort.Slice(ordered, func(a, b int) bool {
			qa, qb := questions[ordered[a]], questions[ordered[b]]
			if qa.Stage != qb.Stage {
				return qa.Stage < qb.Stage
			}
			if qa.CalibratedDifficulty != qb.CalibratedDifficulty {
				return qa.CalibratedDifficulty < qb.CalibratedDifficulty
			}
			if qa.Purity != qb.Purity {
				return qa.Purity > qb.Purity
			}
			return qa.ID < qb.ID
		})

		entries[i].DescendantIDs = desc
		entries[i].ClosureBits = closure
		entries[i].ClosureCount = len(ordered)
		entries[i].StageCounts = stCounts
		entries[i].OrderedBranchDense = ordered
	}

	revNumber := (topoEpoch << 16) ^ graphRev
	revTag := fmt.Sprintf(`"map-v%d"`, revNumber)

	snap := &TopologySnapshot{
		TopoEpoch:          topoEpoch,
		GraphRevision:      graphRev,
		RevisionTag:        revTag,
		BitWords:           bitWords,
		Nodes:              entries,
		NodeIndexByID:      nodeIdxByID,
		NodeIndexByKey:     nodeIdxByKey,
		BroaderEdges:       broaderEdges,
		PrerequisiteEdges:  prereqEdges,
		RelatedEdges:       relatedEdges,
		Questions:          questions,
		QuestionDenseByPK:  denseByPK,
		QuestionDenseByQID: denseByQID,
		AllCategorizedBits: allCategorizedBits,
		TotalCategorized:   popCountBits(allCategorizedBits),
		EasyBits:           easyBits,
		MediumBits:         medBits,
		HardBits:           hardBits,
		StageBits:          stageBits,
	}

	guestMap := buildGlobalMapFromSnapshot(snap, nil, revNumber)
	snap.GuestGlobalMap = guestMap
	snap.GuestMapJSON, _ = json.Marshal(map[string]any{
		"code": 200,
		"msg":  "ok",
		"data": guestMap,
	})
	return snap, nil
}

// loadUserProgress 读取或刷新单个登录用户的通过位图与掌握度缓存（单条 UNION ALL 查询合并两表往返，使冷启动总 SQL <= 5）
func (s *LearningService) loadUserProgress(snap *TopologySnapshot, userUUID string) (*UserProgressEntry, error) {
	userUUID = strings.TrimSpace(userUUID)
	if userUUID == "" {
		return nil, nil
	}
	store := getDBSnapshotStore(s.db)
	curUserEpoch := models.KnowledgeUserEpoch()

	store.usersMu.RLock()
	cached := store.users[userUUID]
	store.usersMu.RUnlock()
	if cached != nil && cached.UserEpoch == curUserEpoch && cached.TopoEpoch == snap.TopoEpoch && cached.BitWords == snap.BitWords {
		return cached, nil
	}

	// 单次 SQL 同时拉取用户已通过题目 ID 与各概念掌握度状态，大幅压缩数据库往返
	type unionProgressRow struct {
		RowKind       int     `gorm:"column:row_kind"`
		EntityID      int     `gorm:"column:entity_id"`
		Mastery       float64 `gorm:"column:mastery"`
		Attempts      int64   `gorm:"column:attempts"`
		WrongAttempts int64   `gorm:"column:wrong_attempts"`
		SolvedCount   int64   `gorm:"column:solved_count"`
		LastAttempt   string  `gorm:"column:last_attempt"`
	}

	solvedBits := make([]uint64, snap.BitWords)
	solvedSet := make(map[int]bool, 32)
	skillStates := make(map[uint]models.UserSkillState, 16)

	var uRows []unionProgressRow
	rawSQL := `SELECT 1 AS row_kind, question_id AS entity_id, 0 AS mastery, 0 AS attempts, 0 AS wrong_attempts, 0 AS solved_count, '' AS last_attempt FROM user_solved_question WHERE user_uuid = ?
UNION ALL
SELECT 2 AS row_kind, concept_id AS entity_id, mastery, attempts, wrong_attempts, solved_count, CAST(last_attempt_at AS CHAR) AS last_attempt FROM user_skill_state WHERE user_id = ?`

	err := s.db.Raw(rawSQL, userUUID, userUUID).Scan(&uRows).Error
	if err != nil {
		// 若极简测试环境未建 user_skill_state 表，安全降级为仅查 user_solved_question
		var ids []int
		if err2 := s.db.Model(&models.UserSolvedQuestion{}).Where("user_uuid = ?", userUUID).Pluck("question_id", &ids).Error; err2 != nil {
			return nil, err2
		}
		for _, qpk := range ids {
			solvedSet[qpk] = true
			if dIdx, ok := snap.QuestionDenseByPK[qpk]; ok {
				setBit(solvedBits, dIdx)
			}
		}
	} else {
		for _, r := range uRows {
			if r.RowKind == 1 {
				solvedSet[r.EntityID] = true
				if dIdx, ok := snap.QuestionDenseByPK[r.EntityID]; ok {
					setBit(solvedBits, dIdx)
				}
			} else if r.RowKind == 2 && r.EntityID > 0 {
				lastTime := parseFlexibleTimestamp(r.LastAttempt)
				cid := uint(r.EntityID)
				skillStates[cid] = models.UserSkillState{
					UserID:        userUUID,
					ConceptID:     cid,
					Mastery:       r.Mastery,
					Attempts:      r.Attempts,
					WrongAttempts: r.WrongAttempts,
					SolvedCount:   r.SolvedCount,
					LastAttemptAt: lastTime,
				}
			}
		}
	}

	entry := &UserProgressEntry{
		UserEpoch:   curUserEpoch,
		BitWords:    snap.BitWords,
		TopoEpoch:   snap.TopoEpoch,
		SolvedBits:  solvedBits,
		SolvedPKSet: solvedSet,
		SkillStates: skillStates,
	}

	store.usersMu.Lock()
	if len(store.users) >= 2048 {
		store.users = map[string]*UserProgressEntry{}
	}
	store.users[userUUID] = entry
	store.usersMu.Unlock()
	return entry, nil
}

// EffectiveMastery 根据已存储掌握度、累计解题数与距上次练习天数动态计算艾宾浩斯遗忘衰减后的有效掌握度
func EffectiveMastery(st models.UserSkillState, now time.Time) float64 {
	m := st.Mastery
	if m <= 0 {
		return 0
	}
	if m > 1 {
		m = 1
	}
	if st.LastAttemptAt.IsZero() {
		return math.Round(m*1000) / 1000
	}
	days := now.Sub(st.LastAttemptAt).Hours() / 24.0
	if days <= 1.5 {
		return math.Round(m*1000) / 1000
	}
	stability := 18.0 * (1.0 + math.Log(1.0+float64(max(int64(0), st.SolvedCount))))
	floor := 0.30 * m
	eff := floor + (m-floor)*math.Exp(-(days-1.5)/stability)
	return math.Round(eff*1000) / 1000
}

// buildGlobalMapFromSnapshot 基于预计算位图与 POPCNT 指令在几十微秒内合成完整知识地图及智能主线推荐
func buildGlobalMapFromSnapshot(snap *TopologySnapshot, prog *UserProgressEntry, revNumber uint64) *GlobalMap {
	now := time.Now()
	nodes := make([]MapNode, len(snap.Nodes))

	// 第一遍：利用位图 POPCNT 快速算出各节点通过题数与有效掌握度
	effByConcept := make(map[uint]float64, len(snap.Nodes))
	solvedByConcept := make(map[uint]int, len(snap.Nodes))

	for i, entry := range snap.Nodes {
		mn := MapNode{
			KnowledgeConcept:    entry.Concept,
			Aliases:             entry.Aliases,
			QuestionCount:       entry.ClosureCount,
			DirectQuestionCount: entry.DirectCount,
			StageCounts:         entry.StageCounts,
			PrerequisiteIDs:     entry.PrerequisiteIDs,
			Unlocked:            true,
			LearningStatus:      "unstarted",
		}
		if prog != nil {
			sc := popCountAnd(entry.ClosureBits, prog.SolvedBits)
			mn.SolvedCount = &sc
			solvedByConcept[entry.Concept.ID] = sc

			st, hasState := prog.SkillStates[entry.Concept.ID]
			rawM := st.Mastery
			effM := EffectiveMastery(st, now)
			// 若历史直接写入 user_solved_question 而无判题证据，按通过占比兜底估算基础掌握度
			if !hasState && sc > 0 && entry.ClosureCount > 0 {
				ratio := math.Min(0.75, float64(sc)/float64(entry.ClosureCount)*0.8)
				rawM = math.Round(ratio*1000) / 1000
				effM = rawM
			}
			att := st.Attempts
			wrong := st.WrongAttempts
			mn.Mastery = &rawM
			mn.EffectiveMastery = &effM
			mn.Attempts = &att
			mn.WrongAttempts = &wrong
			effByConcept[entry.Concept.ID] = effM
		}
		nodes[i] = mn
	}

	// 第二遍：根据先修概念达标情况计算 Unlocked 与五态 LearningStatus，并挑选最佳主线推荐节点
	var bestConceptIdx = -1
	var bestConceptScore = -1e9

	for i := range nodes {
		mn := &nodes[i]
		entry := &snap.Nodes[i]
		if prog == nil {
			// 游客视图：无先修节点的标为推荐起点，有先修的保持普通未开始态（绝不输出 solved_count 字段）
			if len(entry.PrerequisiteIDs) == 0 && entry.ClosureCount > 0 && entry.Concept.Kind == "skill" {
				mn.LearningStatus = "recommended"
				score := 10.0 - float64(entry.Concept.SortOrder)*0.01
				if score > bestConceptScore {
					bestConceptScore = score
					bestConceptIdx = i
				}
			}
			continue
		}

		unlocked := true
		for _, preID := range entry.PrerequisiteIDs {
			preIdx, ok := snap.NodeIndexByID[preID]
			if !ok {
				continue
			}
			preCount := snap.Nodes[preIdx].ClosureCount
			if preCount == 0 {
				continue
			}
			if effByConcept[preID] < 0.45 && solvedByConcept[preID] == 0 {
				unlocked = false
				break
			}
		}
		mn.Unlocked = unlocked

		sc := solvedByConcept[mn.ID]
		rawM := 0.0
		effM := 0.0
		att := int64(0)
		wrong := int64(0)
		if mn.Mastery != nil {
			rawM = *mn.Mastery
		}
		if mn.EffectiveMastery != nil {
			effM = *mn.EffectiveMastery
		}
		if mn.Attempts != nil {
			att = *mn.Attempts
		}
		if mn.WrongAttempts != nil {
			wrong = *mn.WrongAttempts
		}

		switch {
		case !unlocked && sc == 0:
			mn.LearningStatus = "locked"
		case rawM >= 0.75 && effM < 0.65:
			mn.LearningStatus = "review_needed"
		case effM >= 0.78 || (mn.QuestionCount > 0 && sc == mn.QuestionCount && (effM >= 0.45 || sc >= 2)):
			mn.LearningStatus = "mastered"
		case att >= 3 && float64(wrong)/float64(att) >= 0.60 && effM < 0.70:
			mn.LearningStatus = "struggling"
		case unlocked && mn.QuestionCount > sc:
			if sc > 0 && effM >= 0.35 {
				mn.LearningStatus = "learning"
			} else if mn.Kind == "skill" || entry.DirectCount > 0 {
				mn.LearningStatus = "recommended"
			} else if sc > 0 {
				mn.LearningStatus = "learning"
			} else {
				mn.LearningStatus = "unstarted"
			}
		default:
			if sc > 0 {
				mn.LearningStatus = "learning"
			} else {
				mn.LearningStatus = "unstarted"
			}
		}

		// 计算该技能节点成为“今日最佳主线”的优先级得分
		if unlocked && mn.QuestionCount > sc && (mn.Kind == "skill" || entry.DirectCount > 0) {
			score := 0.0
			switch mn.LearningStatus {
			case "struggling":
				score = 90.0 - effM*20.0
			case "review_needed":
				score = 85.0 - effM*20.0
			case "recommended":
				score = 75.0 + float64(len(entry.DependentIDs))*3.0 - float64(mn.SortOrder)*0.02
			case "learning":
				score = 80.0 - math.Abs(0.50-effM)*20.0
			}
			if score > bestConceptScore {
				bestConceptScore = score
				bestConceptIdx = i
			}
		}
	}

	out := &GlobalMap{
		Revision:          revNumber,
		Nodes:             nodes,
		Edges:             snap.BroaderEdges,
		PrerequisiteEdges: snap.PrerequisiteEdges,
		RelatedEdges:      snap.RelatedEdges,
		TotalQuestions:    snap.TotalCategorized,
		DisplayDirection:  "parent_to_child",
	}
	if prog != nil {
		totalSolved := popCountAnd(snap.AllCategorizedBits, prog.SolvedBits)
		out.SolvedCount = &totalSolved
	}

	if bestConceptIdx >= 0 {
		bestEntry := &snap.Nodes[bestConceptIdx]
		bestNode := &nodes[bestConceptIdx]
		out.RecommendedConceptKey = bestEntry.Concept.Key
		eff := 0.0
		if bestNode.EffectiveMastery != nil {
			eff = *bestNode.EffectiveMastery
		}
		if rec := pickNextBestQuestionInBranch(snap, bestEntry, prog, eff); rec != nil {
			out.RecommendedQuestion = rec
		}
	}
	return out
}

// pickNextBestQuestionInBranch 基于最近发展区（ZPD）评分从概念分支挑选当前最适合的下一道未通过题目
func pickNextBestQuestionInBranch(snap *TopologySnapshot, entry *ConceptSnapshotEntry, prog *UserProgressEntry, userEffMastery float64) *RecommendedMapQuestion {
	if len(entry.OrderedBranchDense) == 0 {
		return nil
	}
	targetDiff := clampFloat(userEffMastery+0.22, 0.20, 0.88)
	preferPure := userEffMastery < 0.42

	bestDense := -1
	bestScore := -1e9
	for _, dIdx := range entry.OrderedBranchDense {
		if prog != nil && hasBit(prog.SolvedBits, dIdx) {
			continue
		}
		cq := snap.Questions[dIdx]
		dist := cq.CalibratedDifficulty - targetDiff
		zpdScore := math.Exp(-(dist * dist) / 0.08)
		purityBonus := cq.Purity * 0.25
		if preferPure {
			purityBonus = cq.Purity * 0.55
			if cq.Stage == 1 {
				purityBonus += 0.30
			}
		}
		prereqReady := 0.20
		if prog != nil && len(cq.RequiresConceptIDs) > 0 {
			readyCnt := 0
			for _, reqID := range cq.RequiresConceptIDs {
				if st, ok := prog.SkillStates[reqID]; ok && st.Mastery >= 0.40 {
					readyCnt++
				}
			}
			prereqReady = 0.20 * float64(readyCnt) / float64(len(cq.RequiresConceptIDs))
		}
		totalScore := 0.60*zpdScore + purityBonus + prereqReady - float64(cq.ID)*1e-7
		if totalScore > bestScore {
			bestScore = totalScore
			bestDense = dIdx
		}
	}
	if bestDense < 0 {
		return nil
	}
	cq := snap.Questions[bestDense]
	reason := fmt.Sprintf("「%s」推荐切入题（%s），难度与当前阶段精准匹配", entry.Concept.Name, cq.StageLabel)
	switch {
	case cq.Stage == 1 && cq.Purity >= 0.99:
		reason = fmt.Sprintf("「%s」纯净破冰模板题，无额外前置干扰，适合快速建立代码直觉", entry.Concept.Name)
	case userEffMastery >= 0.45 && cq.Stage == 2:
		reason = fmt.Sprintf("已具备基础模板能力，推荐通过「%s」核心变式题强化条件转化", entry.Concept.Name)
	case userEffMastery >= 0.70 && cq.Stage == 3:
		reason = fmt.Sprintf("冲击「%s」完全精通，检验综合建模与边界掌控力", entry.Concept.Name)
	}
	return &RecommendedMapQuestion{
		ID:          cq.ID,
		QuestionID:  cq.QuestionID,
		Title:       cq.Title,
		Difficulty:  cq.Difficulty,
		Stage:       cq.Stage,
		StageLabel:  cq.StageLabel,
		ConceptKey:  entry.Concept.Key,
		ConceptName: entry.Concept.Name,
		Reason:      reason,
	}
}

func containsUint(slice []uint, target uint) bool {
	for _, v := range slice {
		if v == target {
			return true
		}
	}
	return false
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func parseFlexibleTimestamp(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	if len(raw) >= 19 {
		if t, err := time.Parse("2006-01-02 15:04:05", raw[:19]); err == nil {
			return t
		}
	}
	return time.Time{}
}
