package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/esu-rs/ace/internal/config"
	"github.com/esu-rs/ace/internal/engine"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

// --- Test helpers ---

type testEnv struct {
	app        *App
	eng        *engine.Engine
	store      *session.Store
	workDir    string
	harnessDir string
}

// newTestEnv builds an App over a real engine and store rooted in temporary
// directories. The App's harness guard points at the temporary harness
// directory, never at the real ~/.ace_harness.
func newTestEnv(t *testing.T, client provider.Client) testEnv {
	t.Helper()
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-app")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         client,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		eng.Cancel()
		eng.WaitIdle(5 * time.Second)
	})
	a := NewApp(eng)
	a.harnessDir = harnessDir
	return testEnv{app: a, eng: eng, store: store, workDir: workDir, harnessDir: harnessDir}
}

// waitForUI applies results that background workers publish through postUI,
// as the frame loop does, until cond holds.
func waitForUI(t *testing.T, a *App, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		a.runUIQueue()
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for background UI work")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitForAttachments waits until no background attachment load is in flight.
func waitForAttachments(t *testing.T, a *App) {
	t.Helper()
	waitForUI(t, a, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.attachLoading == 0
	})
}

// renderedLabels returns the text of every label in the last frame passed to
// r.Frame, from Gio's semantic tree.
func renderedLabels(r *input.Router) []string {
	var out []string
	for _, n := range r.AppendSemantics(nil) {
		if n.Desc.Label != "" {
			out = append(out, n.Desc.Label)
		}
	}
	return out
}

func containsLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

func labelContaining(labels []string, sub string) (string, bool) {
	for _, l := range labels {
		if strings.Contains(l, sub) {
			return l, true
		}
	}
	return "", false
}

func storeHasUserMessage(store *session.Store, text string) bool {
	for _, rec := range store.Records() {
		if rec.Kind == session.RecordItem && rec.Item != nil && rec.Item.Role == session.RoleUser && rec.Item.TextContent() == text {
			return true
		}
	}
	return false
}

func toolResultText(store *session.Store, callID string) (string, bool) {
	for _, rec := range store.Records() {
		if rec.Kind == session.RecordItem && rec.Item != nil && rec.Item.Kind == session.KindToolResult && rec.Item.CallID == callID {
			return rec.Item.OutputText, true
		}
	}
	return "", false
}

// frameHarness renders frames the way the Gio event loop does.
type frameHarness struct {
	ops    op.Ops
	router input.Router
}

func (h *frameHarness) render(w layout.Widget, focus any) {
	h.ops.Reset()
	gtx := layout.Context{
		Ops:         &h.ops,
		Source:      h.router.Source(),
		Now:         time.Now(),
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(image.Pt(1380, 860)),
	}
	if focus != nil {
		gtx.Execute(key.FocusCmd{Tag: focus})
	}
	w(gtx)
	h.router.Frame(gtx.Ops)
}

func (h *frameHarness) frame(a *App) {
	h.render(a.layoutRoot, nil)
}

func (h *frameHarness) labels() []string {
	return renderedLabels(&h.router)
}

// pumpEvents forwards engine events to the App, as Run's event pump does,
// until done reports true for an event.
func pumpEvents(t *testing.T, a *App, events <-chan engine.Event, done func(engine.Event) bool) {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case ev := <-events:
			a.handleEngineEvent(ev)
			if done(ev) {
				return
			}
		case <-timeout:
			t.Fatal("timed out waiting for engine event")
		}
	}
}

func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fileURI(p string) string {
	slashed := filepath.ToSlash(p)
	if runtime.GOOS == "windows" && len(slashed) >= 2 && slashed[1] == ':' {
		slashed = "/" + slashed
	}
	return (&url.URL{Scheme: "file", Path: slashed}).String()
}

// scriptedClient is a provider whose main-model turns, reviewer verdict, and
// TLS behavior are fixed by the test.
type scriptedClient struct {
	mu        sync.Mutex
	mainSteps [][]session.Item
	mainIdx   int
	verdict   string
	tlsErr    *provider.TLSDowngradeError
	policy    provider.TLSDowngradePolicy
	policies  []provider.TLSDowngradePolicy
}

func (c *scriptedClient) StreamResponse(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan provider.StreamEvent, 16)
	defer close(ch)
	if c.tlsErr != nil && !c.policy.AllowNonPQC {
		ch <- provider.StreamEvent{Type: provider.EventFailed, Err: c.tlsErr}
		return ch, nil
	}
	if req.JSONSchema != nil && req.JSONSchema.Name == "ace_command_review" {
		ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: c.verdict}
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 100, OutputTokens: 10}}
		return ch, nil
	}
	items := []session.Item{{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Done."}}}}
	if c.mainIdx < len(c.mainSteps) {
		items = c.mainSteps[c.mainIdx]
	}
	c.mainIdx++
	for _, it := range items {
		item := it
		if item.Kind == session.KindMessage {
			ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: item.TextContent()}
		}
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &item}
	}
	ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 1000, OutputTokens: 50}}
	return ch, nil
}

func (c *scriptedClient) ProbeInputTokens(context.Context, provider.Request) (provider.Usage, error) {
	return provider.Usage{InputTokens: 1000}, nil
}

func (c *scriptedClient) SetTLSDowngradePolicy(p provider.TLSDowngradePolicy) {
	c.mu.Lock()
	c.policy = p
	c.policies = append(c.policies, p)
	c.mu.Unlock()
}

func (c *scriptedClient) LastTLSStatus() provider.TLSStatus {
	return provider.TLSStatus{Version: 0x0304, VersionName: "TLS 1.3", CurveName: "X25519MLKEM768", PQCVerified: true}
}

// --- Composer submission (items 1 and 7) ---

func TestSubmitComposerKeepsAttachmentAddedDuringSubmit(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	early := session.ContentPart{Kind: session.PartFile, MIMEType: "application/pdf", Filename: "early.pdf", DataBase64: "AA=="}
	late := session.ContentPart{Kind: session.PartFile, MIMEType: "application/pdf", Filename: "late.pdf", DataBase64: "AQ=="}
	a.mu.Lock()
	a.addPendingAttachmentLocked(early)
	a.mu.Unlock()

	var sent []session.ContentPart
	a.submitUserInput = func(text string, parts []session.ContentPart) error {
		sent = parts
		// A picker or drop finishes on its own goroutine while the engine is
		// still accepting this message.
		done := make(chan struct{})
		go func() {
			a.mu.Lock()
			a.addPendingAttachmentLocked(late)
			a.mu.Unlock()
			close(done)
		}()
		<-done
		return nil
	}
	a.composer.SetText("see attached")
	a.submitComposer()
	waitForUI(t, a, func() bool { return !a.submitting })

	if len(sent) != 1 || sent[0].Filename != "early.pdf" {
		t.Fatalf("expected only early.pdf to be submitted, got %+v", sent)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.pendingAttachments) != 1 || a.pendingAttachments[0].Filename != "late.pdf" || len(a.pendingAttachmentIDs) != 1 {
		t.Fatalf("expected late.pdf to stay pending for the next message, got %+v ids=%v", a.pendingAttachments, a.pendingAttachmentIDs)
	}
	if a.composer.Text() != "" {
		t.Fatalf("expected composer cleared after submit, got %q", a.composer.Text())
	}
}

func TestShellWarningIsShownAboveComposer(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	a.mu.Lock()
	a.telemetry.ShellWarning = "PowerShell 7 was not found; using Windows PowerShell 5.1"
	a.mu.Unlock()
	var h frameHarness
	h.render(a.layoutRoot, nil)
	if !containsLabel(h.labels(), "Shell warning: PowerShell 7 was not found; using Windows PowerShell 5.1") {
		t.Fatalf("expected the shell warning above the composer; labels: %q", h.labels())
	}
}

func TestComposerSubmitErrorIsLabeledAndRedrawn(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	var redraws atomic.Int32
	a.redraw = func() { redraws.Add(1) }
	release := make(chan struct{})
	var calls atomic.Int32
	a.submitUserInput = func(string, []session.ContentPart) error {
		calls.Add(1)
		<-release
		return errors.New("append user item: fsync: disk full")
	}

	var h frameHarness
	h.render(a.layoutRoot, &a.composer)
	h.frame(a)
	a.composer.SetText("hello")
	// Bare Enter submits through the editor's SubmitEvent path.
	h.router.Queue(key.Event{Name: key.NameReturn, State: key.Press})
	h.frame(a)
	if !containsLabel(h.labels(), "Sending…") {
		t.Fatalf("expected a sending status in the frame that handled Enter; labels: %q", h.labels())
	}
	// A second submit while the first is in flight is ignored.
	a.submitComposer()

	close(release)
	waitForUI(t, a, func() bool { return !a.submitting })
	if n := calls.Load(); n != 1 {
		t.Fatalf("expected one send while the first was in flight, got %d", n)
	}
	h.frame(a)
	labels := h.labels()
	if !containsLabel(labels, "Send failed: append user item: fsync: disk full") {
		t.Fatalf("expected the submit error after the send finished; labels: %q", labels)
	}
	if containsLabel(labels, "Sending…") {
		t.Fatalf("expected the sending status to clear; labels: %q", labels)
	}
	if l, ok := labelContaining(labels, "Attachment error"); ok {
		t.Fatalf("a non-attachment error must not be labeled as an attachment error: %q", l)
	}
	if redraws.Load() == 0 {
		t.Fatal("expected a redraw request after the failed submit")
	}
	if a.composer.Text() != "hello" {
		t.Fatalf("expected the unsent text to stay in the composer, got %q", a.composer.Text())
	}
}

// --- Inline image previews (item 2) ---

func TestPreviewCacheLRUEviction(t *testing.T) {
	c := newPreviewCache(250)
	img := image.NewRGBA(image.Rect(0, 0, 5, 5)) // 100 bytes of pixels
	add := func(key string) *cachedPreview {
		p := &cachedPreview{key: key, state: previewLoading}
		c.add(p)
		return p
	}

	pending := add("pending") // Never completes and stays least recently used.
	a := add("a")
	c.complete(a, decodedPreview{img: img})
	b := add("b")
	c.complete(b, decodedPreview{img: img})
	if c.used != 200 {
		t.Fatalf("expected 200 bytes used, got %d", c.used)
	}
	c.get("a") // a becomes most recently used; b is now the oldest finished entry.
	d := add("d")
	c.complete(d, decodedPreview{img: img})

	if c.get("b") != nil {
		t.Fatal("expected the least recently used finished entry (b) to be evicted")
	}
	if c.get("a") != a || c.get("d") != d || c.get("pending") != pending {
		t.Fatal("expected a, d, and the still-loading entry to remain cached")
	}
	if c.used != 200 {
		t.Fatalf("expected 200 bytes used after eviction, got %d", c.used)
	}
	// A decode finishing for an entry evicted meanwhile is ignored.
	c.complete(b, decodedPreview{img: img})
	if c.used != 200 || c.get("b") != nil {
		t.Fatalf("completion of an evicted entry must not be cached (used=%d)", c.used)
	}

	big := newPreviewCache(previewCacheBudget)
	f := &cachedPreview{key: "broken", state: previewLoading}
	big.add(f)
	big.complete(f, decodedPreview{err: errors.New("corrupt")})
	if f.state != previewFailed || f.errMsg != "corrupt" || f.cost != failedPreviewCost || big.used != failedPreviewCost {
		t.Fatalf("expected a cached failure with nominal cost, got %+v used=%d", f, big.used)
	}
}

func TestToolImagePreviewDecodesOffUIGoroutineAndKeysPerCard(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	pngA := encodePNG(t, 24, 16)
	pngB := encodePNG(t, 10, 30)
	// The same call ID in two turns (providers reuse IDs like "call_0").
	keyA := toolCardKey{turn: 1, step: "s1", order: 1, callID: "call_0"}
	keyB := toolCardKey{turn: 2, step: "s1", order: 1, callID: "call_0"}
	cardA := hitl.ToolCard{CallID: "call_0", ToolName: "view_attachment", Status: "done", ImageBytes: pngA, ImageMIME: "image/png"}
	cardB := hitl.ToolCard{CallID: "call_0", ToolName: "view_attachment", Status: "done", ImageBytes: pngB, ImageMIME: "image/png"}

	// Occupy every decode slot so no decode can run: layout must still return,
	// showing the placeholder, which proves decoding never happens inline.
	for i := 0; i < cap(a.decodeSlots); i++ {
		a.decodeSlots <- struct{}{}
	}
	var h frameHarness
	h.render(func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions { return a.layoutToolCard(gtx, keyA, cardA) }),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions { return a.layoutToolCard(gtx, keyB, cardB) }),
		)
	}, nil)
	pA := a.previews.get(toolImageKey{card: keyA, byteLen: len(pngA)})
	pB := a.previews.get(toolImageKey{card: keyB, byteLen: len(pngB)})
	if pA == nil || pB == nil || pA == pB {
		t.Fatalf("expected distinct cache entries for cards sharing a call ID, got %p and %p", pA, pB)
	}
	if pA.state != previewLoading || pB.state != previewLoading {
		t.Fatal("expected layout to return with previews still decoding")
	}
	if l, ok := labelContaining(h.labels(), "Decoding image preview…"); !ok {
		t.Fatalf("expected a decoding placeholder, got %q", l)
	}
	var redraws atomic.Int32
	a.redraw = func() { redraws.Add(1) }
	for i := 0; i < cap(a.decodeSlots); i++ {
		<-a.decodeSlots
	}
	waitForUI(t, a, func() bool { return pA.state != previewLoading && pB.state != previewLoading })
	if pA.state != previewReady || pA.size != image.Pt(24, 16) || pB.state != previewReady || pB.size != image.Pt(10, 30) {
		t.Fatalf("expected each card to show its own image, got %+v and %+v", pA, pB)
	}
	if redraws.Load() == 0 {
		t.Fatal("expected decode completion to request a redraw")
	}
}

func TestDecodePreviewImageDownscalesAndGuardsDimensions(t *testing.T) {
	wide := decodePreviewImage(encodePNG(t, 3000, 1000), maxPreviewSide)
	if wide.err != nil || wide.img.Bounds().Size() != image.Pt(2048, 683) || wide.srcSize != image.Pt(3000, 1000) {
		t.Fatalf("expected 3000x1000 downscaled to 2048x683, got size=%v src=%v err=%v", wide.img.Bounds().Size(), wide.srcSize, wide.err)
	}
	tall := decodePreviewImage(encodePNG(t, 500, 4000), maxPreviewSide)
	if tall.err != nil || tall.img.Bounds().Size() != image.Pt(256, 2048) {
		t.Fatalf("expected 500x4000 downscaled to 256x2048, got %v err=%v", tall.img.Bounds().Size(), tall.err)
	}
	small := decodePreviewImage(encodePNG(t, 40, 20), maxPreviewSide)
	if small.err != nil || small.img.Bounds().Size() != image.Pt(40, 20) {
		t.Fatalf("expected small images kept at full size, got %v err=%v", small.img.Bounds().Size(), small.err)
	}
	if bomb := decodePreviewImage(buildMinimalPNGHeader(9000, 100), maxPreviewSide); bomb.err == nil || !strings.Contains(bomb.err.Error(), "exceeds") {
		t.Fatalf("expected an oversized side to be rejected before decoding, got %v", bomb.err)
	}
	if junk := decodePreviewImage([]byte("not an image"), maxPreviewSide); junk.err == nil {
		t.Fatal("expected undecodable bytes to fail")
	}
}

// --- Drag and drop and Stat-before-Open (item 3) ---

func TestFileDropRunsInBackgroundAndKeepsEveryPerFileError(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app

	valid := filepath.Join(env.workDir, "ok.png")
	if err := os.WriteFile(valid, encodePNG(t, 4, 4), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(env.harnessDir, config.ConfigFileName)
	if err := os.WriteFile(secret, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(env.workDir, "folder")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(env.workDir, "missing.png")

	// The uri-list source blocks until the test writes to it: the drop handler
	// must return at once and show the attaching state meanwhile.
	pr, pw := io.Pipe()
	a.handleComposerFileDrop(pr)
	var h frameHarness
	h.frame(a)
	if !containsLabel(h.labels(), "Attaching…") {
		t.Fatalf("expected an Attaching… status while the drop is processed; labels: %q", h.labels())
	}

	// Rejections come before the success: a later success must not clear them.
	list := strings.Join([]string{fileURI(secret), fileURI(missing), fileURI(dir), fileURI(valid)}, "\r\n") + "\r\n"
	if _, err := pw.Write([]byte(list)); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	waitForAttachments(t, a)

	a.mu.Lock()
	attached := append([]session.ContentPart(nil), a.pendingAttachments...)
	errs := append([]string(nil), a.attachErrs...)
	a.mu.Unlock()
	if len(attached) != 1 || attached[0].Filename != "ok.png" {
		t.Fatalf("expected only ok.png attached, got %+v", attached)
	}
	wantPrefixes := []string{config.ConfigFileName + ": ", "missing.png: ", "folder: "}
	if len(errs) != len(wantPrefixes) {
		t.Fatalf("expected %d per-file errors, got %q", len(wantPrefixes), errs)
	}
	for i, prefix := range wantPrefixes {
		if !strings.HasPrefix(errs[i], prefix) {
			t.Fatalf("error %d: expected prefix %q, got %q", i, prefix, errs[i])
		}
	}
	if !strings.Contains(errs[0], "prohibited") || !strings.Contains(errs[2], "not a regular file") {
		t.Fatalf("unexpected rejection reasons: %q", errs)
	}

	h.frame(a)
	labels := h.labels()
	for _, e := range errs {
		if !containsLabel(labels, "Attachment error: "+e) {
			t.Fatalf("expected every per-file error to be shown, missing %q in %q", e, labels)
		}
	}
	if containsLabel(labels, "Attaching…") {
		t.Fatal("expected the attaching status to clear once the drop finished")
	}
}

func TestOpenVerifiedRegularFileStatsBeforeOpening(t *testing.T) {
	dir := t.TempDir()
	checked := false
	if _, _, err := openVerifiedRegularFile(dir, maxComposerAttachByte, func(os.FileInfo) error { checked = true; return nil }); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected a directory to be rejected, got %v", err)
	}
	// The null device is a character device: opening a device (or FIFO) could
	// block, so it must be rejected from the stat alone.
	if _, _, err := openVerifiedRegularFile(os.DevNull, maxComposerAttachByte, nil); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected %s to be rejected before opening, got %v", os.DevNull, err)
	}
	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openVerifiedRegularFile(empty, maxComposerAttachByte, nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected an empty file to be rejected, got %v", err)
	}
	big := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(big, make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openVerifiedRegularFile(big, 1024, nil); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected an oversized file to be rejected, got %v", err)
	}
	if checked {
		t.Fatal("check must only run for regular files within the size limit")
	}
	vetoed := errors.New("vetoed")
	if _, _, err := openVerifiedRegularFile(big, maxComposerAttachByte, func(os.FileInfo) error { return vetoed }); !errors.Is(err, vetoed) {
		t.Fatalf("expected the pre-open check to veto the open, got %v", err)
	}
	f, info, err := openVerifiedRegularFile(big, maxComposerAttachByte, nil)
	if err != nil || info.Size() != 2048 {
		t.Fatalf("expected a regular file to open, got info=%v err=%v", info, err)
	}
	_ = f.Close()
}

// --- Spilled-log paging (item 4) ---

func TestSpillPagingIsAsyncAndPrevReturnsToExactPageStart(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	var spill strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&spill, "%04d %s\n", i, strings.Repeat("x", 495))
	}
	if _, err := env.store.WriteSpill("c-spill", []byte(spill.String())); err != nil {
		t.Fatal(err)
	}
	key := toolCardKey{turn: 1, step: "s1", order: 1, callID: "c-spill"}
	card := hitl.ToolCard{CallID: "c-spill", ToolName: "shell", Summary: "build", Status: "done", HasSpill: true, Output: "head...tail"}
	a.toolExpanded[key] = true
	sv := a.spillView(key)

	var h frameHarness
	renderCard := func() []string {
		h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutToolCard(gtx, key, card) }, nil)
		return h.labels()
	}
	if labels := renderCard(); !containsLabel(labels, "Page full log (up to 200 lines/page)") {
		t.Fatalf("expected a truthful paging label, got %q", labels)
	}

	page := func(nav spillNav) (int, int) {
		t.Helper()
		a.requestSpillPage(sv, card, nav)
		// Results are applied only on the UI goroutine, so the request is still
		// pending here and the card shows its loading state.
		if !sv.loading {
			t.Fatal("expected the page read to be in flight after requestSpillPage returns")
		}
		if labels := renderCard(); !containsLabel(labels, "Loading spilled log…") {
			t.Fatalf("expected a loading status while the page is read, got %q", labels)
		}
		waitForUI(t, a, func() bool { return !sv.loading })
		if sv.err != "" {
			t.Fatalf("page read failed: %s", sv.err)
		}
		return sv.startLine, sv.endLine
	}

	s1, e1 := page(spillFirst)
	if s1 != 1 || e1 <= 1 || e1 >= spillPageLines {
		t.Fatalf("expected a byte-capped first page shorter than %d lines, got %d–%d", spillPageLines, s1, e1)
	}
	s2, e2 := page(spillNext)
	s3, _ := page(spillNext)
	if s2 != e1+1 || s3 != e2+1 {
		t.Fatalf("expected contiguous pages, got starts %d, %d, %d", s1, s2, s3)
	}
	if s3-spillPageLines == s2 {
		t.Fatal("test spill must make a fixed-size step back land on the wrong line")
	}
	if ps, pe := page(spillPrev); ps != s2 || pe != e2 {
		t.Fatalf("expected Prev to return exactly to page 2 (%d–%d), got %d–%d", s2, e2, ps, pe)
	}
	if ps, _ := page(spillPrev); ps != 1 || len(sv.pageStarts) != 1 {
		t.Fatalf("expected Prev to return to page 1, got start %d (history %v)", ps, sv.pageStarts)
	}
	labels := renderCard()
	if _, ok := labelContaining(labels, fmt.Sprintf("Spill lines 1–%d of 500", e1)); !ok {
		t.Fatalf("expected the page range to be shown, got %q", labels)
	}
}

func TestSpillPagingContinuesLongLinesAndUsesCallSeq(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	// Two turns reuse call ID "c-dup"; only the call seq tells their spills apart.
	long := strings.Repeat("y", 120_000)
	var callSeqs []int64
	for turn, body := range []string{"first\n" + long + "\nlast\n", "second turn output\n"} {
		call, err := env.store.AppendItem(turn+1, "s1", session.Item{Kind: session.KindToolCall, CallID: "c-dup", ToolName: "shell", Arguments: `{"command":"x"}`})
		if err != nil {
			t.Fatal(err)
		}
		spill, err := env.store.WriteSpill("c-dup", []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.AppendItem(turn+1, "s1", session.Item{Kind: session.KindToolResult, CallID: "c-dup", ToolName: "shell", OutputText: "preview", Truncated: true, SpillPath: spill}); err != nil {
			t.Fatal(err)
		}
		callSeqs = append(callSeqs, call.Seq)
	}

	card := hitl.ToolCard{CallID: "c-dup", CallSeq: callSeqs[0], ToolName: "shell", Status: "done", HasSpill: true, Output: "preview"}
	key := newToolCardKey(1, "s1", card)
	if key != (toolCardKey{callSeq: callSeqs[0]}) {
		t.Fatalf("cards with a call seq must be keyed by it alone, got %+v", key)
	}
	sv := a.spillView(key)
	load := func(nav spillNav) {
		t.Helper()
		a.requestSpillPage(sv, card, nav)
		waitForUI(t, a, func() bool { return !sv.loading })
		if sv.err != "" {
			t.Fatalf("page read failed: %s", sv.err)
		}
	}
	load(spillFirst)
	if !strings.Contains(sv.text, "first") || strings.Contains(sv.text, "second turn") || !sv.hasMore {
		t.Fatalf("expected the first page of the older call's spill, got %q (hasMore=%v)", truncateRunes(sv.text, 40), sv.hasMore)
	}
	var pages []string
	for sv.hasMore && len(pages) < 20 {
		load(spillNext)
		pages = append(pages, sv.text)
	}
	if len(pages) < 2 {
		t.Fatalf("expected the long line to span several pages, got %d", len(pages))
	}
	if !strings.Contains(sv.text, "last") || sv.hasMore {
		t.Fatalf("expected Next to reach the end of the log, last page %q", truncateRunes(sv.text, 40))
	}
	resumed := false
	for _, ps := range sv.pageStarts {
		resumed = resumed || (ps.line == 2 && ps.byte > 0)
	}
	if !resumed {
		t.Fatalf("expected a page to resume inside the long line, got starts %+v", sv.pageStarts)
	}
	before := sv.pageStarts[len(sv.pageStarts)-2]
	load(spillPrev)
	if got := sv.pageStarts[len(sv.pageStarts)-1]; got != before {
		t.Fatalf("Prev should return to %+v, got %+v", before, got)
	}
}

// --- Linux portal picker decisions (item 5) ---

func TestFileChooserResponseCodes(t *testing.T) {
	if err := fileChooserResponseErr(0); err != nil {
		t.Fatalf("code 0 must succeed, got %v", err)
	}
	if err := fileChooserResponseErr(1); !errors.Is(err, errFilePickerCanceled) {
		t.Fatalf("code 1 must be a user cancel, got %v", err)
	}
	for _, code := range []uint32{2, 7} {
		err := fileChooserResponseErr(code)
		if err == nil || errors.Is(err, errFilePickerCanceled) || !strings.Contains(err.Error(), fmt.Sprint(code)) {
			t.Fatalf("code %d must surface as an error, got %v", code, err)
		}
	}
}

func TestPortalOwnerLost(t *testing.T) {
	const portal = "org.freedesktop.portal.Desktop"
	cases := []struct {
		name  string
		body  []any
		owner string
		want  bool
	}{
		{"owner exited", []any{portal, ":1.42", ""}, ":1.42", true},
		{"owner replaced", []any{portal, ":1.42", ":1.99"}, ":1.42", true},
		{"activation of the owner", []any{portal, "", ":1.42"}, ":1.42", false},
		{"stale signal about an earlier owner", []any{portal, ":1.7", ""}, ":1.42", false},
		{"other name", []any{"org.example.Other", ":1.42", ""}, ":1.42", false},
		{"owner unknown", []any{portal, "", ""}, "", false},
		{"malformed body", []any{portal, ":1.42"}, ":1.42", false},
		{"wrong types", []any{portal, 42, ""}, ":1.42", false},
	}
	for _, tc := range cases {
		if got := portalOwnerLost(tc.body, portal, tc.owner); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// --- Option click keys (item 6) ---

func TestDecisionAndQuizOptionKeysDoNotCollide(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	// Joined with ":" both options used to share the key "a:b:c".
	q1 := hitl.DecisionQuestion{ID: "a", Prompt: "First", Kind: "single_choice", Options: []hitl.Option{{ID: "b:c", Label: "First option"}}}
	q2 := hitl.DecisionQuestion{ID: "a:b", Prompt: "Second", Kind: "single_choice", Options: []hitl.Option{{ID: "c", Label: "Second option"}}}
	if a.decisionClick(decisionOptionKey{question: q1.ID, option: "b:c"}) == a.decisionClick(decisionOptionKey{question: q2.ID, option: "c"}) {
		t.Fatal("options of different questions must not share a Clickable")
	}

	var h frameHarness
	renderQuestions := func() {
		h.render(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions { return a.layoutDecisionQuestion(gtx, q1) }),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions { return a.layoutDecisionQuestion(gtx, q2) }),
			)
		}, nil)
	}
	renderQuestions()
	a.decisionClick(decisionOptionKey{question: q2.ID, option: "c"}).Click()
	renderQuestions()
	if a.decisionAnswers["a:b"] != "c" {
		t.Fatalf("expected the clicked option to answer question %q, answers=%v", q2.ID, a.decisionAnswers)
	}
	if _, set := a.decisionAnswers["a"]; set {
		t.Fatalf("clicking question %q's option must not answer question %q, answers=%v", q2.ID, q1.ID, a.decisionAnswers)
	}

	quiz := hitl.QuizSpec{Title: "Check", Questions: []hitl.QuizQuestion{
		{ID: "a", Prompt: "First", Options: []hitl.Option{{ID: "b:c", Label: "First option"}}, CorrectID: "b:c"},
		{ID: "a:b", Prompt: "Second", Options: []hitl.Option{{ID: "c", Label: "Second option"}}, CorrectID: "c"},
	}}
	a.quizExpanded[7] = true
	renderQuiz := func() {
		h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutComprehensionQuiz(gtx, 7, quiz) }, nil)
	}
	renderQuiz()
	a.quizOptClick(quizOptionKey{turn: 7, question: "a:b", option: "c"}).Click()
	renderQuiz()
	if a.quizPicked[quizQuestionKey{turn: 7, question: "a:b"}] != "c" {
		t.Fatalf("expected the clicked quiz option to be picked, got %v", a.quizPicked)
	}
	if _, set := a.quizPicked[quizQuestionKey{turn: 7, question: "a"}]; set {
		t.Fatalf("clicking one quiz question must not answer another, got %v", a.quizPicked)
	}

	if stepPanelScopeKey(1, "a:b", "c") == stepPanelScopeKey(1, "a", "b:c") {
		t.Fatal("visual panel scope keys must not collide")
	}
}

// --- Reasoning expansion identity (item 8) ---

func TestReasoningExpansionFollowsOrderNotSliceIndex(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	step := &hitl.StepSnapshot{TurnID: 1, StepID: "s1", Status: hitl.TaskActive}
	step.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Text: "Alpha: survey the repo"})
	step.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Text: "Beta: plan the change"})

	var h frameHarness
	renderBlocks := func() []string {
		var states []string
		for i, n := range step.Narrations {
			nk := narrationKey{turn: step.TurnID, step: step.StepID, order: n.Order}
			if n.Order <= 0 {
				nk.index = i
			}
			entry := n
			h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutNarrationBlock(gtx, nk, entry) }, nil)
			state := "collapsed"
			if containsLabel(h.labels(), "Reasoning trace") {
				state = "expanded"
			}
			states = append(states, strings.SplitN(entry.Text, ":", 2)[0]+"="+state)
		}
		return states
	}
	renderBlocks()
	betaKey := narrationKey{turn: 1, step: "s1", order: step.Narrations[1].Order}
	a.reasonToggleClick(betaKey).Click()
	renderBlocks()

	// An entry inserted ahead of Beta in the slice shifts its index, not its Order.
	step.Narrations = append([]hitl.NarrationEntry{{Kind: "reasoning", Text: "Inserted: late summary", Order: step.AllocOrder()}}, step.Narrations...)
	got := strings.Join(renderBlocks(), " ")
	if want := "Inserted=collapsed Alpha=collapsed Beta=expanded"; got != want {
		t.Fatalf("expected expansion to stay with Beta, got %q", got)
	}

	// Beta keeps growing while streaming and stays expanded.
	step.Narrations[2].Text += " and then verify it"
	if got := strings.Join(renderBlocks(), " "); !strings.Contains(got, "Beta=expanded") {
		t.Fatalf("expected a streaming trace to stay expanded, got %q", got)
	}

	// Migrated work renumbers Orders; a different trace inheriting Beta's Order
	// must not open just because it took over the key.
	betaOrder := step.Narrations[2].Order
	step.Narrations[2].Order = step.AllocOrder() + 10
	step.Narrations = append(step.Narrations, hitl.NarrationEntry{Kind: "reasoning", Text: "Gamma: migrated trace", Order: betaOrder})
	if got := strings.Join(renderBlocks(), " "); !strings.Contains(got, "Gamma=collapsed") {
		t.Fatalf("expected a renumbered trace to stay collapsed, got %q", got)
	}
}

// --- Bidi and invisible characters in approval and TLS cards (item 9) ---

func TestEscapeInvisibleRunes(t *testing.T) {
	cases := []struct{ in, want string }{
		{"rm -rf ./build && go test ./...", "rm -rf ./build && go test ./..."},
		{"line 1\nline 2\tindented", "line 1\nline 2\tindented"},
		{"héllo 日本 \uFFFD", "héllo 日本 \uFFFD"},
		{"echo \u202Etxt.exe", "echo ‹U+202E›txt.exe"},
		{"a\u2066b\u2069c", "a‹U+2066›b‹U+2069›c"},
		{"\u200E\u200F\u061C", "‹U+200E›‹U+200F›‹U+061C›"},
		{"rm\u00A0-rf", "rm‹U+00A0›-rf"},
		{"a\u200Bb\u2060c\uFEFFd", "a‹U+200B›b‹U+2060›c‹U+FEFF›d"},
		{"safe\rrm -rf /", "safe‹U+000D›rm -rf /"},
		{"\x1b[2Kclean", "‹U+001B›[2Kclean"},
		{"x\u2028y", "x‹U+2028›y"},
		{"tag\U000E0041", "tag‹U+E0041›"},
		{"vs\uFE0F", "vs‹U+FE0F›"},
		{"filler\u3164", "filler‹U+3164›"},
		{"bad\xffbyte", "bad‹0xFF›byte"},
		{"literal ‹U+202E›", "literal ‹U+2039›U+202E‹U+203A›"},
	}
	for _, c := range cases {
		if got := escapeInvisibleRunes(c.in); got != c.want {
			t.Errorf("escapeInvisibleRunes(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for _, r := range []rune{0x202A, 0x202B, 0x202C, 0x202D, 0x202E, 0x2066, 0x2067, 0x2068, 0x2069, 0x200E, 0x200F, 0x061C} {
		if got := escapeInvisibleRunes(string(r)); got != fmt.Sprintf("‹U+%04X›", r) {
			t.Errorf("bidi control U+%04X rendered as %q", r, got)
		}
	}

	p := engine.ApprovalPrompt{CallID: "c1", ToolName: "shell", Command: "cat notes\u202Etxt.sh", CWD: "/work/\u2067dir"}
	if got, want := displayUntrusted(approvalTarget(p)), "cat notes‹U+202E›txt.sh"; got != want {
		t.Fatalf("the command awaiting approval shows as %q, want %q", got, want)
	}
	if p.Command != "cat notes\u202Etxt.sh" {
		t.Fatal("escaping must never modify the command being approved")
	}
	attach := engine.ApprovalPrompt{ToolName: "view_attachment", Command: "ignored", FilePath: "shots/\u202Egnp.exe"}
	if got := displayUntrusted(approvalTarget(attach)); got != "shots/‹U+202E›gnp.exe" {
		t.Fatalf("expected the attachment path escaped, got %q", got)
	}

	// The card shows the working directory and command escaped, too.
	a := newTestEnv(t, noopClient{}).app
	var h frameHarness
	h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutApprovalCard(gtx, &p) }, nil)
	if labels := h.labels(); !containsLabel(labels, "in /work/‹U+2067›dir") {
		t.Fatalf("expected the working directory shown escaped, labels=%q", labels)
	}
	if got := a.source("approval").text; got != "cat notes‹U+202E›txt.sh" {
		t.Fatalf("expected the card to show the command escaped, got %q", got)
	}
}

// --- Approval, decision, and TLS click flows against a real engine (item 10) ---

func TestApprovalDenyClickPassesCallIDAndFeedback(t *testing.T) {
	shellArgs, _ := json.Marshal(map[string]any{"command": "echo \u202Edone"})
	client := &scriptedClient{
		verdict:   `{"verdict":"ask_human","reason":"needs a human look","suggested_fix":""}`,
		mainSteps: [][]session.Item{{{Kind: session.KindToolCall, CallID: "c-ask", ToolName: "shell", Arguments: string(shellArgs)}}},
	}
	env := newTestEnv(t, client)
	a := env.app
	events := env.eng.Subscribe()
	if err := env.eng.SubmitUserInput("check something", nil); err != nil {
		t.Fatal(err)
	}
	pumpEvents(t, a, events, func(ev engine.Event) bool { return ev.Kind == engine.EventApprovalRequested })

	var h frameHarness
	h.frame(a)
	labels := h.labels()
	if _, ok := labelContaining(labels, "echo ‹U+202E›done"); !ok {
		t.Fatalf("expected the approval card to show the escaped command, got %q", labels)
	}
	if l, ok := labelContaining(labels, "\u202E"); ok {
		t.Fatalf("raw bidi control rendered in %q", l)
	}

	a.approvalNoteEd.SetText("use git status instead")
	a.denyBtn.Click()
	h.frame(a)
	if a.approvalNoteEd.Text() != "" {
		t.Fatalf("expected the feedback editor reset after deciding, got %q", a.approvalNoteEd.Text())
	}
	pumpEvents(t, a, events, func(ev engine.Event) bool { return ev.Kind == engine.EventTurnFinished })
	out, ok := toolResultText(env.store, "c-ask")
	if !ok || !strings.Contains(out, "The user denied this call. Their feedback: use git status instead") {
		t.Fatalf("expected the engine to receive the denial for c-ask with feedback, got %q (found=%v)", out, ok)
	}
}

func TestDecisionClickFlowSubmitsAnswersAndResetsDrafts(t *testing.T) {
	spec, _ := json.Marshal(hitl.DecisionSpec{
		Title: "Pick caching mode",
		Questions: []hitl.DecisionQuestion{{ID: "mode", Prompt: "Mode?", Kind: "single_choice", Options: []hitl.Option{
			{ID: "fast", Label: "Fast"},
			{ID: "lean", Label: "Lean"},
		}}},
	})
	client := &scriptedClient{mainSteps: [][]session.Item{{{Kind: session.KindToolCall, CallID: "c-dec", ToolName: "decision_prompt", Arguments: string(spec)}}}}
	env := newTestEnv(t, client)
	a := env.app
	events := env.eng.Subscribe()
	if err := env.eng.SubmitUserInput("decide", nil); err != nil {
		t.Fatal(err)
	}
	pumpEvents(t, a, events, func(ev engine.Event) bool { return ev.Kind == engine.EventDecisionRequested })

	var h frameHarness
	h.frame(a) // Initializes the draft for c-dec.
	if a.activeDecCallID != "c-dec" {
		t.Fatalf("expected the draft bound to c-dec, got %q", a.activeDecCallID)
	}
	a.decisionClick(decisionOptionKey{question: "mode", option: "lean"}).Click()
	h.frame(a)
	if a.decisionAnswers["mode"] != "lean" {
		t.Fatalf("expected the clicked option selected, got %v", a.decisionAnswers)
	}
	a.decisionNoteEd.SetText("lean is enough")
	a.decisionSubBtn.Click()
	h.frame(a)
	if a.activeDecCallID != "" || len(a.decisionAnswers) != 0 || a.decisionNoteEd.Text() != "" {
		t.Fatalf("expected drafts reset on submit, got call=%q answers=%v note=%q", a.activeDecCallID, a.decisionAnswers, a.decisionNoteEd.Text())
	}

	pumpEvents(t, a, events, func(ev engine.Event) bool { return ev.Kind == engine.EventTurnFinished })
	out, ok := toolResultText(env.store, "c-dec")
	if !ok || !strings.Contains(out, `"mode":"lean"`) || !strings.Contains(out, `"note":"lean is enough"`) {
		t.Fatalf("expected the engine to receive the decision for c-dec, got %q (found=%v)", out, ok)
	}
}

func TestTLSDowngradeCardClickFlows(t *testing.T) {
	downgrade := func() *provider.TLSDowngradeError {
		return &provider.TLSDowngradeError{
			Observed: provider.TLSStatus{Version: 0x0303, VersionName: "TLS 1.2", CurveName: "X25519"},
			Reason:   "server refused TLS 1.3 \u202Eedarg",
		}
	}

	t.Run("approve", func(t *testing.T) {
		client := &scriptedClient{tlsErr: downgrade()}
		env := newTestEnv(t, client)
		a := env.app
		events := env.eng.Subscribe()
		if err := env.eng.SubmitUserInput("hello", nil); err != nil {
			t.Fatal(err)
		}
		pumpEvents(t, a, events, func(ev engine.Event) bool { return ev.Kind == engine.EventTLSDowngrade })
		var h frameHarness
		h.frame(a)
		if _, ok := labelContaining(h.labels(), "server refused TLS 1.3 ‹U+202E›edarg"); !ok {
			t.Fatalf("expected the escaped TLS reason, got %q", h.labels())
		}
		a.tlsApproveBtn.Click()
		h.frame(a)
		pumpEvents(t, a, events, func(ev engine.Event) bool { return ev.Kind == engine.EventTurnFinished })
		client.mu.Lock()
		defer client.mu.Unlock()
		if len(client.policies) == 0 || client.policies[len(client.policies)-1] != (provider.TLSDowngradePolicy{AllowNonPQC: true, AllowTLS12: true}) {
			t.Fatalf("expected approval of the observed TLS 1.2 session, got policies %+v", client.policies)
		}
	})

	t.Run("abort", func(t *testing.T) {
		client := &scriptedClient{tlsErr: downgrade()}
		env := newTestEnv(t, client)
		a := env.app
		events := env.eng.Subscribe()
		if err := env.eng.SubmitUserInput("hello", nil); err != nil {
			t.Fatal(err)
		}
		pumpEvents(t, a, events, func(ev engine.Event) bool { return ev.Kind == engine.EventTLSDowngrade })
		var h frameHarness
		h.frame(a)
		a.tlsAbortBtn.Click()
		h.frame(a)
		pumpEvents(t, a, events, func(ev engine.Event) bool { return ev.Kind == engine.EventTLSDowngradeCleared })
		if !env.eng.WaitIdle(10 * time.Second) {
			t.Fatal("expected the turn to end after aborting")
		}
		client.mu.Lock()
		defer client.mu.Unlock()
		if len(client.policies) != 0 {
			t.Fatalf("aborting must not relax the TLS policy, got %+v", client.policies)
		}
	})
}

// --- External links ---

func TestValidateExternalURL(t *testing.T) {
	valid := map[string]string{
		"https://example.com/docs?q=1#intro": "https://example.com/docs?q=1#intro",
		"HTTP://Example.com/a b":             "http://Example.com/a%20b",
		"  https://example.com  ":            "https://example.com",
		"mailto:dev@example.com":             "mailto:dev@example.com",
		"http://localhost:8080/health":       "http://localhost:8080/health",
	}
	for in, want := range valid {
		got, err := validateExternalURL(in)
		if err != nil || got != want {
			t.Errorf("validateExternalURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	invalid := []string{
		"",
		"file:///etc/passwd",
		`C:\Windows\System32\calc.exe`,
		"C:/Windows/System32/calc.exe",
		"/etc/passwd",
		"../secrets.txt",
		`\\server\share\doc.pdf`,
		"//example.com/protocol-relative",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"ftp://example.com/file",
		"ms-settings:display",
		"vscode://file/etc/passwd",
		"http:///no-host",
		"http:example.com",
		"https://user:pass@example.com",
		"https://exa\u202Emple.com",
		"https://example.com/\x00",
		"https://example.com/\u200B",
		`https://example.com/?q=" --proxy-server=http://evil`,
		`https://example.com/?q=hello world`,
		`https://example.com/?q=a\b`,
		`mailto:a@b.com" --attach=/etc/passwd`,
		`mailto:a@b.com --attach=/etc/passwd`,
		"https://example.com/a\u00A0b",
		"mailto:",
	}
	for _, in := range invalid {
		if got, err := validateExternalURL(in); err == nil {
			t.Errorf("validateExternalURL(%q) accepted %q", in, got)
		}
	}
}

func TestOpenLinkReportsRejectedLinks(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	a.openExternal = func(u string) error {
		t.Errorf("openExternal must never be called for a rejected link, got %q", u)
		return nil
	}
	a.openLink("file:///etc/passwd")
	var h frameHarness
	h.frame(a)
	if l, ok := labelContaining(h.labels(), "Could not open link: "); !ok || !strings.Contains(l, "http, https, and mailto") {
		t.Fatalf("expected the rejected link to be reported, got %q", h.labels())
	}

	// openLink must forward the canonicalized URL from validateExternalURL, not rawURL.
	opened := make(chan string, 1)
	a.openExternal = func(u string) error { opened <- u; return nil }
	a.openLink("  HTTP://Example.com/a b  ")
	select {
	case got := <-opened:
		if got != "http://Example.com/a%20b" {
			t.Fatalf("openLink forwarded raw URL %q instead of canonicalized URL", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for openExternal")
	}
}

func TestPreviewCacheCompletePromotesEntryToMRU(t *testing.T) {
	c := newPreviewCache(100)
	first := &cachedPreview{key: "k1", state: previewLoading}
	second := &cachedPreview{key: "k2", state: previewLoading}
	c.add(first)
	c.add(second)
	// k2 is now at the front (MRU), k1 is behind it. When k1 finishes decoding
	// with a large image (exceeding budget alone), k1 must be promoted to MRU so
	// evict() keeps k1 instead of immediately evicting the just-decoded entry.
	c.complete(second, decodedPreview{img: image.NewRGBA(image.Rect(0, 0, 4, 4))})
	c.complete(first, decodedPreview{img: image.NewRGBA(image.Rect(0, 0, 10, 10))})
	if c.get("k1") != first {
		t.Fatal("newly completed preview was evicted on completion instead of promoted to MRU")
	}
}

func TestMarkdownHooksLoadLocalImagesAndOpenWebLinks(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	opened := make(chan string, 4)
	a.openExternal = func(u string) error { opened <- u; return nil }

	th := a.mdTheme(defaultMDTheme())
	if th.OpenLink == nil || th.Image == nil {
		t.Fatal("mdTheme must attach both Markdown hooks")
	}

	var pic bytes.Buffer
	if err := png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.workDir, "pic.png"), pic.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.harnessDir, "secret.png"), pic.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	var h frameHarness
	render := func(md string) []string {
		h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutMarkdown(gtx, "hooks", md, th) }, nil)
		return h.labels()
	}
	if labels := render("![pic](pic.png)"); !containsLabel(labels, "Loading image…") {
		t.Fatalf("expected a placeholder while the image loads, got %q", labels)
	}
	waitForUI(t, a, func() bool { return a.markdownImage("pic.png").Ready })
	if got := a.markdownImage("pic.png"); got.Size != image.Pt(3, 2) {
		t.Fatalf("relative image should resolve against the workspace and decode at 3x2, got %+v", got.Size)
	}
	if labels := render("![pic](pic.png)"); containsLabel(labels, "Loading image…") {
		t.Fatalf("expected the loaded image instead of the placeholder, got %q", labels)
	}
	secret := filepath.Join(env.harnessDir, "secret.png")
	waitForUI(t, a, func() bool { return a.markdownImage(secret).Failed })
	if got := a.markdownImage(secret); got.Ready || !strings.Contains(got.Err, ".ace_harness") {
		t.Fatalf("an image inside the harness must not load, got %+v", got)
	}

	th.OpenLink("https://example.com/docs")
	select {
	case u := <-opened:
		if u != "https://example.com/docs" {
			t.Fatalf("opened %q", u)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected the web link to be handed to the system opener")
	}
	th.OpenLink("javascript:alert(1)")
	select {
	case u := <-opened:
		t.Fatalf("a non-web link must never reach the system opener, got %q", u)
	case <-time.After(100 * time.Millisecond):
	}
}

// --- Local Markdown images ---

func TestResolveLocalImagePath(t *testing.T) {
	work := t.TempDir()
	abs := filepath.Join(work, "abs.png")
	ok := map[string]string{
		"img/chart.png":       filepath.Join(work, "img", "chart.png"),
		"./img/../chart.png":  filepath.Join(work, "chart.png"),
		filepath.ToSlash(abs): abs,
		abs:                   abs,
		fileURI(abs):          abs,
		"file://localhost" + strings.TrimPrefix(fileURI(abs), "file://"): abs,
	}
	for dest, want := range ok {
		got, err := resolveLocalImagePath(dest, work)
		if err != nil || got != want {
			t.Errorf("resolveLocalImagePath(%q) = %q, %v; want %q", dest, got, err, want)
		}
	}
	rejected := []string{
		"",
		"https://example.com/a.png",
		"http://example.com/a.png",
		"data:image/png;base64,iVBORw0KGgo=",
		"javascript:alert(1)",
		"ftp://example.com/a.png",
		"//server/share/a.png",
		"file://server/share/a.png",
		"img/a\x00.png",
	}
	if runtime.GOOS == "windows" {
		rejected = append(rejected, `\\server\share\a.png`, `\\?\C:\a.png`, `\\.\pipe\x`, "C:a.png",
			// NT-namespace forms reach network shares without two leading
			// separators, in any mix of slashes and through file URLs.
			`\??\UNC\server\share\a.png`, `/??/UNC/server/share/a.png`, `\??/UNC\server/share\a.png`,
			"file:///%3F%3F/UNC/server/share/a.png", `\??\C:\a.png`)
	}
	for _, dest := range rejected {
		if got, err := resolveLocalImagePath(dest, work); err == nil {
			t.Errorf("resolveLocalImagePath(%q) accepted %q", dest, got)
		}
	}
}

func TestMarkdownLocalImageLoadsAsyncAndCachesFailures(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	if err := os.MkdirAll(filepath.Join(env.workDir, "charts"), 0o700); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(env.workDir, "charts", "out.png")
	if err := os.WriteFile(chart, encodePNG(t, 30, 20), 0o600); err != nil {
		t.Fatal(err)
	}

	var redraws atomic.Int32
	a.redraw = func() { redraws.Add(1) }
	if _, _, ready, failed, _ := a.markdownLocalImage("charts/out.png"); ready || failed {
		t.Fatal("expected the first lookup to return immediately while loading in the background")
	}
	var size image.Point
	waitForUI(t, a, func() bool {
		var ready, failed bool
		var msg string
		_, size, ready, failed, msg = a.markdownLocalImage("charts/out.png")
		if failed {
			t.Fatalf("unexpected failure: %s", msg)
		}
		return ready
	})
	if size != image.Pt(30, 20) {
		t.Fatalf("expected a 30x20 preview, got %v", size)
	}
	if redraws.Load() == 0 {
		t.Fatal("expected the finished load to request a redraw")
	}

	// A broken image fails once and the failure is served from the cache.
	if err := os.WriteFile(filepath.Join(env.workDir, "broken.png"), []byte("definitely not a png"), 0o600); err != nil {
		t.Fatal(err)
	}
	brokenMsg := waitForLocalImageFailure(t, a, "broken.png")
	if !strings.Contains(brokenMsg, "unrecognized or corrupt image data") {
		t.Fatalf("unexpected failure message %q", brokenMsg)
	}
	// With every decode slot taken, a fresh decode could not finish: repeated
	// lookups must keep answering from the cached failure.
	for i := 0; i < cap(a.decodeSlots); i++ {
		a.decodeSlots <- struct{}{}
	}
	for i := 0; i < 5; i++ {
		if _, _, ready, failed, msg := a.markdownLocalImage("broken.png"); ready || !failed || msg != brokenMsg {
			t.Fatalf("expected the cached failure, got ready=%v failed=%v msg=%q", ready, failed, msg)
		}
	}
	for i := 0; i < cap(a.decodeSlots); i++ {
		<-a.decodeSlots
	}

	// A changed file (new size and modification time) is picked up on recheck.
	if err := os.WriteFile(filepath.Join(env.workDir, "broken.png"), encodePNG(t, 8, 9), 0o600); err != nil {
		t.Fatal(err)
	}
	a.localImages["broken.png"].checkedAt = time.Time{}
	waitForUI(t, a, func() bool {
		var ready bool
		_, size, ready, _, _ = a.markdownLocalImage("broken.png")
		return ready
	})
	if size != image.Pt(8, 9) {
		t.Fatalf("expected the rewritten image, got %v", size)
	}

	for dest, want := range map[string]string{
		"https://example.com/a.png": "unsupported image source scheme",
		"//server/share/a.png":      "network image paths",
		"charts":                    "not a regular file",
		"missing.png":               "",
	} {
		msg := waitForLocalImageFailure(t, a, dest)
		if !strings.Contains(msg, want) {
			t.Errorf("%q: expected failure containing %q, got %q", dest, want, msg)
		}
	}
}

func TestMarkdownLocalImageRejectsHarnessFiles(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	secret := filepath.Join(env.harnessDir, "secret.png")
	if err := os.WriteFile(secret, encodePNG(t, 5, 5), 0o600); err != nil {
		t.Fatal(err)
	}
	harnessMsg := errHarnessImage.Error()

	if msg := waitForLocalImageFailure(t, a, secret); msg != harnessMsg {
		t.Fatalf("expected a direct harness path to be rejected, got %q", msg)
	}
	if msg := waitForLocalImageFailure(t, a, fileURI(secret)); msg != harnessMsg {
		t.Fatalf("expected a harness file URL to be rejected, got %q", msg)
	}
	rel, err := filepath.Rel(env.workDir, secret)
	if err != nil {
		t.Fatal(err)
	}
	if msg := waitForLocalImageFailure(t, a, rel); msg != harnessMsg {
		t.Fatalf("expected a relative path escaping into the harness to be rejected, got %q", msg)
	}

	hardlink := filepath.Join(env.workDir, "innocent.png")
	if err := os.Link(secret, hardlink); err != nil {
		t.Logf("skipping hard-link case: %v", err)
	} else if msg := waitForLocalImageFailure(t, a, "innocent.png"); msg != harnessMsg {
		t.Fatalf("expected a hard link to a harness file to be rejected, got %q", msg)
	}

	symlink := filepath.Join(env.workDir, "shortcut.png")
	if err := os.Symlink(secret, symlink); err != nil {
		t.Logf("skipping symlink case: %v", err)
	} else if msg := waitForLocalImageFailure(t, a, "shortcut.png"); msg != harnessMsg {
		t.Fatalf("expected a symlink into the harness to be rejected, got %q", msg)
	}
}

func TestStatLocalImageRevalidatesChangedFiles(t *testing.T) {
	harnessDir, workDir := t.TempDir(), t.TempDir()
	img := filepath.Join(workDir, "plot.png")
	if err := os.WriteFile(img, encodePNG(t, 6, 6), 0o600); err != nil {
		t.Fatal(err)
	}
	key, info, err := statLocalImage("plot.png", workDir, harnessDir, localImageKey{}, nil)
	if err != nil || info == nil || key.size != info.Size() {
		t.Fatalf("expected the workspace image to validate, got key=%+v err=%v", key, err)
	}
	again, _, err := statLocalImage("plot.png", workDir, harnessDir, key, info)
	if err != nil || again != key {
		t.Fatalf("expected an unchanged file to keep its key, got %+v err=%v", again, err)
	}

	// The harness later shares the file's inode and writes through it: the
	// change in size and modification time forces the full guard again.
	if err := os.Link(img, filepath.Join(harnessDir, "events.jsonl")); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(harnessDir, "events.jsonl"), []byte(`{"secret":"sk-live"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := statLocalImage("plot.png", workDir, harnessDir, key, info); !errors.Is(err, errHarnessImage) {
		t.Fatalf("expected the modified file to be revalidated and rejected, got %v", err)
	}
}

// waitForLocalImageFailure polls markdownLocalImage until dest fails and
// returns the failure message; it fails the test if dest loads instead.
func waitForLocalImageFailure(t *testing.T, a *App, dest string) string {
	t.Helper()
	var msg string
	waitForUI(t, a, func() bool {
		_, _, ready, failed, m := a.markdownLocalImage(dest)
		if ready {
			t.Fatalf("expected %q to be rejected, but it loaded", dest)
		}
		msg = m
		return failed
	})
	return msg
}

func TestDecisionReusedCallIDReconcilesAfterAskFirstAndPreventsPreClearLeak(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	var h frameHarness

	// Path A: "Ask First" followed by a re-presented DecisionCard reusing CallID "call_0"
	// while tel.Busy remains true.
	dec1 := &hitl.DecisionCard{
		CallID:  "call_0",
		CallSeq: 10,
		Pending: true,
		Spec: hitl.DecisionSpec{
			Title: "Choose backend",
			Questions: []hitl.DecisionQuestion{
				{ID: "q1", Prompt: "Engine?", Kind: "single_choice", Options: []hitl.Option{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}}, Default: "a"},
				{ID: "obsolete", Prompt: "Old?", Kind: "text", Default: "stale"},
			},
		},
	}
	a.mu.Lock()
	a.telemetry.Busy = true
	a.pendingDecision = dec1
	a.mu.Unlock()

	h.frame(a)
	a.decisionAnswers["q1"] = "b"
	a.decisionNoteEd.SetText("keep this note")

	// Decision clears while Busy=true (as after "Ask First"), then re-presents with reused CallID "call_0".
	a.mu.Lock()
	a.pendingDecision = nil
	a.mu.Unlock()
	h.frame(a)

	dec1Re := &hitl.DecisionCard{
		CallID:  "call_0",
		CallSeq: 14,
		Pending: true,
		QA:      []hitl.QAPair{{Question: "Why?", Answer: "Because."}},
		Spec: hitl.DecisionSpec{
			Title: "Choose backend",
			Questions: []hitl.DecisionQuestion{
				{ID: "q1", Prompt: "Engine?", Kind: "single_choice", Options: []hitl.Option{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}}, Default: "a"},
				{ID: "q2", Prompt: "Added?", Kind: "single_choice", Options: []hitl.Option{{ID: "x", Label: "X"}}, Default: "x"},
			},
		},
	}
	a.mu.Lock()
	a.pendingDecision = dec1Re
	a.mu.Unlock()
	h.frame(a)

	if a.decisionAnswers["q1"] != "b" || a.decisionNoteEd.Text() != "keep this note" {
		t.Fatalf("expected surviving draft and note preserved, got answers=%v note=%q", a.decisionAnswers, a.decisionNoteEd.Text())
	}
	if _, stillHasObsolete := a.decisionAnswers["obsolete"]; stillHasObsolete {
		t.Fatalf("obsolete question was not pruned on reused CallID: %v", a.decisionAnswers)
	}
	if a.decisionAnswers["q2"] != "x" {
		t.Fatalf("new question default was not initialized on reused CallID: %v", a.decisionAnswers)
	}

	// Path B: Click Submit, render a frame BEFORE EventDecisionCleared arrives,
	// clear while Busy=true, then show an unrelated Decision #2 reusing CallID "call_0".
	a.decisionSubBtn.Click()
	h.frame(a)
	h.frame(a) // Pre-clear repaint while pendingDecision is still dec1Re!
	if a.activeDecCallID != "" || len(a.decisionAnswers) != 0 {
		t.Fatalf("pre-clear frame re-initialized submitted decision drafts: call=%q answers=%v", a.activeDecCallID, a.decisionAnswers)
	}
	a.mu.Lock()
	a.pendingDecision = nil
	a.mu.Unlock()
	h.frame(a)

	dec2 := &hitl.DecisionCard{
		CallID:  "call_0",
		CallSeq: 22,
		Pending: true,
		Spec: hitl.DecisionSpec{
			Title: "Unrelated second decision",
			Questions: []hitl.DecisionQuestion{
				{ID: "q1", Prompt: "Different q1?", Kind: "single_choice", Options: []hitl.Option{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}}, Default: "a"},
			},
		},
	}
	a.mu.Lock()
	a.pendingDecision = dec2
	a.mu.Unlock()
	h.frame(a)

	if a.decisionAnswers["q1"] != "a" || a.decisionNoteEd.Text() != "" {
		t.Fatalf("Decision #2 inherited stale state from Decision #1: answers=%v note=%q", a.decisionAnswers, a.decisionNoteEd.Text())
	}
}

func TestReasoningExpansionSurvivesEventItemDoneWhitespaceReformat(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	step := &hitl.StepSnapshot{TurnID: 1, StepID: "s1", Status: hitl.TaskActive}
	step.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Text: "\n**Plan****Check**"})
	nk := narrationKey{turn: 1, step: "s1", order: step.Narrations[0].Order}

	var h frameHarness
	render := func(text string) bool {
		entry := hitl.NarrationEntry{Kind: "reasoning", Text: text, Order: nk.order}
		h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutNarrationBlock(gtx, nk, entry) }, nil)
		return containsLabel(h.labels(), "Reasoning trace")
	}

	if render(step.Narrations[0].Text) {
		t.Fatal("reasoning trace should start collapsed")
	}
	a.reasonToggleClick(nk).Click()
	if !render(step.Narrations[0].Text) {
		t.Fatal("reasoning trace should expand after click")
	}
	// EventItemDone trims leading whitespace and inserts "\n\n" between summary parts.
	if !render("**Plan**\n\n**Check**\n\nMore details") {
		t.Fatal("expanded streaming reasoning trace collapsed after EventItemDone whitespace reformatting")
	}
	// A completely different trace inheriting the same Order must still stay collapsed.
	if render("Gamma: unrelated trace") {
		t.Fatal("different trace reusing Order must remain collapsed")
	}
}

func TestSpillPreviewClearsStalePageState(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	var spill strings.Builder
	for i := 1; i <= 400; i++ {
		fmt.Fprintf(&spill, "%04d %s\n", i, strings.Repeat("z", 495))
	}
	if _, err := env.store.WriteSpill("c-prev", []byte(spill.String())); err != nil {
		t.Fatal(err)
	}
	key := toolCardKey{turn: 1, step: "s1", order: 1, callID: "c-prev"}
	card := hitl.ToolCard{CallID: "c-prev", ToolName: "shell", Summary: "run", Status: "done", HasSpill: true, Output: "SHORT_PREVIEW"}
	a.toolExpanded[key] = true
	sv := a.spillView(key)

	a.requestSpillPage(sv, card, spillFirst)
	waitForUI(t, a, func() bool { return !sv.loading })
	a.requestSpillPage(sv, card, spillNext)
	waitForUI(t, a, func() bool { return !sv.loading })
	if len(sv.pageStarts) != 2 || sv.text == "" {
		t.Fatalf("expected page 2 loaded, got starts=%v textLen=%d", sv.pageStarts, len(sv.text))
	}

	var h frameHarness
	sv.previewBtn.Click()
	h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutToolCard(gtx, key, card) }, nil)
	if sv.active || sv.text != "" || len(sv.pageStarts) != 0 || sv.hasMore {
		t.Fatalf("clicking Preview left stale spill state: active=%v textLen=%d starts=%v hasMore=%v", sv.active, len(sv.text), sv.pageStarts, sv.hasMore)
	}

	// Re-opening page 1 must show preview (not stale page 2 text) while loading.
	a.requestSpillPage(sv, card, spillFirst)
	h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutToolCard(gtx, key, card) }, nil)
	if got := a.source("tool:" + key.String()).raw; got != "SHORT_PREVIEW" {
		t.Fatalf("expected preview text to stay visible while page 1 loads, got %q", got)
	}
	if containsLabel(h.labels(), "Prev") || containsLabel(h.labels(), "Next") {
		t.Fatalf("stale Prev/Next buttons appeared while loading page 1: labels=%q", h.labels())
	}
	waitForUI(t, a, func() bool { return !sv.loading })
}

func TestLeftPaneStepClickResetsScrollImmediatelyOnSameFrame(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	b := hitl.NewBoard()
	b.StartTurn(1, "req")
	if _, err := b.ApplyUpdate(hitl.BoardUpdate{
		Tasks: []hitl.TaskItem{
			{ID: "s1", Title: "Step 1", Status: hitl.TaskDone},
			{ID: "s2", Title: "Step 2", Status: hitl.TaskActive},
		},
		ActiveStepID: "s2",
	}); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.board = b
	a.mu.Unlock()

	var h frameHarness
	h.frame(a) // initial frame on live step s2

	// Simulate user scrolled down on s2 with momentum and pinned bottom.
	a.middle.list.Position = layout.Position{First: 3, Offset: 120}
	a.right.list.Position = layout.Position{First: 2, Offset: 80}
	a.middle.wheelRemPx = 45
	a.middle.attached = true

	// Click historical step s1 in Left pane and render a SINGLE frame.
	a.stepClick("1:s1").Click()
	h.frame(a)

	if a.selectedStepID != "s1" || a.followLive {
		t.Fatalf("expected step s1 selected (followLive=false), got %q follow=%v", a.selectedStepID, a.followLive)
	}
	if a.middle.list.Position.First != 0 || a.middle.list.Position.Offset != 0 || a.right.list.Position.First != 0 || a.right.list.Position.Offset != 0 {
		t.Fatalf("scroll state was not reset on the click frame: mid=%+v right=%+v", a.middle.list.Position, a.right.list.Position)
	}
	if a.middle.wheelRemPx != 0 || a.middle.attached {
		t.Fatalf("wheel momentum or bottom pin survived step switch: rem=%v pinned=%v", a.middle.wheelRemPx, a.middle.attached)
	}
}

func TestDecisionCardEscapesInvisibleAndBidiRunes(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	a.mu.Lock()
	a.pendingDecision = &hitl.DecisionCard{
		CallID:  "c-bidi",
		CallSeq: 5,
		Pending: true,
		QA:      []hitl.QAPair{{Question: "Safe\u200B?", Answer: "Answer \u202Eeslaf"}},
		Spec: hitl.DecisionSpec{
			Title:   "Approve \u202Etcejer",
			Context: "Context \u200Bhidden",
			Questions: []hitl.DecisionQuestion{
				{
					ID: "q1", Prompt: "Pick \u202Eone", Kind: "single_choice",
					Options: []hitl.Option{{ID: "o1", Label: "Opt \u202E1", Description: "Desc \u200B1"}},
				},
				{
					ID: "q2", Prompt: "Budget", Kind: "slider", Min: 0, Max: 10, Unit: "ms\u200B",
				},
			},
		},
	}
	a.mu.Unlock()

	var h frameHarness
	h.frame(a)
	labels := h.labels()
	for _, raw := range []string{"\u202E", "\u200B"} {
		if l, ok := labelContaining(labels, raw); ok {
			t.Fatalf("raw invisible/bidi character %q rendered in decision card label %q", raw, l)
		}
	}
	for _, want := range []string{"Approve ‹U+202E›tcejer", "Pick ‹U+202E›one", "Opt ‹U+202E›1", "Desc ‹U+200B›1", "ms‹U+200B›"} {
		if _, ok := labelContaining(labels, want); !ok {
			t.Fatalf("expected escaped label containing %q, labels=%q", want, labels)
		}
	}
}

func TestSubmittedDecisionSummaryFormatsReadableAnswersAndHidesVisualState(t *testing.T) {
	spec := hitl.DecisionSpec{
		Title: "Storage engine",
		Questions: []hitl.DecisionQuestion{
			{
				ID: "db", Prompt: "Engine", Kind: "single_choice",
				Options: []hitl.Option{{ID: "pg", Label: "PostgreSQL"}, {ID: "sq", Label: "SQLite"}},
			},
			{ID: "budget", Prompt: "Budget", Kind: "slider", Min: 1, Max: 100, Unit: "ms"},
		},
	}
	got := formatSubmittedDecisionAnswers(spec, map[string]any{
		"db":            "pg",
		"budget":        float64(25),
		"_visual_state": map[string]any{"slider": 42},
	})
	if strings.Contains(got, "_visual_state") || strings.Contains(got, "map[") {
		t.Fatalf("submitted summary leaked raw map/_visual_state: %q", got)
	}
	if got != "Engine: PostgreSQL; Budget: 25 ms" {
		t.Fatalf("unexpected formatted summary: %q", got)
	}
}

func TestLinkErrClearsOnTurnStartedAndEncodedUNCClassifiedRemote(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	a.mu.Lock()
	a.linkErr = "could not open link"
	a.mu.Unlock()

	a.handleEngineEvent(engine.Event{Kind: engine.EventTurnStarted, TurnID: 1})
	a.mu.Lock()
	gotErr := a.linkErr
	a.mu.Unlock()
	if gotErr != "" {
		t.Fatalf("expected linkErr cleared on EventTurnStarted, got %q", gotErr)
	}

	if !isRemoteImageSource("file:///%5c%5chost/share/a.png") {
		t.Fatal("percent-encoded UNC file:// URI must be classified as remote")
	}
	if formatThresholdK(250_000) != "250k" || formatThresholdK(400_000) != "400k" || formatThresholdK(125_500) != "125.5k" {
		t.Fatalf("unexpected threshold formatting: %q %q %q", formatThresholdK(250_000), formatThresholdK(400_000), formatThresholdK(125_500))
	}
}
