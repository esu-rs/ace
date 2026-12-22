package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/esu-rs/ace/internal/hitl"
)

// toolArguments is what an expanded tool card shows of a call's JSON
// arguments.
type toolArguments struct {
	raw   string // the arguments it was made from
	title string
	text  string   // the command, or the arguments as readable text
	notes []string // settings that apply to the command
}

// toolArguments returns tc's arguments in readable form, parsing them only
// when they change.
func (a *App) toolArguments(key toolCardKey, tc hitl.ToolCard) toolArguments {
	if args, ok := a.toolArgs[key]; ok && args.raw == tc.Arguments {
		return args
	}
	args := parseToolArguments(tc.ToolName, tc.Arguments)
	if len(a.toolArgs) >= 512 {
		clear(a.toolArgs)
	}
	a.toolArgs[key] = args
	return args
}

// parseToolArguments makes the JSON arguments raw of a call to tool readable:
// a shell call becomes its command, with real line breaks and quotes, and any
// other call one "name: value" line per argument. Arguments that are not a
// JSON object are shown as they are.
func parseToolArguments(tool, raw string) toolArguments {
	args := toolArguments{raw: raw, title: "ARGUMENTS", text: raw}
	if tool == "shell" {
		var sh struct {
			Command        string `json:"command"`
			CWD            string `json:"cwd"`
			TimeoutSeconds int    `json:"timeout_seconds"`
		}
		if err := json.Unmarshal([]byte(raw), &sh); err != nil || sh.Command == "" {
			return args
		}
		args.title, args.text = "FULL COMMAND", sh.Command
		if cwd := strings.TrimSpace(sh.CWD); cwd != "" {
			args.notes = append(args.notes, "in "+cwd)
		}
		if sh.TimeoutSeconds > 0 {
			args.notes = append(args.notes, "timeout "+formatDur(time.Duration(sh.TimeoutSeconds)*time.Second))
		}
		return args
	}

	dec := json.NewDecoder(strings.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return args
	}
	var lines []string
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return args
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return args
		}
		var s string
		if json.Unmarshal(val, &s) == nil {
			if strings.Contains(s, "\n") {
				s = "\n" + s
			}
		} else {
			var compact bytes.Buffer
			if err := json.Compact(&compact, val); err != nil {
				return args
			}
			s = compact.String()
		}
		lines = append(lines, fmt.Sprintf("%v: %s", name, s))
	}
	if len(lines) > 0 {
		args.text = strings.Join(lines, "\n")
	}
	return args
}

// shellRan reports whether tc is a shell call whose command has finished.
// Cards saved by older versions of ace lack Executed.
func shellRan(tc hitl.ToolCard) bool {
	return tc.ToolName == "shell" && tc.Status != "running" && (tc.Executed || tc.DurationMillis > 0 || tc.ExitCode != 0)
}

// shellOutputInfo describes how the shell call of tc ended. extra holds the
// remaining fields of its output's status line (see splitShellOutput).
func shellOutputInfo(tc hitl.ToolCard, extra []string) string {
	took := formatShortDur(time.Duration(tc.DurationMillis) * time.Millisecond)
	var parts []string
	switch {
	case tc.TimedOut:
		parts = append(parts, "timed out after "+took)
	case tc.Status == "canceled":
		parts = append(parts, "canceled after "+took)
	default:
		parts = append(parts, fmt.Sprintf("exit code %d", tc.ExitCode), "took "+took)
	}
	switch {
	case tc.HasSpill:
		parts = append(parts, "output shortened below; the full log is saved")
	case tc.Truncated:
		parts = append(parts, "output shortened")
	}
	return strings.Join(append(parts, extra...), "  •  ")
}

// splitShellOutput splits the status line that starts a finished command's
// output off it. extra holds the status fields other than the exit code,
// duration, and outcome, which the card shows from its own fields.
func splitShellOutput(out string) (extra []string, body string) {
	if !strings.HasPrefix(out, "exit_code: ") {
		return nil, out
	}
	status, body, _ := strings.Cut(out, "\n")
	for _, field := range strings.Split(status, " | ") {
		name, _, _ := strings.Cut(field, ":")
		switch name {
		case "exit_code", "duration_ms", "timed_out", "canceled":
		default:
			extra = append(extra, field)
		}
	}
	return extra, body
}

// formatShortDur formats d with sub-second precision while it is short.
func formatShortDur(d time.Duration) string {
	switch {
	case d < 0:
		return "0 ms"
	case d < time.Second:
		return fmt.Sprintf("%d ms", d.Milliseconds())
	case d < 10*time.Second:
		return fmt.Sprintf("%.1f s", d.Truncate(100*time.Millisecond).Seconds())
	default:
		return formatDur(d)
	}
}

// toolSection lays out one part of an expanded tool card: a line that
// separates it from the part above, a title, and body in the card's full
// width. action, if set, is a button beside the title.
func (a *App) toolSection(title string, action *widget.Clickable, body layout.Widget) layout.FlexChild {
	return layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		return layout.Inset{Top: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(drawDividerH),
				layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							lbl := material.Caption(a.th, title)
							lbl.Font.Weight = font.Bold
							lbl.Color = uiPalette.TextMuted
							return lbl.Layout(gtx)
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							if action == nil {
								return layout.Dimensions{}
							}
							return drawActionButton(gtx, a.th, action, "Copy", uiPalette.TextMuted, uiPalette.Card)
						}),
					)
				}),
				layout.Rigid(layout.Spacer{Height: unit.Dp(5)}.Layout),
				layout.Rigid(body),
			)
		})
	})
}

// caption lays out a line of small muted text.
func (a *App) caption(gtx layout.Context, s string) layout.Dimensions {
	lbl := material.Caption(a.th, s)
	lbl.Color = uiPalette.TextMuted
	return lbl.Layout(gtx)
}

// toolArgumentsSection shows what the call of tc does.
func (a *App) toolArgumentsSection(gtx layout.Context, key toolCardKey, tc hitl.ToolCard) layout.FlexChild {
	args := a.toolArguments(key, tc)
	id := "tool-args:" + key.String()
	copyBtn := a.copyClick(id)
	if copyBtn.Clicked(gtx) {
		copyToClipboard(gtx, args.text)
	}
	return a.toolSection(args.title, copyBtn, func(gtx layout.Context) layout.Dimensions {
		st := codeStyle(codeTextSize)
		st.display = displayUntrusted
		rows := []layout.FlexChild{layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.layoutSource(gtx, id, args.text, st)
		})}
		if len(args.notes) > 0 {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.caption(gtx, escapeInvisibleRunes(strings.Join(args.notes, "  •  ")))
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// toolReviewerSection shows the reviewer's verdict and reasoning.
func (a *App) toolReviewerSection(key toolCardKey, tc hitl.ToolCard) layout.FlexChild {
	title := "REVIEWER"
	if tc.ReviewerVerdict != "" {
		title += " • " + strings.ToUpper(strings.ReplaceAll(tc.ReviewerVerdict, "_", " "))
	}
	return a.toolSection(title, nil, func(gtx layout.Context) layout.Dimensions {
		th := a.mdTheme(defaultMDTheme())
		th.BaseSize = secondaryTextSize
		var rows []layout.FlexChild
		if tc.ReviewerReason != "" {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutMarkdown(gtx, "rev:"+key.String(), escapeInvisibleRunes(tc.ReviewerReason), th)
			}))
		}
		if tc.ReviewerSuggestedFix != "" {
			rows = append(rows,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(2)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return a.caption(gtx, "Suggested fix")
					})
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutMarkdown(gtx, "revfix:"+key.String(), escapeInvisibleRunes(tc.ReviewerSuggestedFix), th)
				}),
			)
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}
