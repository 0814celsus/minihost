package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"minihost/internal/core"
)

const (
	streamChunk    = 256_000
	apiLogChunk    = 2_000_000
	streamInterval = time.Second
)

// readLog reads a log from offset on. A character that was only written in part
// is left for the next time, unless the log is complete.
func readLog(path string, offset, limit int64, complete bool) (text string, next int64) {
	data := core.ReadFrom(path, offset, limit)
	if !complete || int64(len(data)) == limit {
		for i := 1; i < utf8.UTFMax && i <= len(data); i++ {
			if b := data[len(data)-i]; utf8.RuneStart(b) {
				if !utf8.FullRune(data[len(data)-i:]) {
					data = data[:len(data)-i]
				}
				break
			}
		}
	}
	return strings.ToValidUTF8(string(data), "�"), offset + int64(len(data))
}

// streamLog sends a growing log file as server-sent events until its task is
// finished. Event ids are offsets, so a browser that reconnects continues where
// it was.
func (q *req) streamLog(path string, finished func() (bool, error)) error {
	h := q.w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	q.w.WriteHeader(http.StatusOK)
	flush := http.NewResponseController(q.w).Flush
	pos, _ := strconv.ParseInt(q.r.Header.Get("Last-Event-ID"), 10, 64)
	pos = max(pos, 0)
	for {
		// asked before reading, so nothing written until the end is missed
		done, err := finished()
		if err != nil {
			return nil // the browser reconnects
		}
		for {
			text, next := readLog(path, pos, streamChunk, done)
			if text == "" {
				break
			}
			pos = next
			data, _ := json.Marshal(text)
			if _, err := fmt.Fprintf(q.w, "id: %d\ndata: %s\n\n", pos, data); err != nil {
				return nil
			}
		}
		if done {
			_, _ = fmt.Fprint(q.w, "event: done\ndata: {}\n\n")
			return nil
		}
		if flush() != nil {
			return nil
		}
		select {
		case <-q.r.Context().Done():
			return nil
		case <-q.s.closing:
			return nil
		case <-time.After(streamInterval):
		}
	}
}
