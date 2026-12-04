# TopicGraphRetriever 1.4.9 对齐与同输入对照

对照源码：MaiBot v1.4.9 tag `8bcdd666dc6e490b41cadf0dd31532882bdea623`，`src/A_memorix/core/retrieval/topic_graph_retriever.py`（2955 行）、`dual_path.py`、`sparse_bm25.py` 及相关存储契约。

## Go 实现

- `internal/A_memorix/core/retrieval/topic_graph_types.go`：完整 `TopicGraphConfig` 默认值、图快照、紧凑索引结构与存储端口。
- `topic_graph_index.go`：段落/实体/关系读取，段落-实体与段落-关系关联、IDF、字面匹配器、探针草图、CSLS 偏置、后备零分布、结构+同义增强图、图平滑、软话题与重要性求解。
- `topic_graph_solver.go` / `topic_graph_importance.go`：互近邻同义边、软球面 EM、批量 PPR、节点/关系/段落话题重要性、查询路由中心与话题摘要。
- `topic_graph_stats.go` / `topic_graph_math.go` / `topic_graph_sparse.go`：EVT 分位、时效、尾部偏度、极值门限、量化/中位数/标准差、CSR/CSC 运算。
- `topic_graph_incremental.go`：旧索引兼容的 O(ΔN) 增量投影；删除旧段落、漂移超限、节点减少或前缀重排时返回不可投影，由调用方全量重建。
- `topic_graph.go`：在线检索的显著性自举赋权、双池粗召回、图扩散、主题门控、多通道校准与拒识。
- `internal/A_memorix/core/runtime/native/topic_graph_runtime.go`：按存储身份与窗口缓存检索器；`EnsureIndex` 复用缓存、尝试增量投影、失败后全量重建。
- 调用链：`maisaka.runtime.SearchRecentGroupMemory` → `memorix.Host.RetrieveRecentChatContext` → Host facade → Kernel → `MemorySearchService.RetrieveRecentChatContext` → native `ExecuteRecentChatContext` → `TopicGraphRetriever.RetrieveFromMessages`。

索引只保留段落哈希/时间/时效/CSLS 偏置、节点名与 IDF、关系端点与权重、稀疏矩阵、探针与话题矩阵；构建期段落/实体/关系向量矩阵在返回时释放，不进入长期缓存。

## 同输入对照方法

- 使用上游原始 `topic_graph_retriever.py`，仅移除对 `src.*` 内部模块的导入并注入最小桩：`compute_hash`、日志、线程转异步包装、`AhoCorasick`、`RetrievalScope`/`RetrievalResult` 与存储类型名。算法函数与类体未改写。
- 构造确定性夹具：24 段落、10 实体、12 关系、5 条窗口消息；段落向量由实体向量加噪声构成，关系向量由端点向量加噪声构成；时间跨度、别名、`paragraph_entities`、`paragraph_relations` 与图边均固定。
- 两侧使用相同的暴力余弦 `VectorStore`、`MetadataStore` 查询结果、图邻接、编码器和稀疏检索桩；Go 侧使用真实 `TopicGraphRetriever` 与相同夹具。
- 一次全量构建、一次追加段落+节点后的增量投影、一次删除段落后的全量降级，共三次检索。

## 对照结果

| 场景 | 索引计数（上游/Go） | 返回哈希与顺序 | 返回分数最大差 | 话题 ID/权重 | 索引矩阵最大差 |
| --- | --- | --- | --- | --- | --- |
| 全量构建 | full 1 / inc 0（两侧） | 完全一致 | 4.7e-8 | 完全一致 | 5.4e-7 |
| 增量投影 | full 1 / inc 1（两侧） | 完全一致 | 7.4e-8 | 完全一致 | 5.8e-7 |
| 删除后降级 | full 2 / inc 0（两侧） | 完全一致 | 2.2e-8 | 完全一致 | 6.7e-7 |
| 稀疏通道 | — | 完全一致 | 1.6e-8 | — | — |

- 三条结果的 `source` 均为 `topic_graph_fusion`；`score_breakdown` 的 semantic / graph_evidence / sparse / topic_importance / freshness / topic_activation_confidence 在 6 位小数上一致。
- 索引内部 `topic_smoothed_centroids`、`topic_query_centroids`、`node_topic_importance`、`paragraph_topic_importance` 的逐元素最大差均小于 7e-7。
- 稀疏通道使用带词项重叠评分的桩，校准后 sparse 通道分别为 0.739394 / 0.464101 / 0.395883，两侧一致到 1e-8。
- 未覆盖：真实 A_Memorix 向量库/FAISS 下的浮点排序、双字重叠模式的 Aho-Corasick 计数、超大图上的构建耗时。两侧排序在分数相等时采用稳定顺序，上游 `np.argsort` 的并列顺序不保证；测试夹具未出现并列。

## 默认值、异常与降级

- 默认值与上游 dataclass 一致：min/max topics 2/32、topic scale 1.5、16 次 EM、温度 0.14、平滑 0.35/0.35、探针 64、漂移 0.22、同义边 0.72/6/0.60、PPR 0.80/40/1e-6、hub gamma 0.65、段落图比例 0.58、时效 0.14、CSLS 0.50、窗口 6、候选 32/96、话题门控 2/0.10/0.65/0.34/0.72、EVT 0.032/1.0/0.25/0.12、融合 0.32/0.48/0.20/0.24/0.12。
- 空消息、纯标点/语气词、空检索范围、零段落或零向量时返回空结果。
- 消息维度与索引维度不一致、编码数量不一致、元数据/向量查询失败时返回错误；未初始化存储或编码器时拒绝构造。
- 段落删除、段落漂移超限、节点数量减少或节点顺序变化时增量投影返回不可用，自动全量重建；强制重建入口为 `EnsureIndex(true)`。
- 索引缓存键包含图版本、节点版本、段落/图向量数、段落数与最大更新时间；存储身份或窗口变化时重建检索器。

## 真实规模内存与构建时延

- 夹具规模取自线上 A_Memorix：27,650 段落、345 实体、243 关系、1024 维、6 条窗口消息；用确定性按需向量桩模拟 113 MiB 段落向量矩阵，`GOMEMLIMIT=384MiB`、`GOGC=80`、`GOMAXPROCS=2`。
- 全量索引构建：峰值 `HeapInuse` 363.9 MiB、`Sys` 391.7 MiB，构建后 `runtime/debug.FreeOSMemory` 回落到 `HeapAlloc` 24.0 MiB；索引本身只保留 24 MiB 紧凑结构。
- 构建耗时约 27.9 秒（Windows 开发机 2 进程，包含桩向量生成与暴力检索开销）；在线检索在桩向量库上 p50 约 2.0 秒、p95 约 2.2 秒，该桩为全表暴力点积，线上实际耗时需部署后观察。
- 大矩阵乘法使用 `gonum.org/v1/gonum/blas/blas32` 的 Sgemm；模块升级了 `golang.org/x/image` 的依赖声明，但用 `replace` 固定回原版本，避免改变现有图片解码行为。
- 结论：首次群聊召回会触发一次同步索引构建，可能阻塞该次召回数十秒并产生约 360 MiB 瞬时 Go 堆；之后仅保留约 24 MiB。该时延与内存峰值属于真实规模下的已知边界，需在部署后的真实流量中复核。

## Go 必要差异

- 近邻搜索：上游用 FAISS `IndexFlatIP` 在有效实体向量子集上取 Top-K；Go 复用现有 `VectorStore.Search` 逐节点查询并过滤到当前有效节点。当前存储只含活跃实体/关系向量时结果一致；若存储残留已删除实体的旧向量，候选数可能少于上游，属于可接受的降级并随索引重建收敛。
- 数值：向量按 float32 存取，Go 的累加顺序与 BLAS 不同；同夹具逐元素差 <1e-6。并列分数排序使用稳定顺序，上游 `np.argsort` 不保证并列顺序。
- 字面匹配：Go 实现按字节的 Aho-Corasick，报告重叠命中；上游 `ahocorasick_rs` 也报告重叠命中。对照桩使用非重叠 `str.count`，夹具未出现重叠模式，重叠语义未在对照中覆盖。
- 并发：图快照在 `graphProjectionMu` 内捕获，与关系图投影写入互斥；`storage.GraphStore` 自身没有读写锁，沿用现有运行时的写入串行化边界。
- 构建成本：同义边构建逐节点调用向量检索，首次构建为 O(N) 次查询并缓存；上游为 FAISS 批量查询。索引不保留全量向量，构建期临时矩阵随函数返回释放。

## 验证边界

- 上述对照全部在系统临时目录的一次性夹具上完成，未写入真实记忆库，未启动或导入本机 MaiBot 源仓运行数据，未新增持久测试文件。
- 官方 Dashboard 的实际页面交互验证见 `docs/maibot-v1.4.9-alignment.md` 的发布与验证章节。
