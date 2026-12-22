package session

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	SessionsSubdir = "sessions"
	EventsFileName = "events.jsonl"
	OutputsSubdir  = "outputs"
)

// Store manages one append-only, lossless session directory under
// ~/.ace_harness/sessions/<session_id>/. Nothing written to a session is
// ever deleted automatically.
//
// In memory, Store keeps every record but drops payload bytes that nothing in
// the process reads again; events.jsonl always keeps them:
//   - Only the newest board snapshot of each turn keeps its BoardSnap payload
//     (older snapshot records keep their seq, turn, and step).
//   - Appending a compaction drops the attachment bytes (DataBase64) of the
//     items at or below its UpToSeq, which ActiveContext no longer projects,
//     and of the materialized items of the checkpoints it supersedes. The
//     parts themselves stay, so attachment counts are unchanged. A store
//     loaded with Open keeps every attachment until its next compaction, so
//     the board can be restored from them.
type Store struct {
	writeMu     sync.Mutex   // serializes Append; see Append
	mu          sync.RWMutex // guards the in-memory index below
	sessionID   string
	dir         string
	outputsDir  string
	eventsPath  string
	records     []Record
	nextSeq     int64
	bySeq       map[int64]int
	lastComp    *CompactionCheckpoint
	lastCompSeq int64

	// logSize is the byte length of events.jsonl that is covered by records.
	// logDirty is set when a failed append could not be rolled back, so the
	// next Append truncates back to logSize before writing.
	logSize  int64
	logDirty bool

	// Tool call/result pairing (see Item.CallSeq).
	openCalls    map[string][]int64  // call ID -> unanswered tool-call seqs, oldest first
	lastCall     map[string]int64    // call ID -> newest tool-call seq with that ID
	resultByCall map[int64]int64     // tool-call seq -> tool-result seq
	spillResults map[string][]int64  // call ID -> seqs of tool results that carry a SpillPath
	pendingSpill map[string][]string // call ID -> spill files written but not yet referenced by a persisted result

	latestSnapByTurn map[int]int // turn ID -> index in records of that turn's newest board snapshot
}

func newStore(sessionID, dir, outputsDir, eventsPath string) *Store {
	return &Store{
		sessionID:        sessionID,
		dir:              dir,
		outputsDir:       outputsDir,
		eventsPath:       eventsPath,
		nextSeq:          1,
		bySeq:            make(map[int64]int),
		openCalls:        make(map[string][]int64),
		lastCall:         make(map[string]int64),
		resultByCall:     make(map[int64]int64),
		spillResults:     make(map[string][]int64),
		pendingSpill:     make(map[string][]string),
		latestSnapByTurn: make(map[int]int),
	}
}

// NewSessionID generates a sortable, collision-resistant session identifier.
func NewSessionID(now time.Time) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", now.UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

// Create initializes a fresh session store under <harnessDir>/sessions/<sessionID>.
func Create(harnessDir, sessionID string) (*Store, error) {
	if strings.TrimSpace(harnessDir) == "" {
		return nil, errors.New("harness directory must not be empty")
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = NewSessionID(time.Now())
	} else {
		sessionID = strings.TrimSpace(sessionID)
	}
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}

	sessionDir := filepath.Join(harnessDir, SessionsSubdir, sessionID)
	outputsDir := filepath.Join(sessionDir, OutputsSubdir)
	if err := os.MkdirAll(outputsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create session directories: %w", err)
	}

	eventsPath := filepath.Join(sessionDir, EventsFileName)
	f, err := os.OpenFile(eventsPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create session log %q: %w", eventsPath, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close new session log: %w", err)
	}
	syncDirBestEffort(outputsDir)
	syncDirBestEffort(sessionDir)
	syncDirBestEffort(filepath.Dir(sessionDir))

	return newStore(sessionID, sessionDir, outputsDir, eventsPath), nil
}

// Open reloads an existing session from disk. If a crash truncated an
// uncommitted final line (without newline), Open ignores the incomplete tail
// and returns recoveredWarnings > 0 so the caller can surface it visibly.
func Open(sessionDir string) (*Store, int, error) {
	eventsPath := filepath.Join(sessionDir, EventsFileName)
	f, err := os.Open(eventsPath)
	if err != nil {
		return nil, 0, fmt.Errorf("open session log %q: %w", eventsPath, err)
	}
	defer f.Close()

	s := newStore(filepath.Base(sessionDir), sessionDir, filepath.Join(sessionDir, OutputsSubdir), eventsPath)

	reader := bufio.NewReaderSize(f, 64*1024)
	warnings := 0
	lineNo := 0
	var validBytes int64
	truncateTail := false
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, warnings, fmt.Errorf("read session log line %d: %w", lineNo+1, readErr)
		}
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		lineNo++
		hasNewline := len(line) > 0 && line[len(line)-1] == '\n'
		// An unterminated final line (without trailing newline) indicates an uncommitted crash write,
		// even if only whitespace or partial bytes reached disk.
		if errors.Is(readErr, io.EOF) && !hasNewline {
			warnings++
			truncateTail = true
			break
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			validBytes += int64(len(line))
			if errors.Is(readErr, io.EOF) {
				break
			}
			continue
		}

		var rec Record
		if err := json.Unmarshal([]byte(trimmed), &rec); err != nil {
			return nil, warnings, fmt.Errorf("corrupt session log line %d: %w", lineNo, err)
		}
		if rec.Seq < s.nextSeq {
			return nil, warnings, fmt.Errorf("non-monotonic session record seq %d at line %d (expected >= %d)", rec.Seq, lineNo, s.nextSeq)
		}
		// Logs written before call_seq existed are paired in memory the same way
		// Append pairs new records.
		s.assignCallSeqLocked(&rec)
		if err := s.validateRecordLocked(rec); err != nil {
			return nil, warnings, fmt.Errorf("invalid session record at line %d (seq %d): %w", lineNo, rec.Seq, err)
		}
		s.indexRecordLocked(rec)
		validBytes += int64(len(line))
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if truncateTail {
		// Close read handle first (required on Windows before Truncate on some filesystems),
		// then discard the uncommitted partial tail so future Append calls start on a clean line.
		_ = f.Close()
		if err := os.Truncate(eventsPath, validBytes); err != nil {
			return nil, warnings, fmt.Errorf("truncate incomplete crash tail in %q: %w", eventsPath, err)
		}
	}
	s.logSize = validBytes

	return s, warnings, nil
}

func validateSessionID(id string) error {
	if id == "" || len(id) > 128 {
		return fmt.Errorf("invalid session ID %q: must be 1..128 characters", id)
	}
	if strings.HasSuffix(id, ".") || strings.Contains(id, "..") {
		return fmt.Errorf("invalid session ID %q", id)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return fmt.Errorf("invalid session ID %q: must start with ASCII letter or digit", id)
		}
		if !isAlphaNum && c != '.' && c != '_' && c != '-' {
			return fmt.Errorf("invalid session ID %q: contains disallowed character %q", id, c)
		}
	}
	base := id
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	if isWindowsReservedDeviceName(base) {
		return fmt.Errorf("invalid session ID %q: reserved device name", id)
	}
	return nil
}

func isWindowsReservedDeviceName(name string) bool {
	switch strings.ToUpper(name) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM0", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT0", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

func isValidRole(r Role) bool {
	return r == RoleSystem || r == RoleUser || r == RoleAssistant
}

func (s *Store) validateRecordLocked(rec Record) error {
	switch rec.Kind {
	case RecordItem:
		if rec.Item == nil {
			return errors.New("item record missing item payload")
		}
		switch rec.Item.Kind {
		case KindMessage:
			if !isValidRole(rec.Item.Role) {
				return fmt.Errorf("invalid message role %q", rec.Item.Role)
			}
		case KindReasoning, KindToolCall:
		case KindServerTool:
			// The raw item is what gets replayed to the provider.
			if !json.Valid(rec.Item.RawItem) {
				return errors.New("server_tool item requires a valid JSON raw_item")
			}
		case KindToolResult:
			if cs := rec.Item.CallSeq; cs != 0 && !s.isOpenCallLocked(rec.Item.CallID, cs) {
				return fmt.Errorf("tool result call_seq %d does not match an unanswered tool call with call_id %q", cs, rec.Item.CallID)
			}
		default:
			return fmt.Errorf("unknown item kind %q", rec.Item.Kind)
		}
		if rec.Item.Kind != KindToolResult && rec.Item.CallSeq != 0 {
			return fmt.Errorf("call_seq is only valid on tool results, not %s items", rec.Item.Kind)
		}
	case RecordAudit:
		if rec.Audit == nil {
			return errors.New("audit record missing audit payload")
		}
		if cs := rec.Audit.CallSeq; cs != 0 {
			idx, ok := s.bySeq[cs]
			if !ok || s.records[idx].Item == nil || s.records[idx].Item.Kind != KindToolCall || s.records[idx].Item.CallID != rec.Audit.CallID {
				return fmt.Errorf("audit call_seq %d does not reference a tool call with call_id %q", cs, rec.Audit.CallID)
			}
		}
	case RecordCompaction:
		if rec.Compaction == nil {
			return errors.New("compaction record missing checkpoint payload")
		}
		cp := rec.Compaction
		if cp.UpToSeq < 1 || cp.UpToSeq >= rec.Seq {
			return fmt.Errorf("invalid compaction up_to_seq %d for record seq %d", cp.UpToSeq, rec.Seq)
		}
		if s.lastComp != nil && cp.UpToSeq < s.lastComp.UpToSeq {
			return fmt.Errorf("compaction up_to_seq %d regresses below prior checkpoint %d", cp.UpToSeq, s.lastComp.UpToSeq)
		}
		for i, it := range cp.MaterializedItems {
			if it.Kind == KindMessage && !isValidRole(it.Role) {
				return fmt.Errorf("invalid materialized item[%d] role %q", i, it.Role)
			}
		}
	case RecordBoardSnapshot:
		if len(rec.BoardSnap) == 0 {
			return errors.New("board_snapshot record missing snapshot payload")
		}
	default:
		return fmt.Errorf("unknown record kind %q", rec.Kind)
	}
	return nil
}

func (s *Store) indexRecordLocked(rec Record) {
	cloned := rec.Clone()
	idx := len(s.records)
	s.records = append(s.records, cloned)
	s.bySeq[cloned.Seq] = idx
	if cloned.Seq >= s.nextSeq {
		s.nextSeq = cloned.Seq + 1
	}
	if cloned.Kind == RecordCompaction && cloned.Compaction != nil {
		// Shared with the record; neither is mutated while it is the latest.
		s.lastComp = cloned.Compaction
		s.lastCompSeq = cloned.Seq
	}
	if cloned.Kind == RecordItem && cloned.Item != nil {
		it := cloned.Item
		switch it.Kind {
		case KindToolCall:
			if it.CallID != "" {
				s.openCalls[it.CallID] = append(s.openCalls[it.CallID], cloned.Seq)
				s.lastCall[it.CallID] = cloned.Seq
			}
		case KindToolResult:
			if it.CallSeq > 0 {
				s.removeOpenCallLocked(it.CallID, it.CallSeq)
				s.resultByCall[it.CallSeq] = cloned.Seq
			}
			// Containment is checked when the spill is read, not here, so Append
			// never does filesystem work beyond writing the log.
			if it.CallID != "" && it.SpillPath != "" {
				s.spillResults[it.CallID] = append(s.spillResults[it.CallID], cloned.Seq)
				s.clearPendingSpillLocked(it.CallID, it.SpillPath)
			}
		}
	}
	if cloned.Kind == RecordBoardSnapshot {
		if prev, ok := s.latestSnapByTurn[cloned.TurnID]; ok {
			s.records[prev].BoardSnap = nil
		}
		s.latestSnapByTurn[cloned.TurnID] = idx
	}
}

// assignCallSeqLocked pairs a tool result or call-scoped audit with the oldest
// unanswered tool call that has the same call ID, unless CallSeq is already
// set. An audit written after its call was answered pairs with the newest call
// with that ID.
func (s *Store) assignCallSeqLocked(rec *Record) {
	switch {
	case rec.Kind == RecordItem && rec.Item != nil && rec.Item.Kind == KindToolResult:
		if rec.Item.CallSeq == 0 && rec.Item.CallID != "" {
			if q := s.openCalls[rec.Item.CallID]; len(q) > 0 {
				rec.Item.CallSeq = q[0]
			}
		}
	case rec.Kind == RecordAudit && rec.Audit != nil:
		if rec.Audit.CallSeq == 0 && rec.Audit.CallID != "" {
			if q := s.openCalls[rec.Audit.CallID]; len(q) > 0 {
				rec.Audit.CallSeq = q[0]
			} else if last, ok := s.lastCall[rec.Audit.CallID]; ok {
				rec.Audit.CallSeq = last
			}
		}
	}
}

func (s *Store) isOpenCallLocked(callID string, callSeq int64) bool {
	for _, seq := range s.openCalls[callID] {
		if seq == callSeq {
			return true
		}
	}
	return false
}

func (s *Store) removeOpenCallLocked(callID string, callSeq int64) {
	q := s.openCalls[callID]
	for i, seq := range q {
		if seq == callSeq {
			q = append(q[:i:i], q[i+1:]...)
			break
		}
	}
	if len(q) == 0 {
		delete(s.openCalls, callID)
	} else {
		s.openCalls[callID] = q
	}
}

func (s *Store) clearPendingSpillLocked(callID, spillPath string) {
	q := s.pendingSpill[callID]
	base := filepath.Base(spillPath)
	for i, p := range q {
		if filepath.Base(p) == base {
			q = append(q[:i:i], q[i+1:]...)
			break
		}
	}
	if len(q) == 0 {
		delete(s.pendingSpill, callID)
	} else {
		s.pendingSpill[callID] = q
	}
}

func (s *Store) SessionID() string { return s.sessionID }
func (s *Store) Dir() string       { return s.dir }

// Append assigns the next monotonic sequence number and timestamp, persists the
// record durably to events.jsonl, and updates in-memory indexes.
func (s *Store) Append(rec Record) (Record, error) {
	// writeMu serializes appenders. Every mutation of the in-memory index happens
	// under both writeMu and mu, so an appender may read the index while holding
	// only writeMu, and readers are not blocked while the record is fsynced.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	rec = rec.Clone()
	rec.Seq = s.nextSeq
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}
	s.assignCallSeqLocked(&rec)
	if err := s.validateRecordLocked(rec); err != nil {
		return Record{}, fmt.Errorf("validate session record: %w", err)
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		return Record{}, fmt.Errorf("marshal session record: %w", err)
	}
	raw = append(raw, '\n')
	if err := s.appendLineLocked(raw); err != nil {
		return Record{}, err
	}

	s.mu.Lock()
	s.indexRecordLocked(rec)
	if rec.Kind == RecordCompaction {
		s.releaseCompactedAttachmentsLocked()
	}
	s.mu.Unlock()
	return rec.Clone(), nil
}

// releaseCompactedAttachmentsLocked drops, from memory only, the attachment
// bytes that the latest compaction made unreachable (see Store).
func (s *Store) releaseCompactedAttachmentsLocked() {
	if s.lastComp == nil {
		return
	}
	for i := range s.records {
		rec := &s.records[i]
		if rec.Seq >= s.lastCompSeq {
			break
		}
		switch {
		case rec.Kind == RecordItem && rec.Item != nil && rec.Seq <= s.lastComp.UpToSeq:
			dropAttachmentData(rec.Item)
		case rec.Kind == RecordCompaction && rec.Compaction != nil:
			for j := range rec.Compaction.MaterializedItems {
				dropAttachmentData(&rec.Compaction.MaterializedItems[j])
			}
		}
	}
}

func dropAttachmentData(it *Item) {
	for i := range it.Parts {
		if it.Parts[i].Kind != PartText {
			it.Parts[i].DataBase64 = ""
		}
	}
	for i := range it.Attachments {
		it.Attachments[i].DataBase64 = ""
	}
}

// appendLineLocked durably appends one complete JSONL line. A failed write is
// rolled back to the last committed size so later appends never weld onto a
// partial line; if that rollback itself fails, the next call retries it and
// refuses to write until it succeeds.
func (s *Store) appendLineLocked(line []byte) error {
	if s.logDirty {
		if err := os.Truncate(s.eventsPath, s.logSize); err != nil {
			return fmt.Errorf("session log still holds bytes from an earlier failed write and rolling them back failed: %w", err)
		}
		s.logDirty = false
	}

	f, err := os.OpenFile(s.eventsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open session log for append: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat session log: %w", err)
	}
	if st.Size() != s.logSize {
		_ = f.Close()
		return fmt.Errorf("session log %q is %d bytes but ace committed %d bytes; refusing to append to a log changed outside this process", s.eventsPath, st.Size(), s.logSize)
	}

	_, wErr := f.Write(line)
	syncErr := f.Sync()
	closeErr := f.Close()
	if wErr != nil || syncErr != nil || closeErr != nil {
		if tErr := os.Truncate(s.eventsPath, s.logSize); tErr != nil {
			s.logDirty = true
		}
		if wErr != nil {
			return fmt.Errorf("append session record: %w", wErr)
		}
		if syncErr != nil {
			return fmt.Errorf("sync session record: %w", syncErr)
		}
		return fmt.Errorf("close session log: %w", closeErr)
	}
	s.logSize += int64(len(line))
	return nil
}

// syncDirBestEffort flushes directory-entry changes (file creation, rename) to
// stable storage where the platform supports fsync on a directory handle.
// Windows offers no such call through os.File, so this is a no-op there, and
// errors are ignored because some filesystems reject directory fsync outright;
// file contents are always fsynced separately before they are committed.
func syncDirBestEffort(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// AppendItem persists a canonical wire-projectable item.
func (s *Store) AppendItem(turnID int, stepID string, item Item) (Record, error) {
	it := item
	return s.Append(Record{
		TurnID: turnID,
		StepID: stepID,
		Kind:   RecordItem,
		Item:   &it,
	})
}

// AppendAudit persists a non-wire audit event.
func (s *Store) AppendAudit(turnID int, stepID string, audit AuditRecord) (Record, error) {
	a := audit
	return s.Append(Record{
		TurnID: turnID,
		StepID: stepID,
		Kind:   RecordAudit,
		Audit:  &a,
	})
}

// AppendCompaction persists a committed compaction checkpoint.
func (s *Store) AppendCompaction(turnID int, stepID string, cp CompactionCheckpoint) (Record, error) {
	c := cp
	return s.Append(Record{
		TurnID:     turnID,
		StepID:     stepID,
		Kind:       RecordCompaction,
		Compaction: &c,
	})
}

// AppendBoardSnapshot persists an immutable Left/Right board snapshot for time-travel.
func (s *Store) AppendBoardSnapshot(turnID int, stepID string, snap json.RawMessage) (Record, error) {
	cp := make(json.RawMessage, len(snap))
	copy(cp, snap)
	return s.Append(Record{
		TurnID:    turnID,
		StepID:    stepID,
		Kind:      RecordBoardSnapshot,
		BoardSnap: cp,
	})
}

// WriteSpill atomically saves full untruncated tool output permanently inside
// the session's outputs directory without clobbering any prior spill file.
func (s *Store) WriteSpill(callID string, data []byte) (string, error) {
	if err := os.MkdirAll(s.outputsDir, 0o700); err != nil {
		return "", fmt.Errorf("ensure outputs directory: %w", err)
	}
	tmpFile, err := os.CreateTemp(s.outputsDir, "spill-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp spill file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}
	if runtime.GOOS != "windows" {
		if err := tmpFile.Chmod(0o600); err != nil {
			cleanupTmp()
			return "", fmt.Errorf("chmod temp spill file: %w", err)
		}
	}
	if _, err := tmpFile.Write(data); err != nil {
		cleanupTmp()
		return "", fmt.Errorf("write temp spill file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		cleanupTmp()
		return "", fmt.Errorf("sync temp spill file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close temp spill file: %w", err)
	}

	stem := sanitizeCallID(callID)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	finalPath := filepath.Join(s.outputsDir, stem+".log")
	for suffix := 2; ; suffix++ {
		_, statErr := os.Lstat(finalPath)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("stat spill target %q: %w", finalPath, statErr)
		}
		finalPath = filepath.Join(s.outputsDir, fmt.Sprintf("%s-%d.log", stem, suffix))
	}
	if err := renameNewFile(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("commit spill file: %w", err)
	}
	syncDirBestEffort(s.outputsDir)
	if callID != "" {
		// Readable by call_id until the tool result that references it is
		// persisted; after that, pairing goes through the result record.
		s.mu.Lock()
		s.pendingSpill[callID] = append(s.pendingSpill[callID], finalPath)
		s.mu.Unlock()
	}
	return finalPath, nil
}

// renameNewFile renames a file that was just written. On Windows it retries for
// up to about half a second, because antivirus and indexing programs briefly
// open new files, which blocks renaming them.
func renameNewFile(from, to string) error {
	err := os.Rename(from, to)
	for wait := 10 * time.Millisecond; err != nil && runtime.GOOS == "windows" && wait < 500*time.Millisecond; wait *= 2 {
		time.Sleep(wait)
		err = os.Rename(from, to)
	}
	return err
}

func sanitizeCallID(id string) string {
	if strings.TrimSpace(id) == "" {
		var b [6]byte
		_, _ = rand.Read(b[:])
		return "spill-anon-" + hex.EncodeToString(b[:])
	}
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	slug := strings.Trim(b.String(), "_-")
	if slug == "" {
		slug = "id"
	}
	sum := sha256.Sum256([]byte(id))
	return "spill-" + slug + "-" + hex.EncodeToString(sum[:6])
}

func (s *Store) resolveContainedSpillPath(candidate string) (string, error) {
	if strings.TrimSpace(candidate) == "" || strings.TrimSpace(s.outputsDir) == "" {
		return "", errors.New("empty spill path")
	}
	outAbs, err := filepath.Abs(s.outputsDir)
	if err != nil {
		return "", err
	}
	outReal := outAbs
	if eval, err := filepath.EvalSymlinks(outAbs); err == nil {
		outReal = eval
	}
	outReal = filepath.Clean(outReal)

	checkCandidate := func(p string) (string, bool) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", false
		}
		realPath, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return "", false
		}
		realPath = filepath.Clean(realPath)
		if filepath.Dir(realPath) != outReal {
			if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
				if !strings.EqualFold(filepath.Dir(realPath), outReal) {
					return "", false
				}
			} else {
				return "", false
			}
		}
		outInfo, err1 := os.Stat(outReal)
		parentInfo, err2 := os.Stat(filepath.Dir(realPath))
		if err1 != nil || err2 != nil || !os.SameFile(outInfo, parentInfo) {
			return "", false
		}
		fInfo, err := os.Lstat(realPath)
		if err != nil || !fInfo.Mode().IsRegular() {
			return "", false
		}
		if cfgInfo, cfgErr := os.Stat(filepath.Join(outReal, "..", "..", "..", "config.json")); cfgErr == nil && os.SameFile(fInfo, cfgInfo) {
			return "", false
		}
		return realPath, true
	}

	if resolved, ok := checkCandidate(candidate); ok {
		return resolved, nil
	}
	// Support relocated session directories where events.jsonl recorded an older absolute outputsDir prefix,
	// ONLY when candidate's basename lives directly inside the current s.outputsDir.
	base := filepath.Base(candidate)
	if base != "" && base != "." && base != ".." && !strings.ContainsAny(candidate, "\x00") {
		// Do not fall back if candidate explicitly traversed outside an outputs directory (e.g., "../../config.json").
		cleanCand := filepath.ToSlash(filepath.Clean(candidate))
		if strings.Contains(cleanCand, "/"+OutputsSubdir+"/") || (!strings.Contains(cleanCand, "/") && !strings.Contains(cleanCand, `\`)) {
			if resolved, ok := checkCandidate(filepath.Join(outReal, base)); ok {
				return resolved, nil
			}
		}
	}
	return "", fmt.Errorf("spill path %q is outside session outputs directory", candidate)
}

// Records returns a deep copy of all canonical records in order. Superseded
// board snapshots come back with an empty BoardSnap, and compacted
// attachments with an empty DataBase64 (see Store).
func (s *Store) Records() []Record {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Record, len(s.records))
	for i, rec := range s.records {
		out[i] = rec.Clone()
	}
	return out
}

// LastSeq returns the highest sequence number persisted so far (0 if empty).
func (s *Store) LastSeq() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nextSeq - 1
}

// GetBySeq returns a deep copy of the record with the given sequence ID, if present.
func (s *Store) GetBySeq(seq int64) (Record, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	idx, ok := s.bySeq[seq]
	if !ok {
		return Record{}, false
	}
	return s.records[idx].Clone(), true
}

// AssistantTextAfter returns the non-empty text of each assistant message in
// turnID whose seq is greater than afterSeq, in log order.
func (s *Store) AssistantTextAfter(turnID int, afterSeq int64) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	start := sort.Search(len(s.records), func(i int) bool { return s.records[i].Seq > afterSeq })
	var out []string
	for _, rec := range s.records[start:] {
		if rec.TurnID != turnID || rec.Kind != RecordItem || rec.Item == nil {
			continue
		}
		if rec.Item.Kind == KindMessage && rec.Item.Role == RoleAssistant {
			if txt := strings.TrimSpace(rec.Item.TextContent()); txt != "" {
				out = append(out, txt)
			}
		}
	}
	return out
}

// ResultForCall returns a deep copy of the tool-result record paired with the
// tool-call record at callSeq, if that result has been persisted.
func (s *Store) ResultForCall(callSeq int64) (Record, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	resSeq, ok := s.resultByCall[callSeq]
	if !ok {
		return Record{}, false
	}
	idx, ok := s.bySeq[resSeq]
	if !ok {
		return Record{}, false
	}
	return s.records[idx].Clone(), true
}

// LatestBoardSnapshots returns deep copies of the newest board-snapshot record
// of each turn, ordered by seq.
func (s *Store) LatestBoardSnapshots() []Record {
	s.mu.RLock()
	defer s.mu.RUnlock()
	idxs := make([]int, 0, len(s.latestSnapByTurn))
	for _, idx := range s.latestSnapByTurn {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	out := make([]Record, 0, len(idxs))
	for _, idx := range idxs {
		out = append(out, s.records[idx].Clone())
	}
	return out
}

// LastCompaction returns a deep copy of the latest committed compaction checkpoint.
func (s *Store) LastCompaction() (*CompactionCheckpoint, int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.lastComp == nil {
		return nil, 0
	}
	cp := s.lastComp.Clone()
	return &cp, s.lastCompSeq
}
