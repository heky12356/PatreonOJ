package learning

import (
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"
	"patreonoj/internal/models"
	"patreonoj/internal/services/assessment"
)

// newUpgrade100xTestDB 创建包含完整知识目录、先修依赖种子与四维坐标表的独立内存数据库
func newUpgrade100xTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newLearningServiceTestDB(t)
	db.Callback().Create().Remove("fixture:catalog")
	db.Callback().Create().Remove("fixture:alignment")
	if err := db.AutoMigrate(&models.QuestionCoordinate{}); err != nil {
		t.Fatalf("迁移 QuestionCoordinate 失败: %v", err)
	}
	sqlDB, _ := db.DB()
	models.ClearMissingCoordTable(sqlDB)
	if err := models.InstallPracticeMap(db); err != nil {
		t.Fatalf("安装基础目录失败: %v", err)
	}
	if err := models.InstallPrerequisiteSeeds(db); err != nil {
		t.Fatalf("安装先修依赖种子失败: %v", err)
	}
	return db
}

func TestSnapshotZeroSQLOnWarmHitAndUnlockProgression(t *testing.T) {
	db := newUpgrade100xTestDB(t)
	svc := NewLearningService(db)
	assessSvc := assessment.NewAssessmentService(db)

	// 创建前缀和（先修）与二分答案（后继）两道题目
	qPre := models.Question{
		QuestionId: "LQ-PRE-1",
		Title:      "一维前缀和模板",
		Content:    "给定长度为 n (n <= 10^5) 的区间，求连续子数组之和。",
		Difficulty: "简单",
		Tags:       "前缀和",
		Status:     "published",
	}
	qBin := models.Question{
		QuestionId: "LQ-BIN-1",
		Title:      "分巧克力",
		Content:    "最小值最大化问题，n <= 10^5。",
		Difficulty: "中等",
		Tags:       "二分答案",
		Status:     "published",
	}
	if err := db.Create(&qPre).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&qBin).Error; err != nil {
		t.Fatal(err)
	}

	// 首次冷启动构建快照与用户位图
	m1, err := svc.UserMap("student-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(m1.PrerequisiteEdges) == 0 {
		t.Fatal("期望返回内置的先修依赖边集合")
	}

	// 验证热缓存命中时执行 0 条 SQL 查询
	var warmQueries int
	_ = db.Callback().Query().Before("gorm:query").Register("test:warm_zero_sql", func(tx *gorm.DB) {
		if !tx.DryRun {
			warmQueries++
		}
	})
	mWarm, err := svc.UserMap("student-1")
	if err != nil {
		t.Fatal(err)
	}
	if warmQueries != 0 {
		t.Fatalf("热缓存命中期望 0 条 SQL，实际执行了 %d 条", warmQueries)
	}
	_ = db.Callback().Query().Remove("test:warm_zero_sql")

	var binBefore *MapNode
	for i := range mWarm.Nodes {
		if mWarm.Nodes[i].Key == "binary-answer" {
			binBefore = &mWarm.Nodes[i]
			break
		}
	}
	if binBefore == nil {
		t.Fatal("未找到 binary-answer 概念节点")
	}
	if binBefore.Unlocked || binBefore.LearningStatus != "locked" {
		t.Fatalf("前置概念未完成前，二分答案应处于未解锁状态: unlocked=%v status=%s", binBefore.Unlocked, binBefore.LearningStatus)
	}

	// 学生完成前置概念题目后，状态世代自动递增并实时解锁后继路径
	// 同时满足 binary-answer 的另一先修链 binary-position
	qPos := models.Question{
		QuestionId: "LQ-POS-1",
		Title:      "有序数组查找",
		Difficulty: "简单",
		Tags:       "有序定位",
		Status:     "published",
	}
	if err := db.Create(&qPos).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, qp := range []models.Question{qPre, qPos} {
		if err := db.Create(&models.UserSolvedQuestion{UserUUID: "student-1", QuestionID: qp.Id, SolvedAt: now}).Error; err != nil {
			t.Fatal(err)
		}
		if err := assessSvc.RecordSubmission(models.Submission{
			ID:         "sub-" + qp.QuestionId,
			UserID:     "student-1",
			QuestionID: qp.Id,
			Verdict:    "AC",
			UpdatedAt:  now,
		}, true); err != nil {
			t.Fatal(err)
		}
	}

	mAfter, err := svc.UserMap("student-1")
	if err != nil {
		t.Fatal(err)
	}
	var binAfter *MapNode
	for i := range mAfter.Nodes {
		if mAfter.Nodes[i].Key == "binary-answer" {
			binAfter = &mAfter.Nodes[i]
			break
		}
	}
	if binAfter == nil || !binAfter.Unlocked || binAfter.LearningStatus != "recommended" {
		t.Fatalf("前置概念完成后，二分答案应自动解锁并进入推荐主线: %+v", binAfter)
	}
}

func TestUntaggedNewProblemAutoEntersGraphViaSolutionASTAndRoutesQuestionToQuestion(t *testing.T) {
	db := newUpgrade100xTestDB(t)
	svc := NewLearningService(db)

	// 老题库已有：1 道前缀和模板题、1 道二分答案简单模板题、1 道二分答案同层变式题、1 道二分答案+最短路融合困难题
	qPrefix := models.Question{QuestionId: "OLD-PRE", Title: "区间和模板", Difficulty: "简单", Tags: "前缀和", Status: "published"}
	qBinEasy := models.Question{QuestionId: "OLD-BIN-1", Title: "砍树基础模板", Content: "求最大值最小，n <= 10^5", Difficulty: "简单", Tags: "二分答案", Status: "published"}
	qBinVar := models.Question{QuestionId: "OLD-BIN-2", Title: "跳石头变式", Content: "区间连续段最小值最大，n <= 10^5", Difficulty: "中等", Tags: "二分答案", Status: "published"}
	qBridge := models.Question{QuestionId: "OLD-BRIDGE", Title: "通往奥格瑞玛的道路", Content: "有向图边权与点权二分判定最短路，n <= 10^5", Difficulty: "困难", Tags: "二分答案,Dijkstra", Status: "published"}
	for _, q := range []*models.Question{&qPrefix, &qBinEasy, &qBinVar, &qBridge} {
		if err := db.Create(q).Error; err != nil {
			t.Fatal(err)
		}
	}

	// 新导入一道没有任何算法标签（只有赛事年份标签）的蓝桥杯裸题，但附带了 C++ 参考标程！
	qNew := models.Question{
		QuestionId: "LQ-2024-NEW",
		Title:      "星际补给站",
		Content:    "给定 n (n <= 2*10^5) 个连续基地，求满足区间条件的最大化最小补给半径。",
		Difficulty: "中等",
		Tags:       "蓝桥杯,2024,省赛,C++B组",
		Status:     "published",
	}
	if err := db.Create(&qNew).Error; err != nil {
		t.Fatal(err)
	}
	cppSolution := `
#include <bits/stdc++.h>
using namespace std;
int n, k;
long long a[200005], pre[200005];
bool check(long long mid) {
    int cnt = 0;
    for (int i = 1; i <= n; i++) {
        if (pre[i] - pre[i-1] >= mid) cnt++;
    }
    return cnt >= k;
}
int main() {
    for (int i = 1; i <= n; i++) pre[i] = pre[i-1] + a[i];
    long long l = 0, r = 1e14;
    while (l < r) {
        long long mid = (l + r + 1) >> 1;
        if (check(mid)) l = mid;
        else r = mid - 1;
    }
    cout << l << "\n";
    return 0;
}
`
	ref := models.QuestionReference{
		QuestionID:   qNew.Id,
		SolutionCode: cppSolution,
		SolutionLang: "cpp",
		Revision:     1,
	}
	if err := db.Create(&ref).Error; err != nil {
		t.Fatal(err)
	}
	coord, err := models.SyncQuestionCoordinate(db, qNew, &ref)
	if err != nil {
		t.Fatal(err)
	}
	if coord == nil || coord.ReviewNeeded {
		t.Fatalf("带标程的新题应高置信度自动入图且无需人工复核: %+v", coord)
	}

	// 验证新题已自动进入「二分答案」分支题单，且排在第 1 阶破冰模板题之后、第 3 阶困难综合题之前！
	branch, err := svc.FilteredBranchWithStage("binary-answer", 1, 20, "", "", "all", 0)
	if err != nil {
		t.Fatal(err)
	}
	items := branch["items"].([]PracticeQuestion)
	if len(items) != 4 {
		t.Fatalf("期望二分答案分支包含 4 道题（含无算法标签的新题），实际 %d 道: %+v", len(items), items)
	}
	if items[0].QuestionID != "OLD-BIN-1" || items[0].Stage != 1 {
		t.Fatalf("三阶排序错误：首题应为第 1 阶纯净破冰模板题，实际为 %+v", items[0])
	}
	if items[len(items)-1].QuestionID != "OLD-BRIDGE" || items[len(items)-1].Stage != 3 {
		t.Fatalf("三阶排序错误：末题应为第 3 阶综合实战题，实际为 %+v", items[len(items)-1])
	}

	// 验证这题入库瞬间即可生成完整的「题目 → 题目」三维引导链（前置垫脚石 + 孪生变式 + 进阶融合题）
	nav, err := svc.QuestionNavigation("LQ-2024-NEW", "", 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(nav.SteppingStones) == 0 {
		t.Fatalf("期望新题自动路由出前置垫脚石题，实际为空: %+v", nav)
	}
	if len(nav.SimilarVariants) == 0 {
		t.Fatalf("期望新题自动路由出同级相似变式题，实际为空: %+v", nav)
	}
	if len(nav.NextChallenges) == 0 {
		t.Fatalf("期望新题自动路由出下一步进阶/融合挑战题，实际为空: %+v", nav)
	}
}

func TestUnmappedTagsRadarResolveAndPrerequisiteCycleCheck(t *testing.T) {
	db := newUpgrade100xTestDB(t)
	svc := NewLearningService(db)

	q1 := models.Question{QuestionId: "T1", Title: "巴什博弈", Tags: "蓝桥杯,2023,博弈论,SG函数", Status: "published"}
	q2 := models.Question{QuestionId: "T2", Title: "尼姆游戏", Tags: "博弈论,异或", Status: "published"}
	if err := db.Create(&q1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&q2).Error; err != nil {
		t.Fatal(err)
	}

	radar, err := svc.UnmappedTags()
	if err != nil {
		t.Fatal(err)
	}
	if radar.Total == 0 || radar.Items[0].Normalized != "博弈论" || radar.Items[0].IsMetaTag {
		t.Fatalf("高频未归类算法标签“博弈论”应排在赛事元标签之前: %+v", radar.Items)
	}

	// 一键将“博弈论”晋升为新知识节点，并将“SG函数”合并为其别名
	var mathDomain models.KnowledgeConcept
	if err := db.Where("`key` = ?", "math").First(&mathDomain).Error; err != nil {
		t.Fatal(err)
	}
	resPromote, err := svc.ResolveUnmappedTags(ResolveUnmappedTagsInput{
		Items: []ResolveUnmappedTagAction{
			{Tag: "博弈论", Action: "promote", Kind: "skill", ParentIDs: []uint{mathDomain.ID}},
		},
	})
	if err != nil || resPromote.AffectedQuestions != 2 {
		t.Fatalf("晋升新概念并回填题目失败: %+v %v", resPromote, err)
	}

	var gameConcept models.KnowledgeConcept
	if err := db.Where("name = ?", "博弈论").First(&gameConcept).Error; err != nil {
		t.Fatal(err)
	}
	resAlias, err := svc.ResolveUnmappedTags(ResolveUnmappedTagsInput{
		Items: []ResolveUnmappedTagAction{
			{Tag: "SG函数", Action: "alias", TargetConceptID: gameConcept.ID},
		},
	})
	if err != nil || resAlias.ResolvedTags != 1 {
		t.Fatalf("合并同义别名失败: %+v %v", resAlias, err)
	}

	// 验证 SaveConcept 的 prerequisite_ids 环检测保护
	var gcdConcept models.KnowledgeConcept
	if err := db.Where("`key` = ?", "gcd").First(&gcdConcept).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SaveConcept(gameConcept.ID, ConceptInput{
		Name:            gameConcept.Name,
		PrerequisiteIDs: models.IDSelection{gcdConcept.ID},
	}); err != nil {
		t.Fatalf("保存合法先修关系失败: %v", err)
	}
	if _, err := svc.SaveConcept(gcdConcept.ID, ConceptInput{
		Name:            gcdConcept.Name,
		PrerequisiteIDs: models.IDSelection{gameConcept.ID},
	}); !errors.Is(err, ErrConceptInput) {
		t.Fatalf("期望拒绝反向先修闭环，实际返回: %v", err)
	}
}

func TestNavigationStrictCrossTabExclusionAndSiblingRouting(t *testing.T) {
	db := newUpgrade100xTestDB(t)
	svc := NewLearningService(db)

	// 构造同时拥有「递归」与「DFS」主概念的两道同难度同阶梯兄弟题，
	// 复现旧版顺着 递归->DFS 与重叠难度阈值把同一道兄弟题同时塞入三个页签的缺陷
	qCur := models.Question{
		QuestionId: "LQ1833",
		Title:      "组合型搜索甲",
		Content:    "给定 n 个节点进行搜索方案统计。",
		Difficulty: "中等",
		Tags:       "递归,DFS",
		Status:     "published",
	}
	qSibling := models.Question{
		QuestionId: "LQ1834",
		Title:      "组合型搜索乙",
		Content:    "给定 n 个节点进行搜索路径统计。",
		Difficulty: "中等",
		Tags:       "递归,DFS",
		Status:     "published",
	}
	if err := db.Create(&qCur).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&qSibling).Error; err != nil {
		t.Fatal(err)
	}

	nav, err := svc.QuestionNavigation("LQ1833", "", 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(nav.SimilarVariants) != 1 || nav.SimilarVariants[0].QuestionID != "LQ1834" {
		t.Fatalf("期望同难度同阶梯兄弟题唯一归入相似变式，实际 similar_variants=%+v", nav.SimilarVariants)
	}
	if len(nav.SteppingStones) != 0 {
		t.Fatalf("同难度同阶梯兄弟题绝不可出现在前置垫脚石中，实际 stepping_stones=%+v", nav.SteppingStones)
	}
	if len(nav.NextChallenges) != 0 {
		t.Fatalf("同难度同阶梯兄弟题绝不可出现在进阶挑战中，实际 next_challenges=%+v", nav.NextChallenges)
	}

	// 额外校验跨三栏全局互斥不变量
	seen := map[int]string{}
	for _, it := range nav.SteppingStones {
		seen[it.ID] = "stepping_stones"
	}
	for _, it := range nav.SimilarVariants {
		if prev, dup := seen[it.ID]; dup {
			t.Fatalf("题目 %s 同时出现在 %s 与 similar_variants", it.QuestionID, prev)
		}
		seen[it.ID] = "similar_variants"
	}
	for _, it := range nav.NextChallenges {
		if prev, dup := seen[it.ID]; dup {
			t.Fatalf("题目 %s 同时出现在 %s 与 next_challenges", it.QuestionID, prev)
		}
		seen[it.ID] = "next_challenges"
	}
}

func TestLanqiaoPhraseTagsAndSolutionASTExtractionAndMetaFilter(t *testing.T) {
	db := newUpgrade100xTestDB(t)
	if err := models.InstallExtendedCatalogV2(db); err != nil {
		t.Fatalf("增量升级蓝桥杯知识目录 v2 失败: %v", err)
	}
	svc := NewLearningService(db)

	// 1. 青蛙跳杯子：短语标签 "BFS 状态搜索" + queue + unordered_map 距离表
	qFrog := models.Question{
		QuestionId: "LQ1878",
		Title:      "青蛙跳杯子",
		Difficulty: "中等",
		Tags:       "蓝桥杯,第七届,C++B组,BFS 状态搜索",
		Status:     "published",
	}
	// 2. 分考场：短语标签 "DSATUR 精确图着色" + static void dfsColor(...)
	qExam := models.Question{
		QuestionId: "LQ1874",
		Title:      "分考场",
		Difficulty: "困难",
		Tags:       "蓝桥杯,JavaA组,DSATUR 精确图着色",
		Status:     "published",
	}
	// 3. 正则问题：短语标签 "递归下降解析正则表达式" + parseExpr/parseTerm 互递归
	qRegex := models.Question{
		QuestionId: "LQ1887",
		Title:      "正则问题",
		Difficulty: "中等",
		Tags:       "Python研究生组,递归下降解析正则表达式",
		Status:     "published",
	}
	// 4. 复合标签 "最短路与二分"
	qCompound := models.Question{
		QuestionId: "LQ9001",
		Title:      "通信链路规划",
		Difficulty: "困难",
		Tags:       "最短路与二分",
		Status:     "published",
	}
	// 5. 典型日期模拟兜底题（模拟旧导入残留 manual_concepts=true 且无 manual 概念记录）
	qDate := models.Question{
		QuestionId:     "LQ1883",
		Title:          "日期问题",
		Difficulty:     "简单",
		Tags:           "蓝桥杯,第八届",
		ManualConcepts: true,
		Status:         "published",
	}
	for _, q := range []*models.Question{&qFrog, &qExam, &qRegex, &qCompound, &qDate} {
		if err := db.Create(q).Error; err != nil {
			t.Fatal(err)
		}
	}

	refs := []models.QuestionReference{
		{
			QuestionID:   qFrog.Id,
			SolutionLang: "cpp",
			SolutionCode: `
#include <bits/stdc++.h>
using namespace std;
int main() {
    queue<string> q;
    unordered_map<string, int> dist;
    q.push("start");
    dist["start"] = 0;
    while (!q.empty()) {
        string cur = q.front();
        q.pop();
        if (!dist.count(cur)) dist[cur] = 1;
    }
    return 0;
}`,
		},
		{
			QuestionID:   qExam.Id,
			SolutionLang: "cpp",
			SolutionCode: `
#include <bits/stdc++.h>
using namespace std;
static void dfsColor(int colored, int maxColor) {
    if (colored == 0) return;
    dfsColor(colored - 1, maxColor);
}
int main() { dfsColor(3, 1); return 0; }`,
		},
		{
			QuestionID:   qRegex.Id,
			SolutionLang: "cpp",
			SolutionCode: `
#include <bits/stdc++.h>
using namespace std;
int parseTerm();
int parseExpr() {
    int a = parseTerm();
    return a;
}
int parseTerm() {
    return parseExpr();
}
int main() { cout << parseExpr(); return 0; }`,
		},
		{
			QuestionID:   qDate.Id,
			SolutionLang: "cpp",
			SolutionCode: `
#include <bits/stdc++.h>
using namespace std;
int md[13] = {0, 31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31};
bool isLeap(int y) { return (y % 400 == 0) || (y % 4 == 0 && y % 100 != 0); }
int main() { return isLeap(2020); }`,
		},
	}
	for _, r := range refs {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}

	// 触发全库坐标重算，验证所有 5 道蓝桥杯典型题均自动提取准确概念且 ReviewNeeded == false
	summary, err := svc.RebuildCoordinates()
	if err != nil {
		t.Fatalf("全库四维坐标重算失败: %v", err)
	}
	if summary.ReviewNeededQuestions != 0 {
		t.Fatalf("期望 5 道蓝桥杯样题全部自动入图无待人工审核项，实际 summary=%+v", summary)
	}

	// 验证旧导入残留 manual_concepts=true 的日期题已安全恢复为自动模式并归入「模拟」
	var reloadedDate models.Question
	if err := db.First(&reloadedDate, qDate.Id).Error; err != nil {
		t.Fatal(err)
	}
	if reloadedDate.ManualConcepts {
		t.Fatal("旧导入残留且无人工概念记录的题目，在全库重算后应恢复 manual_concepts=false")
	}

	// 验证收件箱准确返回各题识别的概念、review_needed=false 与 is_manual 状态
	inbox, err := svc.CoordinateInbox(1, 20, "all", "")
	if err != nil {
		t.Fatalf("查询四维坐标收件箱失败: %v", err)
	}
	conceptKeysByQID := map[string]map[string]bool{}
	for _, item := range inbox.Items {
		if item.ReviewNeeded {
			t.Fatalf("题目 %s 期望自动入图（review_needed=false），实际仍为待人工指定: %+v", item.QuestionID, item)
		}
		if item.IsManual {
			t.Fatalf("自动入图题目 %s 不应标记为 is_manual=true", item.QuestionID)
		}
		set := map[string]bool{}
		for _, c := range item.Concepts {
			set[c.Name] = true
		}
		conceptKeysByQID[item.QuestionID] = set
	}
	if !conceptKeysByQID["LQ1878"]["BFS"] {
		t.Fatalf("青蛙跳杯子应识别出 BFS，实际概念: %+v", conceptKeysByQID["LQ1878"])
	}
	if !conceptKeysByQID["LQ1874"]["DFS"] {
		t.Fatalf("分考场应识别出 DFS，实际概念: %+v", conceptKeysByQID["LQ1874"])
	}
	if !conceptKeysByQID["LQ1887"]["递归"] {
		t.Fatalf("正则问题应识别出 递归，实际概念: %+v", conceptKeysByQID["LQ1887"])
	}
	if !conceptKeysByQID["LQ9001"]["最短路径"] || !conceptKeysByQID["LQ9001"]["二分查找"] {
		t.Fatalf("复合标签“最短路与二分”应同时识别最短路径与二分查找，实际概念: %+v", conceptKeysByQID["LQ9001"])
	}
	if !conceptKeysByQID["LQ1883"]["模拟"] {
		t.Fatalf("日期问题应自动兜底识别出 模拟，实际概念: %+v", conceptKeysByQID["LQ1883"])
	}

	// 验证未归类标签雷达将 C++B组 / JavaA组 / Python研究生组 / 第七届 全部识别为赛事元标签
	radar, err := svc.UnmappedTags()
	if err != nil {
		t.Fatalf("扫描未归类标签雷达失败: %v", err)
	}
	metaCheck := map[string]bool{
		"c++b组":      false,
		"javaa组":     false,
		"python研究生组": false,
		"第七届":        false,
	}
	for _, it := range radar.Items {
		if _, ok := metaCheck[it.Normalized]; ok {
			if !it.IsMetaTag {
				t.Fatalf("赛事组别标签 %q 应标记为 is_meta_tag=true", it.Tag)
			}
			metaCheck[it.Normalized] = true
		}
	}
	for k, found := range metaCheck {
		if !found {
			t.Fatalf("未在标签雷达中找到预期的赛事元标签 %q", k)
		}
	}
}
