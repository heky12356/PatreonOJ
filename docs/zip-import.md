# 后台导入 ZIP 题包（`problem-v2` 与异步导入手册）

在「后台 → 导入题包」可下载示例压缩包，或从「题目管理」入口进入。管理员可上传标准 ZIP 题包，支持 `problem-v2` 新规范并完全向下兼容旧版 `problem-v1`。

---

## 一、目录约定（`problem-v2`）

单题可直接压缩下列文件；多题时每题放在独立子目录，可选再套一层总目录。所有文件名区分大小写，文本文件统一使用 UTF-8 编码（禁止包含 NUL 字节）。

```text
problem-pack-v2.zip
├── package.json                 # 【选填】整包默认标签与题目显式关系边 edges[]
└── P1001/
    ├── problem.json             # 【必填】题目元数据（v2 须声明 "format_version": 2）
    ├── statement.md             # 【必填】完整 Markdown 题面（可引用 assets/ 下插图）
    ├── editorial.md             # 【选填】管理员私有题解（不会随公开题面下发）
    ├── assets/                  # 【选填】题面插图（仅支持 .png/.jpg/.jpeg/.gif，单图 ≤ 8 MiB）
    │   └── fig1.png
    ├── samples/                 # 【必填】公开样例（至少 1 组 .in + .out/.ans，单文件 ≤ 64 KiB）
    │   ├── 01.in
    │   └── 01.out
    ├── tests/                   # 【必填】隐藏测试（至少 1 组 .in + .out/.ans，单文件默认 ≤ 64 MiB）
    │   ├── cases.json           # 【选填】测试点说明元数据（name / note / purpose）
    │   ├── 01.in
    │   └── 01.out
    └── solutions/               # 【选填】参考标程（.cpp/.cc/.py/.java/.go，单文件 ≤ 256 KiB）
        └── ac.cpp
```

### 容量与安全限制

| 限制项 | `problem-v1`（旧版兼容） | `problem-v2`（推荐，默认值可通过 `config.yaml` 中 `import.*` 调整） |
| :--- | :--- | :--- |
| ZIP 压缩包上限 | 32 MiB | 默认 256 MiB（`import.max_archive_mb`） |
| 解压后总大小上限 | 64 MiB | 默认 512 MiB（`import.max_expanded_mb`） |
| 压缩包总条目上限 | 1,000 | 4,000 |
| 单包题目数量 | 1 ～ 50 题 | 1 ～ 100 题 |
| `statement.md` / `editorial.md` 上限 | 65,535 字节 | 512 KiB |
| 单题样例 + 隐藏测试点数量 | 各至少 1 组，合计 ≤ 100 组 | 各至少 1 组，合计 ≤ 100 组 |
| 单个隐藏测试点文件上限 | ≤ 16 MiB | 默认 ≤ 64 MiB（`import.max_single_case_mb`） |
| 单题所有测试点输入输出总量 | 无额外上限（受整包限制） | 默认 ≤ 256 MiB（`import.max_problem_io_mb`） |
| 题面插图（`assets/`） | 不支持 | 单图 ≤ 8 MiB，宽高 `1..12000`，总像素 ≤ 4,000 万，禁止 SVG |
| 参考标程（`solutions/`） | 不支持 | 单文件 ≤ 256 KiB，仅限 `.cpp/.cc/.py/.java/.go` |

- `samples/` 与 `tests/` 中每个 `.in` 必须配对唯一非空的同名 `.out` 或 `.ans`（不能同时存在）。
- `problem-v2` 自动按样例在前、隐藏测试在后的顺序分配执行序号 `ordinal = 1..N`，自动将测试点文本中的 `\r\n` 规范化为 `\n`。
- 严禁在 ZIP 中放入路径穿越条目、软链接、加密条目或未识别文件。

---

## 二、`problem.json` 与扩展元数据说明

### 2.1 `problem.json`

```json
{
  "format_version": 2,
  "question_id": "P1001",
  "title": "两数之和",
  "difficulty": "简单",
  "time_limit": 2000,
  "memory_limit": 256,
  "concepts": ["输入输出", "基础"],
  "auto_concepts": true,
  "tags": ["入门", "练习"],
  "verify_solution": "solutions/ac.cpp",
  "source": {
    "contest": "基础训练题单",
    "year": 2026
  }
}
```

- `question_id` 与 `title` 必填。题号须匹配 `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`；标题 1～200 字符；难度为「简单」「中等」「困难」；时限 `1..600000` ms，内存 `1..8192` MB。
- **`auto_concepts`（知识分类模式）**：
  - `problem-v2` 默认 `auto_concepts: true`（自动归类模式）：合并 `concepts` 与 `tags` 写入 `question.tags`，保存时自动关联已审核知识概念，**未命中的词汇保留在普通标签中，不会因个别词不在知识目录而拒绝整包**。
  - 若显式设置为 `auto_concepts: false`（或 `problem-v1` 兼容包）：锁定为人工分类模式，严格要求 `concepts` 中每项均命中已审核知识概念，未命中时拒绝导入。
- **`verify_solution`**：选填，指定用于沙箱自检的标程相对路径（如 `"solutions/ac.cpp"`）；省略时自动选用 `solutions/` 目录下按文件名排序的首个支持语言源码。
- **`source`**：选填，允许附带题目来源溯源信息，解析器保留校验兼容而不报错。

### 2.2 `tests/cases.json`（选填）

```json
[
  { "name": "01", "note": "最小边界数据" },
  { "name": "02", "purpose": "极限规模性能测试" }
]
```

为隐藏测试点填充 `name` 与 `note`（若 `note` 为空则回退读取 `purpose`），便于后台测试数据管理查看每个测试点的构造意图。

### 2.3 `package.json`（选填，位于题包公共顶层）

```json
{
  "format_version": 2,
  "pack_id": "algorithm-basics-v2",
  "default_tags": ["基础训练"],
  "edges": [
    { "from": "P1001", "to": "P1002", "type": "PREREQUISITE" }
  ]
}
```

- `default_tags` 会自动合并到包内所有题目的 `tags` 中（自动去重）。
- `edges` 支持 `PREREQUISITE`、`NEXT_LEVEL`、`SIMILAR`、`RELATED`，导入完成后对两端题号均已入库的题目幂等写入已审核人工关系边。

### 2.4 题面插图受控代理

题面中可通过 Markdown 相对路径引用 `assets/` 下插图（如 `![示意图](assets/fig1.png)` 或 `./assets/fig1.png`）。导入器对插图内容计算 SHA-256 去重上传至对象存储私有路径 `problem-assets/<sha256前32位>.<ext>`，并在题目获得物理主键 `id` 后自动将题面链接重写为：

```text
/api/question/<id>/assets/<sha256前32位>.<ext>
```

通过 `GET /question/:id/assets/:name` 受控代理返回图片：
- **草稿题（`status = 'draft'`）**：仅管理员可读取，附带 `Cache-Control: private, no-store`；普通用户访问返回 `403`。
- **已发布题（`status = 'published'`）**：公开可读，附带 `ETag`、`Cache-Control: public, max-age=86400, immutable` 及 `Content-Security-Policy: default-src 'none'; sandbox` 安全头。

---

## 三、异步预览、导入任务与标程沙箱自检流程

所有导入接口均需管理员权限。下列路径通过 Web 代理访问时加上 `/api` 前缀。

后台对不超过 16 MiB 的文件直接使用步骤 1。大文件按以下流程并发上传，完成后直接进入步骤 2。导入页的“上传并发数”默认 4 路，可选 1～8 路，保存在当前浏览器。可在选择题包前或中断后继续上传前调整。进度条包含发送中的数据，确认片数只计算服务端已校验的分片。

| 方法与路径 | 参数与结果 |
| --- | --- |
| `POST /question/import/uploads` | JSON：`filename`、`size`（字节）、可选 `upload_id`（UUID，重试创建时复用）。返回上传编号、`chunk_size`、`received_parts`、`next_index`、`uploaded_bytes` 和 `size`。 |
| `PUT /question/import/uploads/:id/parts/:index` | 从 0 编号，可乱序上传原始字节，每片 8 MiB，末片按剩余大小。请求头 `X-Chunk-SHA256` 填该片 SHA-256 小写十六进制摘要。相同分片重传不重复计数；同编号内容不一致返回 409。 |
| `GET /question/import/uploads/:id` | 查询同一管理员的进度。跳过 `received_parts` 中的所有编号，仅补传缺片。`next_index` 表示最小缺失编号，全部成功时等于总片数。 |
| `POST /question/import/uploads/:id/complete` | 检查长度，执行步骤 1 的 ZIP 校验并返回相同的预览结构。重试可取回尚未使用的预览令牌。 |
| `DELETE /question/import/uploads/:id` | 取消上传并删除暂存文件，不能取消已经启动的导入任务。 |

页面对临时网络故障最多自动重试 3 次，之后可在当前页面手动继续。每名管理员最多同时保留两个未完成的上传，30 分钟无操作后过期，后台每分钟清理。上传进度仅保存在当前 API 进程，刷新页面或服务重建后需重新选文件。分片不改变 v1、v2 各自的格式和容量限制。

1. **上传预览与暂存：`POST /question/import/preview`**
   - 使用 `multipart/form-data`，字段名 `file`（默认上限 256 MiB，可通过 `import.max_archive_mb` 调整；管理员可通过 `GET /question/import/limits` 查询当前生效上限）。
   - 流式写入服务端受控临时文件并校验结构与元数据，查询库内同 `question_id` 的已有已发布版本与草稿数量（**遇重号不再报 409 拒收整包**）。
   - 返回 `200 OK` 及 `preview_token`（有效期 30 分钟，确认导入时无需重传 ZIP）、`format_version`、`has_any_solution`、`duplicate_count` 以及逐题预览摘要 `problems`。

2. **启动后台异步导入任务：`POST /question/import/jobs`**
   - JSON 请求体：
     ```json
     {
       "preview_token": "<预览返回的令牌>",
       "target_status": "published",
       "duplicate_policy": "draft",
       "verify_solution": true
     }
     ```
   - 参数说明：
     - `target_status`：期望导入后的目标状态，`"draft"`（默认）或 `"published"`。
     - `duplicate_policy`：遇到库内已有同业务题号时的处理策略：
       - `"draft"`（默认）：不覆盖旧题，新建独立物理主键记录；若目标为发布且存在同题号已发布版本，自动降级为独立草稿（`conflict_draft`）；
       - `"skip"`：跳过库内已存在同题号的题目（`skipped`）；
       - `"abort"`：只要存在任意重号，立即返回 `409 Conflict` 中止启动。
     - `verify_solution`：是否启用参考标程沙箱自检（仅对携带 `solutions/` 的题目生效）。开启后，后台 Worker 会调用判题沙箱运行全部测试点：仅当全点 `AC` 时允许按目标状态发布；若出现 `WA`/`TLE`/`RE`/`CE` 或沙箱异常，该题安全保留为草稿（`verify_failed_draft`）并在报告中记录 `verdict`、`passed_cases`、`total_cases`。
   - 接口立即返回 `202 Accepted` 与任务对象 `data`。

3. **轮询任务进度与逐题报告：`GET /question/import/jobs/:id`**
   - 返回 `200 OK` 及 `data.job`（`state`、`total_problems`、`processed_problems`、各分类计数与 `current_problem` 实时阶段提示）和 `data.problems`（逐题 `action`、标程自检结果与诊断 `message`）。
   - 任务状态流转支持：`previewed`（解析预览待启动）→ `queued`（已入队）→ `running`（导入中）→ `pausing`（等待当前单题收尾后暂停）→ `paused`（已暂停，保留暂存题包与已处理断点）→ `completed`（完成）/ `failed`（失败）/ `canceled`（已彻底取消）。

4. **暂停与断点续跑：`POST /question/import/jobs/:id/pause` 与 `POST /question/import/jobs/:id/resume`**
   - **暂停导入（`POST /question/import/jobs/:id/pause`）**：
     - 对 `running` 状态任务，标记暂停信号并切为 `pausing`，待当前题目完成收尾落库后自动进入 `paused` 状态，释放后台 Worker 协程，保留服务端暂存 ZIP 文件与已处理题目断点，并顺延暂存有效期 30 分钟。
     - 对尚未开始执行的 `queued` 状态任务，直接原子切换为 `paused`。
     - 响应 `200 OK` 返回最新 `data.job` 与 `data.problems`。
   - **继续导入（`POST /question/import/jobs/:id/resume`）**：
     - 接受空请求体或可选 JSON 参数（仅传入需要修改的字段，其余沿用原任务配置）：
       ```json
       {
         "target_status": "published",
         "duplicate_policy": "draft",
         "verify_solution": false
       }
       ```
     - 将 `paused` 任务（若处于 `pausing` 则短暂等待当前题收尾落稳）重新推进为 `queued` 并入队，后台 Worker 自动恢复已完成题目列表并从 `processed_problems` 断点继续导入剩余题目，绝不重复创建已导入题目。
     - 响应 `200 OK` 返回最新 `data.job` 与 `data.problems`。

5. **分步取消与可选回滚：`POST /question/import/jobs/:id/cancel`**
   - 支持对 `previewed`、`queued`、`running`、`pausing`、`paused` 状态的任务调用；若任务正在后台运行，会立即中断当前上传或沙箱评测、清理正在半途中的未完成题目，待 Worker 安全退出后再执行后续清理。
   - JSON 请求体：
     ```json
     {
       "return_to": "preview",
       "rollback_created": true
     }
     ```
   - 参数说明：
     - `return_to`：取消后的目标步骤：
       - `"discard"`（默认）：彻底丢弃并物理删除服务端暂存 ZIP 文件，任务置为 `canceled`。
       - `"preview"`：保留暂存 ZIP 文件，重新校验当前库内同题号分布并将任务重置为 `previewed`（刷新 30 分钟有效期），响应额外附带完整 `data.preview`（结构与 `POST /question/import/preview` 的 `data` 一致），管理员可直接调整配置后再次调用 `POST /question/import/jobs` 重新导入。
     - `rollback_created`：是否回滚删除本次任务已经创建入库的题目。开启后，后端会清理本次任务新建题目的对象存储测试数据文件，并在事务内删除关联的 `TestCase`、`QuestionReference`、`QuestionConcept`、`QuestionTag`、本次任务期间产生的内部标程自检 `Submission` 及 `Question` 记录，最后刷新知识图谱缓存；关闭时保留已入库题目。
   - 响应 `200 OK` 返回 `data.job`、`data.problems` 及（当 `return_to == "preview"` 时的）`data.preview`。
   - **过期清理**：服务端会自动清理超过 30 分钟有效期且处于 `previewed` 或 `paused` 状态的暂存 ZIP 文件，避免长期遗忘的任务占用磁盘空间。

6. **兼容同步导入接口：`POST /question/import?status=draft|published`**
   - 保留既有同步接口，适合小型题包脚本直接调用。

---

## 四、草稿多版本重号筛选与发布唯一性规则

- **草稿态允许多版本并存**：导入重号题目或新建草稿时，每条记录拥有独立的自增物理主键 `id`，测试数据隔离在 `problems/<id>/`，互不覆盖且**不会干扰线上同名已发布正式题的提交、测试用例解析与知识图谱查询**。
- **后台一键筛重号**：管理员调用 `GET /question/?duplicate=true` 时，后端仅返回存在多条同 `question_id` 记录的题目，按 `question_id ASC, id DESC` 成组相邻排列，并在响应顶层附带 `duplicate_counts` 映射标注各题号总版本数。
- **发布态全局唯一锁**：无论新建还是编辑，只要将题目保存为 `status = 'published'`，后端事务内都会加锁检查同一 `question_id` 是否已有其他已发布题目；若存在冲突则拦截并返回 `409 Conflict` 提示，请先将旧版本改为隐藏（`draft`）或调整题号后再发布。
