package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"mime"
	"net/http"
	"time"
)

const maxSSEEventBytes = 1 << 20

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *tokenUsage     `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func relaySSE(w http.ResponseWriter, resp *http.Response, started time.Time) (tokenUsage, time.Duration, bool) {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get(contentTypeHeader))
	flusher, canFlush := w.(http.Flusher)
	if err != nil || mediaType != "text/event-stream" || !canFlush {
		http.Error(w, "backend did not provide a usable event stream", http.StatusBadGateway)
		return tokenUsage{}, 0, false
	}
	w.Header().Set(contentTypeHeader, "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), maxSSEEventBytes)
	var first time.Duration
	var usage tokenUsage
	for {
		frame, data, framed := readSSEFrame(scanner)
		if !framed {
			return tokenUsage{}, 0, false
		}
		done := bytes.Equal(data, []byte("[DONE]"))
		if !done && !updateStreamState(data, &usage, &first, started) {
			return tokenUsage{}, 0, false
		}
		if _, err := w.Write(frame); err != nil {
			return tokenUsage{}, 0, false
		}
		flusher.Flush()
		if done {
			return usage, first, resp.Request.Context().Err() == nil
		}
	}
}

func updateStreamState(data []byte, usage *tokenUsage, first *time.Duration, started time.Time) bool {
	if len(data) == 0 {
		return true
	}
	var chunk *streamChunk
	if json.Unmarshal(data, &chunk) != nil || chunk == nil {
		return false
	}
	if len(chunk.Error) != 0 && !bytes.Equal(chunk.Error, []byte("null")) {
		return false
	}
	if chunk.Usage != nil {
		*usage = *chunk.Usage
	}
	if *first == 0 && isContentChunk(chunk) {
		*first = time.Since(started)
	}
	return true
}

func isContentChunk(chunk *streamChunk) bool {
	for _, choice := range chunk.Choices {
		if choice.Delta.Content != "" {
			return true
		}
	}
	return false
}

// SSE joins a frame's data lines with newlines and dispatches the frame on a
// blank line. Buffer one bounded frame so malformed data cannot be relayed.
func readSSEFrame(scanner *bufio.Scanner) (frame, data []byte, framed bool) {
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(frame)+len(line)+1 > maxSSEEventBytes {
			return nil, nil, false
		}
		frame = append(frame, line...)
		frame = append(frame, '\n')
		if len(line) == 0 {
			return frame, bytes.TrimSpace(data), true
		}
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
			data = append(data, '\n')
		}
	}
	return nil, nil, false
}
