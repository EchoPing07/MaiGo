package translate

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"MaiGo/plugins/sdk"
)

//go:embed runtime/*.go
var runtimeSources embed.FS

const buildModule = "module MaiGo\n\ngo 1.26.5\n"

type Artifact struct {
	Path   string
	Digest string
}

// Build 编译独立的 Go 插件产物。源码、生成器、SDK、工具链与目标平台共同确定缓存键。
func Build(ctx context.Context, root fs.FS, cache string, manifest Manifest) (Artifact, error) {
	program, inputs, err := compile(root, manifest)
	if err != nil {
		return Artifact{}, err
	}
	if err := ctx.Err(); err != nil {
		return Artifact{}, err
	}
	goCommand := strings.TrimSpace(os.Getenv("MAIGO_PLUGIN_GO"))
	if goCommand == "" {
		goCommand = defaultGoCommand()
	}
	goBin, err := exec.LookPath(goCommand)
	if err != nil {
		return Artifact{}, diagnostic(entryFile, nil, "静态转译需要 Go 工具链: %v", err)
	}
	goBin, err = filepath.Abs(goBin)
	if err != nil {
		return Artifact{}, err
	}
	if err := os.MkdirAll(cache, 0o750); err != nil {
		return Artifact{}, err
	}
	buildCache := filepath.Join(cache, "toolchain")
	if err := os.MkdirAll(buildCache, 0o750); err != nil {
		return Artifact{}, err
	}
	env := toolchainEnv(buildCache)
	command := exec.CommandContext(ctx, goBin, "version")
	command.Env = env
	version, err := command.Output()
	if err != nil {
		return Artifact{}, diagnostic(entryFile, nil, "读取 Go 工具链版本失败: %v", err)
	}
	sources := map[string][]byte{"go.mod": []byte(buildModule), "main.go": program}
	if err := collectEmbedded(sources, sdk.Sources, ".", "plugins/sdk"); err != nil {
		return Artifact{}, err
	}
	if err := collectEmbedded(sources, runtimeSources, "runtime", "static/runtime"); err != nil {
		return Artifact{}, err
	}
	hash, err := sourceDigest(ctx, root, inputs, sources, string(version))
	if err != nil {
		return Artifact{}, err
	}
	exe := hash + "-plugin"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	target := filepath.Join(cache, exe)
	if st, err := os.Lstat(target); err == nil && st.Mode().IsRegular() {
		return Artifact{target, hash}, nil
	}
	work, err := os.MkdirTemp("", "maigo-plugin-build-")
	if err != nil {
		return Artifact{}, err
	}
	defer os.RemoveAll(work)
	for name, raw := range sources {
		file := filepath.Join(work, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			return Artifact{}, err
		}
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			return Artifact{}, err
		}
	}
	stage, err := os.MkdirTemp(cache, ".building-")
	if err != nil {
		return Artifact{}, err
	}
	defer os.RemoveAll(stage)
	staged := filepath.Join(stage, exe)
	command = exec.CommandContext(ctx, goBin, "build", "-mod=readonly", "-buildvcs=false", "-trimpath", "-o", staged, ".")
	command.Dir = work
	command.Env = env
	output, err := command.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return Artifact{}, ctx.Err()
		}
		return Artifact{}, diagnostic(entryFile, nil, "Go 构建失败: %v %s", err, strings.TrimSpace(string(output)))
	}
	if err := os.Rename(staged, target); err != nil {
		if info, statErr := os.Lstat(target); statErr != nil || !info.Mode().IsRegular() {
			return Artifact{}, err
		}
	}
	return Artifact{target, hash}, nil
}

func defaultGoCommand() string {
	if current, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			current = resolved
		}
		name := "go"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		bundled := filepath.Join(filepath.Dir(current), "go", "bin", name)
		if info, err := os.Stat(bundled); err == nil && info.Mode().IsRegular() {
			return bundled
		}
	}
	return "go"
}

func isMissing(err error) bool { return errors.Is(err, fs.ErrNotExist) }

func collectEmbedded(out map[string][]byte, source embed.FS, base, target string) error {
	files, err := fs.ReadDir(source, base)
	if err != nil {
		return err
	}
	for _, entry := range files {
		if entry.IsDir() {
			continue
		}
		raw, err := source.ReadFile(filepath.ToSlash(filepath.Join(base, entry.Name())))
		if err != nil {
			return err
		}
		out[target+"/"+entry.Name()] = raw
	}
	return nil
}

func toolchainEnv(cache string) []string {
	env := []string{
		"GOENV=off", "GOTOOLCHAIN=local", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0",
		"GOOS=" + runtime.GOOS, "GOARCH=" + runtime.GOARCH, "GOCACHE=" + cache,
	}
	for _, key := range []string{"SystemRoot", "WINDIR", "TEMP", "TMP", "TMPDIR", "USERPROFILE", "HOME", "LOCALAPPDATA"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func sourceDigest(ctx context.Context, root fs.FS, inputs, generated map[string][]byte, compiler string) (string, error) {
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00%s\x00%s\x00", runtime.GOOS, runtime.GOARCH, compiler, "python-static-v1")
	paths := map[string][]byte{}
	entries, err := fs.ReadDir(root, ".")
	if err != nil {
		return "", err
	}
	var bytes int
	for _, entry := range entries {
		if entry.IsDir() || (entry.Name() != "_manifest.json" && !strings.HasSuffix(entry.Name(), ".py")) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, parsed := inputs[entry.Name()]; !parsed {
			raw, err := readFile(root, entry.Name(), maxSourceBytes)
			if err != nil {
				return "", diagnostic(entry.Name(), nil, "%v", err)
			}
			inputs[entry.Name()] = raw
		}
	}
	for name, raw := range inputs {
		bytes += len(raw)
		if bytes > 16<<20 {
			return "", diagnostic(name, nil, "Python 源码总量超过 16 MiB")
		}
		paths["input/"+name] = raw
	}
	for key, value := range generated {
		paths[key] = value
	}
	ordered := slices.Sorted(maps.Keys(paths))
	for _, key := range ordered {
		raw := paths[key]
		fmt.Fprintf(hash, "%s\x00%d\x00", key, len(raw))
		hash.Write(raw)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
