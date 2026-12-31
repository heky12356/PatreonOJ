# 概念、学习证据与图投影

## 知识地图的启动与维护

按部署指南配置 MySQL 和对象存储，执行 `bash deploy/compose.sh up -d --build` 启动。首次升级前保留旧镜像、配置和 MySQL 一致性备份，在独立数据库副本启动新版 API 演练。核对题目主键、题面、用例对象键、提交、用户和通过记录。首次事务以 `practice-map-v2` 为标记，按名称与别名复用已有 ID 和 key，建立基础目录并依据线上实际标签归类。重启不重置目录。地图不回放历史能力，不读逐题建议清单。出现别名歧义会回滚，需要先核对冲突节点。

在后台「知识目录」新增节点、调整上级和排序，允许多父，移除一个上级不会删除其他路径。知识分类与题目通过 `question_concept` 多对多关联。录题可同时选择 BFS 和 DFS，两个分支均包含该题，上级「图遍历」按题目主键去重。普通标签保存在 `question.tags`，如「蓝桥杯、省赛」。自动模式仅匹配目录中已审核的完整名称或别名，忽略大小写，不再从未知标签创建节点。只取已发布题、有效节点、已通过的 manual / tag / auto_tag 练习或考查关联。分析任务与模型服务默认不运行，私有题解单独保存。

题库 `GET /question/?concept=graph&tag=蓝桥杯` 同时筛选图论分支和普通标签。分类用稳定 key，包含下级；标签按完整词匹配。响应的 `concept_ids` 按本页题目主键列出直接分类。旧版用 `tag` 查询知识点的调用方请改传 `concept`。

历史误分类由管理员在「知识目录」选择独立知识点，点击「仅保留为普通标签」。`PUT /learning/concepts/:id` 传原名称和 `tag_only: true`，撤销自动关联，保留题目标签、节点 ID 和学习历史。存在目录关系或人工指定时需先调整。以原名新增可恢复节点，再保存对应题目以重新匹配。升级不批量改动已有节点。

题目保存省略 `concept_ids` 延续原模式，传 ID 数组切换为人工指定，空数组保持未归类，传 `auto_concepts: true` 恢复按标签归类。管理端可从 `GET /question/:id/concepts` 回填。目录更新 `parent_ids` 表示完整上级集合，不传则保留。学生访问 `/graph?concept=<key>` 查看分支题单，登录后只按会话和 `user_solved_question` 去重统计。对比公开题数与 `GET /learning/map` 的 `total_questions`，差额在后台「仅看未归类题目」核对，注意区分草稿。

回退时用旧镜像和原配置重建 api、web，保留数据库新增列、目录、对象存储和判题记录。不要清空卷或用旧库整体覆盖上线后的提交。如需恢复关联，先将快照还原到临时库，按题目主键和概念 ID 核对差异后单独处理。

## 模型与关系方向

| 表 | 职责 |
| --- | --- |
| `knowledge_concept` | 稳定数字 ID、不可变 key、首选名称、定义、审核状态 |
| `knowledge_concept_alias` | 规范化别名到概念 ID 的唯一映射 |
| `knowledge_concept_edge` | 概念关系、来源、置信度、审核状态 |
| `question_concept` | 题目与概念的角色、权重、来源、置信度、审核状态 |
| `learning_evidence` | 以提交 ID 去重的判题事件，包含结果、首次解题、时间和执行耗时 |
| `user_skill_state` | 用户与概念 ID 对应的能力投影及尝试、WA、唯一解题计数 |
| `knowledge_outboxes` | 与 SQL 修改同事务提交的待投影事件 |

`PREREQUISITE` 从先修概念指向后续概念，只有 `source=manual, review_status=approved` 才生效，拒绝自环和先修环；人工可将已有关系改为 `rejected` 撤回。`BROADER` 从具体概念指向上位概念；`PART_OF` 从部分指向整体，已审核关系也检查同类环。`RELATED` 无向，按概念 ID 大小只保存一条。查询正向推导后续练习、反向推导前置练习，不再存储配对的 `NEXT_LEVEL`。


题目创建、保存、导入和删除通过模型钩子同步标签产生的对齐。人工对齐不因标签或正文编辑被覆盖。底层批量 SQL 或跳过 GORM 钩子的写入，必须显式调用 `models.SyncQuestionConcepts` 并在同一事务写入 outbox。

## 学习证据

判题结果、唯一解题记录和学习事件在同一个 SQL 事务内提交。只有 `user_solved_question` 真正插入新行时，AC 才增加能力值；重复 AC 仅记录尝试和执行耗时。相同提交 ID 的任务重试不会重复形成证据。WA 记录错误尝试并降低已有能力值；编译错误记录尝试，不改变能力值。系统异常不作为能力下降依据。

能力值目前仍是可解释的启发式指标，尚未做教学或心理测量校准：首次 AC 增益为 `0.2 × 难度系数 × 对齐权重 × (1 - 当前值)`，WA 乘以 `1 - 0.05 × 对齐权重`；值约束在 `[0,1]`。只有 `practice/assesses` 且已审核的对齐参与能力计算，`requires` 不视作已考查知识。难度系数为简单 0.5、中等 0.8、困难 1.2，未知 0.6。置信度展示的是内容对齐或关系的可信程度，尚未作为统计概率使用。

`runtime_ms` 是程序执行时间，`occurred_at` 是判题完成时间；二者均不表示用户实际学习用时。当前没有可靠的学习用时采集，因此不虚构该证据。

## 升级与历史数据

API 启动先执行表迁移，再运行一次 `assessment.MigrateKnowledge`。迁移标记为 `concept-evidence-v1`，与数据转换同事务提交；失败回滚，重启可重试。

迁移从现有题目标签回填概念，按完成时间和提交 ID 回放历史终态提交，并按用户和题目对历史 AC 去重。只有解题记录而没有 AC 提交的旧数据生成带 `legacy-solve:` 前缀的事件。已删除题目的孤立历史记录跳过。旧 `user_skill_mastery` 保留供核查，新的能力画像不复制其中可能因重复 AC 膨胀的分数。历史概念对齐只能按迁移时的题目标签还原，无法恢复过去未保存的标签版本。

`source=auto` 的旧题目边是派生数据，迁移时删除；之后不再物化题目两两自动关系。保留 `manual/legacy` 原记录供核查。旧单题接口读取未经人工审核的 `PREREQUISITE/NEXT_LEVEL` 时降为 `RELATED`，人工审核的旧配对边在读取时合并为单向 `PREREQUISITE`。旧边不会自动变成审核通过的概念先修边。

已有 concept-evidence-v1 标记的实例会跳过历史回放。升级地图只增加目录和题目关联，不重算已有能力状态。

## 接口

以下为 API 原始路由；前端通过 `/api` 代理访问。

| 方法与路径 | 用途 | 权限 |
| --- | --- | --- |
| `GET /learning/map` | 目录和图谱共用的节点、上下级关系、去重题量及登录用户的通过数 | 公开，游客无个人进度 |
| `GET /learning/map/concepts/:key/questions` | 当前节点与下级的合并题单，支持 `page`、`page_size`、`difficulty` 和 `status` | 公开，`solved` 和 `unsolved` 需登录 |
| `GET /learning/questions/:id/knowledge` | 题目描述旁的直接知识点，按题目主键查询 | 仅已发布题目，未归类返回空数组 |
| `GET /learning/concepts?q=&page=1&page_size=120` | 搜索名称和别名、分页目录及已发布题数 | 公开 |
| `GET /learning/concepts/:id?q=&page=1&page_size=20` | 定义、别名、直接关系、覆盖题目和当前会话用户能力 | 公开；匿名不返回个人状态 |
| `POST /learning/concepts` | 创建唯一名称的概念 | admin |
| `PUT /learning/concepts/:id` | 改名、编辑定义、追加别名、排序和调整上级 | admin |
| `POST /learning/concept-edges` | 新建或更新关系及审核状态 | admin |
| `PUT /learning/concepts/:id/questions` | 人工维护题目对齐 | admin |

概念详情不进入公共响应缓存，并返回 `Cache-Control: no-store`。目录和练习均分页；直接关系最多返回 120 条，并提供截断标记。旧的标签图谱与单题图谱继续使用原有缓存和查询预算。

概念维护请求：

```json
{"name":"动态规划","definition":"通过状态转移复用子问题的解。","aliases":["dp"]}
```

审核先修关系请求（ID 需使用目录中的真实值）：

```json
{"from_concept_id":1,"to_concept_id":2,"edge_type":"PREREQUISITE","source":"manual","confidence":0.95,"review_status":"approved"}
```

人工对齐请求（`question_id` 是数据库题目主键）：

```json
{"question_id":123,"role":"assesses","weight":0.8,"confidence":1}
```

管理员在后台「知识目录」维护分类，在题目编辑页调整归类。

## 可选 Neo4j 投影

Neo4j 默认继续关闭。启用时，API 写事务仅写 MySQL 和 outbox，后台每 5 秒消费最多 500 个已提交事件，以一次 Neo4j 事务重建当前公开课程快照。投影节点带 `OJKnowledgeProjection` 标签，包含 `OJConcept/OJQuestion`，保留关系来源、审核与置信度；个人学习证据留在 SQL。

多个投影进程通过 SQL 锁行串行发布。发布失败回滚 SQL 消费事务，事件保留待重试；Neo4j 已成功而 SQL 确认失败时可以安全重放。确认时仅删除实际消费的事件 ID，不使用自增高水位，以免丢失较早分配 ID、较晚提交的事件。启用或重启 API 会追加一次刷新事件。关闭 Neo4j 时事件留队，之后启用再消费。

当前采用全量快照适配现有规模，尚未实现大规模增量投影。旧 `Question` 图模型不作为新的 Web 事实源。Neo4j 离线不会阻止 SQL 判题和概念查询；本次测试验证了发布失败、重试和 SQL 回滚行为，没有连接真实 Neo4j 服务验证 Cypher 或开展 MySQL 并发压测。

## 验证

`go test ./...` 覆盖重复 AC、任务重试、WA 后 AC、事务回滚、迁移幂等、别名和改名、精确概念匹配、关系审核与环检测、维护权限和 outbox 失败重放。前端使用 `npm test`、改动文件的 ESLint 和 `npm run build`，另以模拟数据检查桌面与手机页面交互。
