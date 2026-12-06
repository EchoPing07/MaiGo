package webuiapi

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"MaiGo/internal/learners"
)

func expressionClusterMemberPayloadFromMeta(id int, situation, style string, count int, sessionID string, checked bool, modifiedBy string, chatByID map[string]learners.ChatInfo) map[string]any {
	var chatName any
	var chatIDValue any
	if sessionID != "" {
		chatIDValue = sessionID
		if chat, exists := chatByID[sessionID]; exists && chat.ChatName != "" {
			chatName = chat.ChatName
		} else {
			chatName = sessionID
		}
	}
	var modifiedByValue any
	if modifiedBy != "" {
		modifiedByValue = modifiedBy
	}
	return map[string]any{
		"id":          id,
		"situation":   situation,
		"style":       style,
		"count":       count,
		"chat_id":     chatIDValue,
		"chat_name":   chatName,
		"checked":     checked,
		"modified_by": modifiedByValue,
	}
}

func expressionClusterSummariesFromMeta(meta *expressionVectorIndexMeta, chatByID map[string]learners.ChatInfo) []map[string]any {
	if meta == nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(meta.Clusters))
	for _, cluster := range meta.Clusters {
		members := make([]map[string]any, 0, len(cluster.Members))
		for _, member := range cluster.Members {
			members = append(members, expressionClusterMemberPayloadFromMeta(
				member.ID, member.Situation, member.Style, member.Count, member.SessionID, member.Checked, member.ModifiedBy, chatByID,
			))
		}
		out = append(out, map[string]any{
			"embedding_profile_marker": cluster.EmbeddingProfileMarker,
			"cluster_id":               cluster.ClusterID,
			"size":                     cluster.Size,
			"members":                  members,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		si := intValue(out[i]["size"], 0)
		sj := intValue(out[j]["size"], 0)
		if si != sj {
			return si > sj
		}
		mi := out[i]["embedding_profile_marker"].(string)
		mj := out[j]["embedding_profile_marker"].(string)
		if mi != mj {
			return mi < mj
		}
		return intValue(out[i]["cluster_id"], 0) < intValue(out[j]["cluster_id"], 0)
	})
	return out
}

func expressionIndexSampleCountFromMeta(meta *expressionVectorIndexMeta) int {
	if meta == nil {
		return 0
	}
	if meta.SampleCount >= 0 {
		return meta.SampleCount
	}
	if meta.HasExpressions {
		return meta.ExpressionCount
	}
	if meta.HasItems {
		return meta.ItemCount
	}
	return 0
}

func (d Deps) handleExpressionClusters(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	settings := d.expressionVectorSettings()
	indexPath, meta, exists, err := d.loadExpressionVectorMeta(settings.ExpressionVectorIndexPath)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取表达聚类失败: "+err.Error())
		return
	}
	store := learnerStore()
	chatByID := d.expressionChatMap(r, store, true)
	if !exists {
		writeJSON(w, http.StatusOK, map[string]any{
			"success":      true,
			"index_exists": false,
			"index_path":   indexPath,
			"clusters":     []map[string]any{},
		})
		return
	}
	clusters := expressionClusterSummariesFromMeta(meta, chatByID)
	var embeddingDimensionValue any
	if meta != nil && meta.EmbeddingDimension != 0 {
		embeddingDimensionValue = meta.EmbeddingDimension
	}
	var generatedAt, updatedAt, embeddingModel string
	if meta != nil {
		generatedAt = meta.GeneratedAt
		updatedAt = meta.UpdatedAt
		embeddingModel = meta.EmbeddingModel
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":             true,
		"index_exists":        true,
		"index_path":          indexPath,
		"generated_at":        nullableString(generatedAt),
		"updated_at":          nullableString(updatedAt),
		"embedding_model":     nullableString(embeddingModel),
		"embedding_dimension": embeddingDimensionValue,
		"sample_count":        expressionIndexSampleCountFromMeta(meta),
		"clusters":            clusters,
	})
}

func (d Deps) handleExpressionClusterMembers(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	clusterID, err := strconv.Atoi(strings.TrimSpace(chi.URLParam(r, "cluster_id")))
	if err != nil {
		writeValidationError(w, "cluster_id 必须是整数")
		return
	}
	profileMarker := strings.TrimSpace(r.URL.Query().Get("profile_marker"))
	settings := d.expressionVectorSettings()
	_, meta, exists, err := d.loadExpressionVectorMeta(settings.ExpressionVectorIndexPath)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取表达聚类成员失败: "+err.Error())
		return
	}
	if !exists {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "cluster": nil, "data": []map[string]any{}})
		return
	}
	store := learnerStore()
	chatByID := d.expressionChatMap(r, store, true)
	clusters := expressionClusterSummariesFromMeta(meta, chatByID)
	var cluster map[string]any
	for _, item := range clusters {
		if intValue(item["cluster_id"], 0) != clusterID {
			continue
		}
		if profileMarker != "" && item["embedding_profile_marker"].(string) != profileMarker {
			continue
		}
		cluster = item
		break
	}
	if cluster == nil {
		writeAPIError(w, http.StatusNotFound, fmt.Sprintf("未找到表达聚类: %d", clusterID))
		return
	}
	marker := cluster["embedding_profile_marker"].(string)
	members := make([]map[string]any, 0)
	if meta != nil {
		for _, item := range meta.Expressions {
			if item.ClusterID != clusterID {
				continue
			}
			if marker != "" && item.EmbeddingProfileMarker != marker {
				continue
			}
			members = append(members, expressionClusterMemberPayloadFromMeta(
				item.ID, item.Situation, item.Style, item.Count, item.SessionID, item.Checked, item.ModifiedBy, chatByID,
			))
		}
	}
	sort.SliceStable(members, func(i, j int) bool {
		ci := intValue(members[i]["count"], 0)
		cj := intValue(members[j]["count"], 0)
		if ci != cj {
			return ci > cj
		}
		return intValue(members[i]["id"], 0) < intValue(members[j]["id"], 0)
	})
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "cluster": cluster, "data": members})
}
