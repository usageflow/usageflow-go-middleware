package toolactivity

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

type response struct {
	ID      string   `json:"id"`
	Content []block  `json:"content"`
	Output  []block  `json:"output"`
	Choices []choice `json:"choices"`
}

type choice struct {
	Index        int    `json:"index"`
	Message      block  `json:"message"`
	Delta        block  `json:"delta"`
	FinishReason string `json:"finish_reason"`
}

func (b *Batch) JSON(data []byte, protocol Protocol, now time.Time) {
	if len(data) > MaxBody {
		b.Dropped++
		b.Partial = true
		return
	}
	var doc response
	if json.Unmarshal(data, &doc) != nil {
		b.failure()
		return
	}
	b.Response = id(doc.ID)
	switch protocol {
	case Anthropic:
		for _, part := range doc.Content {
			if anthropicResult(part) {
				b.hostedResult(part, now.UnixMilli())
				continue
			}
			if item := call(part, protocol, now.UnixMilli()); item.At != 0 {
				b.add(&b.Calls, item)
			}
		}
	case Responses:
		for _, part := range doc.Output {
			b.output(part, call(part, protocol, now.UnixMilli()))
		}
	case Chat:
		for _, c := range doc.Choices {
			for _, part := range c.Message.ToolCalls {
				item := call(part, protocol, now.UnixMilli())
				item.Partial = c.FinishReason == "length" || c.FinishReason == "content_filter"
				if item.At != 0 {
					b.add(&b.Calls, item)
				}
			}
		}
	}
}

func (b *Batch) output(part block, item Observation) {
	if item.At == 0 {
		return
	}
	item.Partial = part.Status == "incomplete" || part.Status == "in_progress"
	b.add(&b.Calls, item)
	if item.Execution == "provider" && (part.Status == "completed" || failed(part.Status, part.Error)) {
		b.add(&b.Results, Observation{ID: item.ID, Hosted: true, At: item.At, Bytes: size(part.Output), Failed: failed(part.Status, part.Error)})
	}
}

type fragment struct {
	item Observation
	n    int
	seen bool
	done bool
}

type Stream struct {
	batch    *Batch
	protocol Protocol
	pending  map[[2]int]*fragment
	order    [][2]int
	line     []byte
	event    []byte
	skipLine bool
	skipData bool
	ended    bool
}

func NewStream(batch *Batch, protocol Protocol) *Stream {
	return &Stream{batch: batch, protocol: protocol}
}

// Feed accepts arbitrary read boundaries. Only the current SSE event and
// bounded per-call metadata survive the read, never argument fragments.
func (s *Stream) Feed(data []byte) {
	for len(data) != 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			s.appendLine(data)
			return
		}
		s.appendLine(data[:i])
		if s.skipLine {
			s.skipData = true
		} else {
			line := bytes.TrimSuffix(s.line, []byte("\r"))
			if len(line) == 0 {
				s.dispatch()
			} else if field, ok := bytes.CutPrefix(line, []byte("data:")); ok && !s.skipData {
				field = bytes.TrimPrefix(field, []byte(" "))
				if len(s.event)+len(field)+1 > maxEvent {
					s.skipData = true
					s.batch.failure()
				} else {
					if len(s.event) != 0 {
						s.event = append(s.event, '\n')
					}
					s.event = append(s.event, field...)
				}
			}
		}
		s.line, s.skipLine, data = s.line[:0], false, data[i+1:]
	}
}

func (s *Stream) appendLine(part []byte) {
	if s.skipLine {
		return
	}
	if len(s.line)+len(part) > maxEvent {
		s.skipLine = true
		s.batch.failure()
		return
	}
	s.line = append(s.line, part...)
}

func (s *Stream) dispatch() {
	if !s.skipData && len(s.event) != 0 {
		s.Event(s.event, time.Now())
	}
	s.event, s.skipData = s.event[:0], false
}

func (s *Stream) state(key [2]int, item Observation) *fragment {
	if st := s.pending[key]; st != nil {
		return st
	}
	if len(s.pending) >= maxTools {
		s.batch.Dropped = min(s.batch.Dropped+1, 1000)
		s.batch.Partial = true
		return nil
	}
	if s.pending == nil {
		s.pending = make(map[[2]int]*fragment)
	}
	st := &fragment{item: item}
	s.pending[key] = st
	s.order = append(s.order, key)
	return st
}

func (f *fragment) delta(encoded json.RawMessage) {
	if n := size(encoded); n != nil {
		f.n = min(f.n+*n, maxSize)
		f.seen = true
	}
}

func (f *fragment) observation() Observation {
	item := f.item
	if f.seen {
		item.Bytes = &f.n
	}
	item.Partial = item.Partial || !f.done
	return item
}

func (s *Stream) Event(data []byte, now time.Time) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		s.ended = true
		return
	}
	var ev struct {
		Type        string          `json:"type"`
		ID          string          `json:"id"`
		Response    response        `json:"response"`
		Message     response        `json:"message"`
		Index       int             `json:"index"`
		OutputIndex int             `json:"output_index"`
		Block       block           `json:"content_block"`
		Item        block           `json:"item"`
		Delta       json.RawMessage `json:"delta"`
		Choices     []choice        `json:"choices"`
	}
	if len(data) > maxEvent || json.Unmarshal(data, &ev) != nil {
		s.batch.failure()
		return
	}
	stamp := now.UnixMilli()
	switch s.protocol {
	case Anthropic:
		key := [2]int{0, ev.Index}
		switch ev.Type {
		case "message_start":
			s.batch.Response = id(ev.Message.ID)
		case "content_block_start":
			if anthropicResult(ev.Block) {
				s.batch.hostedResult(ev.Block, stamp)
			} else if item := call(ev.Block, Anthropic, stamp); item.At != 0 {
				s.state(key, item)
			}
		case "content_block_delta":
			if f := s.pending[key]; f != nil {
				var delta struct {
					Partial json.RawMessage `json:"partial_json"`
				}
				if json.Unmarshal(ev.Delta, &delta) == nil {
					f.delta(delta.Partial)
				}
			}
		case "content_block_stop":
			if f := s.pending[key]; f != nil {
				f.done = true
			}
		case "message_stop":
			s.ended = true
		}
	case Responses:
		key := [2]int{0, ev.OutputIndex}
		switch ev.Type {
		case "response.created", "response.in_progress":
			s.batch.Response = id(ev.Response.ID)
		case "response.output_item.added", "response.output_item.done":
			item := call(ev.Item, Responses, stamp)
			if item.At == 0 {
				return
			}
			if f := s.state(key, item); f != nil && ev.Type == "response.output_item.done" {
				item.At = f.item.At
				if item.Bytes == nil {
					item.Bytes = f.observation().Bytes
				}
				f.item, f.seen, f.done = item, false, true
				f.item.Partial = ev.Item.Status == "incomplete" || ev.Item.Status == "in_progress"
				if item.Execution == "provider" && (ev.Item.Status == "completed" || failed(ev.Item.Status, ev.Item.Error)) {
					s.batch.add(&s.batch.Results, Observation{ID: item.ID, Hosted: true, At: stamp, Bytes: size(ev.Item.Output), Failed: failed(ev.Item.Status, ev.Item.Error)})
				}
			}
		case "response.web_search_call.completed", "response.file_search_call.completed",
			"response.code_interpreter_call.completed", "response.image_generation_call.completed",
			"response.mcp_call.completed", "response.mcp_call.failed":
			if f := s.pending[key]; f != nil && f.item.Execution == "provider" {
				f.done = true
				s.batch.add(&s.batch.Results, Observation{ID: f.item.ID, Hosted: true, At: stamp, Failed: ev.Type == "response.mcp_call.failed"})
			}
		case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
			if f := s.pending[key]; f != nil {
				f.delta(ev.Delta)
			}
		case "response.completed", "response.incomplete", "response.failed":
			s.ended = true
			s.batch.Response = first(id(ev.Response.ID), s.batch.Response)
			for index, part := range ev.Response.Output {
				item := call(part, Responses, stamp)
				if item.At == 0 {
					continue
				}
				if f := s.state([2]int{0, index}, item); f != nil && !f.done {
					item.At = f.item.At
					if item.Bytes == nil {
						item.Bytes = f.observation().Bytes
					}
					f.item, f.seen, f.done = item, false, ev.Type == "response.completed"
					f.item.Partial = part.Status == "incomplete" || part.Status == "in_progress"
					if item.Execution == "provider" && (part.Status == "completed" || failed(part.Status, part.Error)) {
						s.batch.add(&s.batch.Results, Observation{ID: item.ID, Hosted: true, At: stamp, Bytes: size(part.Output), Failed: failed(part.Status, part.Error)})
					}
				}
			}
		}
	case Chat:
		s.batch.Response = first(id(ev.ID), s.batch.Response)
		for _, c := range ev.Choices {
			for _, part := range c.Delta.ToolCalls {
				key := [2]int{c.Index, part.Index}
				f := s.state(key, Observation{At: stamp, Execution: "client"})
				if f == nil {
					continue
				}
				f.item.ID = first(part.ID, f.item.ID)
				f.item.Kind = first(part.Type, f.item.Kind)
				var detail *block
				switch {
				case part.Function != nil:
					detail = part.Function
					f.delta(detail.Arguments)
				case part.Custom != nil:
					detail = part.Custom
					f.delta(detail.Input)
				}
				if detail != nil && len(f.item.Name)+len(detail.Name) <= 128 {
					f.item.Name += detail.Name
				} else if detail != nil && detail.Name != "" {
					f.item.Name = strings.Repeat("!", 129)
				}
			}
			if c.FinishReason != "" {
				for key, f := range s.pending {
					if key[0] == c.Index {
						f.done = true
						f.item.Partial = c.FinishReason == "length" || c.FinishReason == "content_filter"
					}
				}
			}
		}
	}
}

func (s *Stream) Finish() {
	for _, key := range s.order {
		item := s.pending[key].observation()
		s.batch.add(&s.batch.Calls, item)
	}
	if !s.ended {
		s.batch.Partial = true
	}
}

func (s *Stream) Ended() bool { return s.ended }
