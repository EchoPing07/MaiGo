package artifact

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
)

const maxNativeCacheEntries = 64

type nativeCacheKey struct {
	srcPath     string
	cacheDir    string
	size        int64
	modTimeUnix int64
}

type nativeCacheValue struct {
	digest     string
	executable string
}

var (
	nativeCacheMu       sync.RWMutex
	nativePreparedCache = make(map[nativeCacheKey]nativeCacheValue)
)

type Manifest struct {
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	Description  string       `json:"description"`
	Version      string       `json:"version"`
	Type         string       `json:"plugin_type"`
	Kind         string       `json:"type"`
	Capabilities []string     `json:"capabilities"`
	Dependencies []Dependency `json:"dependencies"`
	Author       struct {
		Name string `json:"name"`
	} `json:"author"`
}

var pluginIDPattern = regexp.MustCompile(`^[A-Za-z0-9_]+(?:[.-][A-Za-z0-9_]+)+$`)

type Dependency struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version_spec"`
}

type Prepared struct {
	Manifest
	Source     string
	Executable string
	Digest     string
	Mode       Mode
}

type Mode string

const (
	ModeNative       Mode = "go_native"
	ModePythonBridge Mode = "python_bridge"
)

func executableName() string {
	if runtime.GOOS == "windows" {
		return "plugin.exe"
	}
	return "plugin"
}

func NativeEntrypoint(dir string) string {
	return filepath.Join(dir, "bin", runtime.GOOS+"-"+runtime.GOARCH, executableName())
}

func HasNativeEntrypoint(dir string) bool {
	info, err := os.Lstat(NativeEntrypoint(dir))
	return err == nil && info.Mode().IsRegular()
}

// PackageMode 在发现阶段识别候选包，产物和源码的有效性由 Prepare 校验。
func PackageMode(dir string) Mode {
	if HasNativeEntrypoint(dir) {
		return ModeNative
	}
	if info, err := os.Lstat(filepath.Join(dir, "plugin.py")); err == nil && info.Mode().IsRegular() {
		return ModePythonBridge
	}
	return ""
}

func ReadManifest(dir string) (Manifest, error) {
	file, err := os.Open(filepath.Join(dir, "_manifest.json"))
	if err != nil {
		return Manifest{}, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil {
		return Manifest{}, err
	}
	if len(raw) > 1<<20 {
		return Manifest{}, errors.New("插件清单超过 1 MiB")
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, err
	}
	if !pluginIDPattern.MatchString(m.ID) || m.Version == "" || m.Name == "" {
		return Manifest{}, errors.New("插件清单缺少 ID、名称或版本")
	}
	if m.Type == "" {
		m.Type = m.Kind
		if m.Type == "" {
			m.Type = "extension"
		}
	}
	return m, nil
}

// Prepare copies the executable to an immutable cache so a running file never blocks package replacement.
func Prepare(ctx context.Context, dir, cache string) (Prepared, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Prepared{}, err
	}
	cache, err = filepath.Abs(cache)
	if err != nil {
		return Prepared{}, err
	}
	manifest, err := ReadManifest(dir)
	if err != nil {
		return Prepared{}, err
	}
	switch PackageMode(dir) {
	case ModePythonBridge:
		return Prepared{}, fmt.Errorf("插件 %s 是 Python 源码插件，需由 python_bridge 运行时加载", manifest.ID)
	case ModeNative:
	default:
		return Prepared{}, errors.New("插件目录缺少当前平台的 Go 产物或 plugin.py")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Prepared{}, err
	}
	defer root.Close()
	return prepareNative(ctx, root, dir, cache, manifest)
}

func lookupNativePreparedCache(key nativeCacheKey) (nativeCacheValue, bool) {
	nativeCacheMu.RLock()
	entry, ok := nativePreparedCache[key]
	nativeCacheMu.RUnlock()
	if !ok {
		return nativeCacheValue{}, false
	}
	info, err := os.Lstat(entry.executable)
	if err != nil || !info.Mode().IsRegular() || info.Size() != key.size {
		nativeCacheMu.Lock()
		delete(nativePreparedCache, key)
		nativeCacheMu.Unlock()
		return nativeCacheValue{}, false
	}
	return entry, true
}

func storeNativePreparedCache(key nativeCacheKey, value nativeCacheValue) {
	nativeCacheMu.Lock()
	if len(nativePreparedCache) >= maxNativeCacheEntries {
		clear(nativePreparedCache)
	}
	nativePreparedCache[key] = value
	nativeCacheMu.Unlock()
}

func hasCandidateCachedExecutable(cache string, size int64) bool {
	entries, err := os.ReadDir(cache)
	if err != nil {
		return false
	}
	suffix := "-" + executableName()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() && info.Size() == size {
			return true
		}
	}
	return false
}

func prepareNative(ctx context.Context, root *os.Root, dir, cache string, manifest Manifest) (Prepared, error) {
	relative := NativeEntrypoint("")
	input, err := root.Open(relative)
	if err != nil {
		return Prepared{}, err
	}
	defer input.Close()
	stat, err := input.Stat()
	if err != nil {
		return Prepared{}, err
	}
	if !stat.Mode().IsRegular() || stat.Size() > 300<<20 {
		return Prepared{}, errors.New("Go 插件产物必须是小于 300 MiB 的普通文件")
	}
	if err := ctx.Err(); err != nil {
		return Prepared{}, err
	}
	cacheKey := nativeCacheKey{
		srcPath:     filepath.Join(dir, relative),
		cacheDir:    cache,
		size:        stat.Size(),
		modTimeUnix: stat.ModTime().UnixNano(),
	}
	if cached, ok := lookupNativePreparedCache(cacheKey); ok {
		return Prepared{Manifest: manifest, Source: dir, Executable: cached.executable, Digest: cached.digest, Mode: ModeNative}, nil
	}
	if err := os.MkdirAll(cache, 0o750); err != nil {
		return Prepared{}, err
	}
	if hasCandidateCachedExecutable(cache, stat.Size()) {
		hash := sha256.New()
		_, err := io.Copy(hash, input)
		if err := errors.Join(err, ctx.Err()); err != nil {
			return Prepared{}, err
		}
		digest := hex.EncodeToString(hash.Sum(nil))
		executable := filepath.Join(cache, digest+"-"+executableName())
		if matchesCacheDigest(executable, digest, stat.Size()) && validateBinary(executable) == nil {
			storeNativePreparedCache(cacheKey, nativeCacheValue{digest: digest, executable: executable})
			return Prepared{Manifest: manifest, Source: dir, Executable: executable, Digest: digest, Mode: ModeNative}, nil
		}
		if _, err := input.Seek(0, io.SeekStart); err != nil {
			return Prepared{}, err
		}
	}
	stage, err := os.CreateTemp(cache, ".plugin-")
	if err != nil {
		return Prepared{}, err
	}
	defer os.Remove(stage.Name())
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(stage, hash), input)
	if err := errors.Join(err, stage.Close(), ctx.Err()); err != nil {
		return Prepared{}, err
	}
	if err := validateBinary(stage.Name()); err != nil {
		return Prepared{}, err
	}
	if err := os.Chmod(stage.Name(), 0o750); err != nil {
		return Prepared{}, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	executable := filepath.Join(cache, digest+"-"+executableName())
	if matchesCacheDigest(executable, digest, stat.Size()) {
		storeNativePreparedCache(cacheKey, nativeCacheValue{digest: digest, executable: executable})
		return Prepared{Manifest: manifest, Source: dir, Executable: executable, Digest: digest, Mode: ModeNative}, nil
	}
	if err := os.Rename(stage.Name(), executable); err != nil {
		if !matchesCacheDigest(executable, digest, stat.Size()) {
			return Prepared{}, err
		}
	}
	storeNativePreparedCache(cacheKey, nativeCacheValue{digest: digest, executable: executable})
	return Prepared{Manifest: manifest, Source: dir, Executable: executable, Digest: digest, Mode: ModeNative}, nil
}

func matchesCacheDigest(path, digest string, size int64) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, io.LimitReader(file, size+1))
	return err == nil && hex.EncodeToString(hash.Sum(nil)) == digest
}

func validateBinary(path string) error {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return fmt.Errorf("插件产物不是可识别的 Go 可执行文件: %w", err)
	}
	var goos, goarch string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "GOOS":
			goos = setting.Value
		case "GOARCH":
			goarch = setting.Value
		}
	}
	if goos != runtime.GOOS || goarch != runtime.GOARCH {
		return fmt.Errorf("Go 插件的目标平台是 %s/%s", goos, goarch)
	}
	return nil
}
