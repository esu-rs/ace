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
type Store struct {
	mu          sync.RWMutex
	sessionID   string
	dir         string
	outputsDir  string
	eventsPath  string
	records     []Record
	nextSeq     int64
	bySeq       map[int64]int
	byCallSpill map[string]string
	lastComp    *CompactionCheckpoint
	lastCompSeq int64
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

	return &Store{
		sessionID:   sessionID,
		dir:         sessionDir,
		outputsDir:  outputsDir,
		eventsPath:  eventsPath,
		nextSeq:     1,
		bySeq:       make(map[int64]int),
		byCallSpill: make(map[string]string),
	}, nil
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

	s := &Store{
		sessionID:   filepath.Base(sessionDir),
		dir:         sessionDir,
		outputsDir:  filepath.Join(sessionDir, OutputsSubdir),
		eventsPath:  eventsPath,
		nextSeq:     1,
		bySeq:       make(map[int64]int),
		byCallSpill: make(map[string]string),
	}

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
		case KindReasoning, KindToolCall, KindToolResult:
		default:
			return fmt.Errorf("unknown item kind %q", rec.Item.Kind)
		}
	case RecordAudit:
		if rec.Audit == nil {
			return errors.New("audit record missing audit payload")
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
		cp := cloned.Compaction.Clone()
		s.lastComp = &cp
		s.lastCompSeq = cloned.Seq
	}
	if cloned.Kind == RecordItem && cloned.Item != nil && cloned.Item.Kind == KindToolResult {
		if cloned.Item.CallID != "" && cloned.Item.SpillPath != "" {
			if resolved, err := s.resolveContainedSpillPath(cloned.Item.SpillPath); err == nil {
				s.byCallSpill[cloned.Item.CallID] = resolved
			}
		}
	}
}

func (s *Store) SessionID() string  { return s.sessionID }
func (s *Store) Dir() string        { return s.dir }
func (s *Store) OutputsDir() string { return s.outputsDir }

// Append assigns the next monotonic sequence number and timestamp, persists the
// record durably to events.jsonl, and updates in-memory indexes.
func (s *Store) Append(rec Record) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec = rec.Clone()
	rec.Seq = s.nextSeq
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}
	if err := s.validateRecordLocked(rec); err != nil {
		return Record{}, fmt.Errorf("validate session record: %w", err)
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		return Record{}, fmt.Errorf("marshal session record: %w", err)
	}
	raw = append(raw, '\n')

	f, err := os.OpenFile(s.eventsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return Record{}, fmt.Errorf("open session log for append: %w", err)
	}
	origSize := int64(-1)
	if st, statErr := f.Stat(); statErr == nil {
		origSize = st.Size()
	}
	_, wErr := f.Write(raw)
	syncErr := f.Sync()
	closeErr := f.Close()
	if wErr != nil || syncErr != nil || closeErr != nil {
		// Roll back any partial bytes written before '\n' so subsequent Append calls
		// cannot weld onto an incomplete line and corrupt events.jsonl.
		if origSize >= 0 {
			_ = os.Truncate(s.eventsPath, origSize)
		}
		if wErr != nil {
			return Record{}, fmt.Errorf("append session record: %w", wErr)
		}
		if syncErr != nil {
			return Record{}, fmt.Errorf("sync session record: %w", syncErr)
		}
		return Record{}, fmt.Errorf("close session log: %w", closeErr)
	}

	s.indexRecordLocked(rec)
	return rec.Clone(), nil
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
	s.mu.Lock()
	defer s.mu.Unlock()

	finalPath := filepath.Join(s.outputsDir, stem+".log")
	for suffix := 2; ; suffix++ {
		if _, statErr := os.Lstat(finalPath); errors.Is(statErr, os.ErrNotExist) {
			break
		}
		finalPath = filepath.Join(s.outputsDir, fmt.Sprintf("%s-%d.log", stem, suffix))
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("commit spill file: %w", err)
	}
	if callID != "" {
		s.byCallSpill[callID] = finalPath
	}
	return finalPath, nil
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

// Records returns a deep copy of all canonical records in order.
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
