package learners

import (
	"MaiGo/internal/common/fileio"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// 对齐 src/learners/expression_review_store.py

const (
	ReviewEventAI                  = "ai_review"
	ReviewEventManualRescue        = "manual_rescue"
	DefaultExpressionReviewLogPath = "logs/expression_review/review_logs.json"
	maxReviewLogCacheBytes         = 16 << 20
)

// ExpressionReviewState 对齐 local_storage 中的表达审核状态
type ExpressionReviewState struct {
	Checked       bool
	Rejected      bool
	ModifiedBy    *string
	ModifiedByRaw any
}

// AIReviewLogInput append_ai_review_log 入参
type AIReviewLogInput struct {
	SessionID    string
	Situation    string
	Style        string
	Passed       bool
	Reason       string
	Source       string
	ExpressionID *uint
	Error        string
}

// DefaultLocalStorePath 对齐 local_storage 的默认本地存储文件
const DefaultLocalStorePath = "data/local_store.json"

// ExpressionReviewStore 表达审核日志与审核状态存储
type ExpressionReviewStore struct {
	mu             sync.RWMutex
	path           string
	localStorePath string
	states         map[uint]ExpressionReviewState
	localStore     map[string]any
	loaded         bool
	locker         reviewLogLocker

	cachePath    string
	cacheExists  bool
	cacheModTime time.Time
	cacheSize    int64
	cacheValid   bool
	cacheEntries []map[string]any

	tailPath        string
	tailModTime     time.Time
	tailSize        int64
	tailOffset      int64
	tailLastBrace   int64
	tailHasEntries  bool
	tailObjectsOnly bool
	tailValid       bool
}

func NewExpressionReviewStore(path string) *ExpressionReviewStore {
	path = strings.TrimSpace(path)
	if path == "" {
		path = DefaultExpressionReviewLogPath
	}
	return &ExpressionReviewStore{
		path:           path,
		localStorePath: DefaultLocalStorePath,
		states:         map[uint]ExpressionReviewState{},
	}
}

// SetLocalStorePath 覆盖审核状态持久化文件路径（测试隔离用）
func (s *ExpressionReviewStore) SetLocalStorePath(path string) {
	if s == nil {
		return
	}
	path = strings.TrimSpace(path)
	if path == "" {
		path = DefaultLocalStorePath
	}
	s.mu.Lock()
	s.localStorePath = path
	s.loaded = false
	s.localStore = nil
	s.states = map[uint]ExpressionReviewState{}
	s.mu.Unlock()
}

func reviewStateKey(expressionID uint) string {
	return fmt.Sprintf("expression_review:%d", expressionID)
}

var defaultExpressionReviewStore = NewExpressionReviewStore("")

// DefaultExpressionReviewStore 返回进程级审核日志存储
func DefaultExpressionReviewStore() *ExpressionReviewStore {
	return defaultExpressionReviewStore
}

// SetExpressionReviewLogPath 覆盖默认审核日志路径
func SetExpressionReviewLogPath(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		path = DefaultExpressionReviewLogPath
	}
	store := DefaultExpressionReviewStore()
	store.mu.Lock()
	store.path = path
	store.locker = nil
	store.invalidateReviewLogCacheLocked()
	store.mu.Unlock()
}

func (s *ExpressionReviewStore) Path() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.path
}

func (s *ExpressionReviewStore) GetReviewState(expressionID uint) ExpressionReviewState {
	if s == nil || expressionID == 0 {
		return ExpressionReviewState{}
	}
	s.mu.RLock()
	if s.loaded {
		state := s.getReviewStateLocked(expressionID)
		s.mu.RUnlock()
		return state
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocalStoreLocked()
	return s.getReviewStateLocked(expressionID)
}

func (s *ExpressionReviewStore) getReviewStateLocked(expressionID uint) ExpressionReviewState {
	if value, exists := s.localStore[reviewStateKey(expressionID)]; exists {
		if payload, ok := value.(map[string]any); ok {
			return parseExpressionReviewState(payload)
		}
		return ExpressionReviewState{}
	}
	return s.states[expressionID]
}

func (s *ExpressionReviewStore) SetReviewState(expressionID uint, state ExpressionReviewState) {
	if s == nil || expressionID == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocalStoreLocked()
	if s.localStore == nil {
		s.localStore = map[string]any{}
	}
	var modifiedBy any
	if state.ModifiedByRaw != nil {
		modifiedBy = state.ModifiedByRaw
	} else if state.ModifiedBy != nil {
		modifiedBy = *state.ModifiedBy
	}
	payload := map[string]any{
		"checked":     state.Checked,
		"rejected":    state.Rejected,
		"modified_by": modifiedBy,
	}
	s.localStore[reviewStateKey(expressionID)] = payload
	s.states[expressionID] = state
	if err := s.saveLocalStoreLocked(); err != nil {
		zap.L().Warn("表达审核状态持久化失败",
			zap.String("path", s.localStorePath),
			zap.Error(err))
	}
}

func parseExpressionReviewState(value map[string]any) ExpressionReviewState {
	checked, _ := value["checked"].(bool)
	rejected, _ := value["rejected"].(bool)
	rawModifiedBy := value["modified_by"]
	var modifiedBy *string
	if text, ok := rawModifiedBy.(string); ok && strings.TrimSpace(text) != "" {
		trimmed := strings.TrimSpace(text)
		modifiedBy = &trimmed
	}
	return ExpressionReviewState{Checked: checked, Rejected: rejected, ModifiedBy: modifiedBy, ModifiedByRaw: rawModifiedBy}
}

func (s *ExpressionReviewStore) ensureLocalStoreLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.localStore = map[string]any{}
	raw, err := os.ReadFile(s.localStorePath)
	if err != nil {
		if !os.IsNotExist(err) {
			zap.L().Warn("本地存储读取失败，按空存储处理",
				zap.String("path", s.localStorePath),
				zap.Error(err))
		}
		return
	}
	var parsed any
	if err := sonic.Unmarshal(raw, &parsed); err != nil {
		backup := s.localStorePath + ".broken"
		_ = os.Rename(s.localStorePath, backup)
		zap.L().Warn("本地存储损坏，已备份并重建",
			zap.String("path", s.localStorePath),
			zap.String("backup", backup),
			zap.Error(err))
		return
	}
	store, ok := parsed.(map[string]any)
	if !ok {
		_ = os.Remove(s.localStorePath)
		zap.L().Warn("本地存储根节点不是 JSON 对象，已重建", zap.String("path", s.localStorePath))
		return
	}
	s.localStore = store
	for key, value := range store {
		if !strings.HasPrefix(key, "expression_review:") {
			continue
		}
		payload, ok := value.(map[string]any)
		if !ok {
			continue
		}
		idText := strings.TrimPrefix(key, "expression_review:")
		id, err := strconv.ParseUint(strings.TrimSpace(idText), 10, 64)
		if err != nil || id == 0 {
			continue
		}
		s.states[uint(id)] = parseExpressionReviewState(payload)
	}
}

func (s *ExpressionReviewStore) saveLocalStoreLocked() error {
	encoded, err := marshalJSONIndentedNoHTMLEscape(s.localStore)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.localStorePath, encoded, 0o644)
}

type reviewLogFileMeta struct {
	exists         bool
	modTime        time.Time
	size           int64
	tailOffset     int64
	lastBrace      int64
	hasEntries     bool
	hasObjectsOnly bool
}

func (s *ExpressionReviewStore) invalidateReviewLogCacheLocked() {
	s.cachePath = ""
	s.cacheExists = false
	s.cacheModTime = time.Time{}
	s.cacheSize = 0
	s.cacheValid = false
	s.cacheEntries = nil
	s.invalidateReviewLogTailLocked()
}

func (s *ExpressionReviewStore) invalidateReviewLogTailLocked() {
	s.tailPath = ""
	s.tailModTime = time.Time{}
	s.tailSize = 0
	s.tailOffset = -1
	s.tailLastBrace = -1
	s.tailHasEntries = false
	s.tailObjectsOnly = false
	s.tailValid = false
}

func (s *ExpressionReviewStore) setReviewLogCacheLocked(path string, entries []map[string]any, meta reviewLogFileMeta) {
	if meta.exists && meta.tailOffset >= 0 && meta.hasObjectsOnly {
		s.tailPath = path
		s.tailModTime = meta.modTime
		s.tailSize = meta.size
		s.tailOffset = meta.tailOffset
		s.tailLastBrace = meta.lastBrace
		s.tailHasEntries = meta.hasEntries
		s.tailObjectsOnly = meta.hasObjectsOnly
		s.tailValid = true
	} else {
		s.invalidateReviewLogTailLocked()
	}
	if meta.exists && meta.size > maxReviewLogCacheBytes {
		s.cachePath = ""
		s.cacheExists = false
		s.cacheModTime = time.Time{}
		s.cacheSize = 0
		s.cacheValid = false
		s.cacheEntries = nil
		return
	}
	s.cachePath = path
	s.cacheExists = meta.exists
	s.cacheModTime = meta.modTime
	s.cacheSize = meta.size
	s.cacheEntries = entries
	s.cacheValid = true
}

func (s *ExpressionReviewStore) cacheMatchesDiskLocked(path string) bool {
	if !s.cacheValid || s.cachePath != path {
		return false
	}
	info, err := os.Stat(path)
	if !s.cacheExists {
		return os.IsNotExist(err)
	}
	return err == nil && info.Size() == s.cacheSize && info.ModTime().Equal(s.cacheModTime)
}

func (s *ExpressionReviewStore) readEntriesSnapshot() ([]map[string]any, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.RLock()
	if s.cacheMatchesDiskLocked(s.path) {
		entries := s.cacheEntries
		s.mu.RUnlock()
		return entries, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cacheMatchesDiskLocked(s.path) {
		return s.cacheEntries, nil
	}

	var entries []map[string]any
	var meta reviewLogFileMeta
	err := s.withReviewLogLock(true, func() error {
		var readErr error
		entries, meta, readErr = readReviewLogEntriesWithMeta(s.path)
		return readErr
	})
	if err == nil {
		s.setReviewLogCacheLocked(s.path, entries, meta)
		return entries, nil
	}
	var corrupt *corruptedReviewLogError
	if !errors.As(err, &corrupt) {
		return nil, err
	}
	// 共享读锁发现损坏需升级为独占锁，避免多个读者同时重建
	err = s.withReviewLogLock(false, func() error {
		var readErr error
		entries, meta, readErr = s.readEntriesLocked()
		return readErr
	})
	if err == nil {
		s.setReviewLogCacheLocked(s.path, entries, meta)
	}
	return entries, err
}

func (s *ExpressionReviewStore) ReadEntries() ([]map[string]any, error) {
	entries, err := s.readEntriesSnapshot()
	if err != nil || entries == nil {
		return entries, err
	}
	out := make([]map[string]any, len(entries))
	copy(out, entries)
	return out, nil
}

func (s *ExpressionReviewStore) resetCorruptedLog(path string, cause error) error {
	if err := writeFileAtomic(path, []byte("[]"), 0o644); err != nil {
		return err
	}
	zap.L().Warn("表达方式审核日志损坏，已删除并重建",
		zap.String("path", path),
		zap.Error(cause))
	return nil
}

func (s *ExpressionReviewStore) appendEntry(entry map[string]any) (map[string]any, error) {
	written, err := s.appendEntries([]map[string]any{entry})
	if err != nil {
		return nil, err
	}
	return written[0], nil
}

func (s *ExpressionReviewStore) appendEntries(entries []map[string]any) ([]map[string]any, error) {
	if len(entries) == 0 {
		return []map[string]any{}, nil
	}
	encoded, err := marshalJSONIndentedNoHTMLEscape(entries)
	if err != nil {
		return nil, err
	}
	encodedLastBrace := findLastBraceBefore(encoded, len(encoded)-1)

	s.mu.Lock()
	defer s.mu.Unlock()

	err = s.withReviewLogLock(false, func() error {
		if s.tailValid && s.tailPath == s.path && s.tailObjectsOnly && s.tailOffset > 0 {
			ok, newMeta, tailErr := tryTailAppendReviewLog(
				s.path,
				s.tailModTime,
				s.tailSize,
				s.tailOffset,
				s.tailLastBrace,
				s.tailHasEntries,
				encoded,
				encodedLastBrace,
			)
			if tailErr != nil {
				return tailErr
			}
			if ok {
				s.tailModTime = newMeta.modTime
				s.tailSize = newMeta.size
				s.tailOffset = newMeta.tailOffset
				s.tailLastBrace = newMeta.lastBrace
				s.tailHasEntries = true
				s.tailObjectsOnly = true
				s.tailValid = true
				if s.cacheValid && s.cachePath == s.path {
					if newMeta.size <= maxReviewLogCacheBytes {
						s.cacheExists = true
						s.cacheModTime = newMeta.modTime
						s.cacheSize = newMeta.size
						for _, entry := range entries {
							s.cacheEntries = append(s.cacheEntries, cloneReviewEntryMap(entry))
						}
					} else {
						s.cacheValid = false
						s.cacheEntries = nil
					}
				}
				return nil
			}
		}

		createdFresh := false
		writeErr := writeFileAtomicWith(s.path, 0o644, func(temp *os.File) error {
			source, openErr := os.Open(s.path)
			if os.IsNotExist(openErr) {
				createdFresh = true
				_, writeErr := temp.Write(encoded)
				return writeErr
			}
			if openErr != nil {
				return openErr
			}
			defer source.Close()
			if fileio.CloneFile(temp, source) {
				return appendClonedReviewLogJSON(temp, source, encoded)
			}
			return appendReviewLogJSON(temp, source, encoded)
		})
		var corrupt *corruptedReviewLogError
		if errors.As(writeErr, &corrupt) {
			if err := writeFileAtomic(s.path, encoded, 0o644); err != nil {
				return err
			}
			createdFresh = true
			zap.L().Warn("表达方式审核日志损坏，已删除并重建",
				zap.String("path", s.path),
				zap.Error(corrupt))
		} else if writeErr != nil {
			s.invalidateReviewLogCacheLocked()
			return writeErr
		}

		info, statErr := os.Stat(s.path)
		if statErr != nil {
			s.invalidateReviewLogCacheLocked()
			return nil
		}
		meta := reviewLogFileMeta{
			exists:         true,
			modTime:        info.ModTime(),
			size:           info.Size(),
			tailOffset:     info.Size() - 1,
			lastBrace:      info.Size() - int64(len(encoded)) + encodedLastBrace,
			hasEntries:     true,
			hasObjectsOnly: true,
		}
		if createdFresh {
			copied := make([]map[string]any, len(entries))
			for i, entry := range entries {
				copied[i] = cloneReviewEntryMap(entry)
			}
			s.setReviewLogCacheLocked(s.path, copied, meta)
		} else {
			s.cacheValid = false
			s.cacheEntries = nil
			if meta.tailOffset > 0 && meta.lastBrace >= 0 {
				s.tailPath = s.path
				s.tailModTime = meta.modTime
				s.tailSize = meta.size
				s.tailOffset = meta.tailOffset
				s.tailLastBrace = meta.lastBrace
				s.tailHasEntries = true
				s.tailObjectsOnly = true
				s.tailValid = true
			} else {
				s.invalidateReviewLogTailLocked()
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

func cloneReviewEntryMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func findLastBraceBefore(data []byte, end int) int64 {
	for i := end - 1; i >= 0; i-- {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			continue
		case '}':
			return int64(i)
		default:
			return -1
		}
	}
	return -1
}

func findReviewLogTailOffsets(raw []byte, hasEntries bool) (int64, int64) {
	tailOffset := int64(-1)
	for i := len(raw) - 1; i >= 0; i-- {
		switch raw[i] {
		case ' ', '\t', '\r', '\n':
			continue
		case ']':
			tailOffset = int64(i)
		}
		break
	}
	if tailOffset < 0 {
		return -1, -1
	}
	if !hasEntries {
		return tailOffset, -1
	}
	return tailOffset, findLastBraceBefore(raw, int(tailOffset))
}

func tryTailAppendReviewLog(
	path string,
	expectedModTime time.Time,
	expectedSize int64,
	tailOffset int64,
	lastBrace int64,
	hasEntries bool,
	encoded []byte,
	encodedLastBrace int64,
) (bool, reviewLogFileMeta, error) {
	if encodedLastBrace < 0 || len(encoded) < 2 {
		return false, reviewLogFileMeta{}, nil
	}
	if hasEntries && (lastBrace < 0 || lastBrace >= tailOffset) {
		return false, reviewLogFileMeta{}, nil
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		if os.IsNotExist(err) {
			return false, reviewLogFileMeta{}, nil
		}
		return false, reviewLogFileMeta{}, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return false, reviewLogFileMeta{}, err
	}
	if info.Size() != expectedSize || !info.ModTime().Equal(expectedModTime) || tailOffset >= info.Size() {
		_ = file.Close()
		return false, reviewLogFileMeta{}, nil
	}
	var marker [1]byte
	if _, err := file.ReadAt(marker[:], tailOffset); err != nil || marker[0] != ']' {
		_ = file.Close()
		return false, reviewLogFileMeta{}, nil
	}
	var writeOffset int64
	var payload []byte
	var newTailOffset, newLastBrace int64
	if !hasEntries {
		writeOffset = 0
		payload = encoded
		newTailOffset = int64(len(encoded) - 1)
		newLastBrace = encodedLastBrace
	} else {
		if _, err := file.ReadAt(marker[:], lastBrace); err != nil || marker[0] != '}' {
			_ = file.Close()
			return false, reviewLogFileMeta{}, nil
		}
		writeOffset = lastBrace + 1
		payload = make([]byte, len(encoded))
		payload[0] = ','
		copy(payload[1:], encoded[1:])
		newTailOffset = lastBrace + int64(len(encoded))
		newLastBrace = lastBrace + 1 + encodedLastBrace
	}
	if _, err := file.WriteAt(payload, writeOffset); err != nil {
		_ = file.Close()
		return false, reviewLogFileMeta{}, err
	}
	newSize := writeOffset + int64(len(payload))
	if err := file.Truncate(newSize); err != nil {
		_ = file.Close()
		return false, reviewLogFileMeta{}, err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return false, reviewLogFileMeta{}, err
	}
	if err := file.Close(); err != nil {
		return false, reviewLogFileMeta{}, err
	}
	newInfo, err := os.Stat(path)
	if err != nil {
		return false, reviewLogFileMeta{}, err
	}
	return true, reviewLogFileMeta{
		exists:         true,
		modTime:        newInfo.ModTime(),
		size:           newInfo.Size(),
		tailOffset:     newTailOffset,
		lastBrace:      newLastBrace,
		hasEntries:     true,
		hasObjectsOnly: true,
	}, nil
}

// appendClonedReviewLogJSON appends by rewriting only the tail of a private clone.
func appendClonedReviewLogJSON(dst, src *os.File, entryArray []byte) error {
	var hasEntry, hasNonObject bool
	offset, err := scanReviewLogJSON(src, func(item json.RawMessage) error {
		hasEntry = true
		hasNonObject = hasNonObject || item[0] != '{'
		return nil
	})
	if err != nil {
		return err
	}
	if hasNonObject {
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := dst.Truncate(0); err != nil {
			return err
		}
		return appendReviewLogJSON(dst, src, entryArray)
	}
	end, err := dst.Seek(offset-1, io.SeekStart)
	if err != nil {
		return err
	}
	if hasEntry {
		n, err := dst.WriteString(",")
		if err != nil {
			return err
		}
		end += int64(n)
	}
	n, err := dst.Write(entryArray[1:])
	if err != nil {
		return err
	}
	return dst.Truncate(end + int64(n))
}

// appendReviewLogJSON validates and copies the array when cloning is unavailable.
func appendReviewLogJSON(dst io.Writer, src io.Reader, entryArray []byte) error {
	writer := bufio.NewWriterSize(dst, 32*1024)
	if err := writer.WriteByte('['); err != nil {
		return err
	}
	_, err := scanReviewLogJSON(src, func(item json.RawMessage) error {
		if item[0] != '{' {
			return nil
		}
		if _, err := writer.WriteString("\n  "); err != nil {
			return err
		}
		if _, err := writer.Write(item); err != nil {
			return err
		}
		return writer.WriteByte(',')
	})
	if err != nil {
		return err
	}
	if _, err := writer.Write(entryArray[1:]); err != nil {
		return err
	}
	return writer.Flush()
}

func scanReviewLogJSON(src io.Reader, visit func(json.RawMessage) error) (int64, error) {
	decoder := json.NewDecoder(src)
	token, err := decoder.Token()
	if err != nil {
		return 0, reviewLogDecodeError(err)
	}
	if token != json.Delim('[') {
		return 0, &corruptedReviewLogError{cause: fmt.Errorf("表达方式审核日志格式异常，应为 JSON 数组")}
	}
	var item json.RawMessage
	for decoder.More() {
		if err := decoder.Decode(&item); err != nil {
			return 0, reviewLogDecodeError(err)
		}
		if err := visit(item); err != nil {
			return 0, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return 0, reviewLogDecodeError(err)
	}
	offset := decoder.InputOffset()
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return 0, &corruptedReviewLogError{cause: fmt.Errorf("表达方式审核日志数组后存在额外数据")}
		}
		return 0, reviewLogDecodeError(err)
	}
	return offset, nil
}

func reviewLogDecodeError(err error) error {
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &corruptedReviewLogError{cause: err}
	}
	return err
}

func (s *ExpressionReviewStore) readEntriesLocked() ([]map[string]any, reviewLogFileMeta, error) {
	entries, meta, err := readReviewLogEntriesWithMeta(s.path)
	if err == nil {
		return entries, meta, nil
	}
	var corrupt *corruptedReviewLogError
	if !errors.As(err, &corrupt) {
		return nil, reviewLogFileMeta{}, err
	}
	if resetErr := s.resetCorruptedLog(s.path, corrupt); resetErr != nil {
		return nil, reviewLogFileMeta{}, resetErr
	}
	info, statErr := os.Stat(s.path)
	if statErr != nil {
		return []map[string]any{}, reviewLogFileMeta{tailOffset: -1, lastBrace: -1}, nil
	}
	return []map[string]any{}, reviewLogFileMeta{
		exists:         true,
		modTime:        info.ModTime(),
		size:           info.Size(),
		tailOffset:     info.Size() - 1,
		lastBrace:      -1,
		hasEntries:     false,
		hasObjectsOnly: true,
	}, nil
}

type corruptedReviewLogError struct {
	cause error
}

func (e *corruptedReviewLogError) Error() string {
	return e.cause.Error()
}

func (e *corruptedReviewLogError) Unwrap() error {
	return e.cause
}

// readReviewLogEntries 只读解析文件，不修改损坏日志
func readReviewLogEntries(path string) ([]map[string]any, error) {
	entries, _, err := readReviewLogEntriesWithMeta(path)
	return entries, err
}

func readReviewLogEntriesWithMeta(path string) ([]map[string]any, reviewLogFileMeta, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []map[string]any{}, reviewLogFileMeta{exists: false, tailOffset: -1, lastBrace: -1}, nil
		}
		return nil, reviewLogFileMeta{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, reviewLogFileMeta{}, err
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, reviewLogFileMeta{}, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, reviewLogFileMeta{}, &corruptedReviewLogError{cause: io.EOF}
	}
	if trimmed[0] != '[' {
		var check any
		if err := sonic.Unmarshal(trimmed, &check); err != nil {
			return nil, reviewLogFileMeta{}, &corruptedReviewLogError{cause: err}
		}
		return nil, reviewLogFileMeta{}, &corruptedReviewLogError{cause: fmt.Errorf("表达方式审核日志格式异常，应为 JSON 数组")}
	}
	var out []map[string]any
	hasObjectsOnly := true
	if err := sonic.Unmarshal(trimmed, &out); err == nil {
		if out == nil {
			out = []map[string]any{}
		}
		hasNil := false
		for _, item := range out {
			if item == nil {
				hasNil = true
				break
			}
		}
		if hasNil {
			hasObjectsOnly = false
			filtered := out[:0]
			for _, item := range out {
				if item != nil {
					filtered = append(filtered, item)
				}
			}
			out = filtered
		}
	} else {
		var list []any
		if err := sonic.Unmarshal(trimmed, &list); err != nil {
			return nil, reviewLogFileMeta{}, &corruptedReviewLogError{cause: err}
		}
		out = make([]map[string]any, 0, len(list))
		for _, entry := range list {
			if item, ok := entry.(map[string]any); ok {
				out = append(out, item)
			} else {
				hasObjectsOnly = false
			}
		}
	}
	tailOffset, lastBrace := findReviewLogTailOffsets(raw, len(out) > 0)
	meta := reviewLogFileMeta{
		exists:         true,
		modTime:        info.ModTime(),
		size:           info.Size(),
		tailOffset:     tailOffset,
		lastBrace:      lastBrace,
		hasEntries:     len(out) > 0,
		hasObjectsOnly: hasObjectsOnly,
	}
	return out, meta, nil
}

// marshalJSONIndentedNoHTMLEscape 对齐 Python json.dump(ensure_ascii=False, indent=2) 的转义行为
func marshalJSONIndentedNoHTMLEscape(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// writeFileAtomic 同目录临时文件写完并 fsync 后 rename，避免半写 JSON
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomicWith(path, perm, func(temp *os.File) error {
		_, err := temp.Write(data)
		return err
	})
}

func writeFileAtomicWith(path string, perm os.FileMode, write func(*os.File) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	cleanup := func() {
		_ = temp.Close()
		_ = os.Remove(tempPath)
	}
	if err := write(temp); err != nil {
		cleanup()
		return err
	}
	if err := temp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if err := temp.Sync(); err != nil {
		cleanup()
		return err
	}
	fileio.DropCache(temp)
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}

func nowReviewTimestamp() string {
	return time.Now().Format("2006-01-02T15:04:05-07:00")
}

// newReviewLogID 对齐 Python uuid.uuid4().hex：32 位小写十六进制，无连字符
func newReviewLogID() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")
}

func buildAIReviewLogEntry(input AIReviewLogInput) map[string]any {
	var expressionID any
	if input.ExpressionID != nil {
		expressionID = int(*input.ExpressionID)
	}
	entry := map[string]any{
		"id":            newReviewLogID(),
		"event":         ReviewEventAI,
		"created_at":    nowReviewTimestamp(),
		"expression_id": expressionID,
		"session_id":    strings.TrimSpace(input.SessionID),
		"passed":        input.Passed,
		"reason":        strings.TrimSpace(input.Reason),
		"situation":     strings.TrimSpace(input.Situation),
		"style":         strings.TrimSpace(input.Style),
		"source":        input.Source,
	}
	if input.Error != "" {
		entry["error"] = input.Error
	}
	return entry
}

// AppendAIReviewLog 记录一次 AI 审核结果，供 WebUI 回看和人工救回
func (s *ExpressionReviewStore) AppendAIReviewLog(input AIReviewLogInput) (map[string]any, error) {
	return s.appendEntry(buildAIReviewLogEntry(input))
}

// AppendAIReviewLogs 批量记录多条 AI 审核结果，减少文件锁与落盘次数
func (s *ExpressionReviewStore) AppendAIReviewLogs(inputs []AIReviewLogInput) ([]map[string]any, error) {
	if len(inputs) == 0 {
		return []map[string]any{}, nil
	}
	entries := make([]map[string]any, len(inputs))
	for i, input := range inputs {
		entries[i] = buildAIReviewLogEntry(input)
	}
	return s.appendEntries(entries)
}

// AppendManualRescueLog 记录一次从 AI 审核日志中人工恢复表达方式的操作
func (s *ExpressionReviewStore) AppendManualRescueLog(reviewLogID string, expressionID uint) (map[string]any, error) {
	entry := map[string]any{
		"id":            newReviewLogID(),
		"event":         ReviewEventManualRescue,
		"created_at":    nowReviewTimestamp(),
		"review_log_id": reviewLogID,
		"expression_id": int(expressionID),
	}
	return s.appendEntry(entry)
}

func parseReviewCreatedAt(value any) time.Time {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return time.Unix(0, 0)
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999-07:00"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed
		}
	}
	return time.Unix(0, 0)
}

type timedReviewEntry struct {
	entry     map[string]any
	id        string
	createdAt time.Time
}

func rescueByReviewID(entries []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	latestAt := map[string]time.Time{}
	for _, entry := range entries {
		event, _ := entry["event"].(string)
		reviewLogID := strings.TrimSpace(stringAny(entry["review_log_id"]))
		if event != ReviewEventManualRescue || reviewLogID == "" {
			continue
		}
		createdAt := parseReviewCreatedAt(entry["created_at"])
		if prev, exists := latestAt[reviewLogID]; !exists || createdAt.After(prev) {
			out[reviewLogID] = entry
			latestAt[reviewLogID] = createdAt
		}
	}
	return out
}

func withRescueState(entry, rescue map[string]any) map[string]any {
	enriched := make(map[string]any, len(entry)+3)
	for key, value := range entry {
		enriched[key] = value
	}
	enriched["rescued"] = rescue != nil
	if rescue != nil {
		enriched["rescued_expression_id"] = rescue["expression_id"]
		enriched["rescued_at"] = rescue["created_at"]
	} else {
		enriched["rescued_expression_id"] = nil
		enriched["rescued_at"] = nil
	}
	return enriched
}

// GetRecentAIReviewLogs 返回最近的 AI 审核记录并按 created_at 倒序
func (s *ExpressionReviewStore) GetRecentAIReviewLogs(limit int, passed *bool, sessionID string) ([]map[string]any, error) {
	entries, err := s.readEntriesSnapshot()
	if err != nil {
		return nil, err
	}
	rescues := rescueByReviewID(entries)
	normalizedSessionID := strings.TrimSpace(sessionID)

	reviews := make([]timedReviewEntry, 0, len(entries))
	for _, entry := range entries {
		if !reviewLogEntryIsAI(entry) {
			continue
		}
		id := strings.TrimSpace(stringAny(entry["id"]))
		if id == "" {
			continue
		}
		if passed != nil {
			entryPassed, _ := entry["passed"].(bool)
			if entryPassed != *passed {
				continue
			}
		}
		if normalizedSessionID != "" && strings.TrimSpace(stringAny(entry["session_id"])) != normalizedSessionID {
			continue
		}
		reviews = append(reviews, timedReviewEntry{
			entry:     entry,
			id:        id,
			createdAt: parseReviewCreatedAt(entry["created_at"]),
		})
	}

	sort.SliceStable(reviews, func(i, j int) bool {
		return reviews[i].createdAt.After(reviews[j].createdAt)
	})
	if limit < 1 {
		limit = 1
	}
	if len(reviews) > limit {
		reviews = reviews[:limit]
	}
	out := make([]map[string]any, 0, len(reviews))
	for _, item := range reviews {
		out = append(out, withRescueState(item.entry, rescues[item.id]))
	}
	return out, nil
}

// GetAIReviewLog 按日志 ID 获取一条 AI 审核记录
func (s *ExpressionReviewStore) GetAIReviewLog(reviewLogID string) (map[string]any, error) {
	normalizedID := strings.TrimSpace(reviewLogID)
	if normalizedID == "" {
		return nil, nil
	}
	entries, err := s.readEntriesSnapshot()
	if err != nil {
		return nil, err
	}
	rescues := rescueByReviewID(entries)
	for _, entry := range entries {
		if !reviewLogEntryIsAI(entry) {
			continue
		}
		if strings.TrimSpace(stringAny(entry["id"])) == normalizedID {
			return withRescueState(entry, rescues[normalizedID]), nil
		}
	}
	return nil, nil
}

// reviewLogEntryIsAI 对齐 Python entry.get("event", AI_REVIEW_EVENT)：缺省视为 AI，空/其他值排除
func reviewLogEntryIsAI(entry map[string]any) bool {
	raw, exists := entry["event"]
	if !exists {
		return true
	}
	event, ok := raw.(string)
	return ok && event == ReviewEventAI
}

// stringAny 宽松转字符串，nil 视为空
func stringAny(value any) string {
	return jsonAnyText(value)
}
