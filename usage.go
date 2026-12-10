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
