package memruntime

// 向量空间输入映射，对齐 sdk_memory_kernel.py 的 _vector_space_inputs 与 vector_space_service 的输入记录
// 输入映射按活动向量空间保存到 vectors/embedding_inputs.json，键为 item_type:item_id

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"MaiGo/internal/A_memorix/core/utils"
)

type vectorSpaceInputsCommit struct {
	path     string
	revision uint64
	file     os.FileInfo
}

// VectorSpaceInputHash 对齐 input_hash，返回文本的 sha256 十六进制摘要
func VectorSpaceInputHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// VectorSpaceInputs 返回输入映射副本
func (k *Kernel) VectorSpaceInputs() map[string]string {
	k.stateMu.RLock()
	defer k.stateMu.RUnlock()
	out := make(map[string]string, len(k.vectorSpaceInputs))
	for key, value := range k.vectorSpaceInputs {
		out[key] = value
	}
	return out
}

// SetVectorSpaceInputs 替换输入映射
func (k *Kernel) SetVectorSpaceInputs(inputs map[string]string) {
	copied := make(map[string]string, len(inputs))
	for key, value := range inputs {
		copied[key] = value
	}
	k.replaceVectorSpaceInputs(copied)
}

func (k *Kernel) replaceVectorSpaceInputs(inputs map[string]string) {
	if inputs == nil {
		inputs = make(map[string]string)
	}
	k.stateMu.Lock()
	k.vectorSpaceInputs = inputs
	k.vectorSpaceInputsRevision++
	k.stateMu.Unlock()
}

// RecordVectorSpaceInput 记录一次向量编码输入，对齐 record_input
func (k *Kernel) RecordVectorSpaceInput(itemType string, itemID string, text string) {
	key := itemType + ":" + itemID
	hash := VectorSpaceInputHash(text)
	k.stateMu.Lock()
	defer k.stateMu.Unlock()
	if k.vectorSpaceInputs[key] == hash {
		return
	}
	if k.vectorSpaceInputs == nil {
		k.vectorSpaceInputs = map[string]string{}
	}
	k.vectorSpaceInputs[key] = hash
	k.vectorSpaceInputsRevision++
}

// VectorSpaceInputsPath 返回当前活动向量空间的输入映射文件
func (k *Kernel) VectorSpaceInputsPath() string {
	return k.vectorSpaceInputsPath(k.ActiveVectorSpaceID())
}

func (k *Kernel) vectorSpaceInputsPath(space string) string {
	root := filepath.Join(k.dataDir, "vectors")
	if space != "" {
		root = filepath.Join(root, "spaces", space)
	}
	return filepath.Join(root, "embedding_inputs.json")
}

// SaveVectorSpaceInputs 持久化输入映射，对齐 _save_inputs 的原子写入
func (k *Kernel) SaveVectorSpaceInputs() error {
	k.vectorSpaceInputsSaveMu.Lock()
	defer k.vectorSpaceInputsSaveMu.Unlock()

	k.stateMu.RLock()
	path := k.vectorSpaceInputsPath(k.activeVectorSpaceID)
	revision := k.vectorSpaceInputsRevision
	saved := k.savedVectorSpaceInputs
	if saved.file != nil && path == saved.path && revision == saved.revision {
		info, err := os.Stat(path)
		if err == nil && info.Size() == saved.file.Size() && info.ModTime().Equal(saved.file.ModTime()) && os.SameFile(info, saved.file) {
			k.stateMu.RUnlock()
			return nil
		}
	}
	entries := make([]vectorSpaceInputEntry, 0, len(k.vectorSpaceInputs))
	for key, value := range k.vectorSpaceInputs {
		entries = append(entries, vectorSpaceInputEntry{key, value})
	}
	k.stateMu.RUnlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
	if err := utils.AtomicWriteFile(path, 0o666, func(file *os.File) error {
		w := bufio.NewWriterSize(file, 32<<10)
		w.WriteByte('{')
		for i, entry := range entries {
			if i > 0 {
				w.WriteByte(',')
			}
			if err := utils.WriteJSONString(w, entry.key, true); err != nil {
				return err
			}
			w.WriteByte(':')
			if err := utils.WriteJSONString(w, entry.value, true); err != nil {
				return err
			}
		}
		w.WriteByte('}')
		return w.Flush()
	}); err != nil {
		return fmt.Errorf("写入向量输入映射失败: %w", err)
	}
	info, _ := os.Stat(path)
	k.savedVectorSpaceInputs = vectorSpaceInputsCommit{path: path, revision: revision, file: info}
	return nil
}

type vectorSpaceInputEntry struct {
	key   string
	value string
}

// LoadVectorSpaceInputs 从当前活动空间读取输入映射
func (k *Kernel) LoadVectorSpaceInputs() error {
	k.vectorSpaceInputsSaveMu.Lock()
	defer k.vectorSpaceInputsSaveMu.Unlock()

	path := k.VectorSpaceInputsPath()
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			k.replaceVectorSpaceInputs(nil)
			return nil
		}
		return fmt.Errorf("读取向量输入映射失败: %w", err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	var inputs map[string]string
	if err := decoder.Decode(&inputs); err != nil {
		return fmt.Errorf("解析向量输入映射失败: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return fmt.Errorf("解析向量输入映射失败: %w", err)
		}
		return fmt.Errorf("解析向量输入映射失败: 存在多个 JSON 值")
	}
	k.replaceVectorSpaceInputs(inputs)
	return nil
}
