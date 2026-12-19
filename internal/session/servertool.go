package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Types of the OpenRouter server tools that ace enables. Items of other
// server-tool types still parse, generically.
const (
	ServerToolWebSearch = "openrouter:web_search"
	ServerToolWebFetch  = "openrouter:web_fetch"
	ServerToolDatetime  = "openrouter:datetime"
)

// ServerToolCall is the parsed form of a KindServerTool item, for display and
// session history. Fields that a tool does not report stay empty.
type ServerToolCall struct {
	Type       string
	Status     string   // "completed", "failed", "in_progress", or another provider status
	Query      string   // web search: the query
	Sources    []string // web search: the result URLs
	URL        string   // web fetch: the fetched URL
	Title      string   // web fetch: the page title
	HTTPStatus int      // web fetch: the HTTP status of the fetch
	Content    string   // web fetch: the page text the model received
	Datetime   string   // datetime: the reported time
	Timezone   string   // datetime: its time zone
	Error      string
}

// ParseServerToolCall parses a server-tool item's RawItem. It never fails: a
// malformed or partial item yields whatever fields it has, and the type falls
// back to it.ToolName.
func ParseServerToolCall(it Item) ServerToolCall {
	return ParseServerToolRaw(it.RawItem, it.ToolName)
}

// ParseServerToolRaw parses a server-tool output item, such as one still in
// progress. fallbackType is used when the item does not name its type.
func ParseServerToolRaw(raw json.RawMessage, fallbackType string) ServerToolCall {
	var w struct {
		Type   string `json:"type"`
		Status string `json:"status"`
		Action *struct {
			Query   string `json:"query"`
			Sources []struct {
				URL string `json:"url"`
			} `json:"sources"`
		} `json:"action"`
		URL        string          `json:"url"`
		Title      string          `json:"title"`
		HTTPStatus int             `json:"httpStatus"`
		Content    string          `json:"content"`
		Datetime   string          `json:"datetime"`
		Timezone   string          `json:"timezone"`
		Error      json.RawMessage `json:"error"`
	}
	// Best effort: Unmarshal keeps every field it could decode even when a
	// field has an unexpected type.
	_ = json.Unmarshal(raw, &w)
	c := ServerToolCall{
		Type:       strings.TrimSpace(w.Type),
		Status:     strings.TrimSpace(w.Status),
		URL:        strings.TrimSpace(w.URL),
		Title:      strings.TrimSpace(w.Title),
		HTTPStatus: w.HTTPStatus,
		Content:    w.Content,
		Datetime:   strings.TrimSpace(w.Datetime),
		Timezone:   strings.TrimSpace(w.Timezone),
		Error:      decodeServerToolError(w.Error),
	}
	if c.Type == "" {
		c.Type = strings.TrimSpace(fallbackType)
	}
	if w.Action != nil {
		c.Query = strings.TrimSpace(w.Action.Query)
		for _, s := range w.Action.Sources {
			if u := strings.TrimSpace(s.URL); u != "" {
				c.Sources = append(c.Sources, u)
			}
		}
	}
	return c
}

// decodeServerToolError reads an error that is either a string or an object
// with a message.
func decodeServerToolError(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(trimmed, &obj) == nil && strings.TrimSpace(obj.Message) != "" {
		return strings.TrimSpace(obj.Message)
	}
	return truncateUTF8Bytes(string(trimmed), 500)
}

// ShortName returns the tool's type without the "openrouter:" prefix, such as
// "web_search".
func (c ServerToolCall) ShortName() string {
	if name := strings.TrimPrefix(c.Type, "openrouter:"); name != "" {
		return name
	}
	return "server_tool"
}

// Failed reports whether the call did not complete: it reported an error or a
// status other than completed or in progress (for example "failed" or
// "key_limit_reached").
func (c ServerToolCall) Failed() bool {
	if c.Error != "" {
		return true
	}
	switch c.Status {
	case "", "completed", "in_progress":
		return false
	default:
		return true
	}
}

// Summary returns a one-line description of the call, such as
// "search: go 1.26 release notes".
func (c ServerToolCall) Summary() string {
	var s string
	switch c.Type {
	case ServerToolWebSearch:
		s = "search"
		if c.Query != "" {
			s += ": " + c.Query
		}
	case ServerToolWebFetch:
		s = "fetch"
		if c.URL != "" {
			s += ": " + c.URL
		}
	case ServerToolDatetime:
		s = "current date and time"
	default:
		s = c.ShortName()
	}
	return strings.Join(strings.Fields(s), " ")
}

// Arguments returns the call's request as a small JSON object (the query or
// URL), for session_history's tool index.
func (c ServerToolCall) Arguments() string {
	args := map[string]string{}
	if c.Query != "" {
		args["query"] = c.Query
	}
	if c.URL != "" {
		args["url"] = c.URL
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// Text renders the call and its result as plain text for session history,
// compaction, and tool cards. maxContent caps the fetched page text in bytes;
// 0 means no cap.
func (c ServerToolCall) Text(maxContent int) string {
	var b strings.Builder
	b.WriteString(c.ShortName())
	switch {
	case c.Query != "":
		b.WriteString(": " + c.Query)
	case c.URL != "":
		b.WriteString(": " + c.URL)
	}
	b.WriteByte('\n')
	if c.Status != "" {
		b.WriteString("status: " + c.Status)
		if c.HTTPStatus != 0 {
			fmt.Fprintf(&b, " (HTTP %d)", c.HTTPStatus)
		}
		b.WriteByte('\n')
	}
	if c.Error != "" {
		b.WriteString("error: " + c.Error + "\n")
	}
	if c.Datetime != "" {
		b.WriteString("datetime: " + c.Datetime)
		if c.Timezone != "" {
			b.WriteString(" (" + c.Timezone + ")")
		}
		b.WriteByte('\n')
	}
	if len(c.Sources) > 0 {
		b.WriteString("sources:\n")
		for _, u := range c.Sources {
			b.WriteString("- " + u + "\n")
		}
	}
	if c.Title != "" {
		b.WriteString("title: " + c.Title + "\n")
	}
	if c.Content != "" {
		content := c.Content
		if maxContent > 0 && len(content) > maxContent {
			kept := truncateUTF8Bytes(content, maxContent)
			content = kept + fmt.Sprintf("\n[... %d more bytes not shown]", len(c.Content)-len(kept))
		}
		b.WriteString("\n" + content)
	}
	return strings.TrimRight(b.String(), "\n")
}
