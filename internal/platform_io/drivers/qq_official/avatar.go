package qq_official

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"
)

type botAvatarEntry struct {
	account string
	url     string
	expires time.Time
}

type userAvatarEntry struct {
	url     string
	expires time.Time
}

func (a *Adapter) rememberUserAvatar(openID, userID, address string) {
	address = strings.TrimSpace(address)
	if address == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for id, entry := range a.userAvatars {
		if !now.Before(entry.expires) {
			delete(a.userAvatars, id)
		}
	}
	entry := userAvatarEntry{url: address, expires: now.Add(24 * time.Hour)}
	a.userAvatars[openID], a.userAvatars[userID] = entry, entry
	for len(a.userAvatars) > 2000 {
		var oldestID string
		oldest := entry.expires
		for id, candidate := range a.userAvatars {
			if oldestID == "" || candidate.expires.Before(oldest) {
				oldestID, oldest = id, candidate.expires
			}
		}
		delete(a.userAvatars, oldestID)
	}
}

func (a *Adapter) avatar(ctx context.Context, _, _ string, args map[string]any) (any, error) {
	if args["platform"] != PlatformQQ {
		return map[string]any{"status": "unsupported"}, nil
	}
	kind := "user"
	if value, exists := args["target_type"]; exists {
		kind, _ = value.(string)
	}
	if kind != "user" && kind != "group" {
		return nil, fmt.Errorf("target_type 必须为 user 或 group")
	}
	target, _ := args["target_id"].(string)
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, fmt.Errorf("target_id 必须非空")
	}
	a.mu.Lock()
	client := a.client
	identities := a.union
	cached := a.userAvatars[target]
	mapping := a.mapping.User
	if kind == "group" {
		mapping = a.mapping.Group
	}
	target = firstNonEmpty(strings.TrimSpace(mapping[target]), target)
	account, unified := a.runtime.AccountID(), a.settings.QQOfficial.UnifiedAccountID
	appID := strings.TrimSpace(a.settings.QQOfficial.AppID)
	a.mu.Unlock()
	if kind == "user" && (target == account || target == unified) {
		return a.fetchBotAvatar(ctx, client, account), nil
	}
	if kind == "user" && time.Now().Before(cached.expires) {
		return availableAvatar(cached.url, max(1, int(time.Until(cached.expires).Seconds()))), nil
	}
	if strings.Trim(target, "0123456789") == "" {
		id := strings.TrimLeft(target, "0")
		if id == "" {
			return nil, fmt.Errorf("target_id 必须为正整数")
		}
		address := "https://q1.qlogo.cn/g?b=qq&nk=" + id + "&s=640"
		if kind == "group" {
			address = "https://p.qlogo.cn/gh/" + id + "/" + id + "/640"
		}
		return availableAvatar(address, 86400), nil
	}
	if kind == "group" || appID == "" {
		return map[string]any{"status": "unsupported"}, nil
	}
	if openID, err := identities.resolveUser(appID, "", target, mapping); err == nil {
		target = openID
	} else {
		var latest unionBinding
		for _, row := range identities.Bindings {
			if row.AppID == appID && (row.UnionOpenID == target || row.OpenID == target) &&
				(latest.OpenID == "" || row.ObservedAt > latest.ObservedAt) {
				latest = row
			}
		}
		if latest.OpenID == "" {
			return map[string]any{"status": "unsupported"}, nil
		}
		target = latest.OpenID
	}
	pathPart := func(value string) string { return strings.ReplaceAll(url.QueryEscape(value), "+", "%20") }
	return availableAvatar("https://q.qlogo.cn/qqapp/"+pathPart(appID)+"/"+pathPart(target)+"/100", 86400), nil
}

func (a *Adapter) fetchBotAvatar(ctx context.Context, client *Client, account string) map[string]any {
	a.profileMu.Lock()
	defer a.profileMu.Unlock()
	if client != nil {
		cached := a.botProfile
		if cached.account != account || !time.Now().Before(cached.expires) {
			profile, err := client.apiRequest(ctx, http.MethodGet, "/users/@me", nil, 0)
			if err != nil {
				zap.L().Warn("QQ 机器人详情查询失败", zap.Error(err))
			} else if address := strings.TrimSpace(asString(profile["avatar"])); address != "" {
				a.botProfile = botAvatarEntry{account: account, url: address, expires: time.Now().Add(time.Hour)}
			}
		}
		cached = a.botProfile
		if cached.account == account && time.Now().Before(cached.expires) {
			return availableAvatar(cached.url, max(1, int(time.Until(cached.expires).Seconds())))
		}
	}
	return map[string]any{"status": "missing"}
}

func availableAvatar(address string, ttl int) map[string]any {
	return map[string]any{"status": "available", "url": address, "expires_in": ttl}
}
