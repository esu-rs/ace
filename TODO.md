# TODO

- **Native macOS file picker (`filepicker_darwin.go`):** Implement the GUI Attach button on macOS using AppKit `NSOpenPanel` (macOS currently supports drag-and-drop only, while Windows and Linux have native file pickers).
- **Native clipboard image paste in the Gio composer:** Support pasting screenshots and images directly from the OS clipboard (Windows, macOS, and Linux) into the prompt composer without saving to a file first (Gio's built-in `io/clipboard` is text-focused, so this requires small OS-specific clipboard shims alongside the file-attachment flow).
- **Web search and browsing tool call(s):** Add first-class web search and URL fetching/browsing tool call(s) so the agent can query live documentation, papers, and web pages cleanly with reviewer oversight, output bounds, and privacy/security guards rather than crafting ad-hoc `curl` commands via `shell`.
