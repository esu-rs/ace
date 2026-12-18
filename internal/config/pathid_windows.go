//go:build windows

package config

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// volumeNameGUID asks GetFinalPathNameByHandle for \\?\Volume{GUID}\ paths,
// which name local volumes uniquely regardless of drive letters or mounted
// folders. It fails for network paths.
const volumeNameGUID = 0x1

// openForIdentity opens p without requesting data access, following symlinks
// and junctions, so its identity and final path can be queried.
func openForIdentity(p string) (windows.Handle, error) {
	h, err := openForIdentityRaw(p)
	if err == nil || len(p) < 248 || strings.HasPrefix(p, `\\?\`) || !filepath.IsAbs(p) {
		return h, err
	}
	ext := toExtendedWindowsPath(p)
	if ext == "" || ext == p {
		return h, err
	}
	return openForIdentityRaw(ext)
}

func openForIdentityRaw(p string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

func toExtendedWindowsPath(p string) string {
	clean := filepath.Clean(strings.ReplaceAll(p, "/", `\`))
	if strings.HasPrefix(clean, `\\?\`) {
		return clean
	}
	if strings.HasPrefix(clean, `\\`) {
		return `\\?\UNC\` + strings.TrimPrefix(clean, `\\`)
	}
	if len(clean) >= 2 && clean[1] == ':' {
		return `\\?\` + clean
	}
	return ""
}

// finalPathGUID returns the lowercase canonical path of an open handle with
// every symlink, junction, and mount point resolved. ok is false for network
// paths and on error.
func finalPathGUID(h windows.Handle) (string, bool) {
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), volumeNameGUID)
		if err != nil || n == 0 {
			return "", false
		}
		if int(n) < len(buf) {
			return strings.ToLower(windows.UTF16ToString(buf[:n])), true
		}
		buf = make([]uint16, n+1)
	}
}

func finalPathOf(p string) (string, bool) {
	h, err := openForIdentity(p)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	return finalPathGUID(h)
}

// finalPathInside reports whether targetPath, or its deepest existing
// ancestor, resolves (through symlinks, junctions, and mounted folders) to a
// location inside harnessDir. filepath.EvalSymlinks does not resolve
// junctions, so the lexical checks alone would miss a junction into the
// harness.
func finalPathInside(harnessDir, targetPath string) bool {
	hFinal, ok := finalPathOf(harnessDir)
	if !ok {
		return false
	}
	abs, err := filepath.Abs(targetPath)
	if err != nil {
		return false
	}
	for cur := abs; ; {
		if tFinal, ok := finalPathOf(cur); ok {
			return tFinal == hFinal || strings.HasPrefix(tFinal, strings.TrimSuffix(hFinal, `\`)+`\`)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// canSkipIdentityWalk reports whether targetPath cannot alias an entry inside
// harnessDir once its resolved final path has already been verified outside
// harnessDir: either a regular local file with a single hard link, or a
// non-reparse local directory (NTFS does not allow directory hard links, and
// junctions/mount points are already resolved by finalPathInside).
func canSkipIdentityWalk(targetPath string) bool {
	h, err := openForIdentity(targetPath)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return false
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 && fi.NumberOfLinks != 1 {
		return false
	}
	_, local := finalPathGUID(h)
	return local
}

// openFileFastPath inspects an already-opened *os.File handle directly so
// normal single-link local files outside harnessDir skip walking the harness
// tree without introducing a TOCTOU window.
func openFileFastPath(harnessDir string, f *os.File, _ os.FileInfo) (decided, inside bool) {
	if f == nil {
		return false, false
	}
	hFinal, ok := finalPathOf(harnessDir)
	if !ok {
		return false, false
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return false, false
	}
	var (
		fi     windows.ByHandleFileInformation
		fiErr  error
		tFinal string
		tOK    bool
	)
	if err := rc.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		fiErr = windows.GetFileInformationByHandle(h, &fi)
		if fiErr == nil {
			tFinal, tOK = finalPathGUID(h)
		}
	}); err != nil || fiErr != nil || !tOK {
		return false, false
	}
	if tFinal == hFinal || strings.HasPrefix(tFinal, strings.TrimSuffix(hFinal, `\`)+`\`) {
		return true, true
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, false
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 || fi.NumberOfLinks == 1 {
		return true, false
	}
	return false, false
}
