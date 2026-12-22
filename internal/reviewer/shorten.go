package reviewer

import (
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/esu-rs/ace/internal/session"
)

const (
	// maxTranscriptBytes is the most that a shortened transcript holds.
	maxTranscriptBytes = 256_000
	// trimStep is the step in which what is left out of a shortened transcript
	// grows, in bytes.
	trimStep = 32_000
	// noteBytes is room for the note on what was left out.
	noteBytes = 300

	// truncationMarker replaces the middle of a message that is cut to fit.
	truncationMarker = "\n[... truncated for reviewer budget ...]\n"
)

// transcriptBytes is the size of the transcript's text.
func transcriptBytes(top []session.TopLevelEntry) int {
	n := 0
	for _, entry := range top {
		n += len(entry.Text)
	}
	return n
}

// cutMiddle cuts the middle out of the entry's text if it is longer than
// maxBytes.
func cutMiddle(entry session.TopLevelEntry, maxBytes int) session.TopLevelEntry {
	if maxBytes <= 0 || len(entry.Text) <= maxBytes {
		return entry
	}
	const marker = truncationMarker
	if maxBytes <= len(marker)+16 {
		end := maxBytes
		for step := 0; end > 0 && step < utf8.UTFMax-1 && !utf8.RuneStart(entry.Text[end]); step++ {
			end--
		}
		entry.Text = entry.Text[:end]
		return entry
	}
	avail := maxBytes - len(marker)
	headMax := avail / 2
	tailMax := avail - headMax

	headEnd := headMax
	for step := 0; headEnd > 0 && step < utf8.UTFMax-1 && !utf8.RuneStart(entry.Text[headEnd]); step++ {
		headEnd--
	}
	tailStart := len(entry.Text) - tailMax
	for step := 0; tailStart < len(entry.Text) && step < utf8.UTFMax-1 && !utf8.RuneStart(entry.Text[tailStart]); step++ {
		tailStart++
	}
	entry.Text = entry.Text[:headEnd] + marker + entry.Text[tailStart:]
	return entry
}

// shortenTranscript fits the transcript into maxTranscriptBytes. It first cuts
// the middle out of very long entries. It then leaves out the agent's oldest
// messages and, only if that is not enough, the human's oldest ones, with a
// note on how many are missing. The first entry (the human's initial request),
// the one that opens the current turn, and the newest one always stay.
//
// What is left out grows in steps of trimStep bytes, so the result keeps the
// same beginning, and with it the reviewer's prompt cache, over many calls.
func shortenTranscript(top []session.TopLevelEntry) []session.TopLevelEntry {
	if transcriptBytes(top) <= maxTranscriptBytes {
		return top
	}

	const budget = maxTranscriptBytes - noteBytes
	kept := slices.Clone(top)
	total := 0
	for i := range kept {
		// The three entries that always stay fit the budget together.
		limit := budget / 4
		if i == 0 {
			limit = budget / 2
		}
		kept[i] = cutMiddle(kept[i], limit)
		total += len(kept[i].Text)
	}
	newest := len(kept) - 1
	opening := newest
	for opening > 0 && kept[opening-1].TurnID == kept[newest].TurnID {
		opening--
	}

	over := total - budget
	omitted := make(map[session.Role]int)
	leaveOut := make([]bool, len(kept))
	for _, role := range []session.Role{session.RoleAssistant, session.RoleUser} {
		if over <= 0 {
			break
		}
		goal := (over + trimStep - 1) / trimStep * trimStep
		for i, entry := range kept {
			if goal <= 0 {
				break
			}
			if i == 0 || i == opening || i == newest || entry.Role != role || entry.Via == session.ViaHarnessNote {
				continue
			}
			leaveOut[i] = true
			omitted[role]++
			goal -= len(entry.Text)
			over -= len(entry.Text)
		}
	}
	if len(omitted) == 0 {
		return kept
	}
	out := make([]session.TopLevelEntry, 0, len(kept)+1)
	for i, entry := range kept {
		if !leaveOut[i] {
			out = append(out, entry)
		}
		if i == 0 {
			out = append(out, session.TopLevelEntry{
				Role: session.RoleUser,
				Via:  session.ViaHarnessNote,
				Text: fmt.Sprintf("To fit the review budget, %d of the agent's messages and %d of the human's messages were left out of the conversation that follows, oldest first.", omitted[session.RoleAssistant], omitted[session.RoleUser]),
			})
		}
	}
	return out
}
