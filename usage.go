package main

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"
)

type tokenUsage struct{ Prompt, Completion int64 }

// usageBody passes an upstream response through unchanged while watching it
// for token counts: Ollama's native API reports prompt_eval_count/eval_count
// (in the final chunk when streaming), the OpenAI-compatible API reports a
// "usage" object (in the final SSE event when streaming). When the body is
// closed, done is called exactly once with the last counts seen.
type usageBody struct {
	rc       io.ReadCloser
	buf      []byte
	skipping bool
	usage    tokenUsage
	once     sync.Once
	done     func(tokenUsage)
}

const maxScanLine = 16 << 20 // lines longer than this are passed through but not parsed

func newUsageBody(rc io.ReadCloser, done func(tokenUsage)) *usageBody {
	return &usageBody{rc: rc, done: done}
}

func (b *usageBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.feed(p[:n])
	}
	return n, err
}

func (b *usageBody) feed(chunk []byte) {
	for len(chunk) > 0 {
		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			if !b.skipping {
				b.buf = append(b.buf, chunk...)
				if len(b.buf) > maxScanLine {
					b.buf, b.skipping = b.buf[:0], true
				}
			}
			return
		}
		if !b.skipping {
			b.buf = append(b.buf, chunk[:i]...)
			b.parse(b.buf)
		}
		b.buf, b.skipping = b.buf[:0], false
		chunk = chunk[i+1:]
	}
}

func (b *usageBody) parse(line []byte) {
	line = bytes.TrimSpace(line)
	line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if len(line) == 0 || line[0] != '{' {
		return
	}
	var m struct {
		PromptEvalCount int64 `json:"prompt_eval_count"`
		EvalCount       int64 `json:"eval_count"`
		Usage           *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(line, &m) != nil {
		return
	}
	if m.PromptEvalCount > 0 || m.EvalCount > 0 {
		b.usage = tokenUsage{m.PromptEvalCount, m.EvalCount}
	}
	if m.Usage != nil && (m.Usage.PromptTokens > 0 || m.Usage.CompletionTokens > 0) {
		b.usage = tokenUsage{m.Usage.PromptTokens, m.Usage.CompletionTokens}
	}
}

func (b *usageBody) Close() error {
	err := b.rc.Close()
	b.once.Do(func() {
		if !b.skipping && len(b.buf) > 0 {
			b.parse(b.buf)
		}
		b.done(b.usage)
	})
	return err
}

// sseUsageStripper removes usage-only events ("choices": [] plus "usage")
// from an OpenAI-style event stream. It is used when the guard asked Ollama
// for usage on the client's behalf, so clients that read choices[0] of every
// chunk keep working. Everything else passes through as soon as each event
// is complete.
type sseUsageStripper struct {
	src io.ReadCloser
	in  []byte
	out []byte
	err error
}

const maxSSEEvent = 4 << 20

func (s *sseUsageStripper) Read(p []byte) (int, error) {
	for len(s.out) == 0 && s.err == nil {
		buf := make([]byte, 32<<10)
		n, err := s.src.Read(buf)
		s.in = append(s.in, buf[:n]...)
		for {
			i := bytes.Index(s.in, []byte("\n\n"))
			if i < 0 {
				break
			}
			ev := s.in[:i+2]
			if !isUsageOnlyEvent(ev) {
				s.out = append(s.out, ev...)
			}
			s.in = s.in[i+2:]
		}
		if len(s.in) > maxSSEEvent { // not the stream we expected; stop filtering
			s.out, s.in = append(s.out, s.in...), nil
		}
		if err != nil {
			s.out, s.in, s.err = append(s.out, s.in...), nil, err
		}
	}
	if len(s.out) == 0 {
		return 0, s.err
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	return n, nil
}

func (s *sseUsageStripper) Close() error { return s.src.Close() }

func isUsageOnlyEvent(ev []byte) bool {
	line := bytes.TrimSpace(ev)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	line = bytes.TrimSpace(line[len("data:"):])
	if len(line) == 0 || line[0] != '{' {
		return false
	}
	var m struct {
		Choices []json.RawMessage `json:"choices"`
		Usage   json.RawMessage   `json:"usage"`
	}
	return json.Unmarshal(line, &m) == nil && len(m.Choices) == 0 && len(m.Usage) > 0 && string(m.Usage) != "null"
}
