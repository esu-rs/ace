package provider

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxSSEEventBytes = 32 * 1024 * 1024 // 32 MiB cap per SSE line and event payload
	// defaultStallTimeout bounds how long a stream may carry nothing but
	// keepalive comments, which reset the idle timeout. It is long because a
	// model can reason for minutes without sending an event.
	defaultStallTimeout = 15 * time.Minute
)

type sseMessage struct {
	Event string
	Data  string
}

var (
	errStreamIdleTimeout = errors.New("stream idle read timeout exceeded")
	errStreamStalled     = errors.New("the provider kept the connection alive but sent nothing for too long")
	errSSEEventTooLarge  = fmt.Errorf("SSE frame exceeded %d-byte safety limit", maxSSEEventBytes)
)

// idleTimeoutReader enforces a per-Read idle timeout and prompt context-cancel
// wakeup without keeping the timer armed while downstream callbacks process a
// received frame.
type idleTimeoutReader struct {
	r           io.Reader
	idleTimeout time.Duration
	abort       func()
	timedOut    atomic.Bool
}

func newIdleTimeoutReader(ctx context.Context, body io.ReadCloser, idleTimeout time.Duration, abort func()) (*idleTimeoutReader, func()) {
	var closeOnce sync.Once
	abortFn := abort
	if abortFn == nil {
		abortFn = func() {
			closeOnce.Do(func() {
				_ = body.Close()
			})
		}
	}
	ir := &idleTimeoutReader{
		r:           body,
		idleTimeout: idleTimeout,
		abort:       abortFn,
	}
	stopCancel := context.AfterFunc(ctx, abortFn)
	return ir, func() {
		stopCancel()
	}
}

func (ir *idleTimeoutReader) Read(p []byte) (int, error) {
	if ir.idleTimeout <= 0 {
		return ir.r.Read(p)
	}
	var (
		mu   sync.Mutex
		done bool
	)
	timer := time.AfterFunc(ir.idleTimeout, func() {
		mu.Lock()
		if done {
			mu.Unlock()
			return
		}
		ir.timedOut.Store(true)
		mu.Unlock()
		ir.abort()
	})
	n, err := ir.r.Read(p)
	mu.Lock()
	done = true
	timedOut := ir.timedOut.Load()
	mu.Unlock()
	timer.Stop()
	if err != nil && timedOut {
		return n, errStreamIdleTimeout
	}
	return n, err
}

// readSSE consumes an SSE stream supporting \r\n, \n, and standalone \r line
// delimiters (WHATWG SSE / RFC 8895), stripping an optional leading UTF-8 BOM,
// enforcing a 32 MiB line/event memory cap, ignoring comment lines (such as
// ": OPENROUTER PROCESSING"), and discarding uncommitted partial frames at EOF.
func readSSE(ctx context.Context, body io.ReadCloser, idleTimeout time.Duration, onMsg func(sseMessage) error) error {
	return readSSEWithAbort(ctx, body, idleTimeout, defaultStallTimeout, nil, onMsg)
}

// readSSEWithAbort is readSSE with an explicit way to abort the request, and
// with stallTimeout as the longest time that keepalive comments alone may keep
// the stream open (it then returns errStreamStalled).
func readSSEWithAbort(
	ctx context.Context,
	body io.ReadCloser,
	idleTimeout time.Duration,
	stallTimeout time.Duration,
	abort func(),
	onMsg func(sseMessage) error,
) error {
	ir, cleanup := newIdleTimeoutReader(ctx, body, idleTimeout, abort)
	defer cleanup()

	reader := bufio.NewReaderSize(ir, 64*1024)
	var (
		firstLine = true
		pendingCR bool
		eventName string
		hasData   bool
		dataBuf   bytes.Buffer
		lastEvent = time.Now()
	)

	flush := func() error {
		if eventName == "" && !hasData {
			return nil
		}
		data := strings.TrimSuffix(dataBuf.String(), "\n")
		msg := sseMessage{
			Event: eventName,
			Data:  data,
		}
		eventName = ""
		hasData = false
		dataBuf.Reset()
		if data == "" {
			return nil
		}
		err := onMsg(msg)
		lastEvent = time.Now()
		return err
	}

	for {
		line, hasDelim, err := readSSELine(reader, &pendingCR, maxSSEEventBytes)
		if firstLine && (len(line) > 0 || hasDelim) {
			firstLine = false
			line = strings.TrimPrefix(line, "\xEF\xBB\xBF")
		}

		// Per WHATWG SSE §9.2.6, only delimiter-terminated lines are processed;
		// an unterminated trailing line at io.EOF is an incomplete frame and is
		// discarded rather than dispatched.
		if hasDelim {
			if line == "" {
				if cbErr := flush(); cbErr != nil {
					return cbErr
				}
			} else if strings.HasPrefix(line, ":") {
				if time.Since(lastEvent) > stallTimeout {
					return errStreamStalled
				}
			} else {
				field, val, hasColon := strings.Cut(line, ":")
				if hasColon && strings.HasPrefix(val, " ") {
					val = val[1:]
				}
				switch field {
				case "event":
					eventName = strings.TrimSpace(val)
				case "data":
					if dataBuf.Len()+len(val)+1 > maxSSEEventBytes {
						return errSSEEventTooLarge
					}
					hasData = true
					dataBuf.WriteString(val)
					dataBuf.WriteByte('\n')
				}
			}
		}

		if err != nil {
			if ir.timedOut.Load() || errors.Is(err, errStreamIdleTimeout) {
				return errStreamIdleTimeout
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// readSSELine reads a single SSE line terminated by \n, \r\n, or standalone \r
// without peeking past a \r boundary (so standalone \r\r frames dispatch
// immediately even when the server pauses afterward), bounding memory at maxBytes.
func readSSELine(r *bufio.Reader, pendingCR *bool, maxBytes int) (line string, hasDelim bool, err error) {
	var buf []byte
	for {
		b, readErr := r.ReadByte()
		if readErr != nil {
			*pendingCR = false
			return string(buf), false, readErr
		}
		if *pendingCR {
			*pendingCR = false
			if b == '\n' {
				continue
			}
		}
		if b == '\n' {
			return string(buf), true, nil
		}
		if b == '\r' {
			*pendingCR = true
			return string(buf), true, nil
		}
		if len(buf) >= maxBytes {
			return "", false, errSSEEventTooLarge
		}
		buf = append(buf, b)
	}
}
