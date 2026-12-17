# TODO

- **Native clipboard image paste in the Gio composer:** Support pasting screenshots and images directly from the OS clipboard (Windows, macOS, and Linux) into the prompt composer without saving to a file first (Gio's built-in `io/clipboard` is text-focused, so this requires small OS-specific clipboard shims alongside the existing native file-picker attachment flow).
