package board

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

const EventVersion = 1

// Event is one line of board.jsonl. ID, V and TS are assigned by the store.
type Event struct {
	V         int             `json:"v"`
	ID        int64           `json:"id"`
	TS        string          `json:"ts"`
	RequestID string          `json:"request_id"`
	From      string          `json:"from"`
	To        []string        `json:"to,omitempty"`
	Type      string          `json:"type"`
	Task      string          `json:"task,omitempty"`
	Attempt   int             `json:"attempt,omitempty"`
	Refs      []int64         `json:"refs,omitempty"`
	Body      string          `json:"body,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// Request is what a caller submits; the store turns it into an Event.
type Request struct {
	RequestID string
	From      string
	To        []string
	Type      string
	Task      string
	Attempt   int
	Refs      []int64
	Body      string
	Data      json.RawMessage
}

// contentHash identifies the semantic content of an event so that a retried
// request_id can be told apart from a reused one with different content.
func contentHash(from string, to []string, typ, task string, attempt int, refs []int64, body string, data json.RawMessage) string {
	payload, _ := json.Marshal(struct {
		From    string          `json:"from"`
		To      []string        `json:"to"`
		Type    string          `json:"type"`
		Task    string          `json:"task"`
		Attempt int             `json:"attempt"`
		Refs    []int64         `json:"refs"`
		Body    string          `json:"body"`
		Data    json.RawMessage `json:"data"`
	}{from, to, typ, task, attempt, refs, body, data})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func (e *Event) hash() string {
	return contentHash(e.From, e.To, e.Type, e.Task, e.Attempt, e.Refs, e.Body, e.Data)
}

func compactData(data json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		return nil, errf(InvalidArgument, "data is not valid JSON: %v", err)
	}
	if buf.Len() == 0 || buf.Bytes()[0] != '{' {
		return nil, errf(InvalidArgument, "data must be a JSON object")
	}
	return buf.Bytes(), nil
}
