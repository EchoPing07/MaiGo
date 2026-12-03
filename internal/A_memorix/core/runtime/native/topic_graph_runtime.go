package native

import (
	"context"
	"fmt"

	"MaiGo/internal/A_memorix/core/embedding"
	"MaiGo/internal/A_memorix/core/retrieval"
)

type topicGraphRuntimeKey struct {
	paragraph  any
	graph      any
	metadata   any
	encoder    any
	sparse     any
	graphStore any
}

type topicGraphEncoderAdapter struct {
	inner *embedding.EmbeddingAPIAdapter
}

func (a topicGraphEncoderAdapter) EncodeBatch(ctx context.Context, texts []string) ([][]float32, error) {
	return a.inner.EncodeBatch(ctx, texts, nil)
}

func (r *Runtime) topicGraphRetrieverForWindow(windowSize int) (*retrieval.TopicGraphRetriever, error) {
	r.topicGraphMu.Lock()
	defer r.topicGraphMu.Unlock()
	key := topicGraphRuntimeKey{
		paragraph: r.paragraphVectorStore, graph: r.graphVectorStore, metadata: r.metadataStore,
		encoder: r.embeddingManager, sparse: r.sparseIndex, graphStore: r.graphStore,
	}
	if r.topicGraphRetriever != nil && r.topicGraphWindow == windowSize && r.topicGraphKey == key {
		return r.topicGraphRetriever, nil
	}
	if r.paragraphVectorStore == nil || r.metadataStore == nil {
		return nil, fmt.Errorf("群聊近期记忆检索所需的存储未初始化")
	}
	if r.embeddingManager == nil {
		return nil, fmt.Errorf("群聊近期记忆检索所需的向量编码器未初始化")
	}
	config := retrieval.DefaultTopicGraphConfig()
	config.MaxRecentMessages = windowSize
	retriever, err := retrieval.NewTopicGraphRetriever(retrieval.TopicGraphOptions{
		ParagraphVectorStore: r.paragraphVectorStore,
		GraphVectorStore:     r.graphVectorStore,
		GraphStore:           r.graphStore,
		MetadataStore:        r.metadataStore,
		Encoder:              topicGraphEncoderAdapter{inner: r.embeddingManager},
		SparseIndex:          r.sparseIndex,
		SnapshotProvider: func() (retrieval.GraphSnapshot, error) {
			r.graphProjectionMu.Lock()
			defer r.graphProjectionMu.Unlock()
			return retrieval.CaptureTopicGraphSnapshot(r.graphStore), nil
		},
		Config: &config,
	})
	if err != nil {
		return nil, err
	}
	r.topicGraphRetriever = retriever
	r.topicGraphWindow = windowSize
	r.topicGraphKey = key
	return retriever, nil
}
