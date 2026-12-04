package snowluma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
)

type banRecord struct {
	GroupID  string `json:"group_id"`
	UserID   string `json:"user_id"`
	LiftTime int64  `json:"lift_time"`
}

func (r banRecord) key() string { return r.GroupID + ":" + r.UserID }

type banTracker struct {
	mu      sync.Mutex
	path    string
	records map[string]banRecord
}

func (b *banTracker) load() {
	if b.path == "" {
		return
	}
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var items []map[string]any
	if err != nil || json.Unmarshal(data, &items) != nil {
		zap.L().Warn("读取 OneBot 禁言状态失败", zap.String("path", b.path))
		return
	}
	for _, item := range items {
		record := banRecord{
			GroupID:  asString(item["group_id"]),
			UserID:   asString(item["user_id"]),
			LiftTime: int64(asInt(item["lift_time"], -1)),
		}
		if record.GroupID != "" && record.UserID != "" {
			b.records[record.key()] = record
		}
	}
}

func (b *banTracker) persistLocked() {
	if b.path == "" {
		return
	}
	records := make([]banRecord, 0, len(b.records))
	for _, key := range slices.Sorted(maps.Keys(b.records)) {
		records = append(records, b.records[key])
	}
	if err := atomicWriteFile(b.path, 0o600, func(out *os.File) error {
		return json.NewEncoder(out).Encode(records)
	}); err != nil {
		zap.L().Warn("保存 OneBot 禁言状态失败", zap.Error(err))
	}
}

func atomicWriteFile(path string, perm os.FileMode, write func(*os.File) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := write(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (b *banTracker) record(payload map[string]any) {
	if asString(payload["notice_type"]) != "group_ban" || asBool(payload["is_natural_lift"], false) {
		return
	}
	record := banRecord{GroupID: asString(payload["group_id"]), UserID: firstNonEmpty(asString(payload["user_id"]), "0"), LiftTime: -1}
	if record.GroupID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch asString(payload["sub_type"]) {
	case "ban":
		if duration := asInt(payload["duration"], 0); duration > 0 && record.UserID != "0" {
			record.LiftTime = time.Now().Unix() + int64(duration)
		}
		b.records[record.key()] = record
	case "lift_ban", "whole_lift_ban":
		if _, exists := b.records[record.key()]; !exists {
			return
		}
		delete(b.records, record.key())
	default:
		return
	}
	b.persistLocked()
}

func (r *Router) watchBans(ctx context.Context) {
	r.refreshBans(ctx, true)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.refreshBans(ctx, false)
		}
	}
}

func (r *Router) refreshBans(ctx context.Context, reconnect bool) {
	r.bans.mu.Lock()
	snapshot := slices.Collect(maps.Values(r.bans.records))
	r.bans.mu.Unlock()
	now := time.Now()
	for _, record := range snapshot {
		if ctx.Err() != nil || !r.runtime.Connected() {
			return
		}
		lifted, liftTime := false, record.LiftTime
		switch {
		case record.UserID == "0":
			info, err := r.query.GetGroupInfo(ctx, record.GroupID, true)
			state, valid := strconv.ParseInt(asString(info["group_all_shut"]), 10, 64)
			lifted = err == nil && valid == nil && state == 0
		case reconnect:
			info, err := r.query.GetGroupMemberInfo(ctx, record.GroupID, record.UserID, true)
			if err == nil {
				liftTime, _ = strconv.ParseInt(asString(info["shut_up_timestamp"]), 10, 64)
				lifted = liftTime == 0
			}
		default:
			lifted = liftTime != -1 && liftTime <= now.Unix()
		}
		if ctx.Err() == nil && r.bans.refresh(record, liftTime, lifted) && lifted {
			subtype := "lift_ban"
			if record.UserID == "0" {
				subtype = "whole_lift_ban"
			}
			payload := map[string]any{
				"post_type": "notice", "notice_type": "group_ban", "sub_type": subtype,
				"group_id": record.GroupID, "user_id": record.UserID, "operator_id": nil,
				"time": float64(now.UnixMicro()) / 1e6, "is_natural_lift": true,
			}
			if err := r.handleNotice(ctx, payload); err != nil {
				zap.L().Warn("投递 OneBot 自然解禁通知失败", zap.Error(fmt.Errorf("群 %s: %w", record.GroupID, err)))
			}
		}
	}
}

func (b *banTracker) refresh(record banRecord, liftTime int64, lifted bool) bool {
	if !lifted && liftTime == record.LiftTime {
		return false
	}
	key := record.key()
	b.mu.Lock()
	defer b.mu.Unlock()
	if current, exists := b.records[key]; !exists || current != record {
		return false
	}
	if lifted {
		delete(b.records, key)
	} else {
		record.LiftTime = liftTime
		b.records[key] = record
	}
	b.persistLocked()
	return true
}
