// Tencent is pleased to support the open source community by making trpc-mcp-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-mcp-go is licensed under the Apache License Version 2.0.

package mcp

import (
	"bufio"
	"io"
	"strings"
)

type sseEvent struct {
	name string
	data string
	id   *string
}

type sseEventReader struct {
	reader    *bufio.Reader
	firstLine bool
	skipLF    bool
}

func newSSEEventReader(body io.Reader) *sseEventReader {
	return &sseEventReader{reader: bufio.NewReader(body), firstLine: true}
}

// next reads through the blank line that dispatches an SSE event.
func (r *sseEventReader) next() (sseEvent, error) {
	var event sseEvent
	var data []string
	for {
		line, err := r.readLine()
		if err != nil {
			return sseEvent{}, err
		}
		if r.firstLine {
			line = strings.TrimPrefix(line, "\ufeff")
			r.firstLine = false
		}
		if line == "" {
			if len(data) > 0 || event.id != nil {
				event.data = strings.Join(data, "\n")
				return event, nil
			}
			event.name = ""
			continue
		}

		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event.name = value
		case "data":
			data = append(data, value)
		case "id":
			if !strings.ContainsRune(value, 0) {
				event.id = &value
			}
		}
	}
}

// readLine accepts LF, CRLF and CR. A CR ends the line immediately, even
// when the next byte has not arrived yet.
func (r *sseEventReader) readLine() (string, error) {
	var line strings.Builder
	for {
		b, err := r.reader.ReadByte()
		if err != nil {
			return "", err
		}
		if r.skipLF {
			r.skipLF = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\r':
			r.skipLF = true
			return line.String(), nil
		case '\n':
			return line.String(), nil
		default:
			line.WriteByte(b)
		}
	}
}
