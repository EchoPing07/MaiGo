package identity

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gorm.io/gorm"
)

const maxIdentityCacheEntries = 64

type fileStamp struct {
	exists  bool
	modTime int64
	size    int64
}

type cachedFileState struct {
	stamp fileStamp
	state State
}

type dbVersion struct {
	dataVersion   int64
	schemaVersion int64
}

type cachedDBState struct {
	hasTable   bool
	hasRow     bool
	version    dbVersion
	rawPayload []byte
	state      State
}

var (
	identityCacheMu sync.RWMutex
	fileStateCache  = map[string]cachedFileState{}
	dbStateCache    = map[any]cachedDBState{}
)

type PrivateRoute struct {
	Platform        string `json:"platform"`
	UserID          string `json:"user_id"`
	TransportUserID string `json:"transport_user_id"`
	AccountID       string `json:"account_id"`
	Scope           string `json:"scope"`
}

type State struct {
	Version        int                          `json:"version"`
	Aliases        map[string]map[string]string `json:"aliases"`
	PrivateRoutes  []PrivateRoute               `json:"private_routes"`
	UserTransports map[string]map[string]string `json:"user_transports,omitempty"`

	personIDAliases map[string]string
	privateRouteMap map[[4]string]string
}

type Queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func AliasPath(root string) string {
	return filepath.Join(root, "data", "person_identity_aliases.json")
}

func InvalidateCache() {
	identityCacheMu.Lock()
	clear(fileStateCache)
	clear(dbStateCache)
	identityCacheMu.Unlock()
}

func InvalidateDatabase(db *gorm.DB) {
	key := databaseCacheKey(db)
	if key == nil {
		return
	}
	identityCacheMu.Lock()
	delete(dbStateCache, key)
	identityCacheMu.Unlock()
}

func emptyState() State {
	return State{
		Version:         1,
		Aliases:         map[string]map[string]string{},
		PrivateRoutes:   []PrivateRoute{},
		personIDAliases: map[string]string{},
		privateRouteMap: map[[4]string]string{},
	}
}

func (state State) clone() State {
	out := State{
		Version:         state.Version,
		Aliases:         make(map[string]map[string]string, len(state.Aliases)),
		PrivateRoutes:   append([]PrivateRoute{}, state.PrivateRoutes...),
		personIDAliases: state.personIDAliases,
		privateRouteMap: state.privateRouteMap,
	}
	for platform, users := range state.Aliases {
		copied := make(map[string]string, len(users))
		for k, v := range users {
			copied[k] = v
		}
		out.Aliases[platform] = copied
	}
	if state.UserTransports != nil {
		out.UserTransports = make(map[string]map[string]string, len(state.UserTransports))
		for platform, users := range state.UserTransports {
			copied := make(map[string]string, len(users))
			for k, v := range users {
				copied[k] = v
			}
			out.UserTransports[platform] = copied
		}
	}
	return out
}

func databaseCacheKey(db *gorm.DB) any {
	if db == nil {
		return nil
	}
	if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
		return sqlDB
	}
	if db.Config != nil && db.Config.ConnPool != nil {
		return db.Config.ConnPool
	}
	return db.Statement.ConnPool
}

func statAliasFile(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileStamp{exists: false}, nil
		}
		return fileStamp{}, err
	}
	return fileStamp{
		exists:  true,
		modTime: info.ModTime().UnixNano(),
		size:    info.Size(),
	}, nil
}

func loadFromFileCached(root string) (State, error) {
	if root == "" {
		return emptyState(), nil
	}
	path := AliasPath(root)
	stamp, err := statAliasFile(path)
	if err != nil {
		return State{}, err
	}
	identityCacheMu.RLock()
	cached, ok := fileStateCache[path]
	identityCacheMu.RUnlock()
	if ok && cached.stamp == stamp {
		return cached.state, nil
	}

	var state State
	if !stamp.exists {
		state = emptyState()
	} else {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				stamp = fileStamp{exists: false}
				state = emptyState()
			} else {
				return State{}, readErr
			}
		} else {
			decoded, decErr := Decode(data)
			if decErr != nil {
				return State{}, decErr
			}
			state = decoded
		}
	}

	identityCacheMu.Lock()
	if len(fileStateCache) >= maxIdentityCacheEntries {
		clear(fileStateCache)
	}
	fileStateCache[path] = cachedFileState{stamp: stamp, state: state}
	identityCacheMu.Unlock()
	return state, nil
}

func querySQLiteVersion(ctx context.Context, db Queryer) (dbVersion, bool) {
	var v dbVersion
	err := db.QueryRowContext(ctx, `SELECT (SELECT * FROM pragma_data_version), (SELECT * FROM pragma_schema_version)`).
		Scan(&v.dataVersion, &v.schemaVersion)
	if err != nil {
		return dbVersion{}, false
	}
	return v, true
}

func getCachedDBState(key any) (cachedDBState, bool) {
	if key == nil {
		return cachedDBState{}, false
	}
	identityCacheMu.RLock()
	entry, ok := dbStateCache[key]
	identityCacheMu.RUnlock()
	return entry, ok
}

func setCachedDBState(key any, entry cachedDBState) {
	if key == nil {
		return
	}
	identityCacheMu.Lock()
	if len(dbStateCache) >= maxIdentityCacheEntries {
		clear(dbStateCache)
	}
	dbStateCache[key] = entry
	identityCacheMu.Unlock()
}

func LoadDatabase(ctx context.Context, db *gorm.DB, root string) (State, error) {
	if db == nil || db.Dialector.Name() != "sqlite" {
		return loadFromFileCached(root)
	}
	query, ok := db.Statement.ConnPool.(Queryer)
	if !ok {
		return State{}, errors.New("人物身份数据库连接不可用")
	}
	_, isTx := db.Statement.ConnPool.(*sql.Tx)
	dbKey := databaseCacheKey(db)

	if entry, cached := getCachedDBState(dbKey); cached {
		if !entry.hasTable {
			if v, verOK := querySQLiteVersion(ctx, query); verOK && v == entry.version {
				return loadFromFileCached(root)
			}
		} else {
			var data []byte
			err := query.QueryRowContext(ctx, `SELECT payload FROM main.person_identity_state WHERE id=1`).Scan(&data)
			if err == nil {
				if entry.hasRow && bytes.Equal(entry.rawPayload, data) {
					return entry.state, nil
				}
				decoded, decErr := Decode(data)
				if decErr != nil {
					return State{}, decErr
				}
				if !isTx {
					setCachedDBState(dbKey, cachedDBState{
						hasTable:   true,
						hasRow:     true,
						version:    entry.version,
						rawPayload: data,
						state:      decoded,
					})
				}
				return decoded, nil
			}
			if errors.Is(err, sql.ErrNoRows) {
				if entry.hasRow && !isTx {
					setCachedDBState(dbKey, cachedDBState{
						hasTable: true,
						hasRow:   false,
						version:  entry.version,
					})
				}
				return loadFromFileCached(root)
			}
		}
	}

	v, hasVersion := querySQLiteVersion(ctx, query)
	var hasTable bool
	if err := query.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='person_identity_state' AND type='table')`).Scan(&hasTable); err != nil {
		return State{}, err
	}
	if !hasTable {
		if hasVersion && !isTx {
			setCachedDBState(dbKey, cachedDBState{hasTable: false, version: v})
		}
		return loadFromFileCached(root)
	}
	var data []byte
	err := query.QueryRowContext(ctx, `SELECT payload FROM main.person_identity_state WHERE id=1`).Scan(&data)
	if err == nil {
		decoded, decErr := Decode(data)
		if decErr != nil {
			return State{}, decErr
		}
		if !isTx {
			setCachedDBState(dbKey, cachedDBState{
				hasTable:   true,
				hasRow:     true,
				version:    v,
				rawPayload: data,
				state:      decoded,
			})
		}
		return decoded, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return State{}, err
	}
	if !isTx {
		setCachedDBState(dbKey, cachedDBState{
			hasTable: true,
			hasRow:   false,
			version:  v,
		})
	}
	return loadFromFileCached(root)
}

func Load(ctx context.Context, db Queryer, root string) (State, error) {
	if db != nil {
		var hasTable bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='person_identity_state' AND type='table')`).Scan(&hasTable); err != nil {
			return State{}, err
		}
		if hasTable {
			var data []byte
			err := db.QueryRowContext(ctx, `SELECT payload FROM main.person_identity_state WHERE id=1`).Scan(&data)
			if err == nil {
				return Decode(data)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return State{}, err
			}
		}
	}
	if root != "" {
		state, err := loadFromFileCached(root)
		if err != nil {
			return State{}, err
		}
		return state.clone(), nil
	}
	return emptyState(), nil
}

func Decode(data []byte) (State, error) {
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, err
	}
	if state.Version != 1 || state.Aliases == nil || state.PrivateRoutes == nil {
		return State{}, errors.New("人物身份别名状态格式错误")
	}
	for _, mappings := range []map[string]map[string]string{state.Aliases, state.UserTransports} {
		for platform, users := range mappings {
			if !ValidID(platform) || users == nil {
				return State{}, errors.New("人物身份映射缺少平台")
			}
			for source, target := range users {
				if !ValidID(source) || !ValidID(target) {
					return State{}, errors.New("人物身份映射缺少用户 ID")
				}
			}
		}
	}
	aliasCount := 0
	for _, users := range state.Aliases {
		aliasCount += len(users)
	}
	personIDAliases := make(map[string]string, aliasCount)
	for platform, users := range state.Aliases {
		for source := range users {
			target, err := ResolveAlias(users, source)
			if err != nil {
				return State{}, err
			}
			personIDAliases[PersonID(platform, source)] = PersonID(platform, target)
		}
	}
	state.personIDAliases = personIDAliases

	privateRouteMap := make(map[[4]string]string, len(state.PrivateRoutes))
	for _, route := range state.PrivateRoutes {
		if !ValidID(route.Platform) || !ValidID(route.UserID) || !ValidID(route.TransportUserID) {
			return State{}, errors.New("人物私聊路由缺少平台或用户 ID")
		}
		key := [4]string{route.Platform, route.UserID, route.AccountID, route.Scope}
		if _, exists := privateRouteMap[key]; exists {
			return State{}, errors.New("人物私聊路由重复")
		}
		privateRouteMap[key] = route.TransportUserID
	}
	state.privateRouteMap = privateRouteMap
	return state, nil
}

func ValidID(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && !strings.ContainsRune(value, 0)
}

func ResolveAlias(mappings map[string]string, userID string) (string, error) {
	for steps := 0; ; steps++ {
		next, exists := mappings[userID]
		if !exists {
			return userID, nil
		}
		if steps >= len(mappings) {
			return "", errors.New("人物身份别名存在循环")
		}
		userID = next
	}
}

func (state State) ResolveUserID(platform, userID string) string {
	resolved, err := ResolveAlias(state.Aliases[platform], userID)
	if err != nil {
		return userID
	}
	return resolved
}

func (state State) ResolvePersonID(personID string) string {
	if state.personIDAliases != nil {
		if resolved, ok := state.personIDAliases[personID]; ok {
			return resolved
		}
		return personID
	}
	for platform, mappings := range state.Aliases {
		for source := range mappings {
			if PersonID(platform, source) == personID {
				return PersonID(platform, state.ResolveUserID(platform, source))
			}
		}
	}
	return personID
}

func (state State) ResolvePrivateTransportUser(platform, userID, accountID, scope string) string {
	if state.privateRouteMap != nil {
		if transportUserID, ok := state.privateRouteMap[[4]string{platform, userID, accountID, scope}]; ok {
			return transportUserID
		}
	} else {
		for _, route := range state.PrivateRoutes {
			if route.Platform == platform && route.UserID == userID && route.AccountID == accountID && route.Scope == scope {
				return route.TransportUserID
			}
		}
	}
	if physicalID := state.UserTransports[platform][userID]; physicalID != "" {
		return physicalID
	}
	return userID
}

func PersonID(platform string, userID any) string {
	if parts := strings.SplitN(strings.TrimSpace(platform), "-", 3); len(parts) > 1 {
		platform = parts[1]
	} else {
		platform = parts[0]
	}
	digest := md5.Sum([]byte(platform + "_" + fmt.Sprint(userID)))
	return hex.EncodeToString(digest[:])
}
