package artifact

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"MaiGo/plugins/sdk"
)

type Process struct {
	Metadata sdk.Metadata
	peer     *sdk.Peer
	done     chan struct{}
	stop     sync.Once
}

func Open(ctx context.Context, artifact Prepared, handler sdk.Handler) (*Process, error) {
	cmd := exec.Command(artifact.Executable)
	cmd.Dir = filepath.Dir(artifact.Executable)
	cmd.Stderr = os.Stderr
	cmd.Env = []string{sdk.StreamFramesEnv + "=1"}
	for _, key := range []string{"SystemRoot", "WINDIR", "PATH", "TEMP", "TMP", "TMPDIR", "TZ"} {
		if value, exists := os.LookupEnv(key); exists {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	for _, setting := range []struct{ key, fallback string }{
		{"GOGC", "50"},
		{"GOMEMLIMIT", "24MiB"},
	} {
		value, exists := os.LookupEnv("MAIGO_GO_NATIVE_" + setting.key)
		if !exists {
			value, exists = os.LookupEnv(setting.key)
		}
		if !exists {
			value = setting.fallback
		}
		cmd.Env = append(cmd.Env, setting.key+"="+value)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	process := &Process{peer: sdk.NewPeer(out, in, handler), done: make(chan struct{})}
	go func() {
		defer close(process.done)
		<-process.peer.Done()
		_ = in.Close()
		_ = out.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	metadata, err := process.Call(ctx, "plugin.describe", nil)
	if err == nil {
		var encoded []byte
		encoded, err = json.Marshal(metadata)
		if err == nil {
			err = json.Unmarshal(encoded, &process.Metadata)
			process.Metadata.DefaultConfig, _ = metadata["default_config"].(map[string]any)
		}
	}
	if err == nil {
		m := process.Metadata
		if m.WireVersion != sdk.WireVersion || m.ID != artifact.ID || m.Version != artifact.Version {
			err = fmt.Errorf("插件产物与清单的 ID、版本或 SDK 协议不一致")
		}
	}
	if err != nil {
		process.Close()
		return nil, err
	}
	if process.Metadata.StreamFrames {
		process.peer.EnableStreamFrames()
	}
	return process, nil
}

func (p *Process) Call(ctx context.Context, method string, payload map[string]any) (map[string]any, error) {
	select {
	case <-p.done:
		return nil, io.ErrClosedPipe
	default:
		return p.peer.Call(ctx, method, payload)
	}
}

func (p *Process) Done() <-chan struct{} { return p.done }

func (p *Process) Close() {
	p.stop.Do(func() { p.peer.Close() })
	<-p.done
}
