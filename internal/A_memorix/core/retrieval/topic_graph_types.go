package retrieval

import (
	"context"
	"regexp"

	"MaiGo/internal/A_memorix/core/storage"
)

var (
	topicPureNoisePattern = regexp.MustCompile(`^[\s\p{P}\p{S}_]+$`)
	topicRepeatedLaugh    = regexp.MustCompile(`^[哈嘿嘻呵啊哦嗯唔啦呀噢唉卧槽草6\s\p{P}\p{S}_]+$`)
	topicSlotConflict     = regexp.MustCompile(`(?:周[一二三四五六日天末]|星期[一二三四五六日天]|礼拜[一二三四五六日天]|\d+(?:\.\d+)?|[零一二两三四五六七八九十百千万亿]+)`)
)

var topicGenericStopEntities = map[string]struct{}{
	"今天": {}, "明天": {}, "昨天": {}, "后天": {}, "前天": {}, "今晚": {}, "昨晚": {},
	"上午": {}, "下午": {}, "中午": {}, "晚上": {}, "早上": {}, "最近": {}, "刚才": {},
	"现在": {}, "之前": {}, "以后": {}, "时候": {}, "时间": {}, "大家": {}, "我们": {},
	"你们": {}, "他们": {}, "她们": {}, "自己": {}, "别人": {}, "有人": {}, "群友": {},
	"群里": {}, "群主": {}, "东西": {}, "事情": {}, "问题": {}, "情况": {}, "感觉": {},
	"意思": {}, "地方": {}, "方面": {}, "结果": {}, "原因": {}, "办法": {}, "消息": {},
	"内容": {}, "聊天": {}, "说话": {}, "哈哈": {}, "什么": {}, "怎么": {}, "哪里": {},
	"哪个": {}, "多少": {}, "为什么": {}, "这个": {}, "那个": {}, "这些": {}, "那些": {},
	"这里": {}, "那里": {},
}

type TopicGraphConfig struct {
	MinTopics             int
	MaxTopics             int
	TopicCountScale       float64
	KMeansIterations      int
	SoftTopicTemperature  float64
	GraphSmoothingBeta    float64
	NodeSmoothingLambda   float64
	ProbeSketchSize       int
	IncrementalDriftRatio float64

	EnableSynonymEdges         bool
	SynonymSimilarityThreshold float64
	SynonymTopK                int
	SynonymEdgeWeight          float64

	PPRDamping                    float64
	PPRMaxIterations              int
	PPRTolerance                  float64
	HubDebiasGamma                float64
	ParagraphGraphImportanceRatio float64
	TemporalFreshnessStrength     float64

	QueryInstructionPrefix  string
	CSLSDebiasWeight        float64
	MaxRecentMessages       int
	RecencyTieBreakStrength float64
	RecencyDecay            float64
	CandidateParagraphTopK  int
	CandidateGraphTopK      int
	ActiveTopTopics         int
	TopicRoutingTemperature float64
	Hop1Decay               float64
	Hop2Decay               float64
	TopicGateStrength       float64

	EVTFalseAlarmAlpha    float64
	EVTNoiseScale         float64
	QueryTriggerThreshold float64
	MinRelevanceScore     float64

	SemanticWeight          float64
	GraphConnectivityWeight float64
	SparseWeight            float64
	TopicModulationStrength float64
	TopicPriorBoostWeight   float64
}

func DefaultTopicGraphConfig() TopicGraphConfig {
	return TopicGraphConfig{
		MinTopics: 2, MaxTopics: 32, TopicCountScale: 1.5, KMeansIterations: 16,
		SoftTopicTemperature: 0.14, GraphSmoothingBeta: 0.35, NodeSmoothingLambda: 0.35,
		ProbeSketchSize: 64, IncrementalDriftRatio: 0.22,
		EnableSynonymEdges: true, SynonymSimilarityThreshold: 0.72, SynonymTopK: 6, SynonymEdgeWeight: 0.60,
		PPRDamping: 0.80, PPRMaxIterations: 40, PPRTolerance: 1e-6, HubDebiasGamma: 0.65,
		ParagraphGraphImportanceRatio: 0.58, TemporalFreshnessStrength: 0.14,
		QueryInstructionPrefix: "", CSLSDebiasWeight: 0.50, MaxRecentMessages: 6,
		RecencyTieBreakStrength: 0.20, RecencyDecay: 0.72, CandidateParagraphTopK: 32,
		CandidateGraphTopK: 96, ActiveTopTopics: 2, TopicRoutingTemperature: 0.10,
		Hop1Decay: 0.65, Hop2Decay: 0.34, TopicGateStrength: 0.72,
		EVTFalseAlarmAlpha: 0.032, EVTNoiseScale: 1.00, QueryTriggerThreshold: 0.25,
		MinRelevanceScore: 0.12,
		SemanticWeight:    0.32, GraphConnectivityWeight: 0.48, SparseWeight: 0.20,
		TopicModulationStrength: 0.24, TopicPriorBoostWeight: 0.12,
	}
}

func (c TopicGraphConfig) normalized() TopicGraphConfig {
	defaults := DefaultTopicGraphConfig()
	if c.MinTopics < 1 {
		c.MinTopics = defaults.MinTopics
	}
	if c.MaxTopics < c.MinTopics {
		c.MaxTopics = defaults.MaxTopics
		if c.MaxTopics < c.MinTopics {
			c.MaxTopics = c.MinTopics
		}
	}
	if c.TopicCountScale <= 0 {
		c.TopicCountScale = defaults.TopicCountScale
	}
	if c.KMeansIterations < 1 {
		c.KMeansIterations = defaults.KMeansIterations
	}
	if c.SoftTopicTemperature <= 0 {
		c.SoftTopicTemperature = defaults.SoftTopicTemperature
	}
	if c.ProbeSketchSize < 1 {
		c.ProbeSketchSize = defaults.ProbeSketchSize
	}
	if c.IncrementalDriftRatio <= 0 {
		c.IncrementalDriftRatio = defaults.IncrementalDriftRatio
	}
	if c.SynonymTopK < 1 {
		c.SynonymTopK = defaults.SynonymTopK
	}
	if c.SynonymEdgeWeight <= 0 {
		c.SynonymEdgeWeight = defaults.SynonymEdgeWeight
	}
	if c.PPRDamping <= 0 || c.PPRDamping >= 1 {
		c.PPRDamping = defaults.PPRDamping
	}
	if c.PPRMaxIterations < 1 {
		c.PPRMaxIterations = defaults.PPRMaxIterations
	}
	if c.PPRTolerance <= 0 {
		c.PPRTolerance = defaults.PPRTolerance
	}
	if c.MaxRecentMessages < 1 {
		c.MaxRecentMessages = defaults.MaxRecentMessages
	}
	if c.RecencyDecay <= 0 || c.RecencyDecay > 1 {
		c.RecencyDecay = defaults.RecencyDecay
	}
	if c.CandidateParagraphTopK < 1 {
		c.CandidateParagraphTopK = defaults.CandidateParagraphTopK
	}
	if c.CandidateGraphTopK < 1 {
		c.CandidateGraphTopK = defaults.CandidateGraphTopK
	}
	if c.ActiveTopTopics < 1 {
		c.ActiveTopTopics = defaults.ActiveTopTopics
	}
	if c.QueryTriggerThreshold <= 0 {
		c.QueryTriggerThreshold = defaults.QueryTriggerThreshold
	}
	if c.MinRelevanceScore <= 0 {
		c.MinRelevanceScore = defaults.MinRelevanceScore
	}
	return c
}

type GraphSnapshot struct {
	NodeNames     []string
	RawAdj        *csrMatrix
	GraphRevision int64
	NodeRevision  int64
}

type TopicClusterSummary struct {
	TopicID                int
	EffectiveParagraphMass float64
	TopEntities            []string
	TopParagraphHashes     []string
}

type topicIndexKey struct {
	GraphRevision    int64
	NodeRevision     int64
	ParagraphVectors int
	GraphVectors     int
	ParagraphCount   int
	MaxUpdated       float64
}

type TopicImportanceIndex struct {
	CacheKey               topicIndexKey
	BuiltAt                float64
	Dimension              int
	FullBuildCount         int
	IncrementalUpdateCount int
	BaseParagraphCount     int

	ParagraphHashes     []string
	ParagraphHashToIdx  map[string]int
	ParagraphTimestamps []float64
	ParagraphFreshness  []float32
	ParagraphCSLSBias   []float32

	NodeNames      []string
	NodeHashes     []string
	NodeNameToIdx  map[string]int
	NodeHashToIdx  map[string]int
	NodeDF         []float32
	NodeIDF        []float32
	NodeCSLSBias   []float32
	LiteralMatcher *topicAhoCorasick
	PatternToNodes map[string][]int

	RelationHashes    []string
	RelHashToIdx      map[string]int
	RelationEndpoints [][2]int32
	RelationWeights   []float32
	RelationCSLSBias  []float32

	NormPropagation         *csrMatrix
	ParagraphNodeMatrix     *csrMatrix
	ParagraphRelationMatrix *csrMatrix
	ParagraphRelationLists  [][]relationGrounding

	ConeBaseline          float64
	ParaTailFactor        float64
	EntityTailFactor      float64
	RelationTailFactor    float64
	QueryConeShift        []float32
	ParaProbeVectors      *denseMatrix
	ParaProbeCSLSBias     []float32
	EntityProbeVectors    *denseMatrix
	EntityProbeCSLSBias   []float32
	RelationProbeVectors  *denseMatrix
	RelationProbeCSLSBias []float32
	FallbackParaNull      [2]float64
	FallbackEntityNull    [2]float64
	FallbackRelationNull  [2]float64

	TopicCount               int
	TopicSmoothedCentroids   *denseMatrix
	TopicQueryCentroids      *denseMatrix
	GlobalNodePageRank       []float32
	NodeTopicImportance      *denseMatrix
	ParagraphTopicImportance *denseMatrix
	TopicSummaries           []TopicClusterSummary
}

type relationGrounding struct {
	relation int
	weight   float32
}

type TopicGraphVectorStore interface {
	Search(query []float32, k int, filterDeleted bool, allowedIDs []string) ([]string, []float64, error)
	Dimension() int
	NumVectors() int
	IterVectorsByIDs(ids []string, batchSize int, fn func(batch map[string][]float32) error) error
}

type TopicGraphMetadataStore interface {
	Query(sql string, params ...any) ([]map[string]any, error)
}

type TopicGraphGraphStore interface {
	GetNodes() []string
	GetWeightedNeighbors(node string) []storage.WeightedNeighbor
	GraphRevision() int64
	NodeRevision() int64
}

type TopicGraphEncoder interface {
	EncodeBatch(ctx context.Context, texts []string) ([][]float32, error)
}

type TopicGraphSparseIndex interface {
	Search(query string, k int, allowedIDs []string) []map[string]any
}

type TopicGraphSnapshotProvider func() (GraphSnapshot, error)

func CaptureTopicGraphSnapshot(store TopicGraphGraphStore) GraphSnapshot {
	if store == nil {
		return GraphSnapshot{}
	}
	nodes := store.GetNodes()
	index := make(map[string]int, len(nodes))
	for i, name := range nodes {
		index[name] = i
	}
	entries := make([]csrEntry, 0)
	for i, name := range nodes {
		for _, neighbor := range store.GetWeightedNeighbors(name) {
			col, ok := index[neighbor.Node]
			if !ok {
				continue
			}
			entries = append(entries, csrEntry{row: i, col: col, val: float32(neighbor.Weight)})
		}
	}
	return GraphSnapshot{
		NodeNames: nodes, RawAdj: buildCSR(len(nodes), len(nodes), entries),
		GraphRevision: store.GraphRevision(), NodeRevision: store.NodeRevision(),
	}
}
