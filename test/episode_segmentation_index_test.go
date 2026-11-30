package test

import (
	"encoding/json"
	"strings"
	"testing"

	episodeutils "MaiGo/internal/A_memorix/core/utils"
)

func TestEpisodeNormalizeAcceptsJSONIntegralIndices(t *testing.T) {
	service := episodeutils.NewEpisodeSegmentationService(nil, nil, nil)
	hashes := []string{"hash-1", "hash-2"}
	payload, err := service.SafeJSONLoads(`{"episodes":[{"title":"t","summary":"s","paragraph_indices":[1,2]}]}`)
	if err != nil {
		t.Fatalf("SafeJSONLoads failed: %v", err)
	}
	episodes, err := service.NormalizeEpisodes(payload, hashes)
	if err != nil {
		t.Fatalf("NormalizeEpisodes rejected JSON integers: %v", err)
	}
	if len(episodes) != 1 {
		t.Fatalf("episodes = %d, want 1", len(episodes))
	}
	got := episodes[0]["paragraph_hashes"].([]string)
	if len(got) != 2 || got[0] != "hash-1" || got[1] != "hash-2" {
		t.Fatalf("paragraph_hashes = %v", got)
	}
}

func TestEpisodeNormalizeAcceptsIntegralValueTypes(t *testing.T) {
	service := episodeutils.NewEpisodeSegmentationService(nil, nil, nil)
	hashes := []string{"hash-1", "hash-2"}

	cases := []struct {
		name  string
		index any
		hash  string
	}{
		{name: "float64 one", index: float64(1), hash: "hash-1"},
		{name: "float64 twenty in range", index: float64(2), hash: "hash-2"},
		{name: "json.Number integer", index: json.Number("2"), hash: "hash-2"},
		{name: "int", index: int(1), hash: "hash-1"},
		{name: "float32", index: float32(2), hash: "hash-2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{"episodes": []any{
				map[string]any{
					"title":             "t",
					"summary":           "s",
					"paragraph_indices": []any{tc.index},
				},
			}}
			episodes, err := service.NormalizeEpisodes(payload, hashes)
			if err != nil {
				t.Fatalf("NormalizeEpisodes failed: %v", err)
			}
			got := episodes[0]["paragraph_hashes"].([]string)
			if len(got) != 1 || got[0] != tc.hash {
				t.Fatalf("paragraph_hashes = %v, want [%s]", got, tc.hash)
			}
		})
	}
}

func TestEpisodeNormalizeRejectsInvalidIndices(t *testing.T) {
	service := episodeutils.NewEpisodeSegmentationService(nil, nil, nil)
	hashes := []string{"hash-1", "hash-2"}

	cases := []struct {
		name  string
		index any
	}{
		{name: "fractional float", index: float64(1.5)},
		{name: "zero", index: float64(0)},
		{name: "negative float", index: float64(-1)},
		{name: "negative int", index: int(-1)},
		{name: "string", index: "1"},
		{name: "out of range", index: float64(3)},
		{name: "json.Number fractional", index: json.Number("1.5")},
		{name: "json.Number out of range", index: json.Number("3")},
		{name: "float beyond int", index: float64(1 << 63)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{"episodes": []any{
				map[string]any{
					"title":             "t",
					"summary":           "s",
					"paragraph_indices": []any{tc.index},
				},
			}}
			_, err := service.NormalizeEpisodes(payload, hashes)
			if err == nil {
				t.Fatalf("NormalizeEpisodes accepted invalid index %v", tc.index)
			}
			if !strings.Contains(err.Error(), "episode_paragraph_index_invalid") {
				t.Fatalf("error = %v, want episode_paragraph_index_invalid", err)
			}
		})
	}
}
