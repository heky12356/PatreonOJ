package learning

import (
	"gorm.io/gorm"
	"patreonoj/internal/models"
	"sort"
)

func (s *LearningService) QuestionLocation(id int) ([]MapNode, error) {
	var q models.Question
	if err := s.db.Where("id = ? AND status = ?", id, "published").First(&q).Error; err != nil {
		return nil, err
	}
	var concepts []models.KnowledgeConcept
	sub := models.PracticeLinks(s.db).Select("concept_id").Where("question_id=?", id)
	if err := s.db.Where("id IN (?)", sub).Order("sort_order,id").Find(&concepts).Error; err != nil {
		return nil, err
	}
	out := []MapNode{}
	for _, c := range concepts {
		out = append(out, MapNode{KnowledgeConcept: c})
	}
	return out, nil
}

func (s *LearningService) MapBranch(key string, page, size int) (map[string]interface{}, error) {
	m, err := s.GlobalMap()
	if err != nil {
		return nil, err
	}
	var root uint
	for _, n := range m.Nodes {
		if n.Key == key {
			root = n.ID
		}
	}
	if root == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	selected := map[uint]bool{root: true}
	for change := true; change; {
		change = false
		for _, e := range m.Edges {
			if selected[e.ToConceptID] && !selected[e.FromConceptID] {
				selected[e.FromConceptID] = true
				change = true
			}
		}
	}
	nodes := []MapNode{}
	for _, n := range m.Nodes {
		if selected[n.ID] {
			nodes = append(nodes, n)
		}
	}
	page = max(1, page)
	size = min(120, max(1, size))
	start := min(len(nodes), (page-1)*size)
	end := min(len(nodes), start+size)
	return map[string]interface{}{"nodes": nodes[start:end], "total": len(nodes), "page": page, "page_size": size, "truncated": end < len(nodes), "display_direction": m.DisplayDirection}, nil
}

type MapNode struct {
	models.KnowledgeConcept
	Aliases       []string `json:"aliases,omitempty"`
	SolvedCount   *int     `json:"solved_count,omitempty"`
	QuestionCount int      `json:"question_count"`
}
type GlobalMap struct {
	Nodes            []MapNode                     `json:"nodes"`
	Edges            []models.KnowledgeConceptEdge `json:"edges"`
	SolvedCount      *int                          `json:"solved_count,omitempty"`
	TotalQuestions   int                           `json:"total_questions"`
	DisplayDirection string                        `json:"display_direction"`
}

func (s *LearningService) directory() (*GlobalMap, error) {
	out := &GlobalMap{Nodes: []MapNode{}, Edges: []models.KnowledgeConceptEdge{}, DisplayDirection: "parent_to_child"}
	var cs []models.KnowledgeConcept
	if err := s.db.Where("review_status = ?", "approved").Order("sort_order, id").Find(&cs).Error; err != nil {
		return nil, err
	}
	valid := map[uint]bool{}
	for _, c := range cs {
		valid[c.ID] = true
	}
	var edges []models.KnowledgeConceptEdge
	if err := s.db.Where("edge_type = ? AND source = ? AND review_status = ?", "BROADER", "manual", "approved").Find(&edges).Error; err != nil {
		return nil, err
	}

	for _, e := range edges {
		if valid[e.FromConceptID] && valid[e.ToConceptID] {
			out.Edges = append(out.Edges, e)

		}
	}
	for _, c := range cs {
		out.Nodes = append(out.Nodes, MapNode{KnowledgeConcept: c})
	}
	return out, nil
}
func (s *LearningService) GlobalMap() (*GlobalMap, error) { return s.UserMap("") }
func (s *LearningService) UserMap(user string) (*GlobalMap, error) {
	out, err := s.directory()
	if err != nil {
		return nil, err
	}
	parents := map[uint][]uint{}
	for _, e := range out.Edges {
		parents[e.FromConceptID] = append(parents[e.FromConceptID], e.ToConceptID)
	}
	aliases := map[uint][]string{}
	var rows []models.KnowledgeConceptAlias
	if err := s.db.Order("name").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, a := range rows {
		aliases[a.ConceptID] = append(aliases[a.ConceptID], a.Name)
	}
	var links []models.QuestionConcept
	if err := models.PracticeLinks(s.db).Select("concept_id,question_id").Where("question_id IN (?)", s.db.Model(&models.Question{}).Select("id").Where("status = ?", "published")).Find(&links).Error; err != nil {
		return nil, err
	}
	solved := map[int]bool{}
	if user != "" {
		var ids []int
		if err := s.db.Model(&models.UserSolvedQuestion{}).Where("user_uuid=?", user).Pluck("question_id", &ids).Error; err != nil {
			return nil, err
		}
		for _, id := range ids {
			solved[id] = true
		}
	}
	count := func(set map[int]bool) *int {
		if user == "" {
			return nil
		}
		n := 0
		for id := range set {
			if solved[id] {
				n++
			}
		}
		return &n
	}
	sets := map[uint]map[int]bool{}
	all := map[int]bool{}
	for _, l := range links {

		queue := []uint{l.ConceptID}
		seen := map[uint]bool{}
		for len(queue) > 0 {
			n := queue[0]
			queue = queue[1:]
			if seen[n] {
				continue
			}
			seen[n] = true
			if sets[n] == nil {
				sets[n] = map[int]bool{}
			}
			sets[n][l.QuestionID] = true
			queue = append(queue, parents[n]...)
		}
		all[l.QuestionID] = true
	}
	for i, n := range out.Nodes {
		out.Nodes[i].Aliases = aliases[n.ID]
		out.Nodes[i].QuestionCount = len(sets[n.ID])
		out.Nodes[i].SolvedCount = count(sets[n.ID])
	}
	out.SolvedCount = count(all)
	out.TotalQuestions = len(all)
	return out, nil
}
func (s *LearningService) BranchQuestions(key string, page, size int) (map[string]interface{}, error) {
	return s.FilteredBranch(key, page, size, "", "", "")
}

type PracticeQuestion struct {
	ID         int    `json:"id"`
	QuestionID string `json:"question_id"`
	Title      string `json:"title"`
	Difficulty string `json:"difficulty"`
	Solved     *bool  `json:"solved,omitempty"`
}

func (s *LearningService) FilteredBranch(key string, page, size int, user, difficulty, status string) (map[string]interface{}, error) {
	m, err := s.directory()
	if err != nil {
		return nil, err
	}
	var root uint
	for _, n := range m.Nodes {
		if n.Key == key {
			root = n.ID
		}
	}
	descendants := map[uint]bool{}
	if root == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	if root != 0 {
		descendants[root] = true
	}
	for changed := true; changed; {
		changed = false
		for _, e := range m.Edges {
			if descendants[e.ToConceptID] && !descendants[e.FromConceptID] {
				descendants[e.FromConceptID] = true
				changed = true
			}
		}
	}
	ids := []uint{}
	for id := range descendants {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	sub := models.PracticeLinks(s.db).Select("question_id").Where("concept_id IN ?", ids)
	base := s.db.Model(&models.Question{}).Where("status='published' AND id IN (?)", sub)
	if difficulty != "" {
		base = base.Where("difficulty=?", difficulty)
	}
	solved := s.db.Model(&models.UserSolvedQuestion{}).Select("question_id").Where("user_uuid=?", user)
	switch status {
	case "solved":
		base = base.Where("id IN (?)", solved)
	case "unsolved":
		base = base.Where("id NOT IN (?)", solved)
	}
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, err
	}
	page = max(1, page)
	size = min(100, max(1, size))
	qs := []PracticeQuestion{}
	fields := "id,question_id,title,difficulty"
	if user != "" {
		base = base.Select(fields+", id IN (?) AS solved", solved)
	} else {
		base = base.Select(fields)
	}
	err = base.Order("id ASC").Offset((page - 1) * size).Limit(size).Scan(&qs).Error
	return map[string]interface{}{"items": qs, "total": total, "page": page, "page_size": size}, err
}
