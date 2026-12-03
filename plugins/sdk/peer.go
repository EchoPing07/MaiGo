package sdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

const WireVersion = 1
const maxMessageSize = 16 << 20
const maxStreamMessageSize = 384 << 20
const streamChunkSize = 4 << 20

const StreamFramesEnv = "MAIGO_GO_PLUGIN_STREAM_FRAMES"

type Message struct {
	ID       uint64         `json:"id"`
	Method   string         `json:"method,omitempty"`
	Body     map[string]any `json:"body,omitempty"`
	Response bool           `json:"response,omitempty"`
	Cancel   bool           `json:"cancel,omitempty"`
	Error    string         `json:"error,omitempty"`
}

type Handler func(context.Context, string, map[string]any) (map[string]any, error)

type Peer struct {
	ctx     context.Context
	close   context.CancelFunc
	out     chan []byte
	next    atomic.Uint64
	stream  atomic.Bool
	mu      sync.Mutex
	pending map[uint64]chan Message
	active  map[uint64]context.CancelFunc
}

func NewPeer(reader io.Reader, writer io.Writer, handler Handler) *Peer {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Peer{ctx: ctx, close: cancel, out: make(chan []byte, 32), pending: make(map[uint64]chan Message), active: make(map[uint64]context.CancelFunc)}
	go p.write(writer)
	go p.read(reader, handler)
	return p
}

func (p *Peer) Done() <-chan struct{} { return p.ctx.Done() }
func (p *Peer) Close()                { p.close() }
func (p *Peer) EnableStreamFrames()   { p.stream.Store(true) }

func (p *Peer) Call(ctx context.Context, method string, body map[string]any) (map[string]any, error) {
	id := p.next.Add(1)
	ch := make(chan Message, 1)
	p.mu.Lock()
	p.pending[id] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()
	if err := p.send(ctx, Message{ID: id, Method: method, Body: body}); err != nil {
		return nil, err
	}
	select {
	case response := <-ch:
		if response.Error != "" {
			return nil, errors.New(response.Error)
		}
		return response.Body, nil
	case <-p.Done():
		return nil, io.ErrClosedPipe
	case <-ctx.Done():
		frame, _ := json.Marshal(Message{ID: id, Cancel: true})
		select {
		case p.out <- append(frame, '\n'):
		default:
		}
		return nil, ctx.Err()
	}
}

func (p *Peer) send(ctx context.Context, message Message) error {
	frame, err := json.Marshal(message)
	if err != nil {
		return err
	}
	limit := maxMessageSize
	if p.stream.Load() {
		limit = maxStreamMessageSize
	}
	if len(frame) >= limit {
		return fmt.Errorf("插件请求超过 %d 字节", limit)
	}
	select {
	case p.out <- append(frame, '\n'):
		return nil
	case <-p.Done():
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Peer) write(writer io.Writer) {
	defer p.Close()
	for {
		select {
		case <-p.Done():
			return
		case frame := <-p.out:
			if err := writeFrame(writer, frame); err != nil {
				return
			}
		}
	}
}

func writeFrame(writer io.Writer, frame []byte) error {
	if len(frame) <= maxMessageSize {
		_, err := writer.Write(frame)
		return err
	}
	for len(frame) > streamChunkSize {
		if _, err := io.WriteString(writer, "+"); err != nil {
			return err
		}
		if _, err := writer.Write(frame[:streamChunkSize]); err != nil {
			return err
		}
		if _, err := io.WriteString(writer, "\n"); err != nil {
			return err
		}
		frame = frame[streamChunkSize:]
	}
	if _, err := io.WriteString(writer, "="); err != nil {
		return err
	}
	_, err := writer.Write(frame)
	return err
}

func (p *Peer) read(reader io.Reader, handle Handler) {
	defer p.Close()
	buffer := bufio.NewReaderSize(reader, 4096)
	var continued []byte
	for readErr := error(nil); readErr == nil; {
		var frame []byte
		frame, readErr = readFrame(buffer)
		if frame == nil {
			return
		}
		if len(frame) != 0 && (frame[0] == '+' || frame[0] == '=') {
			if !p.stream.Load() || len(continued)+len(frame)-1 >= maxStreamMessageSize {
				return
			}
			continued = append(continued, frame[1:]...)
			if frame[0] == '+' {
				continue
			}
			frame, continued = continued, nil
		} else if len(continued) != 0 {
			return
		}
		var message Message
		if err := decodeJSON(frame, &message); err != nil || message.ID == 0 {
			return
		}
		normalizeNumbers(message.Body)
		p.mu.Lock()
		switch {
		case message.Response:
			if ch := p.pending[message.ID]; ch != nil {
				select {
				case ch <- message:
				default:
				}
			}
			p.mu.Unlock()
		case message.Cancel:
			cancel := p.active[message.ID]
			p.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		default:
			if len(p.active) >= 64 || p.active[message.ID] != nil {
				p.mu.Unlock()
				return
			}
			ctx, cancel := context.WithCancel(p.ctx)
			p.active[message.ID] = cancel
			p.mu.Unlock()
			go p.dispatch(ctx, cancel, handle, message)
		}
	}
}

func readFrame(reader *bufio.Reader) ([]byte, error) {
	var frame []byte
	for {
		part, err := reader.ReadSlice('\n')
		size := len(frame) + len(part)
		if size > maxMessageSize || (size == maxMessageSize && err != nil) {
			return nil, fmt.Errorf("插件单帧超过 %d 字节", maxMessageSize)
		}
		if err == bufio.ErrBufferFull {
			frame = append(frame, part...)
			continue
		}
		if len(frame) != 0 {
			part = append(frame, part...)
		}
		if len(part) == 0 && err != nil {
			return nil, err
		}
		part = bytes.TrimSuffix(part, []byte{'\n'})
		return bytes.TrimSuffix(part, []byte{'\r'}), err
	}
}

func decodeJSON(raw []byte, value any) error {
	if !json.Valid(raw) {
		return errors.New("插件协议收到无效 JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(value)
}

func normalizeNumbers(object map[string]any) {
	for key, value := range object {
		object[key] = normalizeNumber(value)
	}
}

func normalizeNumber(value any) any {
	switch item := value.(type) {
	case json.Number:
		if !strings.ContainsAny(string(item), ".eE") {
			if integer, err := item.Int64(); err == nil {
				return integer
			}
			return item
		}
		if fraction, err := item.Float64(); err == nil {
			return fraction
		}
	case map[string]any:
		normalizeNumbers(item)
	case []any:
		for index, child := range item {
			item[index] = normalizeNumber(child)
		}
	}
	return value
}

func (p *Peer) dispatch(ctx context.Context, cancel context.CancelFunc, handle Handler, request Message) {
	defer cancel()
	defer func() {
		p.mu.Lock()
		delete(p.active, request.ID)
		p.mu.Unlock()
	}()
	response := Message{ID: request.ID, Response: true}
	body, err := handle(ctx, request.Method, request.Body)
	if err != nil {
		response.Error = err.Error()
	} else {
		response.Body = body
	}
	if err := p.send(p.ctx, response); err != nil && p.ctx.Err() == nil {
		_ = p.send(p.ctx, Message{ID: request.ID, Response: true, Error: err.Error()})
	}
}
